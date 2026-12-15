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
		"LOTAN_CA_BUNDLE", "SHACHAR_CA_BUNDLE", "SSL_CERT_FILE", "REQUESTS_CA_BUNDLE"} {
		t.Setenv(k, "")
	}
}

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
	for _, env := range []string{"LOTAN_CA_BUNDLE", "SHACHAR_CA_BUNDLE", "SSL_CERT_FILE", "REQUESTS_CA_BUNDLE"} {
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
			t.Setenv("SHACHAR_CA_BUNDLE", path)
			if _, err := NewHTTPTransport(); err == nil || !strings.Contains(err.Error(), path) {
				t.Fatalf("NewHTTPTransport error = %v, want one naming %s", err, path)
			}
			if resp, err := NewHTTPClient(time.Second, true).Get(srv.URL); err == nil {
				_ = resp.Body.Close()
				t.Fatal("a client whose CA bundle failed to load must not send requests")
			}
		})
	}
	// LOTAN_CA_BUNDLE wins over the legacy SHACHAR_CA_BUNDLE: a good legacy bundle does not
	// mask an unusable canonical one.
	t.Run("canonical wins", func(t *testing.T) {
		good := filepath.Join(dir, "good.pem")
		srvTLS := httptest.NewTLSServer(http.NotFoundHandler())
		defer srvTLS.Close()
		if err := os.WriteFile(good, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvTLS.Certificate().Raw}), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv("SHACHAR_CA_BUNDLE", good)
		t.Setenv("LOTAN_CA_BUNDLE", notPEM)
		if _, err := NewHTTPTransport(); err == nil || !strings.Contains(err.Error(), notPEM) {
			t.Fatalf("NewHTTPTransport error = %v, want one naming the LOTAN_CA_BUNDLE file %s", err, notPEM)
		}
	})
	// An ambient variable naming a file that does not exist is ignored.
	clearProxyEnv(t)
	t.Setenv("SSL_CERT_FILE", filepath.Join(dir, "absent.pem"))
	if _, err := NewHTTPTransport(); err != nil {
		t.Fatalf("a missing SSL_CERT_FILE must not fail: %v", err)
	}
}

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
