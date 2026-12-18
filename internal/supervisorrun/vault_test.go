package supervisorrun

import (
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// tlsVault is a TLS Vault double recording the tokens and namespaces it saw.
type tlsVault struct {
	srv *httptest.Server

	mu         sync.Mutex
	tokens     []string
	namespaces []string
	renewed    int

	lookup func(w http.ResponseWriter) // nil: 200 renewable
	renew  func(w http.ResponseWriter) // nil: 200
}

func newTLSVault(t *testing.T) *tlsVault {
	t.Helper()
	v := &tlsVault{}
	v.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v.mu.Lock()
		v.tokens = append(v.tokens, r.Header.Get("X-Vault-Token"))
		v.namespaces = append(v.namespaces, r.Header.Get("X-Vault-Namespace"))
		v.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/auth/token/lookup-self":
			if v.lookup != nil {
				v.lookup(w)
				return
			}
			_, _ = io.WriteString(w, `{"data":{"renewable":true}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/auth/token/renew-self":
			v.mu.Lock()
			v.renewed++
			v.mu.Unlock()
			if v.renew != nil {
				v.renew(w)
				return
			}
			_, _ = io.WriteString(w, `{"auth":{"renewable":true}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(v.srv.Close)
	return v
}

// seen returns copies of the recorded tokens and namespaces and the
// renew-self count.
func (v *tlsVault) seen() (tokens, namespaces []string, renewed int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.tokens...), append([]string(nil), v.namespaces...), v.renewed
}

// caFile writes the server certificate as a PEM bundle in a fresh directory.
func (v *tlsVault) caFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "vault-ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: v.srv.Certificate().Raw})
	if err := os.WriteFile(p, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// isolateVaultEnv blanks every ambient variable the renewer or netutil reads
// and points HOME at an empty directory.
func isolateVaultEnv(t *testing.T) string {
	t.Helper()
	for _, k := range []string{"VAULT_ADDR", "VAULT_TOKEN", "VAULT_NAMESPACE", "VAULT_CACERT", "VAULT_CAPATH",
		"HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "NO_PROXY", "no_proxy",
		"LOTAN_CA_BUNDLE", "SSL_CERT_FILE", "REQUESTS_CA_BUNDLE"} {
		t.Setenv(k, "")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	return home
}

func writeToken(t *testing.T, path, token string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(token+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func renewOnce(t *testing.T, cfg HTTPVaultConfig) error {
	t.Helper()
	r, err := NewHTTPVaultRenewer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return r.Renew(ctx)
}

func TestHTTPVaultRenewsOverCustomCAWithNamespace(t *testing.T) {
	for _, via := range []string{"VAULT_CACERT", "VAULT_CAPATH"} {
		t.Run(via, func(t *testing.T) {
			isolateVaultEnv(t)
			v := newTLSVault(t)
			ca := v.caFile(t)
			t.Setenv("VAULT_ADDR", v.srv.URL)
			t.Setenv("VAULT_TOKEN", "s.envtoken")
			t.Setenv("VAULT_NAMESPACE", "team/a")
			if err := renewOnce(t, HTTPVaultConfig{}); err == nil {
				t.Fatal("an unknown authority must be refused without the Vault CA")
			}
			if via == "VAULT_CACERT" {
				t.Setenv(via, ca)
			} else {
				t.Setenv(via, filepath.Dir(ca))
			}
			if err := renewOnce(t, HTTPVaultConfig{}); err != nil {
				t.Fatalf("Renew = %v, want nil", err)
			}
			tokens, namespaces, renewed := v.seen()
			if renewed != 1 {
				t.Fatalf("renew-self called %d times, want 1", renewed)
			}
			for i, ns := range namespaces {
				if ns != "team/a" || tokens[i] != "s.envtoken" {
					t.Fatalf("request %d sent namespace %q token %q", i, ns, tokens[i])
				}
			}
		})
	}
}

func TestHTTPVaultTokenPrecedence(t *testing.T) {
	home := isolateVaultEnv(t)
	v := newTLSVault(t)
	t.Setenv("VAULT_CACERT", v.caFile(t))
	t.Setenv("VAULT_ADDR", v.srv.URL)
	explicit := filepath.Join(t.TempDir(), "token")
	writeToken(t, explicit, "s.file")
	writeToken(t, filepath.Join(home, ".vault-token"), "s.home")
	t.Setenv("VAULT_TOKEN", "s.env")

	last := func() string {
		tokens, _, _ := v.seen()
		if len(tokens) == 0 {
			return ""
		}
		return tokens[len(tokens)-1]
	}
	if err := renewOnce(t, HTTPVaultConfig{TokenFile: explicit}); err != nil || last() != "s.file" {
		t.Fatalf("token_file: err %v, sent %q", err, last())
	}
	if err := renewOnce(t, HTTPVaultConfig{}); err != nil || last() != "s.env" {
		t.Fatalf("VAULT_TOKEN: err %v, sent %q", err, last())
	}
	t.Setenv("VAULT_TOKEN", "")
	r, err := NewHTTPVaultRenewer(HTTPVaultConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Renew(context.Background()); err != nil || last() != "s.home" {
		t.Fatalf("~/.vault-token: err %v, sent %q", err, last())
	}
	// Read fresh per pass: a new `vault login` is picked up without a restart.
	writeToken(t, filepath.Join(home, ".vault-token"), "s.relogin")
	if err := r.Renew(context.Background()); err != nil || last() != "s.relogin" {
		t.Fatalf("re-login: err %v, sent %q", err, last())
	}
}

func TestHTTPVaultNeedsReauth(t *testing.T) {
	forbidden := func(w http.ResponseWriter) { http.Error(w, `{"errors":["permission denied"]}`, http.StatusForbidden) }
	cases := map[string]struct {
		lookup, renew func(w http.ResponseWriter)
		setup         func(t *testing.T, home string) HTTPVaultConfig
	}{
		"lookup 403": {lookup: forbidden},
		"renew 403":  {renew: forbidden},
		"lookup not renewable": {lookup: func(w http.ResponseWriter) {
			_, _ = io.WriteString(w, `{"data":{"renewable":false}}`)
		}},
		"renew 400 not renewable": {renew: func(w http.ResponseWriter) {
			http.Error(w, `{"errors":["lease is not renewable"]}`, http.StatusBadRequest)
		}},
		"missing home token": {setup: func(t *testing.T, _ string) HTTPVaultConfig {
			t.Setenv("VAULT_TOKEN", "")
			return HTTPVaultConfig{}
		}},
		"missing token_file does not fall through": {setup: func(t *testing.T, _ string) HTTPVaultConfig {
			return HTTPVaultConfig{TokenFile: filepath.Join(t.TempDir(), "absent")}
		}},
		"symlinked token_file": {setup: func(t *testing.T, _ string) HTTPVaultConfig {
			dir := t.TempDir()
			writeToken(t, filepath.Join(dir, "real"), "s.linked")
			link := filepath.Join(dir, "link")
			if err := os.Symlink(filepath.Join(dir, "real"), link); err != nil {
				t.Fatal(err)
			}
			return HTTPVaultConfig{TokenFile: link}
		}},
		"symlinked ~/.vault-token": {setup: func(t *testing.T, home string) HTTPVaultConfig {
			t.Setenv("VAULT_TOKEN", "")
			real := filepath.Join(t.TempDir(), "real")
			writeToken(t, real, "s.linked")
			if err := os.Symlink(real, filepath.Join(home, ".vault-token")); err != nil {
				t.Fatal(err)
			}
			return HTTPVaultConfig{}
		}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			home := isolateVaultEnv(t)
			v := newTLSVault(t)
			v.lookup, v.renew = tc.lookup, tc.renew
			t.Setenv("VAULT_CACERT", v.caFile(t))
			t.Setenv("VAULT_ADDR", v.srv.URL)
			t.Setenv("VAULT_TOKEN", "s.env")
			cfg := HTTPVaultConfig{}
			if tc.setup != nil {
				cfg = tc.setup(t, home)
			}
			if err := renewOnce(t, cfg); !errors.Is(err, ErrVaultReauth) {
				t.Fatalf("Renew = %v, want ErrVaultReauth", err)
			}
			tokens, _, _ := v.seen()
			for _, tok := range tokens {
				if tok == "s.linked" {
					t.Fatal("a symlinked token file was read and sent")
				}
			}
		})
	}
}

func TestHTTPVaultTransientErrorsCarryNoToken(t *testing.T) {
	const token = "s.SECRET-token-bytes"
	const body = "internal failure for s.SECRET-token-bytes"
	cases := map[string]func(t *testing.T, v *tlsVault) string{
		"500": func(_ *testing.T, v *tlsVault) string {
			v.renew = func(w http.ResponseWriter) { http.Error(w, body, http.StatusInternalServerError) }
			return v.srv.URL
		},
		"outage": func(_ *testing.T, v *tlsVault) string {
			addr := v.srv.URL
			v.srv.Close()
			return addr
		},
		"302 not followed": func(t *testing.T, v *tlsVault) string {
			target := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				t.Errorf("redirect target reached (token header %q)", r.Header.Get("X-Vault-Token"))
			}))
			t.Cleanup(target.Close)
			v.lookup = func(w http.ResponseWriter) {
				w.Header().Set("Location", target.URL+"/v1/auth/token/lookup-self")
				w.WriteHeader(http.StatusFound)
			}
			return v.srv.URL
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			isolateVaultEnv(t)
			v := newTLSVault(t)
			t.Setenv("VAULT_CACERT", v.caFile(t))
			t.Setenv("VAULT_TOKEN", token)
			t.Setenv("VAULT_ADDR", setup(t, v))
			err := renewOnce(t, HTTPVaultConfig{})
			if err == nil || errors.Is(err, ErrVaultReauth) {
				t.Fatalf("Renew = %v, want a transient error", err)
			}
			if strings.Contains(err.Error(), "SECRET") || strings.Contains(err.Error(), "internal failure") {
				t.Fatalf("error leaks the token or response body: %v", err)
			}
		})
	}
}

func TestHTTPVaultRefusesUnsafeAddress(t *testing.T) {
	isolateVaultEnv(t)
	for _, addr := range []string{"", "http://vault.corp.example:8200", "https://user:pw@vault.example"} {
		t.Setenv("VAULT_ADDR", addr)
		_, err := NewHTTPVaultRenewer(HTTPVaultConfig{})
		if err == nil {
			t.Fatalf("address %q accepted", addr)
		}
		if addr != "" && strings.Contains(err.Error(), addr) {
			t.Fatalf("error echoes the address: %v", err)
		}
	}
	t.Setenv("VAULT_ADDR", "http://vault.corp.example:8200")
	if _, err := NewHTTPVaultRenewer(HTTPVaultConfig{Address: "https://vault.example"}); err != nil {
		t.Fatalf("explicit Address must win over VAULT_ADDR: %v", err)
	}
}
