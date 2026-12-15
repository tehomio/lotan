package sandbox

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/netutil"
)

func envOf(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestProxyResolveUpstreamPrecedence(t *testing.T) {
	all := map[string]string{
		"HTTPS_PROXY": "http://a.example:1",
		"https_proxy": "http://b.example:2",
		"HTTP_PROXY":  "http://c.example:3",
		"http_proxy":  "http://d.example:4",
	}
	cases := []struct {
		name     string
		cfg      string
		drop     []string
		wantHost string
		set      map[string]string
	}{
		{"config wins", "http://cfg.example:9", nil, "cfg.example", nil},
		{"HTTPS_PROXY", "", nil, "a.example", nil},
		{"https_proxy", "", []string{"HTTPS_PROXY"}, "b.example", nil},
		{"HTTP_PROXY", "", []string{"HTTPS_PROXY", "https_proxy"}, "c.example", nil},
		{"http_proxy", "", []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY"}, "d.example", nil},
		{"empty values are skipped", "", []string{"HTTPS_PROXY", "https_proxy"}, "c.example", map[string]string{"HTTPS_PROXY": "  "}},
	}
	for _, tc := range cases {
		env := map[string]string{}
		for k, v := range all {
			env[k] = v
		}
		for _, k := range tc.drop {
			delete(env, k)
		}
		for k, v := range tc.set {
			env[k] = v
		}
		up, err := ResolveUpstreamProxy(tc.cfg, "", envOf(env))
		if err != nil || up.Host != tc.wantHost {
			t.Errorf("%s: got %+v, %v; want host %s", tc.name, up, err, tc.wantHost)
		}
	}
}

func TestProxyResolveDefaultsAndKeepsUserinfo(t *testing.T) {
	up, err := ResolveUpstreamProxy("https://alice:s3cret@proxy.corp", "", envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	if up.Scheme != "https" || up.Port != "443" || up.HostPort() != "proxy.corp:443" {
		t.Errorf("https default = %+v", up)
	}
	if pw, _ := up.User.Password(); up.User.Username() != "alice" || pw != "s3cret" {
		t.Errorf("userinfo not preserved: %v", up.User)
	}
	up, err = ResolveUpstreamProxy("http://[2001:db8::1]", "", envOf(nil))
	if err != nil || up.HostPort() != "[2001:db8::1]:80" {
		t.Errorf("http/ipv6 default = %+v, %v", up, err)
	}
}

func TestProxyResolveFailsClosedWithoutLeaking(t *testing.T) {
	cases := map[string]string{
		"absent":       "",
		"socks scheme": "socks5://user:s3cret@proxy.corp:1080",
		"bad port":     "http://user:s3cret@proxy.corp:99999",
		"no host":      "http://user:s3cret@:8080",
		"parse error":  "http://user:s3cret@proxy.corp:80%zz",
	}
	for name, raw := range cases {
		env := map[string]string{}
		if raw != "" {
			env["HTTPS_PROXY"] = raw
		}
		_, err := ResolveUpstreamProxy("", "", envOf(env))
		if !errors.Is(err, errs.ErrConfig) {
			t.Errorf("%s: err = %v, want errs.ErrConfig", name, err)
			continue
		}
		for _, leak := range []string{"s3cret", "user:", "proxy.corp"} {
			if strings.Contains(err.Error(), leak) {
				t.Errorf("%s: error leaks %q: %v", name, leak, err)
			}
		}
	}
	if _, err := ResolveUpstreamProxy("", "", nil); !errors.Is(err, errs.ErrConfig) {
		t.Errorf("nil lookup: err = %v", err)
	}
}

func TestProxyResolveRefusesLocalShachar(t *testing.T) {
	cases := []struct {
		proxy, server string
		refuse        bool
	}{
		{"http://127.0.0.1:7420", "", true},
		{"http://localhost:7420", "", true},
		{"http://LOCALHOST.:7420", "", true},
		{"http://[::1]:7420", "", true},
		{"http://0.0.0.0:7420", "", true},
		{"http://[::]:7420", "", true},
		{"http://127.0.0.2:7420", "", true},
		{"http://localhost:7420", "0.0.0.0:7420", true},
		{"http://127.0.0.1:9000", "[::1]:9000", true},
		{"http://127.0.0.1:9000", ":9000", true},
		{"http://hub.corp:9000", "HUB.corp:9000", true},
		{"http://127.0.0.1:7420", "garbage", true},
		{"http://127.0.0.1:3128", "", false},
		{"http://hub.corp:7421", "hub.corp:7420", false},
		{"http://proxy.corp:7420", "", false},
		{"http://proxy.corp:9000", "hub.corp:9000", false},
	}
	for _, tc := range cases {
		_, err := ResolveUpstreamProxy(tc.proxy, tc.server, envOf(nil))
		if tc.refuse && !errors.Is(err, errs.ErrConfig) {
			t.Errorf("proxy %s server %q: err = %v, want refusal", tc.proxy, tc.server, err)
		}
		if !tc.refuse && err != nil {
			t.Errorf("proxy %s server %q: unexpected error %v", tc.proxy, tc.server, err)
		}
	}
}

// fakeProxy is a minimal real HTTP proxy: it tunnels CONNECT and forwards
// absolute-URI requests, recording the Proxy-Authorization it saw.
type fakeProxy struct {
	srv  *httptest.Server
	mu   sync.Mutex
	auth []string
}

func newFakeProxy(t *testing.T, useTLS bool) *fakeProxy {
	t.Helper()
	fp := &fakeProxy{}
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fp.mu.Lock()
		fp.auth = append(fp.auth, r.Header.Get("Proxy-Authorization"))
		fp.mu.Unlock()
		if r.Method == http.MethodConnect {
			dst, err := net.Dial("tcp", r.Host)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			conn, _, err := w.(http.Hijacker).Hijack()
			if err != nil {
				_ = dst.Close()
				return
			}
			_, _ = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
			go func() { _, _ = io.Copy(dst, conn); _ = dst.Close() }()
			go func() { _, _ = io.Copy(conn, dst); _ = conn.Close() }()
			return
		}
		r.RequestURI = ""
		resp, err := http.DefaultTransport.RoundTrip(r)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer func() { _ = resp.Body.Close() }()
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
	if useTLS {
		fp.srv = httptest.NewTLSServer(h)
	} else {
		fp.srv = httptest.NewServer(h)
	}
	t.Cleanup(fp.srv.Close)
	return fp
}

func (fp *fakeProxy) upstream(t *testing.T, userinfo string) UpstreamProxy {
	t.Helper()
	u, err := url.Parse(fp.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	if userinfo != "" {
		name, pass, _ := strings.Cut(userinfo, ":")
		u.User = url.UserPassword(name, pass)
	}
	up, err := ResolveUpstreamProxy(u.String(), "127.0.0.1:1", envOf(nil))
	if err != nil {
		t.Fatal(err)
	}
	return up
}

func (fp *fakeProxy) auths() []string {
	fp.mu.Lock()
	defer fp.mu.Unlock()
	return append([]string(nil), fp.auth...)
}

func basicAuth(user, pass string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
}

// trustPEM writes cert as a CA bundle and points SHACHAR_CA_BUNDLE at it.
func trustCert(t *testing.T, cert *x509.Certificate) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(netutil.CABundleEnv, path)
}

func clientVia(proxyURL string, rootCAs *x509.CertPool) *http.Client {
	pu, _ := url.Parse(proxyURL)
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			Proxy:           http.ProxyURL(pu),
			TLSClientConfig: &tls.Config{RootCAs: rootCAs, MinVersion: tls.VersionTLS12},
		},
	}
}

func get(t *testing.T, c *http.Client, target string) string {
	t.Helper()
	resp, err := c.Get(target)
	if err != nil {
		t.Fatalf("GET %s: %v", target, err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: status %d: %s", target, resp.StatusCode, b)
	}
	return string(b)
}

func TestProxyTCPRelayForwardsHTTPWithProxyAuthorization(t *testing.T) {
	fp := newFakeProxy(t, false)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "plain-ok") }))
	defer target.Close()

	relay, err := StartTCPProxyRelay(fp.upstream(t, "alice:s3cret"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relay.Close() }()

	env := relay.EnvOverrides()
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy"} {
		want := "http://alice:s3cret@127.0.0.1:" + strconv.Itoa(relay.Port())
		if env[name] != want {
			t.Errorf("%s = %q, want %q", name, env[name], want)
		}
	}
	if got := relay.EnvUnset(); len(got) != 2 || got[0] != "NO_PROXY" || got[1] != "no_proxy" {
		t.Errorf("EnvUnset = %v", got)
	}
	if !strings.HasPrefix(relay.Addr(), "127.0.0.1:") {
		t.Errorf("relay bound %q, want loopback", relay.Addr())
	}

	if got := get(t, clientVia(env["HTTP_PROXY"], nil), target.URL); got != "plain-ok" {
		t.Errorf("body = %q", got)
	}
	if got := fp.auths(); len(got) != 1 || got[0] != basicAuth("alice", "s3cret") {
		t.Errorf("upstream saw Proxy-Authorization %v, want the client's Basic credentials", got)
	}
}

func TestProxyTCPRelayOmitsUserinfoWhenUpstreamHasNone(t *testing.T) {
	fp := newFakeProxy(t, false)
	relay, err := StartTCPProxyRelay(fp.upstream(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relay.Close() }()
	if got, want := relay.EnvOverrides()["HTTPS_PROXY"], "http://127.0.0.1:"+strconv.Itoa(relay.Port()); got != want {
		t.Errorf("HTTPS_PROXY = %q, want %q", got, want)
	}
}

func TestProxyTCPRelayTunnelsHTTPSConnect(t *testing.T) {
	fp := newFakeProxy(t, false)
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "tls-ok") }))
	defer target.Close()
	pool := x509.NewCertPool()
	pool.AddCert(target.Certificate())

	relay, err := StartTCPProxyRelay(fp.upstream(t, "bob:hunter2"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relay.Close() }()

	// End-to-end TLS: the client verifies the target's certificate, so the
	// relay cannot have terminated TLS.
	if got := get(t, clientVia(relay.EnvOverrides()["HTTPS_PROXY"], pool), target.URL); got != "tls-ok" {
		t.Errorf("body = %q", got)
	}
	if got := fp.auths(); len(got) != 1 || got[0] != basicAuth("bob", "hunter2") {
		t.Errorf("CONNECT Proxy-Authorization = %v", got)
	}
}

func TestProxyTCPRelayDialsHTTPSUpstreamWithCustomCA(t *testing.T) {
	fp := newFakeProxy(t, true)
	trustCert(t, fp.srv.Certificate())
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "via-tls-proxy") }))
	defer target.Close()

	up := fp.upstream(t, "carol:pw")
	if up.Scheme != "https" {
		t.Fatalf("scheme = %s", up.Scheme)
	}
	relay, err := StartTCPProxyRelay(up)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relay.Close() }()

	// The agent speaks plain HTTP to the loopback relay; the relay speaks TLS upstream.
	if got := get(t, clientVia(relay.EnvOverrides()["HTTP_PROXY"], nil), target.URL); got != "via-tls-proxy" {
		t.Errorf("body = %q", got)
	}
	if got := fp.auths(); len(got) != 1 || got[0] != basicAuth("carol", "pw") {
		t.Errorf("Proxy-Authorization = %v", got)
	}
}

func TestProxyTCPRelayRefusesUntrustedHTTPSUpstream(t *testing.T) {
	// Isolate from any ambient CA bundles so the test CA is genuinely unknown.
	for _, k := range []string{netutil.CABundleEnv, "SSL_CERT_FILE", "REQUESTS_CA_BUNDLE"} {
		t.Setenv(k, "")
	}
	fp := newFakeProxy(t, true)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "must-not-arrive") }))
	defer target.Close()

	relay, err := StartTCPProxyRelay(fp.upstream(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relay.Close() }()
	resp, err := clientVia(relay.EnvOverrides()["HTTP_PROXY"], nil).Get(target.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatalf("request through an upstream with an untrusted certificate succeeded: %s", resp.Status)
	}
	if len(fp.auths()) != 0 {
		t.Errorf("upstream received a request despite failed verification")
	}
}

func TestProxyTCPRelayFailsClosedOnUnreadableCABundle(t *testing.T) {
	t.Setenv(netutil.CABundleEnv, filepath.Join(t.TempDir(), "missing.pem"))
	up := UpstreamProxy{Scheme: "https", Host: "proxy.corp", Port: "443"}
	relay, err := StartTCPProxyRelay(up)
	if err == nil {
		_ = relay.Close()
		t.Fatal("StartTCPProxyRelay succeeded with an unreadable SHACHAR_CA_BUNDLE")
	}
	if !errors.Is(err, errs.ErrConfig) {
		t.Errorf("err = %v, want errs.ErrConfig", err)
	}
}

// halfCloseUpstream reads until EOF, then answers; it only works if the relay
// propagates the client's half-close.
func halfCloseUpstream(t *testing.T) UpstreamProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				b, _ := io.ReadAll(c)
				_, _ = c.Write([]byte("echo:" + string(b)))
			}()
		}
	}()
	return UpstreamProxy{Scheme: "http", Host: "127.0.0.1", Port: strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)}
}

func roundTripHalfClose(t *testing.T, network, addr string) {
	t.Helper()
	c, err := net.Dial(network, addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if err := c.(interface{ CloseWrite() error }).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	got, err := io.ReadAll(c)
	if err != nil || string(got) != "echo:hello" {
		t.Errorf("reply = %q, %v; want half-close propagated", got, err)
	}
}

func TestProxyTCPRelayPropagatesHalfClose(t *testing.T) {
	relay, err := StartTCPProxyRelay(halfCloseUpstream(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relay.Close() }()
	roundTripHalfClose(t, "tcp", relay.Addr())
}

func TestProxyTCPRelayCloseStopsListeningAndSeversConnections(t *testing.T) {
	// An upstream that never answers keeps the tunnel open.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = c.Close() }()
		}
	}()
	up := UpstreamProxy{Scheme: "http", Host: "127.0.0.1", Port: strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)}
	relay, err := StartTCPProxyRelay(up)
	if err != nil {
		t.Fatal(err)
	}
	addr := relay.Addr()
	live, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = live.Close() }()

	done := make(chan struct{})
	go func() { _ = relay.Close(); _ = relay.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return with a connection open")
	}
	_ = live.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := live.Read(make([]byte, 1)); err == nil {
		t.Error("live connection still open after Close")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Error("live connection was not severed by Close")
	}
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		_ = c.Close()
		t.Error("relay still accepts connections after Close")
	}
}

func TestProxyUDSRelayLayoutPermissionsAndCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets and modes")
	}
	base := t.TempDir()
	relay, err := StartUDSProxyRelay(halfCloseUpstream(t), base)
	if err != nil {
		t.Fatal(err)
	}
	sock, dir := relay.SocketPath(), relay.Dir()
	if filepath.Dir(sock) != dir || filepath.Base(sock) != "r.sock" {
		t.Errorf("socket %q not r.sock inside %q", sock, dir)
	}
	if len(sock) >= 96 {
		t.Errorf("socket path is %d bytes, want < 96", len(sock))
	}
	di, err := os.Stat(dir)
	if err != nil || di.Mode().Perm() != 0o700 {
		t.Errorf("dir mode = %v, %v; want 0700", di, err)
	}
	si, err := os.Stat(sock)
	if err != nil || si.Mode().Perm() != 0o600 || si.Mode()&os.ModeSocket == 0 {
		t.Errorf("socket mode = %v, %v; want 0600 socket", si, err)
	}
	roundTripHalfClose(t, "unix", sock)

	if err := relay.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dir still present after Close: %v", err)
	}
	if err := relay.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

func TestProxyUDSRelayFallsBackToTmpForDeepTempDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets")
	}
	deep := filepath.Join(t.TempDir(), strings.Repeat("d", 100))
	relay, err := StartUDSProxyRelay(halfCloseUpstream(t), deep)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relay.Close() }()
	if n := len(relay.SocketPath()); n >= 96 {
		t.Errorf("socket path is %d bytes, want < 96 (%s)", n, relay.SocketPath())
	}
	if strings.HasPrefix(relay.SocketPath(), deep) {
		t.Errorf("socket %q was not moved out of the deep temp dir", relay.SocketPath())
	}
	roundTripHalfClose(t, "unix", relay.SocketPath())
}

func TestProxyBridgeChainsTCPThroughUDSToUpstreamProxy(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets")
	}
	fp := newFakeProxy(t, false)
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "chain-ok") }))
	defer target.Close()
	pool := x509.NewCertPool()
	pool.AddCert(target.Certificate())

	relay, err := StartUDSProxyRelay(fp.upstream(t, "dave:pw"), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relay.Close() }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bridge, err := RunTCPToUDSBridge(ctx, relay.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = bridge.Close() }()
	if !strings.HasPrefix(bridge.Addr().String(), "127.0.0.1:") || bridge.Port() == 0 {
		t.Fatalf("bridge bound %v, want loopback ephemeral", bridge.Addr())
	}

	// The in-sandbox helper rebuilds the env from the userinfo it was handed.
	user := url.UserPassword("dave", "pw")
	proxyURL := ProxyEnvOverrides(bridge.Port(), user)["HTTPS_PROXY"]
	if got := get(t, clientVia(proxyURL, pool), target.URL); got != "chain-ok" {
		t.Errorf("body = %q", got)
	}
	if got := fp.auths(); len(got) != 1 || got[0] != basicAuth("dave", "pw") {
		t.Errorf("CONNECT Proxy-Authorization = %v", got)
	}
}

func TestProxyBridgeStopsWhenContextIsCancelled(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix sockets")
	}
	relay, err := StartUDSProxyRelay(halfCloseUpstream(t), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relay.Close() }()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bridge, err := RunTCPToUDSBridge(ctx, relay.SocketPath())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bridge.Close() })
	roundTripHalfClose(t, "tcp", bridge.Addr().String())

	addr := bridge.Addr().String()
	cancel()
	// Only the cancelled context may stop the bridge: Close is deferred to cleanup.
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err != nil {
			return
		}
		_ = c.Close()
		if time.Now().After(deadline) {
			t.Fatal("bridge still accepts connections 5s after cancel")
		}
		time.Sleep(20 * time.Millisecond)
	}
}
