package hubdeploy

import (
	"context"
	"sync"
	"time"
)

// FakeVault is a scripted VaultMinter for tests. For tests only; no non-test
// file names it.
type FakeVault struct {
	// Token is the secret every Mint returns; Err, when set, fails Mint.
	Token string
	Err   error

	mu      sync.Mutex
	minted  []FakeMint
	revoked []string
}

// FakeMint is one Mint call.
type FakeMint struct {
	Policy, DisplayName string
	TTL                 time.Duration
}

var _ VaultMinter = (*FakeVault)(nil)

// Mint records the call and returns Token under accessor "acc-<n>".
func (f *FakeVault) Mint(_ context.Context, policy, displayName string, ttl time.Duration) (VaultToken, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return VaultToken{}, f.Err
	}
	f.minted = append(f.minted, FakeMint{Policy: policy, DisplayName: displayName, TTL: ttl})
	return VaultToken{Token: f.Token, Accessor: "acc-" + policy, Address: "https://vault.example:8200", Namespace: "ns"}, nil
}

// Revoke records the accessor.
func (f *FakeVault) Revoke(_ context.Context, accessor string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.revoked = append(f.revoked, accessor)
	return nil
}

// Minted is every Mint call, in order.
func (f *FakeVault) Minted() []FakeMint {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]FakeMint(nil), f.minted...)
}

// Revoked is every revoked accessor, in order.
func (f *FakeVault) Revoked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.revoked...)
}

// FakePreflightCall records one VaultPreflighter.Check call.
type FakePreflightCall struct {
	HubRepoID string
	Specs     []VaultPreflightSpec
}

// FakeVaultPreflighter is a scripted VaultPreflighter for tests. For tests
// only; no non-test file names it.
type FakeVaultPreflighter struct {
	// Results is returned by Check when Fn is nil.
	Results []VaultPreflightResult
	// Err is returned by Check when Fn is nil.
	Err error
	// Fn, when set, overrides Results and Err.
	Fn func(ctx context.Context, hubRepoID string, specs []VaultPreflightSpec) ([]VaultPreflightResult, error)

	mu    sync.Mutex
	calls []FakePreflightCall
}

var _ VaultPreflighter = (*FakeVaultPreflighter)(nil)

// Check records the call and returns Fn's result or the scripted Results/Err.
func (f *FakeVaultPreflighter) Check(ctx context.Context, hubRepoID string, specs []VaultPreflightSpec) ([]VaultPreflightResult, error) {
	copied := MergePreflightSpecs(specs, nil)
	f.mu.Lock()
	f.calls = append(f.calls, FakePreflightCall{HubRepoID: hubRepoID, Specs: copied})
	fn, results, err := f.Fn, append([]VaultPreflightResult(nil), f.Results...), f.Err
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, hubRepoID, copied)
	}
	return results, err
}

// Calls returns every Check call, in order.
func (f *FakeVaultPreflighter) Calls() []FakePreflightCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]FakePreflightCall, len(f.calls))
	for i, c := range f.calls {
		out[i] = FakePreflightCall{HubRepoID: c.HubRepoID, Specs: MergePreflightSpecs(c.Specs, nil)}
	}
	return out
}
