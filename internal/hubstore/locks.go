package hubstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// LockOwnerKind values allowed by hub_locks.owner_kind.
const (
	LockOwnerLease  = "lease"
	LockOwnerDeploy = "deploy"
)

// ErrLockHeld is returned when a lock cannot be acquired because another live
// owner holds it.
var ErrLockHeld = errors.New("hubstore: lock held by another owner")

// Lock is a hub_locks row: a TTL-backed distributed mutual-exclusion lock
// keyed by LockKey across leases and deploys.
type Lock struct {
	LockKey    string
	OwnerKind  string // LockOwnerLease ("lease") or LockOwnerDeploy ("deploy")
	OwnerID    string
	HubRepoID  string
	AcquiredAt time.Time
	ExpiresAt  time.Time
}

// LockStore persists TTL-backed mutual-exclusion locks in hub_locks. It is
// embedded in Store.
type LockStore interface {
	// AcquireLock atomically acquires lock.LockKey if it is unheld, expired
	// (expires_at <= lock.AcquiredAt), or already held by the same
	// (OwnerKind, OwnerID) (re-entrant renewal). Returns (true, acquiredLock, nil)
	// on success, or (false, currentHolder, nil) when another live owner holds
	// the lock.
	AcquireLock(ctx context.Context, lock Lock) (acquired bool, holder Lock, err error)
	// RenewLock extends expires_at for lockKey when currently held by
	// (ownerKind, ownerID). Returns (true, nil) if renewed, (false, nil) if
	// the lock does not exist or is held by a different owner.
	RenewLock(ctx context.Context, lockKey, ownerKind, ownerID string, expiresAt time.Time) (bool, error)
	// ReleaseLock deletes lockKey when held by (ownerKind, ownerID). It is a
	// no-op when absent or held by another owner.
	ReleaseLock(ctx context.Context, lockKey, ownerKind, ownerID string) error
	// ReleaseLocksByOwner deletes all locks held by (ownerKind, ownerID).
	ReleaseLocksByOwner(ctx context.Context, ownerKind, ownerID string) error
	// ListLocks returns all live locks (expires_at > now), optionally filtered
	// to hubRepoID when non-empty, ordered by lock_key.
	ListLocks(ctx context.Context, hubRepoID string, now time.Time) ([]Lock, error)
}

const lockCols = `lock_key, owner_kind, owner_id, hub_repo_id, acquired_at, expires_at`

func scanLock(sc scanner) (Lock, error) {
	var (
		l          Lock
		acquiredAt string
		expiresAt  string
	)
	if err := sc.Scan(&l.LockKey, &l.OwnerKind, &l.OwnerID, &l.HubRepoID, &acquiredAt, &expiresAt); err != nil {
		return Lock{}, err
	}
	var err error
	if l.AcquiredAt, err = parseTime(acquiredAt); err != nil {
		return Lock{}, err
	}
	if l.ExpiresAt, err = parseTime(expiresAt); err != nil {
		return Lock{}, err
	}
	return l, nil
}

func (s *sqlStore) SetDrainHold(ctx context.Context, hubRepoID, beadID string, hold bool, reason, heldBy string) error {
	if !hold {
		reason = ""
		heldBy = ""
	}
	res, err := s.exec(ctx, `UPDATE hub_drains SET hold_closeout = ?, hold_reason = ?, held_by = ? WHERE hub_repo_id = ? AND bead_id = ?`,
		boolInt(hold), reason, heldBy, hubRepoID, beadID)
	if err != nil {
		return err
	}
	if affected(res) == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *sqlStore) AcquireLock(ctx context.Context, lock Lock) (bool, Lock, error) {
	if lock.LockKey == "" {
		return false, Lock{}, errors.New("hubstore: lock_key is required")
	}
	if lock.OwnerKind != LockOwnerLease && lock.OwnerKind != LockOwnerDeploy {
		return false, Lock{}, fmt.Errorf("hubstore: invalid lock owner_kind %q", lock.OwnerKind)
	}
	if lock.OwnerID == "" {
		return false, Lock{}, errors.New("hubstore: lock owner_id is required")
	}
	if lock.AcquiredAt.IsZero() {
		lock.AcquiredAt = time.Now().UTC()
	} else {
		lock.AcquiredAt = lock.AcquiredAt.UTC()
	}
	lock.ExpiresAt = lock.ExpiresAt.UTC()
	if !lock.ExpiresAt.After(lock.AcquiredAt) {
		return false, Lock{}, errors.New("hubstore: lock expires_at must be after acquired_at")
	}

	acquiredStr := formatTime(lock.AcquiredAt)
	expiresStr := formatTime(lock.ExpiresAt)

	// Single conditional upsert provides atomic mutual exclusion on both SQLite
	// and Postgres: inserts if absent, or overwrites in place if the stored row
	// is expired (expires_at <= acquired_at) or owned by the same (owner_kind,
	// owner_id). If another live owner holds the key, RowsAffected is 0 and we
	// read the current holder. A tiny retry loop handles the rare window where
	// the competing holder released the lock between the failed upsert and the
	// holder read.
	const upsertSQL = `INSERT INTO hub_locks (` + lockCols + `)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT (lock_key) DO UPDATE SET
  owner_kind  = excluded.owner_kind,
  owner_id    = excluded.owner_id,
  hub_repo_id = excluded.hub_repo_id,
  acquired_at = excluded.acquired_at,
  expires_at  = excluded.expires_at
WHERE hub_locks.expires_at <= excluded.acquired_at
   OR (hub_locks.owner_kind = excluded.owner_kind AND hub_locks.owner_id = excluded.owner_id)`

	for range 3 {
		res, err := s.exec(ctx, upsertSQL,
			lock.LockKey, lock.OwnerKind, lock.OwnerID, lock.HubRepoID, acquiredStr, expiresStr)
		if err != nil {
			return false, Lock{}, err
		}
		if affected(res) > 0 {
			return true, lock, nil
		}
		holder, err := scanLock(s.queryRow(ctx, `SELECT `+lockCols+` FROM hub_locks WHERE lock_key = ?`, lock.LockKey))
		if errors.Is(err, sql.ErrNoRows) {
			// Holder released the lock between the upsert and the read; retry.
			continue
		}
		if err != nil {
			return false, Lock{}, err
		}
		return false, holder, nil
	}
	return false, Lock{}, fmt.Errorf("hubstore: acquire lock %q: retry limit exceeded", lock.LockKey)
}

func (s *sqlStore) RenewLock(ctx context.Context, lockKey, ownerKind, ownerID string, expiresAt time.Time) (bool, error) {
	if lockKey == "" || ownerKind == "" || ownerID == "" {
		return false, nil
	}
	res, err := s.exec(ctx, `UPDATE hub_locks SET expires_at = ? WHERE lock_key = ? AND owner_kind = ? AND owner_id = ?`,
		formatTime(expiresAt), lockKey, ownerKind, ownerID)
	if err != nil {
		return false, err
	}
	return affected(res) > 0, nil
}

func (s *sqlStore) ReleaseLock(ctx context.Context, lockKey, ownerKind, ownerID string) error {
	_, err := s.exec(ctx, `DELETE FROM hub_locks WHERE lock_key = ? AND owner_kind = ? AND owner_id = ?`,
		lockKey, ownerKind, ownerID)
	return err
}

func (s *sqlStore) ReleaseLocksByOwner(ctx context.Context, ownerKind, ownerID string) error {
	_, err := s.exec(ctx, `DELETE FROM hub_locks WHERE owner_kind = ? AND owner_id = ?`,
		ownerKind, ownerID)
	return err
}

func (s *sqlStore) ListLocks(ctx context.Context, hubRepoID string, now time.Time) ([]Lock, error) {
	if now.IsZero() {
		now = time.Now().UTC()
	}
	var (
		rows *sql.Rows
		err  error
	)
	if hubRepoID != "" {
		rows, err = s.query(ctx, `SELECT `+lockCols+` FROM hub_locks WHERE hub_repo_id = ? AND expires_at > ? ORDER BY lock_key`,
			hubRepoID, formatTime(now))
	} else {
		rows, err = s.query(ctx, `SELECT `+lockCols+` FROM hub_locks WHERE expires_at > ? ORDER BY lock_key`,
			formatTime(now))
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Lock
	for rows.Next() {
		l, err := scanLock(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	return out, rows.Err()
}
