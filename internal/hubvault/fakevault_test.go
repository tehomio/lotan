package hubvault

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const fakeServerToken = "root-token-secret"

// fakeVault is an httptest Vault token API: it renews the server token and
// mints, tracks and revokes child tokens by accessor. It also serves
// kubernetes and approle logins, issuing server tokens it then accepts.
type fakeVault struct {
	*httptest.Server

	mu         sync.Mutex
	renewable  bool
	renews     int
	valid      map[string]bool // accepted server tokens
	pastMaxTTL map[string]bool // renew-self refuses these with "max ttl"
	// Login: k8sRole/k8sJWT and roleID/secretID are the credentials that
	// succeed; loginDown fails every login with HTTP 500, echoing the body.
	k8sRole, k8sJWT  string
	roleID, secretID string
	loginDown        bool
	loginTTL         int
	// loginGate, when set, holds each login request (outside the lock)
	// until it is closed; loginEntered then receives one value per login.
	loginGate    chan struct{}
	loginEntered chan struct{}
	logins       []string // credential presented on each login (JWT or secret_id)
	issued       []string // tokens issued by login
	creators     []string // server token behind each create
	minted       []mintedToken
	revoked      map[string]bool
	namespaces   []string
	createBody   map[string]any
}

type mintedToken struct{ token, accessor string }

func newFakeVault(t *testing.T) *fakeVault {
	t.Helper()
	v := &fakeVault{
		renewable: true, revoked: map[string]bool{}, valid: map[string]bool{fakeServerToken: true},
		pastMaxTTL: map[string]bool{}, loginTTL: 3600,
	}
	v.Server = httptest.NewServer(http.HandlerFunc(v.serve))
	t.Cleanup(v.Close)
	return v
}

func (v *fakeVault) serve(w http.ResponseWriter, r *http.Request) {
	if strings.HasSuffix(r.URL.Path, "/login") {
		v.mu.Lock()
		gate, entered := v.loginGate, v.loginEntered
		v.mu.Unlock()
		if gate != nil {
			entered <- struct{}{}
			<-gate
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.namespaces = append(v.namespaces, r.Header.Get("X-Vault-Namespace"))
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	if r.URL.Path == "/v1/auth/kubernetes/login" || r.URL.Path == "/v1/auth/approle/login" {
		v.login(w, r.URL.Path, body)
		return
	}
	token := r.Header.Get("X-Vault-Token")
	if !v.valid[token] {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
		return
	}
	switch r.URL.Path {
	case "/v1/auth/token/lookup-self":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"renewable": v.renewable}})
	case "/v1/auth/token/renew-self":
		if v.pastMaxTTL[token] {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"errors":["token is past its max ttl"]}`))
			return
		}
		v.renews++
		_, _ = w.Write([]byte(`{"auth":{"lease_duration":3600}}`))
	case "/v1/auth/token/create":
		v.createBody = body
		v.creators = append(v.creators, token)
		n := len(v.minted) + 1
		m := mintedToken{token: fmt.Sprintf("hvs.lease-secret-%d", n), accessor: fmt.Sprintf("acc-%d", n)}
		v.minted = append(v.minted, m)
		_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{
			"client_token": m.token, "accessor": m.accessor, "lease_duration": 600, "renewable": false,
		}})
	case "/v1/auth/token/revoke-accessor":
		acc, _ := body["accessor"].(string)
		for _, m := range v.minted {
			if m.accessor == acc {
				v.revoked[acc] = true
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errors":["1 error occurred:\n\t* invalid accessor\n\n"]}`))
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func (v *fakeVault) isRevoked(accessor string) bool {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.revoked[accessor]
}

func (v *fakeVault) login(w http.ResponseWriter, path string, body map[string]any) {
	str := func(k string) string { s, _ := body[k].(string); return s }
	presented, ok := str("jwt"), str("role") == v.k8sRole && str("jwt") == v.k8sJWT
	if path == "/v1/auth/approle/login" {
		presented, ok = str("secret_id"), str("role_id") == v.roleID && str("secret_id") == v.secretID
	}
	v.logins = append(v.logins, presented)
	if v.loginDown {
		// A misbehaving Vault echoing the request: the client must not relay it.
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]any{"errors": []any{body}})
		return
	}
	if !ok {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"errors":["invalid credentials"]}`))
		return
	}
	tok := fmt.Sprintf("hvs.login-secret-%d", len(v.issued)+1)
	v.issued = append(v.issued, tok)
	v.valid[tok] = true
	_ = json.NewEncoder(w).Encode(map[string]any{"auth": map[string]any{
		"client_token": tok, "lease_duration": v.loginTTL, "renewable": true,
	}})
}

// set mutates the fake under its lock.
func (v *fakeVault) set(f func(v *fakeVault)) {
	v.mu.Lock()
	defer v.mu.Unlock()
	f(v)
}
