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
