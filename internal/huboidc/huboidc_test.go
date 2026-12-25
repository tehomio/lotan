package huboidc_test

import (
	"context"
	"crypto/rsa"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/huboidc"
)

// TestJWKSKeySetPicksUpARotatedSigningKey: a token signed by a key GitHub
// publishes after the hub cached its set verifies once the set is refetched,
// the refetch is rate limited, and the retired key stops verifying.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Operator steps run only in authorized CI jobs
func TestJWKSKeySetPicksUpARotatedSigningKey(t *testing.T) {
	ctx := context.Background()
	oldKey, newKey := newKey(t), newKey(t)
	jwks := newFakeJWKS(t, map[string]*rsa.PublicKey{"k1": &oldKey.PublicKey})
	var mu sync.Mutex
	now := time.Now()
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); defer mu.Unlock(); now = now.Add(d) }
	keys := &huboidc.JWKSKeySet{URL: jwks.url, MinRefresh: time.Minute, Now: clock}
	v := &huboidc.GitHubVerifier{Keys: keys, Now: clock}

	if _, err := v.Verify(ctx, signToken(t, oldKey, "RS256", "k1", validClaims(clock()))); err != nil {
		t.Fatalf("token under the published key: %v", err)
	}
	jwks.rotate(map[string]*rsa.PublicKey{"k2": &newKey.PublicKey})
	rotated := signToken(t, newKey, "RS256", "k2", validClaims(clock()))

	// Inside MinRefresh an unknown kid does not hammer the JWKS endpoint.
	if _, err := v.Verify(ctx, rotated); err == nil {
		t.Fatal("rotated key verified before the refresh window elapsed")
	}
	if got := jwks.fetchCount(); got != 1 {
		t.Fatalf("JWKS fetched %d times inside the refresh window, want 1", got)
	}

	advance(2 * time.Minute)
	claims, err := v.Verify(ctx, signToken(t, newKey, "RS256", "k2", validClaims(clock())))
	if err != nil {
		t.Fatalf("token under the rotated key after the refresh window: %v", err)
	}
	if claims.RunID != "4242" || jwks.fetchCount() != 2 {
		t.Fatalf("claims = %+v after %d fetches, want run 4242 after one refetch", claims, jwks.fetchCount())
	}
	if _, err := v.Verify(ctx, signToken(t, oldKey, "RS256", "k1", validClaims(clock()))); err == nil {
		t.Fatal("retired key still verified after the rotation")
	}
}

// TestGitHubVerifierRefusesForgedAndMisaddressedTokens: only an RS256
// token from a published key, for GitHub's issuer and the hub's audience,
// inside its validity window verifies, and it yields the run's claims.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Operator steps run only in authorized CI jobs
func TestGitHubVerifierRefusesForgedAndMisaddressedTokens(t *testing.T) {
	ctx := context.Background()
	key, other := newKey(t), newKey(t)
	now := time.Now()
	v := &huboidc.GitHubVerifier{
		Keys: &huboidc.JWKSKeySet{URL: newFakeJWKS(t, map[string]*rsa.PublicKey{"k1": &key.PublicKey}).url},
		Now:  func() time.Time { return now },
	}
	edited := func(edit func(map[string]any)) map[string]any {
		c := validClaims(now)
		edit(c)
		return c
	}
	for name, tok := range map[string]string{
		"foreign signer": signToken(t, other, "RS256", "k1", validClaims(now)),
		"unknown kid":    signToken(t, key, "RS256", "k9", validClaims(now)),
		"alg HS256":      signToken(t, key, "HS256", "k1", validClaims(now)),
		"wrong audience": signToken(t, key, "RS256", "k1", edited(func(c map[string]any) { c["aud"] = "sts.amazonaws.com" })),
		"wrong issuer":   signToken(t, key, "RS256", "k1", edited(func(c map[string]any) { c["iss"] = "https://example.com" })),
		"no exp":         signToken(t, key, "RS256", "k1", edited(func(c map[string]any) { delete(c, "exp") })),
		"expired":        signToken(t, key, "RS256", "k1", edited(func(c map[string]any) { c["exp"] = now.Add(-10 * time.Minute).Unix() })),
		"not yet valid":  signToken(t, key, "RS256", "k1", edited(func(c map[string]any) { c["nbf"] = now.Add(10 * time.Minute).Unix() })),
		"not a jws":      "abc.def",
		"oversized":      signToken(t, key, "RS256", "k1", edited(func(c map[string]any) { c["pad"] = strings.Repeat("a", 17*1024) })),
	} {
		if c, err := v.Verify(ctx, tok); err == nil {
			t.Fatalf("%s: verified with claims %+v, want refused", name, c)
		}
	}

	listAud := edited(func(c map[string]any) { c["aud"] = []string{"other", huboidc.HubAudience} })
	c, err := v.Verify(ctx, signToken(t, key, "RS256", "k1", listAud))
	if err != nil {
		t.Fatalf("valid token with a list audience: %v", err)
	}
	if c.Repository != "org/infra" || c.WorkflowRef != "org/infra/.github/workflows/deploy.yml@refs/heads/main" ||
		c.EventName != "workflow_dispatch" || c.RunID != "4242" || c.Actor != "aaron" || !c.ExpiresAt.Equal(time.Unix(now.Add(5*time.Minute).Unix(), 0)) {
		t.Fatalf("claims = %+v, want the run's identity", c)
	}
}

// TestWorkflowRunRefusesAnyOtherRun: verified claims must name the trusted
// repository's workflow file, ref and event; only the repository owner/name
// is case-insensitive.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Operator steps run only in authorized CI jobs
func TestWorkflowRunRefusesAnyOtherRun(t *testing.T) {
	want := huboidc.WorkflowRun{Repository: "org/infra", Workflow: "deploy.yml"}
	ok := huboidc.Claims{
		Repository: "org/infra", Ref: "refs/heads/main", EventName: "workflow_dispatch",
		WorkflowRef: "org/infra/.github/workflows/deploy.yml@refs/heads/main",
	}
	if why := want.Mismatch(ok); why != "" {
		t.Fatalf("matching run refused: %s", why)
	}
	upper := ok
	upper.Repository, upper.WorkflowRef = "Org/Infra", "Org/Infra/.github/workflows/deploy.yml@refs/heads/main"
	if why := want.Mismatch(upper); why != "" {
		t.Fatalf("repository in another case refused: %s", why)
	}

	for name, edit := range map[string]func(*huboidc.Claims){
		"other repository": func(c *huboidc.Claims) { c.Repository = "org/app" },
		"other ref":        func(c *huboidc.Claims) { c.Ref = "refs/heads/feature" },
		"other workflow":   func(c *huboidc.Claims) { c.WorkflowRef = "org/infra/.github/workflows/ci.yml@refs/heads/main" },
		"workflow file in another case": func(c *huboidc.Claims) {
			c.WorkflowRef = "org/infra/.github/workflows/Deploy.yml@refs/heads/main"
		},
		"push event": func(c *huboidc.Claims) { c.EventName = "push" },
	} {
		c := ok
		edit(&c)
		if why := want.Mismatch(c); why == "" {
			t.Fatalf("%s: accepted, want a mismatch", name)
		}
	}
	if why := (huboidc.WorkflowRun{Repository: "org/infra"}).Mismatch(ok); why == "" {
		t.Fatal("a target with no workflow accepted a run")
	}
}

// TestNonceVerifiesOnlyItsOwnUnvoidedHash: a nonce verifies against its own
// stored hash only, never against another nonce's or a voided hash, so a
// consumed nonce cannot be replayed.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Operator steps run only in authorized CI jobs
func TestNonceVerifiesOnlyItsOwnUnvoidedHash(t *testing.T) {
	nonce, hash, err := huboidc.NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	other, otherHash, err := huboidc.NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	if nonce == other || hash == otherHash || strings.Contains(hash, nonce) {
		t.Fatalf("nonces %q/%q hashes %q/%q, want distinct nonces stored only as hashes", nonce, other, hash, otherHash)
	}
	if !huboidc.VerifyNonce(nonce, hash) || !huboidc.VerifyNonce(" "+nonce+"\n", hash) {
		t.Fatal("nonce did not verify against its own hash")
	}
	for name, c := range map[string][2]string{
		"another nonce's hash": {nonce, otherHash},
		"a guess":              {"someone-elses-guess", hash},
		"the hash itself":      {hash, hash},
		"empty nonce":          {"", huboidc.NonceHash("")},
		"voided hash (replay)": {nonce, ""},
	} {
		if huboidc.VerifyNonce(c[0], c[1]) {
			t.Fatalf("%s: verified, want refused", name)
		}
	}
}
