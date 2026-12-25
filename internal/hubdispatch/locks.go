package hubdispatch

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

// LabelLock is the bead label prefix declaring a distributed mutual-exclusion
// lock held in hub_locks for the lifetime of the bead's lease.
const LabelLock = "lock:"

// lockKeyPattern is the canonical lock key syntax shared with hubdeploy.
var lockKeyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._:-]{0,63}$`)

// LockKeysOf extracts normalized, deduplicated, lexicographically sorted
// lock:<key> values from bead labels. Labels whose key does not match
// ^[a-z0-9][a-z0-9._:-]{0,63}$ after trimming and lowercasing are ignored.
func LockKeysOf(labels []string) []string {
	var keys []string
	for _, l := range labels {
		l = strings.ToLower(strings.TrimSpace(l))
		key, ok := strings.CutPrefix(l, LabelLock)
		if !ok || !lockKeyPattern.MatchString(key) {
			continue
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil
	}
	slices.Sort(keys)
	return slices.Compact(keys)
}

// acquireLeaseLocksLocked acquires every lock in keys (which must be sorted)
// for leaseID in hub_locks. If any lock is held by another live owner or fails
// to acquire, any locks already taken in this attempt are rolled back and
// (false, holder, err) is returned.
func (d *Dispatcher) acquireLeaseLocksLocked(
	ctx context.Context, hubRepoID, leaseID string, keys []string, now, expiresAt time.Time,
) (bool, hubstore.Lock, error) {
	for i, key := range keys {
		ok, holder, err := d.store.AcquireLock(ctx, hubstore.Lock{
			LockKey:    key,
			OwnerKind:  hubstore.LockOwnerLease,
			OwnerID:    leaseID,
			HubRepoID:  hubRepoID,
			AcquiredAt: now,
			ExpiresAt:  expiresAt,
		})
		if err != nil || !ok {
			if i > 0 {
				d.releaseLeaseLocksLocked(ctx, leaseID)
			}
			return false, holder, err
		}
	}
	return true, hubstore.Lock{}, nil
}

// renewLeaseLocksLocked extends expires_at on every hub_locks row owned by
// leaseID. Failures are logged; lease renewal itself is not aborted.
func (d *Dispatcher) renewLeaseLocksLocked(ctx context.Context, hubRepoID, leaseID string, now, expiresAt time.Time) {
	// Subtract a small margin so a lock right at expires_at == now (still
	// valid for LeaseRenew) is included in ListLocks's strict `>` filter.
	locks, err := d.store.ListLocks(ctx, hubRepoID, now.Add(-time.Second))
	if err != nil {
		d.log.Warn("hub dispatch: listing lease locks for renewal", "lease", leaseID, "err", err)
		return
	}
	for _, lk := range locks {
		if lk.OwnerKind != hubstore.LockOwnerLease || lk.OwnerID != leaseID {
			continue
		}
		if _, err := d.store.RenewLock(ctx, lk.LockKey, hubstore.LockOwnerLease, leaseID, expiresAt); err != nil {
			d.log.Warn("hub dispatch: renewing lease lock", "lease", leaseID, "lock_key", lk.LockKey, "err", err)
		}
	}
}

// releaseLeaseLocksLocked releases every hub_locks row owned by leaseID.
func (d *Dispatcher) releaseLeaseLocksLocked(ctx context.Context, leaseID string) {
	if err := d.store.ReleaseLocksByOwner(ctx, hubstore.LockOwnerLease, leaseID); err != nil {
		d.log.Warn("hub dispatch: releasing lease locks", "lease", leaseID, "err", err)
	}
}
