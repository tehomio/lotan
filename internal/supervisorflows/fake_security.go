package supervisorflows

import (
	"context"
	"fmt"
	"maps"
	"os"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

// FakeSecurityBeads is an in-memory SecurityBeads for tests: filed beads stay
// open until Close.
type FakeSecurityBeads struct {
	mu    sync.Mutex
	open  []SecurityBead
	Filed []FixBeadSpec
	// ListErr fails OpenSecurityBeads.
	ListErr error
}

// OpenSecurityBeads implements SecurityBeads.
func (f *FakeSecurityBeads) OpenSecurityBeads(context.Context, string) ([]SecurityBead, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ListErr != nil {
		return nil, f.ListErr
	}
	return slices.Clone(f.open), nil
}

// FileSecurityBead implements SecurityBeads with ids "sec-1", "sec-2", ...
func (f *FakeSecurityBeads) FileSecurityBead(_ context.Context, _ string, spec FixBeadSpec) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Filed = append(f.Filed, spec)
	id := "sec-" + strconv.Itoa(len(f.Filed))
	f.open = append(f.open, SecurityBead{ID: id, Title: spec.Title, Labels: slices.Clone(spec.Labels)})
	return id, nil
}

// Close finishes bead id so it no longer lists as open.
func (f *FakeSecurityBeads) Close(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.open = slices.DeleteFunc(f.open, func(b SecurityBead) bool { return b.ID == id })
}

// FiledSpecs returns a snapshot of every filed bead spec.
func (f *FakeSecurityBeads) FiledSpecs() []FixBeadSpec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.Filed)
}

var _ SecurityBeads = (*FakeSecurityBeads)(nil)

// FakeSecurityApprovals is an in-memory SecurityApprovals. Withdrawn and
// rejected IDs are tombstones, so EnsureCard never reopens one.
type FakeSecurityApprovals struct {
	mu        sync.Mutex
	cards     map[string]SecurityApprovalCard
	withdrawn map[string]bool
	rejected  map[string]bool
	approved  map[string]time.Time
	// EnsureErr fails EnsureCard when non-nil.
	EnsureErr error
}

// EnsureCard implements SecurityApprovals.
func (f *FakeSecurityApprovals) EnsureCard(_ context.Context, card SecurityApprovalCard) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.EnsureErr != nil {
		return f.EnsureErr
	}
	if f.withdrawn[card.ID] || f.rejected[card.ID] {
		return nil
	}
	if _, ok := f.approved[card.ID]; ok {
		return nil
	}
	if f.cards == nil {
		f.cards = map[string]SecurityApprovalCard{}
	}
	if _, ok := f.cards[card.ID]; !ok {
		f.cards[card.ID] = card
	}
	return nil
}

// Approve marks id as approved at time at, removing it from pending cards.
func (f *FakeSecurityApprovals) Approve(id string, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.cards, id)
	if f.approved == nil {
		f.approved = map[string]time.Time{}
	}
	f.approved[id] = at
}

// Reject marks id as rejected by an operator, removing it from pending cards.
func (f *FakeSecurityApprovals) Reject(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.cards, id)
	if f.rejected == nil {
		f.rejected = map[string]bool{}
	}
	f.rejected[id] = true
}

// CardStatus reports the current status of id, or "" when unknown.
func (f *FakeSecurityApprovals) CardStatus(_ context.Context, id string) (string, error) {
	st, _, err := f.CardState(context.Background(), id)
	return st, err
}

// CardState reports the current status and resolved timestamp of id.
func (f *FakeSecurityApprovals) CardState(_ context.Context, id string) (string, time.Time, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if at, ok := f.approved[id]; ok {
		return hubstore.ApprovalApproved, at, nil
	}
	if f.rejected[id] {
		return hubstore.ApprovalRejected, time.Time{}, nil
	}
	if f.withdrawn[id] {
		return hubstore.ApprovalWithdrawn, time.Time{}, nil
	}
	if _, ok := f.cards[id]; ok {
		return hubstore.ApprovalPending, time.Time{}, nil
	}
	return "", time.Time{}, nil
}

// WithdrawStale implements SecurityApprovals.
func (f *FakeSecurityApprovals) WithdrawStale(_ context.Context, repo, kind string, keep map[string]bool) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	for id, c := range f.cards {
		if c.Repo == repo && c.Kind == kind && !keep[id] {
			delete(f.cards, id)
			if f.withdrawn == nil {
				f.withdrawn = map[string]bool{}
			}
			f.withdrawn[id] = true
		}
	}
	return nil
}

// Pending returns a snapshot of the pending cards by ID.
func (f *FakeSecurityApprovals) Pending() map[string]SecurityApprovalCard {
	f.mu.Lock()
	defer f.mu.Unlock()
	return maps.Clone(f.cards)
}

// Withdrawn reports whether id was withdrawn.
func (f *FakeSecurityApprovals) Withdrawn(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.withdrawn[id]
}

var _ SecurityApprovals = (*FakeSecurityApprovals)(nil)

// FakeSecurityRotator records every rotation request and answers with
// Outcome (and Err).
type FakeSecurityRotator struct {
	mu       sync.Mutex
	Outcome  SecurityRotationOutcome
	Err      error
	requests []SecurityRotationRequest
}

// Rotate implements SecurityRotator.
func (f *FakeSecurityRotator) Rotate(_ context.Context, req SecurityRotationRequest) (SecurityRotationOutcome, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests = append(f.requests, req)
	return f.Outcome, f.Err
}

// Requests returns a snapshot of every request so far.
func (f *FakeSecurityRotator) Requests() []SecurityRotationRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

var _ SecurityRotator = (*FakeSecurityRotator)(nil)

// FakeSecurityMirror serves Files (path to content) at Head.
type FakeSecurityMirror struct {
	Head  string
	Files map[string]string
}

// ReadHeadFile implements SecurityMirror.
func (f *FakeSecurityMirror) ReadHeadFile(_ context.Context, _, rel string) ([]byte, string, error) {
	body, ok := f.Files[rel]
	if !ok {
		return nil, f.Head, fmt.Errorf("fake mirror: %s: %w", rel, os.ErrNotExist)
	}
	return []byte(body), f.Head, nil
}

// ListHeadFiles implements SecurityMirror.
func (f *FakeSecurityMirror) ListHeadFiles(context.Context, string, string) ([]string, error) {
	return slices.Sorted(maps.Keys(f.Files)), nil
}

var _ SecurityMirror = (*FakeSecurityMirror)(nil)
