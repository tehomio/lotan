package hubserver

import (
	"context"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

// NotifyStore wraps a hubstore.Store and reports every drain, lease, deploy
// soak, defect, defect retro or deploy authorization write that succeeds as a
// ChangeDrains, ChangeLeases, ChangeDefects or ChangeDeployAuth, so the SSE
// stream tells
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

// UpsertDeploySoak implements hubstore.Store.
func (n *NotifyStore) UpsertDeploySoak(ctx context.Context, d hubstore.DeploySoak) error {
	err := n.Store.UpsertDeploySoak(ctx, d)
	if err == nil {
		n.notify(ChangeDefects, d.HubRepoID)
	}
	return err
}

// UpsertDefect implements hubstore.Store.
func (n *NotifyStore) UpsertDefect(ctx context.Context, d hubstore.Defect) (hubstore.Defect, error) {
	out, err := n.Store.UpsertDefect(ctx, d)
	if err == nil {
		n.notify(ChangeDefects, d.HubRepoID)
	}
	return out, err
}

// UpsertDefectRetro implements hubstore.Store.
func (n *NotifyStore) UpsertDefectRetro(ctx context.Context, r hubstore.DefectRetro) error {
	err := n.Store.UpsertDefectRetro(ctx, r)
	if err == nil {
		n.notify(ChangeDefects, r.HubRepoID)
	}
	return err
}

// PutDeployAuth implements hubstore.Store.
func (n *NotifyStore) PutDeployAuth(ctx context.Context, d hubstore.DeployAuth) (hubstore.DeployAuth, error) {
	out, err := n.Store.PutDeployAuth(ctx, d)
	if err == nil {
		n.notify(ChangeDeployAuth, out.HubRepoID)
	}
	return out, err
}

// RevokeDeployAuth implements hubstore.Store. A no-op revocation (no grant,
// or one already inactive) publishes nothing.
func (n *NotifyStore) RevokeDeployAuth(ctx context.Context, hubRepoID, by, note string, now time.Time) (hubstore.DeployAuth, bool, error) {
	out, revoked, err := n.Store.RevokeDeployAuth(ctx, hubRepoID, by, note, now)
	if err == nil && revoked {
		n.notify(ChangeDeployAuth, hubRepoID)
	}
	return out, revoked, err
}
