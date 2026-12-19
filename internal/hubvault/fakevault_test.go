package hubvault

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

const fakeServerToken = "root-token-secret"

// fakeVault is an httptest Vault token API: it renews the server token and
// mints, tracks and revokes child tokens by accessor.
type fakeVault struct {
	*httptest.Server

	mu         sync.Mutex
	renewable  bool
	renews     int
	minted     []mintedToken
	revoked    map[string]bool
	namespaces []string
	createBody map[string]any
}

type mintedToken struct{ token, accessor string }

func newFakeVault(t *testing.T) *fakeVault {
	t.Helper()
	v := &fakeVault{renewable: true, revoked: map[string]bool{}}
	v.Server = httptest.NewServer(http.HandlerFunc(v.serve))
	t.Cleanup(v.Close)
	return v
}

func (v *fakeVault) serve(w http.ResponseWriter, r *http.Request) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.namespaces = append(v.namespaces, r.Header.Get("X-Vault-Namespace"))
	if r.Header.Get("X-Vault-Token") != fakeServerToken {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":["permission denied"]}`))
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch r.URL.Path {
	case "/v1/auth/token/lookup-self":
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"renewable": v.renewable}})
	case "/v1/auth/token/renew-self":
		v.renews++
		_, _ = w.Write([]byte(`{"auth":{"lease_duration":3600}}`))
	case "/v1/auth/token/create":
		v.createBody = body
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
