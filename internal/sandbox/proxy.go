package sandbox

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/netutil"
)

// ProxyUserinfoEnv names the one environment variable that carries the
// upstream proxy's userinfo from `shachar worker` to the Linux
// _sandbox-proxy-bridge helper, so credentials never appear on argv.
const ProxyUserinfoEnv = "SHACHAR_SANDBOX_PROXY_USERINFO"

const (
	proxyDialTimeout = 15 * time.Second
	// udsPathLimit keeps the relay socket path well under the 108-byte
	// sockaddr_un limit (104 on macOS).
	udsPathLimit = 96
	udsDirPrefix = "shachar-px-"
	udsSockName  = "r.sock"
)

// proxyEnvVars are the variables rewritten to point the agent at the relay.
var proxyEnvVars = []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy"}

// proxyEnvUnset are the variables removed so nothing bypasses the relay.
var proxyEnvUnset = []string{"NO_PROXY", "no_proxy"}

// UpstreamProxy is a validated upstream HTTP(S) proxy the relay forwards to.
// User is held in memory only and is never included in an error or log line.
type UpstreamProxy struct {
	// Scheme is "http" (plain TCP to the proxy) or "https" (TLS to the proxy).
	Scheme string
	// Host is the proxy host without brackets or port; it is the TLS ServerName.
	Host string
	// Port is the proxy port, defaulted from the scheme.
	Port string
	// User is the proxy userinfo, or nil.
	User *url.Userinfo
}

// HostPort returns the dialable "host:port" of the upstream proxy.
func (u UpstreamProxy) HostPort() string { return net.JoinHostPort(u.Host, u.Port) }

// ResolveUpstreamProxy picks the upstream proxy for network = "proxy-only":
// cfgProxy ([worker.sandbox] proxy), then HTTPS_PROXY, https_proxy,
// HTTP_PROXY, http_proxy. It fails closed (errs.Configf) when none is set,
// when the chosen value is malformed, and when the upstream targets the local
// shachar-server (serverAddr, default config.DefaultServerAddress), which an
// agent must never reach through the relay. Errors name only the source of the
// value, never the URL or its userinfo.
func ResolveUpstreamProxy(cfgProxy, serverAddr string, lookupEnv func(string) (string, bool)) (UpstreamProxy, error) {
	source, raw := "[worker.sandbox] proxy", strings.TrimSpace(cfgProxy)
	if raw == "" {
		source = ""
		if lookupEnv != nil {
			for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
				if v, ok := lookupEnv(name); ok && strings.TrimSpace(v) != "" {
					source, raw = name, strings.TrimSpace(v)
					break
				}
			}
		}
	}
	if raw == "" {
		return UpstreamProxy{}, errs.Configf(`network "proxy-only" requires an upstream proxy: set [worker.sandbox] proxy, HTTPS_PROXY or HTTP_PROXY`)
	}
	up, ok := parseUpstream(raw)
	if !ok {
		return UpstreamProxy{}, errs.Configf(`network "proxy-only": the upstream proxy from %s is not a valid http:// or https:// URL with a host`, source)
	}
	if targetsLocalServer(up, serverAddr) {
		return UpstreamProxy{}, errs.Configf(`network "proxy-only": the upstream proxy from %s targets the local shachar-server address; refusing so the agent cannot reach the hub`, source)
	}
	return up, nil
}

// parseUpstream parses without ever echoing raw (url.Parse errors embed it).
func parseUpstream(raw string) (UpstreamProxy, bool) {
	if strings.ContainsFunc(raw, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return UpstreamProxy{}, false
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		return UpstreamProxy{}, false
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || u.Hostname() == "" {
		return UpstreamProxy{}, false
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if scheme == "https" {
			port = "443"
		}
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return UpstreamProxy{}, false
	}
	return UpstreamProxy{Scheme: scheme, Host: u.Hostname(), Port: port, User: u.User}, true
}

// targetsLocalServer reports whether up addresses the local shachar-server:
// same port AND (both hosts loopback/wildcard OR identical host names).
func targetsLocalServer(up UpstreamProxy, serverAddr string) bool {
	if strings.TrimSpace(serverAddr) == "" {
		serverAddr = config.DefaultServerAddress
	}
	sHost, sPort, err := net.SplitHostPort(strings.TrimSpace(serverAddr))
	if err != nil {
		// An unparseable server address cannot be compared; fail closed.
		return true
	}
	if up.Port != sPort {
		return false
	}
	if isLocalHost(up.Host) && isLocalHost(sHost) {
		return true
	}
	return normalizeHost(up.Host) == normalizeHost(sHost)
}

func normalizeHost(h string) string {
	h = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(h), "."))
	if i := strings.IndexByte(h, '%'); i >= 0 {
		h = h[:i]
	}
	return strings.Trim(h, "[]")
}

// isLocalHost reports loopback or wildcard hosts; an empty host (":7420")
// binds every interface and so counts as a wildcard.
func isLocalHost(h string) bool {
	h = normalizeHost(h)
	if h == "" || h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

// ProxyEnvOverrides returns the six proxy variables pointing at the relay on
// 127.0.0.1:port, carrying user as http://[userinfo@]127.0.0.1:<port>.
func ProxyEnvOverrides(port int, user *url.Userinfo) map[string]string {
	u := url.URL{Scheme: "http", User: user, Host: net.JoinHostPort("127.0.0.1", strconv.Itoa(port))}
	out := make(map[string]string, len(proxyEnvVars))
	for _, name := range proxyEnvVars {
		out[name] = u.String()
	}
	return out
}

// ProxyEnvUnset returns the variables that must be removed from the agent's
// environment (NO_PROXY/no_proxy) so no destination bypasses the relay.
func ProxyEnvUnset() []string { return append([]string(nil), proxyEnvUnset...) }

// streamServer accepts connections on ln and pipes each to a freshly dialled
// peer until closed. Closing it stops the accept loop, severs live
// connections and waits for every goroutine.
type streamServer struct {
	ln     net.Listener
	dial   func(context.Context) (net.Conn, error)
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
	once   sync.Once
}

func newStreamServer(parent context.Context, ln net.Listener, dial func(context.Context) (net.Conn, error)) *streamServer {
	ctx, cancel := context.WithCancel(parent)
	s := &streamServer{ln: ln, dial: dial, ctx: ctx, cancel: cancel, conns: map[net.Conn]struct{}{}}
	s.wg.Add(2)
	go func() {
		defer s.wg.Done()
		s.acceptLoop()
	}()
	go func() { // context cancellation (parent or Close) tears everything down
		defer s.wg.Done()
		<-ctx.Done()
		s.shutdown()
	}()
	return s
}

func (s *streamServer) acceptLoop() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			if s.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			var ne net.Error
			if errors.As(err, &ne) && ne.Timeout() {
				continue
			}
			return
		}
		if !s.track(c) {
			_ = c.Close()
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.handle(c)
		}()
	}
}

func (s *streamServer) track(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return false
	}
	s.conns[c] = struct{}{}
	return true
}

func (s *streamServer) untrack(c net.Conn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
	_ = c.Close()
}

func (s *streamServer) handle(client net.Conn) {
	defer s.untrack(client)
	peer, err := s.dial(s.ctx)
	if err != nil {
		return
	}
	if !s.track(peer) {
		_ = peer.Close()
		return
	}
	defer s.untrack(peer)
	pipe(client, peer)
}

func (s *streamServer) shutdown() {
	s.mu.Lock()
	s.closed = true
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	_ = s.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
}

// Close stops accepting, closes live connections and waits. Idempotent.
func (s *streamServer) Close() {
	s.once.Do(func() {
		s.cancel()
		s.wg.Wait()
	})
}

// pipe copies a↔b until both directions end, propagating half-close so a
// finished request body (or response) reaches the far side as EOF while the
// other direction keeps flowing. A copy error closes both ends at once.
func pipe(a, b net.Conn) {
	var wg sync.WaitGroup
	wg.Add(2)
	cp := func(dst, src net.Conn) {
		defer wg.Done()
		if _, err := io.Copy(dst, src); err != nil {
			_ = dst.Close()
			_ = src.Close()
			return
		}
		closeWrite(dst)
	}
	go cp(a, b)
	go cp(b, a)
	wg.Wait()
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// upstreamDialer returns a dial func for up: raw TCP for http://, TLS with
// ServerName and the merged system/custom CA pool for https://.
func upstreamDialer(up UpstreamProxy) (func(context.Context) (net.Conn, error), error) {
	nd := &net.Dialer{Timeout: proxyDialTimeout}
	addr := up.HostPort()
	if up.Scheme != "https" {
		return func(ctx context.Context) (net.Conn, error) { return nd.DialContext(ctx, "tcp", addr) }, nil
	}
	pool, err := netutil.RootCAs()
	if err != nil {
		return nil, errs.Configf(`network "proxy-only": loading CA bundles for the https upstream proxy: %v`, err)
	}
	td := &tls.Dialer{NetDialer: nd, Config: &tls.Config{ServerName: up.Host, RootCAs: pool, MinVersion: tls.VersionTLS12}}
	return func(ctx context.Context) (net.Conn, error) { return td.DialContext(ctx, "tcp", addr) }, nil
}

// ProxyRelay is a running host-side relay to the upstream proxy: a raw byte
// forwarder (no HTTP parsing, no TLS termination) so CONNECT tunnels and
// Proxy-Authorization headers pass through untouched.
type ProxyRelay struct {
	srv      *streamServer
	upstream UpstreamProxy
	addr     string // TCP "127.0.0.1:port" or UDS path
	port     int
	udsDir   string
	once     sync.Once
}

// StartTCPProxyRelay binds 127.0.0.1:0 and relays each connection to upstream.
// Used where the sandbox can reach loopback TCP directly (macOS Seatbelt).
func StartTCPProxyRelay(upstream UpstreamProxy) (*ProxyRelay, error) {
	dial, err := upstreamDialer(upstream)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, errs.Configf(`network "proxy-only": binding the proxy relay: %v`, err)
	}
	r := &ProxyRelay{upstream: upstream, addr: ln.Addr().String(), port: ln.Addr().(*net.TCPAddr).Port}
	r.srv = newStreamServer(context.Background(), ln, dial)
	return r, nil
}

// StartUDSProxyRelay relays a Unix socket to upstream, for a sandbox with no
// network namespace access (Linux bwrap --unshare-net). It makes a 0700
// directory under tempDir (or /tmp when tempDir would push the socket path to
// 96 bytes or more) holding a 0600 r.sock; Close removes the directory.
func StartUDSProxyRelay(upstream UpstreamProxy, tempDir string) (*ProxyRelay, error) {
	dial, err := upstreamDialer(upstream)
	if err != nil {
		return nil, err
	}
	base := tempDir
	if base == "" {
		base = os.TempDir()
	}
	if len(filepath.Join(base, udsDirPrefix+"0000000000", udsSockName)) >= udsPathLimit {
		base = "/tmp"
	}
	dir, err := os.MkdirTemp(base, udsDirPrefix)
	if err != nil {
		return nil, errs.Configf(`network "proxy-only": creating the relay socket directory: %v`, err)
	}
	fail := func(err error) (*ProxyRelay, error) {
		_ = os.RemoveAll(dir)
		return nil, errs.Configf(`network "proxy-only": binding the proxy relay socket: %v`, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fail(err)
	}
	sock := filepath.Join(dir, udsSockName)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return fail(err)
	}
	if err := os.Chmod(sock, 0o600); err != nil {
		_ = ln.Close()
		return fail(err)
	}
	r := &ProxyRelay{upstream: upstream, addr: sock, udsDir: dir}
	r.srv = newStreamServer(context.Background(), ln, dial)
	return r, nil
}

// Addr returns the relay's TCP "127.0.0.1:port" or, for a UDS relay, its socket path.
func (r *ProxyRelay) Addr() string { return r.addr }

// Port returns the bound loopback port of a TCP relay (0 for a UDS relay).
func (r *ProxyRelay) Port() int { return r.port }

// SocketPath returns the UDS relay's socket path ("" for a TCP relay).
func (r *ProxyRelay) SocketPath() string {
	if r.udsDir == "" {
		return ""
	}
	return r.addr
}

// Dir returns the UDS relay's private directory ("" for a TCP relay).
func (r *ProxyRelay) Dir() string { return r.udsDir }

// EnvOverrides returns the proxy variables for an agent that reaches a TCP
// relay directly: http://[userinfo@]127.0.0.1:<port>. For a UDS relay the
// bridge builds them inside the sandbox via ProxyEnvOverrides.
func (r *ProxyRelay) EnvOverrides() map[string]string {
	return ProxyEnvOverrides(r.port, r.upstream.User)
}

// EnvUnset returns the variables to remove (NO_PROXY, no_proxy).
func (r *ProxyRelay) EnvUnset() []string { return ProxyEnvUnset() }

// Close stops the relay, severs active connections, waits for its goroutines
// and removes a UDS relay's directory. Safe to call more than once.
func (r *ProxyRelay) Close() error {
	r.once.Do(func() {
		r.srv.Close()
		if r.udsDir != "" {
			_ = os.RemoveAll(r.udsDir)
		}
	})
	return nil
}

// UDSBridge is a running in-sandbox TCP→UDS forwarder.
type UDSBridge struct {
	srv  *streamServer
	addr net.Addr
}

// RunTCPToUDSBridge binds 127.0.0.1:0 and forwards every accepted TCP
// connection to the Unix socket at udsPath, with half-close propagation. It
// returns once bound; the caller reads Port (to build proxy env vars) and
// calls Close, or cancels ctx, to stop it.
func RunTCPToUDSBridge(ctx context.Context, udsPath string) (*UDSBridge, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	nd := &net.Dialer{Timeout: proxyDialTimeout}
	dial := func(ctx context.Context) (net.Conn, error) { return nd.DialContext(ctx, "unix", udsPath) }
	return &UDSBridge{srv: newStreamServer(ctx, ln, dial), addr: ln.Addr()}, nil
}

// Addr returns the bound loopback address.
func (b *UDSBridge) Addr() net.Addr { return b.addr }

// Port returns the bound loopback port.
func (b *UDSBridge) Port() int { return b.addr.(*net.TCPAddr).Port }

// Close stops the bridge and waits for its goroutines. Idempotent.
func (b *UDSBridge) Close() error {
	b.srv.Close()
	return nil
}
