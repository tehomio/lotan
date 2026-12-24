package hubcmd

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubserver"
)

// staticOIDCKeys is an OIDCKeySource over fixed keys.
type staticOIDCKeys map[string]*rsa.PublicKey

func (k staticOIDCKeys) PublicKey(_ context.Context, kid string) (*rsa.PublicKey, error) {
	if key := k[kid]; key != nil {
		return key, nil
	}
	return nil, errors.New("unknown key id")
}

// signOIDC is a GitHub Actions OIDC token for the hub, signed RS256 by key.
func signOIDC(t *testing.T, key *rsa.PrivateKey, kid string) string {
	t.Helper()
	enc := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return base64.RawURLEncoding.EncodeToString(b)
	}
	now := time.Now()
	signing := enc(map[string]string{"alg": "RS256", "kid": kid, "typ": "JWT"}) + "." + enc(map[string]any{
		"iss": hubserver.GitHubOIDCIssuer, "aud": hubserver.ReleaseOIDCAudience, "sub": "repo:org/app:ref:refs/heads/main",
		"repository": "org/app", "iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(5 * time.Minute).Unix(),
	})
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig)
}
