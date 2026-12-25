package huboidc_test

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/huboidc"
)

// fakeJWKS serves a GitHub-style JSON Web Key Set over HTTP whose keys a
// test can rotate, and counts the fetches.
type fakeJWKS struct {
	url string

	mu      sync.Mutex
	keys    map[string]*rsa.PublicKey
	fetches int
}

func newFakeJWKS(t *testing.T, keys map[string]*rsa.PublicKey) *fakeJWKS {
	t.Helper()
	f := &fakeJWKS{keys: keys}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.fetches++
		set := []map[string]string{}
		for kid, key := range f.keys {
			set = append(set, map[string]string{
				"kty": "RSA", "kid": kid, "use": "sig", "alg": "RS256",
				"n": base64.RawURLEncoding.EncodeToString(key.N.Bytes()),
				"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.E)).Bytes()),
			})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": set})
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL
	return f
}

// rotate replaces the published keys.
func (f *fakeJWKS) rotate(keys map[string]*rsa.PublicKey) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys = keys
}

func (f *fakeJWKS) fetchCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetches
}

func newKey(t *testing.T) *rsa.PrivateKey {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// validClaims are the claims of a workflow_dispatch run of
// org/infra/.github/workflows/deploy.yml on main, valid at now.
func validClaims(now time.Time) map[string]any {
	return map[string]any{
		"iss": huboidc.GitHubIssuer, "aud": huboidc.HubAudience, "sub": "repo:org/infra:ref:refs/heads/main",
		"exp": now.Add(5 * time.Minute).Unix(), "nbf": now.Add(-time.Minute).Unix(), "iat": now.Unix(),
		"repository": "org/infra", "ref": "refs/heads/main", "event_name": "workflow_dispatch",
		"workflow_ref": "org/infra/.github/workflows/deploy.yml@refs/heads/main",
		"run_id":       "4242", "run_attempt": "1", "actor": "aaron",
	}
}

// signToken is a compact JWS of claims with header alg and kid, signed
// RS256 by key.
func signToken(t *testing.T, key *rsa.PrivateKey, alg, kid string, claims map[string]any) string {
	t.Helper()
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	signing := enc(map[string]string{"alg": alg, "kid": kid, "typ": "JWT"}) + "." + enc(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}
