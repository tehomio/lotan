package telemetry

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func writePEM(t *testing.T, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func serverCAPath(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	return writePEM(t, "ca.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
}

// genClientPair returns PEM-encoded certificate and key paths and the DER cert.
func genClientPair(t *testing.T) (certPath, keyPath string, der []byte) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "client"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err = x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPath = writePEM(t, "client.pem", pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
	keyPath = writePEM(t, "client.key", pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}))
	return certPath, keyPath, der
}

func post(c *http.Client, url string) (*http.Response, error) {
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader([]byte("x")))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer SECRET")
	return c.Do(req)
}

func TestOTLPHTTPClientRefusesRedirect(t *testing.T) {
	for _, code := range []int{301, 302, 303, 307, 308} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			isolate(t)
			var hits atomic.Int32
			var mu sync.Mutex
			var auths []string
			sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				mu.Lock()
				auths = append(auths, r.Header.Get("Authorization"))
				mu.Unlock()
			}))
			defer sink.Close()
			gw := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", sink.URL+"/v1/traces")
				w.WriteHeader(code)
			}))
			defer gw.Close()
			t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", serverCAPath(t, gw))

			c := otlpHTTPClient(otlpSignalTraces, 5*time.Second)
			resp, err := post(c, gw.URL+"/v1/traces")
			if err != nil {
				t.Fatalf("post: %v", err)
			}
			if err := resp.Body.Close(); err != nil {
				t.Errorf("I/O: %v", err)
			}
			if resp.StatusCode != code {
				t.Fatalf("status = %d, want %d", resp.StatusCode, code)
			}
			if n := hits.Load(); n != 0 {
				t.Fatalf("sink got %d requests, want 0", n)
			}

			if code == 302 || code == 307 {
				leak := &http.Client{Transport: c.Transport}
				resp, err := post(leak, gw.URL+"/v1/traces")
				if err != nil {
					t.Fatalf("control post: %v", err)
				}
				if err := resp.Body.Close(); err != nil {
					t.Errorf("I/O: %v", err)
				}
				mu.Lock()
				defer mu.Unlock()
				if hits.Load() == 0 || len(auths) == 0 || auths[0] != "Bearer SECRET" {
					t.Fatalf("control: sink hits=%d auths=%q, want a leaked Bearer SECRET", hits.Load(), auths)
				}
			}
		})
	}
}

func okTLSServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	t.Cleanup(srv.Close)
	return srv
}

func isUnknownAuthority(err error) bool {
	var cv *tls.CertificateVerificationError
	var ua x509.UnknownAuthorityError
	return errors.As(err, &cv) || errors.As(err, &ua)
}

// @spec-ref: openspec/specs/lotan/observability/telemetry-config/spec.md#Universal HTTP proxy and custom CA adherence
func TestOTLPHTTPClientUsesEnvCA(t *testing.T) {
	t.Run("none then env", func(t *testing.T) {
		isolate(t)
		srv := okTLSServer(t)
		_, err := post(otlpHTTPClient(otlpSignalTraces, 5*time.Second), srv.URL)
		if err == nil || !isUnknownAuthority(err) {
			t.Fatalf("err = %v, want unknown authority", err)
		}
		t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", serverCAPath(t, srv))
		resp, err := post(otlpHTTPClient(otlpSignalTraces, 5*time.Second), srv.URL)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Errorf("I/O: %v", err)
		}
		if resp.StatusCode != 200 {
			t.Fatalf("status = %d", resp.StatusCode)
		}
	})
	t.Run("signal override", func(t *testing.T) {
		isolate(t)
		srv := okTLSServer(t)
		unrelated, _, _ := genClientPair(t)
		t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", unrelated)
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE", serverCAPath(t, srv))
		resp, err := post(otlpHTTPClient(otlpSignalTraces, 5*time.Second), srv.URL)
		if err != nil {
			t.Fatalf("traces post: %v", err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Errorf("I/O: %v", err)
		}
		if _, err := post(otlpHTTPClient(otlpSignalMetrics, 5*time.Second), srv.URL); err == nil || !isUnknownAuthority(err) {
			t.Fatalf("metrics err = %v, want unknown authority", err)
		}
	})
	t.Run("fallback", func(t *testing.T) {
		isolate(t)
		srv := okTLSServer(t)
		t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", serverCAPath(t, srv))
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE", filepath.Join(t.TempDir(), "missing.pem"))
		resp, err := post(otlpHTTPClient(otlpSignalTraces, 5*time.Second), srv.URL)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		if err := resp.Body.Close(); err != nil {
			t.Errorf("I/O: %v", err)
		}
	})
}

func TestOTLPEnvTLS(t *testing.T) {
	_, _, derA := genClientPair(t)
	caA := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: derA})
	pairPEM := func(t *testing.T) (c, k []byte, der []byte) {
		cp, kp, d := genClientPair(t)
		c, _ = os.ReadFile(cp)
		k, _ = os.ReadFile(kp)
		return c, k, d
	}
	gc, gk, gder := pairPEM(t)
	sc, sk, sder := pairPEM(t)

	run := func(env map[string]string, files map[string][]byte) *tls.Config {
		return otlpEnvTLS(
			func(k string) string { return env[k] },
			func(p string) ([]byte, error) {
				if b, ok := files[p]; ok {
					return b, nil
				}
				return nil, os.ErrNotExist
			}, otlpSignalTraces)
	}
	const p = "OTEL_EXPORTER_OTLP_"
	files := map[string][]byte{"ca": caA, "gc": gc, "gk": gk, "sc": sc, "sk": sk, "bad": []byte("junk")}

	if cfg := run(nil, files); cfg != nil {
		t.Fatalf("nothing set: %v, want nil", cfg)
	}
	if cfg := run(map[string]string{p + "CLIENT_CERTIFICATE": "gc"}, files); cfg != nil {
		t.Fatal("cert without key: want nil")
	}
	if cfg := run(map[string]string{p + "CERTIFICATE": "bad"}, files); cfg != nil {
		t.Fatal("invalid PEM: want nil")
	}
	cfg := run(map[string]string{p + "CERTIFICATE": "  ca \n"}, files)
	if cfg == nil || cfg.RootCAs == nil {
		t.Fatal("trimmed value not honoured")
	}
	want := x509.NewCertPool()
	want.AppendCertsFromPEM(caA)
	if !cfg.RootCAs.Equal(want) {
		t.Fatal("RootCAs differ")
	}
	if cfg.InsecureSkipVerify {
		t.Fatal("InsecureSkipVerify set")
	}

	generic := map[string]string{p + "CLIENT_CERTIFICATE": "gc", p + "CLIENT_KEY": "gk"}
	cfg = run(generic, files)
	if cfg == nil || len(cfg.Certificates) != 1 || !bytes.Equal(cfg.Certificates[0].Certificate[0], gder) {
		t.Fatal("generic pair not used")
	}
	both := map[string]string{
		p + "CLIENT_CERTIFICATE": "gc", p + "CLIENT_KEY": "gk",
		p + "TRACES_CLIENT_CERTIFICATE": "sc", p + "TRACES_CLIENT_KEY": "sk",
	}
	cfg = run(both, files)
	if cfg == nil || len(cfg.Certificates) != 1 || !bytes.Equal(cfg.Certificates[0].Certificate[0], sder) {
		t.Fatal("signal pair does not win")
	}
	both[p+"TRACES_CLIENT_KEY"] = "bad"
	cfg = run(both, files)
	if cfg == nil || len(cfg.Certificates) != 1 || !bytes.Equal(cfg.Certificates[0].Certificate[0], gder) {
		t.Fatal("invalid signal pair should keep generic pair")
	}
}

func TestOTLPEnvTLSClientCertPresented(t *testing.T) {
	isolate(t)
	var peers atomic.Int32
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS != nil && len(r.TLS.PeerCertificates) == 1 {
			peers.Add(1)
		}
	}))
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert}
	srv.StartTLS()
	defer srv.Close()
	t.Setenv("OTEL_EXPORTER_OTLP_CERTIFICATE", serverCAPath(t, srv))

	if resp, err := post(otlpHTTPClient(otlpSignalLogs, 5*time.Second), srv.URL); err == nil {
		if err := resp.Body.Close(); err != nil {
			t.Errorf("I/O: %v", err)
		}
		t.Fatal("request without client pair succeeded")
	}
	cp, kp, _ := genClientPair(t)
	t.Setenv("OTEL_EXPORTER_OTLP_CLIENT_CERTIFICATE", cp)
	t.Setenv("OTEL_EXPORTER_OTLP_CLIENT_KEY", kp)
	resp, err := post(otlpHTTPClient(otlpSignalLogs, 5*time.Second), srv.URL)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Errorf("I/O: %v", err)
	}
	if peers.Load() != 1 {
		t.Fatalf("server saw %d client certs, want 1", peers.Load())
	}
}
