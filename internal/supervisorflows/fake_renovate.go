package supervisorflows

import (
	"context"
	"maps"
	"sync"
)

// FakeRenovateApprovals is an in-memory RenovateApprovals for tests.
// Withdrawn card IDs are kept as tombstones so EnsureCard is a no-op on any
// previously created or withdrawn ID, matching hubstore.ErrApprovalExists.
type FakeRenovateApprovals struct {
	mu          sync.Mutex
	cards       map[string]RenovateApprovalCard
	withdrawn   map[string]bool
	EnsureErr   error
	WithdrawErr error
}

// EnsureCard implements RenovateApprovals.
func (f *FakeRenovateApprovals) EnsureCard(_ context.Context, card RenovateApprovalCard) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.EnsureErr != nil {
		return f.EnsureErr
	}
	if f.withdrawn[card.ID] {
		return nil
	}
	if f.cards == nil {
		f.cards = map[string]RenovateApprovalCard{}
	}
	if _, exists := f.cards[card.ID]; !exists {
		f.cards[card.ID] = card
	}
	return nil
}

// WithdrawStale implements RenovateApprovals.
func (f *FakeRenovateApprovals) WithdrawStale(_ context.Context, repo string, keepIDs map[string]bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.WithdrawErr != nil {
		return f.WithdrawErr
	}
	for id, card := range f.cards {
		if card.Repo != repo {
			continue
		}
		if !keepIDs[id] {
			delete(f.cards, id)
			if f.withdrawn == nil {
				f.withdrawn = map[string]bool{}
			}
			f.withdrawn[id] = true
		}
	}
	return nil
}

// Pending returns a snapshot of currently pending approval cards keyed by ID.
func (f *FakeRenovateApprovals) Pending() map[string]RenovateApprovalCard {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.cards)
}

// Withdrawn reports whether id was withdrawn.
func (f *FakeRenovateApprovals) Withdrawn(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.withdrawn[id]
}

var _ RenovateApprovals = (*FakeRenovateApprovals)(nil)
