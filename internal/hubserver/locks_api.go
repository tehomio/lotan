package hubserver

import (
	"context"
	"net/http"
	"time"

	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubstore"
)

// DeployLocks is the hubdeploy.LockManager over hub_locks, so an adapter's
// lock_key excludes leases carrying lock:<key> labels and other deploys
// across the hub (and is listed by GET /api/v1/locks).
type DeployLocks struct {
	Store hubstore.LockStore
	// Now is the clock; nil is time.Now.
	Now func() time.Time
}

var _ hubdeploy.LockManager = (*DeployLocks)(nil)

func (l *DeployLocks) now() time.Time {
	if l.Now != nil {
		return l.Now()
	}
	return time.Now()
}

// AcquireLock takes req.Key in hub_locks for req.Owner until req.TTL
// elapses; a live holder is returned with acquired false.
func (l *DeployLocks) AcquireLock(ctx context.Context, req hubdeploy.LockRequest) (hubdeploy.LockOwner, bool, error) {
	now := l.now()
	ok, holder, err := l.Store.AcquireLock(ctx, hubstore.Lock{
		LockKey: req.Key, OwnerKind: req.Owner.Kind, OwnerID: req.Owner.ID, HubRepoID: req.HubRepoID,
		AcquiredAt: now, ExpiresAt: now.Add(req.TTL),
	})
	if err != nil {
		return hubdeploy.LockOwner{}, false, err
	}
	return hubdeploy.LockOwner{Kind: holder.OwnerKind, ID: holder.OwnerID}, ok, nil
}

// ReleaseLock drops key when owner holds it.
func (l *DeployLocks) ReleaseLock(ctx context.Context, key string, owner hubdeploy.LockOwner) error {
	return l.Store.ReleaseLock(ctx, key, owner.Kind, owner.ID)
}

// lockView is one live hub_locks row.
type lockView struct {
	LockKey    string `json:"lockKey"`
	OwnerKind  string `json:"ownerKind"`
	OwnerID    string `json:"ownerId"`
	HubRepoID  string `json:"hubRepoId"`
	AcquiredAt string `json:"acquiredAt"`
	ExpiresAt  string `json:"expiresAt"`
}

type lockList struct {
	Locks []lockView `json:"locks"`
}

// handleLockList serves GET /api/v1/locks?hub_repo_id=: the live
// mutual-exclusion locks (hub_locks) held by leases and deploy jobs, ordered
// by lock key, filtered to the repositories the caller's token allows (a
// repository-scoped supervisor naming a foreign ?hub_repo_id= is refused
// before this handler). A lock bound to no repository is listed for
// all-repository tokens only.
func (s *Server) handleLockList(w http.ResponseWriter, r *http.Request) {
	st := s.tokenStore(w)
	if st == nil {
		return
	}
	locks, err := st.ListLocks(r.Context(), r.URL.Query().Get("hub_repo_id"), s.auth.now())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "listing the hub locks failed")
		return
	}
	allowed := hubRepoScope(r, st)
	out := lockList{Locks: make([]lockView, 0, len(locks))}
	for _, l := range locks {
		if !allowed(l.HubRepoID) {
			continue
		}
		out.Locks = append(out.Locks, lockView{
			LockKey: l.LockKey, OwnerKind: l.OwnerKind, OwnerID: l.OwnerID, HubRepoID: l.HubRepoID,
			AcquiredAt: formatTime(l.AcquiredAt), ExpiresAt: formatTime(l.ExpiresAt),
		})
	}
	writeJSON(w, http.StatusOK, out)
}
