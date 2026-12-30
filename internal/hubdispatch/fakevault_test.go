package hubdispatch

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/hubvault"
)

// fakeBroker is a VaultBroker that mints sequential tokens ("tok-1" with
// accessor "acc-1") for the repositories in policies and records every
// revocation.
type fakeBroker struct {
	mu         sync.Mutex
	policies   map[string]string // hub repo id -> policy; absent means none
	minted     int
	revoked    []string
	failMint   bool
	failRevoke bool
	now        func() time.Time
	mintCalls  int
	// mintGate, when set, blocks MintForLease until it is closed, after
	// closing mintEntered (once) to say a mint has begun.
	mintGate    chan struct{}
	mintEntered chan struct{}
	// revokeGate, when set, blocks RevokeAccessor until it is closed, after
	// closing revokeEntered (once) to say a revocation has begun.
	revokeGate    chan struct{}
	revokeEntered chan struct{}
}

func (b *fakeBroker) MintForLease(_ context.Context, leaseID, hubRepoID, _ string) (*hubvault.LeaseToken, error) {
	b.mu.Lock()
	gate, entered := b.mintGate, b.mintEntered
	b.mintEntered = nil
	b.mu.Unlock()
	if entered != nil {
		close(entered)
	}
	if gate != nil {
		<-gate
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.mintCalls++
	policy := b.policies[hubRepoID]
	if policy == "" {
		return nil, nil
	}
	if b.failMint {
		return nil, errors.New("vault unavailable")
	}
	b.minted++
	now := b.now()
	return &hubvault.LeaseToken{
		Token: fmt.Sprintf("tok-%d", b.minted), Accessor: fmt.Sprintf("acc-%d", b.minted), Policy: policy,
		Address: "https://vault.test", Namespace: "ns", MintedAt: now, ExpiresAt: now.Add(time.Hour),
	}, nil
}

func (b *fakeBroker) RevokeAccessor(ctx context.Context, accessor string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	gate, entered := b.revokeGate, b.revokeEntered
	b.revokeEntered = nil
	b.mu.Unlock()
	if entered != nil {
		close(entered)
	}
	if gate != nil {
		<-gate
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.failRevoke {
		return errors.New("vault unavailable")
	}
	b.revoked = append(b.revoked, accessor)
	return nil
}

func (b *fakeBroker) revokedAccessors() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.revoked...)
}

func (b *fakeBroker) mintAttempts() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.mintCalls
}

func (b *fakeBroker) set(f func(*fakeBroker)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	f(b)
}
