package hubvault

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

var t0 = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

func newClient(t *testing.T, v *fakeVault, mutate ...func(*Config)) *Client {
	t.Helper()
	cfg := Config{Address: v.URL, Token: fakeServerToken, Namespace: "team", Now: func() time.Time { return t0 }}
	for _, m := range mutate {
		m(&cfg)
	}
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestNewRefusesUnsafeOrMissingConfig(t *testing.T) {
	for name, cfg := range map[string]Config{
		"no address":     {Token: "t"},
		"plain http":     {Address: "http://vault.example.com", Token: "t"},
		"user info":      {Address: "https://u:p@vault.example.com", Token: "t"},
		"no token":       {Address: "https://vault.example.com"},
		"blank token":    {Address: "https://vault.example.com", Token: "  "},
		"bad CA bundle":  {Address: "https://vault.example.com", Token: "t", CACert: filepath.Join(t.TempDir(), "missing.pem")},
		"bad CA dirpath": {Address: "https://vault.example.com", Token: "t", CAPath: filepath.Join(t.TempDir(), "nodir")},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("%s: New succeeded, want an error", name)
		}
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Vault self-renewal and per-lease worker token brokering
func TestRenewRenewsARenewableServerToken(t *testing.T) {
	v := newFakeVault(t)
	c := newClient(t, v)

	if err := c.Renew(context.Background()); err != nil {
		t.Fatalf("Renew: %v", err)
	}
	if v.renews != 1 {
		t.Fatalf("renew-self calls = %d, want 1", v.renews)
	}
	if v.namespaces[0] != "team" {
		t.Fatalf("namespace header = %q, want team", v.namespaces[0])
	}
}

func TestRenewNeedsReauthWhenTheTokenCannotBeRenewed(t *testing.T) {
	v := newFakeVault(t)
	v.renewable = false
	if err := newClient(t, v).Renew(context.Background()); !errors.Is(err, ErrReauth) {
		t.Fatalf("non-renewable Renew = %v, want ErrReauth", err)
	}
	if v.renews != 0 {
		t.Fatalf("renew-self called for a non-renewable token")
	}
	bad := newClient(t, v, func(c *Config) { c.Token = "wrong" })
	if err := bad.Renew(context.Background()); !errors.Is(err, ErrReauth) {
		t.Fatalf("forbidden Renew = %v, want ErrReauth", err)
	}
	if err := newClient(t, v, func(c *Config) { c.Token = ""; c.TokenFile = filepath.Join(t.TempDir(), "none") }).Renew(context.Background()); !errors.Is(err, ErrReauth) {
		t.Fatalf("missing token file Renew = %v, want ErrReauth", err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Vault self-renewal and per-lease worker token brokering
func TestMintLeaseTokenReturnsTokenAndAccessorForANonRenewablePolicyToken(t *testing.T) {
	v := newFakeVault(t)
	c := newClient(t, v)

	tok, err := c.MintLeaseToken(context.Background(), MintRequest{Policy: "worker", TTL: 10 * time.Minute, DisplayName: "lotan-lease-L1"})
	if err != nil {
		t.Fatalf("MintLeaseToken: %v", err)
	}
	if tok.Token != "hvs.lease-secret-1" || tok.Accessor != "acc-1" || tok.Policy != "worker" ||
		tok.Address != v.URL || tok.Namespace != "team" || !tok.ExpiresAt.Equal(t0.Add(600*time.Second)) {
		t.Fatalf("token = %+v", tok)
	}
	if pol, _ := v.createBody["policies"].([]any); len(pol) != 1 || pol[0] != "worker" {
		t.Fatalf("create policies = %v, want [worker]", v.createBody["policies"])
	}
	if v.createBody["renewable"] != false || v.createBody["ttl"] != "600s" {
		t.Fatalf("create body = %v, want non-renewable ttl 600s", v.createBody)
	}
	if _, err := c.MintLeaseToken(context.Background(), MintRequest{}); err == nil {
		t.Fatal("MintLeaseToken without a policy succeeded")
	}
}

func TestErrorsNeverCarryTheRawTokenOrServerToken(t *testing.T) {
	v := newFakeVault(t)
	good := newClient(t, v)
	tok, err := good.MintLeaseToken(context.Background(), MintRequest{Policy: "worker"})
	if err != nil {
		t.Fatal(err)
	}
	v.Close() // every later call fails in transport
	for _, err := range []error{
		good.Renew(context.Background()),
		good.RevokeAccessor(context.Background(), tok.Accessor),
		func() error { _, e := good.MintLeaseToken(context.Background(), MintRequest{Policy: "p"}); return e }(),
	} {
		if err == nil {
			t.Fatal("call to a closed Vault succeeded")
		}
		if strings.Contains(err.Error(), tok.Token) || strings.Contains(err.Error(), fakeServerToken) || strings.Contains(err.Error(), v.URL) {
			t.Fatalf("error leaks a secret or URL: %v", err)
		}
	}
}

func TestRevokeAccessorRevokesAndIsIdempotent(t *testing.T) {
	v := newFakeVault(t)
	c := newClient(t, v)
	tok, err := c.MintLeaseToken(context.Background(), MintRequest{Policy: "worker"})
	if err != nil {
		t.Fatal(err)
	}

	if err := c.RevokeAccessor(context.Background(), tok.Accessor); err != nil {
		t.Fatalf("RevokeAccessor: %v", err)
	}
	if !v.isRevoked(tok.Accessor) {
		t.Fatal("Vault did not receive the revocation")
	}
	if err := c.RevokeAccessor(context.Background(), "unknown-accessor"); err != nil {
		t.Fatalf("revoking an accessor Vault does not know = %v, want success", err)
	}
	forbidden := newClient(t, v, func(c *Config) { c.Token = "wrong" })
	if err := forbidden.RevokeAccessor(context.Background(), tok.Accessor); !errors.Is(err, ErrReauth) {
		t.Fatalf("forbidden revoke = %v, want ErrReauth", err)
	}
}

// storeWithLeases opens a sqlite hub store holding live leases ids.
func storeWithLeases(t *testing.T, ids ...string) hubstore.Store {
	t.Helper()
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "o/r", DoltHost: "dolt", DoltPort: 3306, DoltDatabase: "db", UpdatedAt: t0}); err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		_, err := st.CreateLease(ctx, hubstore.NewLease{
			LeaseID: id, HubRepoID: "o/r", BeadID: "bd-" + id, WorkerClientID: "w", WorkerSessionID: "s", Now: t0, ExpiresAt: t0.Add(time.Hour),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return st
}

func end(t *testing.T, st hubstore.Store, id string) {
	t.Helper()
	err := st.TransitionLease(context.Background(), hubstore.LeaseTransition{
		LeaseID: id, Fencing: 1, From: []hubstore.LeaseState{hubstore.LeasePendingAck}, To: hubstore.LeaseReleased, Now: t0,
	})
	if err != nil {
		t.Fatal(err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Vault self-renewal and per-lease worker token brokering
func TestBrokerMintAndRevokeLeaseLifecycle(t *testing.T) {
	ctx := context.Background()
	v := newFakeVault(t)
	st := storeWithLeases(t, "L1")
	b := &Broker{Client: newClient(t, v), Policy: func(repo, wf string) string {
		if repo == "o/r" && wf == "build" {
			return "worker"
		}
		return ""
	}}

	if tok, err := b.MintForLease(ctx, "L2", "o/r", "review"); tok != nil || err != nil {
		t.Fatalf("lease without a policy = %v, %v; want no token", tok, err)
	}
	tok, err := b.MintForLease(ctx, "L1", "o/r", "build")
	if err != nil || tok == nil {
		t.Fatalf("MintForLease = %v, %v", tok, err)
	}
	if err := st.PutVaultLease(ctx, hubstore.VaultLease{
		LeaseID: "L1", TokenAccessor: tok.Accessor, PolicyName: tok.Policy, MintedAt: tok.MintedAt, ExpiresAt: tok.ExpiresAt,
	}); err != nil {
		t.Fatal(err)
	}

	if err := RevokeLease(ctx, st, b, "L1", t0); err != nil {
		t.Fatalf("RevokeLease: %v", err)
	}
	if !v.isRevoked(tok.Accessor) {
		t.Fatal("Vault token not revoked")
	}
	if stored, _ := st.GetVaultLease(ctx, "L1"); stored.RevokedAt == nil {
		t.Fatal("revoked_at not stamped")
	}
	if err := RevokeLease(ctx, st, b, "no-vault-lease", t0); err != nil {
		t.Fatalf("RevokeLease of a lease without a token = %v, want no-op", err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/security-and-vault/spec.md#Vault self-renewal and per-lease worker token brokering
func TestSweepOrphanedAccessorsRevokesOnlyEndedLeasesAndRetriesFailures(t *testing.T) {
	ctx := context.Background()
	v := newFakeVault(t)
	st := storeWithLeases(t, "L1", "L2", "L3")
	c := newClient(t, v)
	for _, id := range []string{"L1", "L2", "L3"} {
		tok, err := c.MintLeaseToken(ctx, MintRequest{Policy: "worker"})
		if err != nil {
			t.Fatal(err)
		}
		if err := st.PutVaultLease(ctx, hubstore.VaultLease{LeaseID: id, TokenAccessor: tok.Accessor, PolicyName: "worker", MintedAt: t0, ExpiresAt: t0.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	end(t, st, "L1")
	end(t, st, "L2")

	n, err := SweepOrphanedAccessors(ctx, st, c, t0)
	if err != nil || n != 2 {
		t.Fatalf("sweep = %d, %v; want 2 revoked", n, err)
	}
	if !v.isRevoked("acc-1") || !v.isRevoked("acc-2") || v.isRevoked("acc-3") {
		t.Fatalf("revoked = %v, want acc-1 and acc-2 only (L3 is live)", v.revoked)
	}
	if n, err := SweepOrphanedAccessors(ctx, st, c, t0); n != 0 || err != nil {
		t.Fatalf("second sweep = %d, %v; want nothing left", n, err)
	}

	// A Vault outage leaves the accessor unrevoked for the next sweep.
	end(t, st, "L3")
	down := newClient(t, v, func(c *Config) { c.Token = "wrong" })
	if n, err := SweepOrphanedAccessors(ctx, st, down, t0); n != 0 || err == nil {
		t.Fatalf("sweep with a forbidden token = %d, %v; want a failure", n, err)
	}
	if got, _ := st.GetVaultLease(ctx, "L3"); got.RevokedAt != nil {
		t.Fatal("failed revocation was stamped revoked")
	}
	if n, err := SweepOrphanedAccessors(ctx, st, c, t0); n != 1 || err != nil {
		t.Fatalf("retry sweep = %d, %v; want 1", n, err)
	}
}

func TestRevokeLeaseRevokesAllRotatedAccessorsAndHandlesPartialFailure(t *testing.T) {
	ctx := context.Background()
	v := newFakeVault(t)
	st := storeWithLeases(t, "L1")
	c := newClient(t, v)

	var accessors []string
	for i := range 3 {
		tok, err := c.MintLeaseToken(ctx, MintRequest{Policy: "worker"})
		if err != nil {
			t.Fatal(err)
		}
		accessors = append(accessors, tok.Accessor)
		minted := t0.Add(time.Duration(i) * time.Minute)
		if err := st.PutVaultLease(ctx, hubstore.VaultLease{
			LeaseID: "L1", TokenAccessor: tok.Accessor, PolicyName: "worker", MintedAt: minted, ExpiresAt: minted.Add(time.Hour),
		}); err != nil {
			t.Fatal(err)
		}
	}

	// Simulate Vault failing only on the middle accessor (acc-2).
	v.mu.Lock()
	v.rawHandlers["/v1/auth/token/revoke-accessor"] = func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		acc, _ := body["accessor"].(string)
		if acc == accessors[1] {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"errors":["transient failure"]}`))
			return
		}
		v.revoked[acc] = true
		w.WriteHeader(http.StatusNoContent)
	}
	v.mu.Unlock()

	if err := RevokeLease(ctx, st, c, "L1", t0); err == nil {
		t.Fatal("RevokeLease with partial failure succeeded, want error")
	}
	if !v.isRevoked(accessors[0]) || v.isRevoked(accessors[1]) || !v.isRevoked(accessors[2]) {
		t.Fatalf("revoked = %v, want %s and %s only", v.revoked, accessors[0], accessors[2])
	}
	rows, err := st.ListVaultLeases(ctx, "L1")
	if err != nil || len(rows) != 3 {
		t.Fatalf("ListVaultLeases = %+v, %v", rows, err)
	}
	if rows[0].RevokedAt == nil || !rows[0].RevokedAt.Equal(t0) ||
		rows[1].RevokedAt != nil ||
		rows[2].RevokedAt == nil || !rows[2].RevokedAt.Equal(t0) {
		t.Fatalf("rows after partial revoke = %+v, want only acc-2 unrevoked", rows)
	}

	// Clear the injected failure and retry: only acc-2 should be revoked and stamped.
	v.mu.Lock()
	delete(v.rawHandlers, "/v1/auth/token/revoke-accessor")
	v.mu.Unlock()

	tRetry := t0.Add(5 * time.Minute)
	if err := RevokeLease(ctx, st, c, "L1", tRetry); err != nil {
		t.Fatalf("retry RevokeLease: %v", err)
	}
	if !v.isRevoked(accessors[1]) {
		t.Fatalf("retry did not revoke %s", accessors[1])
	}
	rows, err = st.ListVaultLeases(ctx, "L1")
	if err != nil || len(rows) != 3 {
		t.Fatalf("ListVaultLeases after retry = %+v, %v", rows, err)
	}
	if rows[0].RevokedAt == nil || !rows[0].RevokedAt.Equal(t0) ||
		rows[1].RevokedAt == nil || !rows[1].RevokedAt.Equal(tRetry) ||
		rows[2].RevokedAt == nil || !rows[2].RevokedAt.Equal(t0) {
		t.Fatalf("rows after retry = %+v", rows)
	}
	// A third call is a clean no-op.
	if err := RevokeLease(ctx, st, c, "L1", tRetry.Add(time.Hour)); err != nil {
		t.Fatalf("idempotent RevokeLease: %v", err)
	}
}

func TestSweepOrphanedAccessorsRevokesAllRotatedAccessorsOnTerminalLeases(t *testing.T) {
	ctx := context.Background()
	v := newFakeVault(t)
	st := storeWithLeases(t, "L1", "L2")
	c := newClient(t, v)

	for _, id := range []string{"L1", "L2"} {
		for i := range 2 {
			tok, err := c.MintLeaseToken(ctx, MintRequest{Policy: "worker"})
			if err != nil {
				t.Fatal(err)
			}
			minted := t0.Add(time.Duration(i) * time.Minute)
			if err := st.PutVaultLease(ctx, hubstore.VaultLease{
				LeaseID: id, TokenAccessor: tok.Accessor, PolicyName: "worker", MintedAt: minted, ExpiresAt: minted.Add(time.Hour),
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	end(t, st, "L1")

	// Fail only L1's first accessor (acc-1); acc-2 should still be swept and stamped.
	v.mu.Lock()
	v.rawHandlers["/v1/auth/token/revoke-accessor"] = func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		acc, _ := body["accessor"].(string)
		if acc == "acc-1" {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"errors":["transient failure"]}`))
			return
		}
		v.revoked[acc] = true
		w.WriteHeader(http.StatusNoContent)
	}
	v.mu.Unlock()

	n, err := SweepOrphanedAccessors(ctx, st, c, t0)
	if err == nil || n != 1 {
		t.Fatalf("partial sweep = %d, %v; want 1 revoked and error", n, err)
	}
	if v.isRevoked("acc-1") || !v.isRevoked("acc-2") || v.isRevoked("acc-3") || v.isRevoked("acc-4") {
		t.Fatalf("revoked after partial sweep = %v, want acc-2 only", v.revoked)
	}

	v.mu.Lock()
	delete(v.rawHandlers, "/v1/auth/token/revoke-accessor")
	v.mu.Unlock()

	n, err = SweepOrphanedAccessors(ctx, st, c, t0.Add(time.Minute))
	if err != nil || n != 1 {
		t.Fatalf("retry sweep = %d, %v; want 1 revoked and nil error", n, err)
	}
	if !v.isRevoked("acc-1") || !v.isRevoked("acc-2") || v.isRevoked("acc-3") || v.isRevoked("acc-4") {
		t.Fatalf("revoked after retry sweep = %v, want acc-1 and acc-2 only (L2 is live)", v.revoked)
	}
}

func TestBrokerPolicyForAndEndpoint(t *testing.T) {
	var nilBroker *Broker
	if got := nilBroker.PolicyFor("org/repo", "deploy"); got != "" {
		t.Errorf("nil Broker.PolicyFor = %q, want empty", got)
	}
	if addr, ns := nilBroker.Endpoint(); addr != "" || ns != "" {
		t.Errorf("nil Broker.Endpoint = (%q, %q), want empty", addr, ns)
	}

	emptyBroker := &Broker{}
	if got := emptyBroker.PolicyFor("org/repo", "deploy"); got != "" {
		t.Errorf("empty Broker.PolicyFor = %q, want empty", got)
	}
	if addr, ns := emptyBroker.Endpoint(); addr != "" || ns != "" {
		t.Errorf("empty Broker.Endpoint = (%q, %q), want empty", addr, ns)
	}

	c, err := New(Config{Address: "https://vault.example:8200/", Namespace: " team ", Token: "s.tok"})
	if err != nil {
		t.Fatal(err)
	}
	b := &Broker{
		Client: c,
		Policy: func(repo, wf string) string {
			if repo == "org/repo" && wf == "deploy" {
				return "  p-deploy  "
			}
			return ""
		},
	}
	if got := b.PolicyFor("org/repo", "deploy"); got != "p-deploy" {
		t.Errorf("PolicyFor(org/repo, deploy) = %q, want p-deploy", got)
	}
	if got := b.PolicyFor("org/repo", "build"); got != "" {
		t.Errorf("PolicyFor(org/repo, build) = %q, want empty", got)
	}
	if addr, ns := b.Endpoint(); addr != "https://vault.example:8200" || ns != "team" {
		t.Errorf("Endpoint() = (%q, %q), want (https://vault.example:8200, team)", addr, ns)
	}
}
