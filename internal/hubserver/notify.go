package hubserver

import (
	"context"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

// NotifyStore wraps a hubstore.Store and reports every drain or lease write
// that succeeds as a ChangeDrains or ChangeLeases, so the SSE stream tells
// the dashboard without the writers (the dispatcher, the closeout runner, the
// admin API) knowing about it. Hand the same NotifyStore to the Server
// (Options.Store) and to whatever else writes: New binds it to the server's
// registry. Until then, and when the store is not bound, writes publish
// nothing.
type NotifyStore struct {
	hubstore.Store

	mu   sync.RWMutex
	sink func(kind ChangeKind, hubRepoID string)
}

// NewNotifyStore wraps st.
func NewNotifyStore(st hubstore.Store) *NotifyStore { return &NotifyStore{Store: st} }

func (n *NotifyStore) bind(sink func(ChangeKind, string)) {
	n.mu.Lock()
	n.sink = sink
	n.mu.Unlock()
}

func (n *NotifyStore) notify(kind ChangeKind, hubRepoID string) {
	n.mu.RLock()
	sink := n.sink
	n.mu.RUnlock()
	if sink != nil && hubRepoID != "" {
		sink(kind, hubRepoID)
	}
}

// CreateLease implements hubstore.Store.
func (n *NotifyStore) CreateLease(ctx context.Context, l hubstore.NewLease) (hubstore.Lease, error) {
	out, err := n.Store.CreateLease(ctx, l)
	if err == nil {
		n.notify(ChangeLeases, out.HubRepoID)
	}
	return out, err
}

// TransitionLease implements hubstore.Store.
func (n *NotifyStore) TransitionLease(ctx context.Context, t hubstore.LeaseTransition) error {
	err := n.Store.TransitionLease(ctx, t)
	if err == nil {
		if l, gerr := n.GetLease(ctx, t.LeaseID); gerr == nil {
			n.notify(ChangeLeases, l.HubRepoID)
		}
	}
	return err
}

// RenewLease implements hubstore.Store. A renewal only moves expires_at, so
// it publishes nothing.
func (n *NotifyStore) RenewLease(ctx context.Context, leaseID string, fencing uint32, expiresAt, now time.Time) error {
	return n.Store.RenewLease(ctx, leaseID, fencing, expiresAt, now)
}

// DeleteLease implements hubstore.Store.
func (n *NotifyStore) DeleteLease(ctx context.Context, leaseID string) error {
	l, gerr := n.GetLease(ctx, leaseID)
	err := n.Store.DeleteLease(ctx, leaseID)
	if err == nil && gerr == nil {
		n.notify(ChangeLeases, l.HubRepoID)
	}
	return err
}

// PutDrain implements hubstore.Store.
func (n *NotifyStore) PutDrain(ctx context.Context, d hubstore.Drain) error {
	err := n.Store.PutDrain(ctx, d)
	if err == nil {
		n.notify(ChangeDrains, d.HubRepoID)
	}
	return err
}

// RemoveDrain implements hubstore.Store.
func (n *NotifyStore) RemoveDrain(ctx context.Context, hubRepoID, beadID string) error {
	err := n.Store.RemoveDrain(ctx, hubRepoID, beadID)
	if err == nil {
		n.notify(ChangeDrains, hubRepoID)
	}
	return err
}

// SetDrainAllowed implements hubstore.Store.
func (n *NotifyStore) SetDrainAllowed(ctx context.Context, hubRepoID, beadID string, allowed []string) error {
	err := n.Store.SetDrainAllowed(ctx, hubRepoID, beadID, allowed)
	if err == nil {
		n.notify(ChangeDrains, hubRepoID)
	}
	return err
}

// UpsertSecurityFinding implements hubstore.Store.
func (n *NotifyStore) UpsertSecurityFinding(ctx context.Context, f hubstore.SecurityFinding) (hubstore.SecurityFinding, error) {
	out, err := n.Store.UpsertSecurityFinding(ctx, f)
	if err == nil {
		n.notify(ChangeSecurity, out.HubRepoID)
	}
	return out, err
}

// MarkMissingSourceFindingsFixed implements hubstore.Store.
func (n *NotifyStore) MarkMissingSourceFindingsFixed(ctx context.Context, hubRepoID, kind, source string, present []string, now time.Time) (int64, error) {
	changed, err := n.Store.MarkMissingSourceFindingsFixed(ctx, hubRepoID, kind, source, present, now)
	if err == nil && changed > 0 {
		n.notify(ChangeSecurity, hubRepoID)
	}
	return changed, err
}

// UpsertSecurityRotation implements hubstore.Store.
func (n *NotifyStore) UpsertSecurityRotation(ctx context.Context, r hubstore.SecurityRotation) (hubstore.SecurityRotation, error) {
	out, err := n.Store.UpsertSecurityRotation(ctx, r)
	if err == nil {
		n.notify(ChangeSecurity, out.HubRepoID)
	}
	return out, err
}

// UpsertSecurityAudit implements hubstore.Store.
func (n *NotifyStore) UpsertSecurityAudit(ctx context.Context, a hubstore.SecurityAudit) (hubstore.SecurityAudit, error) {
	out, err := n.Store.UpsertSecurityAudit(ctx, a)
	if err == nil {
		n.notify(ChangeSecurity, out.HubRepoID)
	}
	return out, err
}
