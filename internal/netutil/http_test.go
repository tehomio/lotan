package netutil

import (
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// clearProxyEnv blanks every proxy variable so the host's own never leaks in.
func clearProxyEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy",
		"LOTAN_CA_BUNDLE", "SSL_CERT_FILE", "REQUESTS_CA_BUNDLE"} {
		t.Setenv(k, "")
	}
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#Universal HTTP proxy and custom CA adherence
func TestProxyIsTakenFromTheEnvironmentAndNoProxyBypassesIt(t *testing.T) {
	clearProxyEnv(t)
	hits := make(chan string, 4)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits <- r.URL.Host
		_, _ = io.WriteString(w, "via proxy")
	}))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)

	// A non-loopback name: Go never proxies loopback destinations.
	resp, err := NewHTTPClient(5*time.Second, true).Get("http://corp.example.test/x")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "via proxy" || len(hits) != 1 || <-hits != "corp.example.test" {
		t.Fatalf("request did not travel through the proxy: body %q", body)
	}

	// NO_PROXY: a stub dialer proves the direct dial without touching the network.
	t.Setenv("NO_PROXY", "corp.example.test")
	tr, err := NewHTTPTransport()
	if err != nil {
		t.Fatal(err)
	}
	var dialed []string
	tr.DialContext = func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		return nil, errors.New("stub dialer: no network")
	}
	if resp, err := (&http.Client{Transport: tr}).Get("http://corp.example.test/x"); err == nil {
		_ = resp.Body.Close()
		t.Fatal("the stub dialer refuses every connection")
	}
	if len(dialed) != 1 || dialed[0] != "corp.example.test:80" {
		t.Fatalf("NO_PROXY host dialed %v, want a direct dial of corp.example.test:80", dialed)
	}
	if len(hits) != 0 {
		t.Fatal("NO_PROXY host reached the proxy")
	}
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#Universal HTTP proxy and custom CA adherence
func TestCustomCABundleIsMergedWithoutDisablingVerification(t *testing.T) {
	clearProxyEnv(t)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()
	bundle := filepath.Join(t.TempDir(), "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(bundle, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	if resp, err := NewHTTPClient(5*time.Second, true).Get(srv.URL); err == nil {
		_ = resp.Body.Close()
		t.Fatal("an unknown authority must be refused without a bundle")
	}
	for _, env := range []string{"LOTAN_CA_BUNDLE", "SSL_CERT_FILE", "REQUESTS_CA_BUNDLE"} {
		t.Run(env, func(t *testing.T) {
			t.Setenv(env, bundle)
			resp, err := NewHTTPClient(5*time.Second, true).Get(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
		})
	}
	t.Run("explicit file", func(t *testing.T) {
		resp, err := NewHTTPClient(5*time.Second, true, bundle).Get(srv.URL)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
	})
}

func TestUnusableCABundleFailsClosed(t *testing.T) {
	clearProxyEnv(t)
	dir := t.TempDir()
	notPEM := filepath.Join(dir, "junk.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	for name, path := range map[string]string{"junk": notPEM, "missing": filepath.Join(dir, "absent.pem")} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("LOTAN_CA_BUNDLE", path)
			if _, err := NewHTTPTransport(); err == nil || !strings.Contains(err.Error(), path) {
				t.Fatalf("NewHTTPTransport error = %v, want one naming %s", err, path)
			}
			if resp, err := NewHTTPClient(time.Second, true).Get(srv.URL); err == nil {
				_ = resp.Body.Close()
				t.Fatal("a client whose CA bundle failed to load must not send requests")
			}
		})
	}
	// The pre-Lotan SHACHAR_CA_BUNDLE is not read: an unusable one does not fail the transport.
	t.Run("legacy spelling is ignored", func(t *testing.T) {
		t.Setenv("LOTAN_CA_BUNDLE", "")
		t.Setenv("SHACHAR_CA_BUNDLE", notPEM)
		if _, err := NewHTTPTransport(); err != nil {
			t.Fatalf("NewHTTPTransport = %v; SHACHAR_CA_BUNDLE must be ignored", err)
		}
	})
	// An ambient variable naming a file that does not exist is ignored.
	clearProxyEnv(t)
	t.Setenv("SSL_CERT_FILE", filepath.Join(dir, "absent.pem"))
	if _, err := NewHTTPTransport(); err != nil {
		t.Fatalf("a missing SSL_CERT_FILE must not fail: %v", err)
	}
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#Universal HTTP proxy and custom CA adherence
func TestNoRedirectReturnsTheRedirectResponse(t *testing.T) {
	clearProxyEnv(t)
	target := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the redirect target must not be contacted")
	}))
	defer target.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer srv.Close()
	resp, err := NewHTTPClient(5*time.Second, true).Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want the unfollowed 302", resp.StatusCode)
	}
}

func TestCAPathFilesListsRegularFilesSortedAndFailsClosed(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{"b.pem", "a.crt", ".hidden.pem"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "nested.pem"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "a.crt"), filepath.Join(dir, "c.0")); err != nil {
		t.Fatal(err)
	}
	got, err := CAPathFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(dir, "a.crt"), filepath.Join(dir, "b.pem"), filepath.Join(dir, "c.0")}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("CAPathFiles = %v, want %v", got, want)
	}
	if _, err := CAPathFiles(filepath.Join(dir, "absent")); err == nil {
		t.Fatal("a missing CA directory must fail closed")
	}
}
