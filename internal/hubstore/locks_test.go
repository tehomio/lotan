package hubstore

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func testDrainHold(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r")

	if err := s.PutDrain(ctx, Drain{
		HubRepoID: "o/r", BeadID: "ep-1", Kind: "epic", Rank: 1, SetBy: "op", SetAt: t0,
	}); err != nil {
		t.Fatalf("PutDrain: %v", err)
	}
	if err := s.SetDrainHold(ctx, "o/r", "ep-1", true, "freeze window", "alice"); err != nil {
		t.Fatalf("SetDrainHold(true): %v", err)
	}
	ds, err := s.ListDrains(ctx, "o/r")
	if err != nil || len(ds) != 1 {
		t.Fatalf("ListDrains = %+v, %v", ds, err)
	}
	if !ds[0].HoldCloseout || ds[0].HoldReason != "freeze window" || ds[0].HeldBy != "alice" {
		t.Fatalf("drain hold fields = (%v, %q, %q), want (true, %q, %q)",
			ds[0].HoldCloseout, ds[0].HoldReason, ds[0].HeldBy, "freeze window", "alice")
	}

	// Re-putting an existing drain (e.g. rank change) preserves hold state.
	if err := s.PutDrain(ctx, Drain{
		HubRepoID: "o/r", BeadID: "ep-1", Kind: "epic", Rank: 5, SetBy: "op", SetAt: t0,
	}); err != nil {
		t.Fatalf("re-PutDrain: %v", err)
	}
	ds, err = s.ListDrains(ctx, "o/r")
	if err != nil || !ds[0].HoldCloseout || ds[0].HoldReason != "freeze window" || ds[0].HeldBy != "alice" {
		t.Fatalf("hold state lost on re-PutDrain: %+v, %v", ds, err)
	}

	// Clearing hold resets hold metadata.
	if err := s.SetDrainHold(ctx, "o/r", "ep-1", false, "ignored", "bob"); err != nil {
		t.Fatalf("SetDrainHold(false): %v", err)
	}
	ds, err = s.ListDrains(ctx, "o/r")
	if err != nil || ds[0].HoldCloseout || ds[0].HoldReason != "" || ds[0].HeldBy != "" {
		t.Fatalf("unheld drain = %+v, %v; want cleared hold fields", ds, err)
	}

	// Missing drain returns ErrNotFound.
	if err := s.SetDrainHold(ctx, "o/r", "missing", true, "r", "alice"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetDrainHold(missing) = %v, want ErrNotFound", err)
	}

	// Inserting a new drain with HoldCloseout=true persists hold metadata directly.
	if err := s.PutDrain(ctx, Drain{
		HubRepoID: "o/r", BeadID: "ep-2", Kind: "epic", Rank: 6, SetBy: "alice", SetAt: t0,
		HoldCloseout: true, HoldReason: "initial park", HeldBy: "alice",
	}); err != nil {
		t.Fatalf("PutDrain(held): %v", err)
	}
	ds, err = s.ListDrains(ctx, "o/r")
	if err != nil || len(ds) != 2 || !ds[1].HoldCloseout || ds[1].HoldReason != "initial park" || ds[1].HeldBy != "alice" {
		t.Fatalf("new held drain = %+v, %v", ds, err)
	}
}

func testLocksLifecycle(t *testing.T, s Store) {
	ctx := context.Background()
	mustRepo(t, s, "o/r1")
	mustRepo(t, s, "o/r2")

	// Initial acquisition succeeds.
	l1 := Lock{
		LockKey:    "tf-homelab",
		OwnerKind:  LockOwnerLease,
		OwnerID:    "lease-1",
		HubRepoID:  "o/r1",
		AcquiredAt: t0,
		ExpiresAt:  t0.Add(10 * time.Minute),
	}
	ok, holder, err := s.AcquireLock(ctx, l1)
	if err != nil || !ok || holder.OwnerID != "lease-1" {
		t.Fatalf("AcquireLock(l1) = (%v, %+v, %v), want acquired by lease-1", ok, holder, err)
	}

	// Different owner is refused while live and sees current holder.
	l2 := Lock{
		LockKey:    "tf-homelab",
		OwnerKind:  LockOwnerDeploy,
		OwnerID:    "deploy-1",
		HubRepoID:  "o/r1",
		AcquiredAt: t0.Add(1 * time.Minute),
		ExpiresAt:  t0.Add(11 * time.Minute),
	}
	ok, holder, err = s.AcquireLock(ctx, l2)
	if err != nil || ok || holder.OwnerKind != LockOwnerLease || holder.OwnerID != "lease-1" {
		t.Fatalf("AcquireLock(l2 while held) = (%v, %+v, %v), want refused with lease-1", ok, holder, err)
	}

	// Same OwnerID with a different OwnerKind is not treated as the same owner.
	lSameIDDiffKind := Lock{
		LockKey:    "tf-homelab",
		OwnerKind:  LockOwnerDeploy,
		OwnerID:    "lease-1",
		HubRepoID:  "o/r1",
		AcquiredAt: t0.Add(1 * time.Minute),
		ExpiresAt:  t0.Add(11 * time.Minute),
	}
	ok, holder, err = s.AcquireLock(ctx, lSameIDDiffKind)
	if err != nil || ok || holder.OwnerKind != LockOwnerLease || holder.OwnerID != "lease-1" {
		t.Fatalf("AcquireLock(same OwnerID, different OwnerKind) = (%v, %+v, %v), want refused with lease/lease-1", ok, holder, err)
	}

	// Re-entrant acquisition by same owner renews expiry beyond original t0+10m to t0+20m.
	l1Renew := Lock{
		LockKey:    "tf-homelab",
		OwnerKind:  LockOwnerLease,
		OwnerID:    "lease-1",
		HubRepoID:  "o/r1",
		AcquiredAt: t0.Add(2 * time.Minute),
		ExpiresAt:  t0.Add(20 * time.Minute),
	}
	ok, holder, err = s.AcquireLock(ctx, l1Renew)
	if err != nil || !ok || !holder.ExpiresAt.Equal(t0.Add(20*time.Minute)) {
		t.Fatalf("re-entrant AcquireLock = (%v, %+v, %v)", ok, holder, err)
	}
	// Observable proof of re-entrant renewal: competing owner at t0+15m (past original t0+10m) is still refused.
	l2At15m := Lock{
		LockKey:    "tf-homelab",
		OwnerKind:  LockOwnerDeploy,
		OwnerID:    "deploy-1",
		HubRepoID:  "o/r1",
		AcquiredAt: t0.Add(15 * time.Minute),
		ExpiresAt:  t0.Add(25 * time.Minute),
	}
	ok, holder, err = s.AcquireLock(ctx, l2At15m)
	if err != nil || ok || holder.OwnerKind != LockOwnerLease || holder.OwnerID != "lease-1" {
		t.Fatalf("AcquireLock(l2 at t0+15m after re-entrant renew) = (%v, %+v, %v), want refused with lease-1", ok, holder, err)
	}

	// RenewLock succeeds for holder and returns false for non-holder, wrong kind, or unknown key.
	if renewed, err := s.RenewLock(ctx, "tf-homelab", LockOwnerDeploy, "deploy-1", t0.Add(30*time.Minute)); err != nil || renewed {
		t.Fatalf("RenewLock(wrong owner) = (%v, %v), want (false, nil)", renewed, err)
	}
	if renewed, err := s.RenewLock(ctx, "tf-homelab", LockOwnerDeploy, "lease-1", t0.Add(30*time.Minute)); err != nil || renewed {
		t.Fatalf("RenewLock(same OwnerID, wrong OwnerKind) = (%v, %v), want (false, nil)", renewed, err)
	}
	if renewed, err := s.RenewLock(ctx, "tf-homelab", LockOwnerLease, "lease-1", t0.Add(30*time.Minute)); err != nil || !renewed {
		t.Fatalf("RenewLock(owner) = (%v, %v), want (true, nil)", renewed, err)
	}
	if renewed, err := s.RenewLock(ctx, "no-such-lock", LockOwnerLease, "lease-1", t0.Add(30*time.Minute)); err != nil || renewed {
		t.Fatalf("RenewLock(missing) = (%v, %v), want (false, nil)", renewed, err)
	}
	// Observable proof of RenewLock: competing owner at t0+25m (past prior t0+20m) is still refused.
	l2At25m := Lock{
		LockKey:    "tf-homelab",
		OwnerKind:  LockOwnerDeploy,
		OwnerID:    "deploy-1",
		HubRepoID:  "o/r1",
		AcquiredAt: t0.Add(25 * time.Minute),
		ExpiresAt:  t0.Add(35 * time.Minute),
	}
	ok, holder, err = s.AcquireLock(ctx, l2At25m)
	if err != nil || ok || holder.OwnerKind != LockOwnerLease || holder.OwnerID != "lease-1" {
		t.Fatalf("AcquireLock(l2 at t0+25m after RenewLock) = (%v, %+v, %v), want refused with lease-1", ok, holder, err)
	}

	// TTL expiry reclaim: at expires_at, another owner reclaims atomically.
	l2Reclaim := Lock{
		LockKey:    "tf-homelab",
		OwnerKind:  LockOwnerDeploy,
		OwnerID:    "deploy-1",
		HubRepoID:  "o/r1",
		AcquiredAt: t0.Add(30 * time.Minute),
		ExpiresAt:  t0.Add(45 * time.Minute),
	}
	ok, holder, err = s.AcquireLock(ctx, l2Reclaim)
	if err != nil || !ok || holder.OwnerKind != LockOwnerDeploy || holder.OwnerID != "deploy-1" {
		t.Fatalf("AcquireLock(reclaim expired) = (%v, %+v, %v)", ok, holder, err)
	}

	// Add a second lock for the same owner and one in another repo.
	for _, lk := range []Lock{
		{LockKey: "tf-dns", OwnerKind: LockOwnerDeploy, OwnerID: "deploy-1", HubRepoID: "o/r1", AcquiredAt: t0.Add(30 * time.Minute), ExpiresAt: t0.Add(45 * time.Minute)},
		{LockKey: "tf-other", OwnerKind: LockOwnerLease, OwnerID: "lease-2", HubRepoID: "o/r2", AcquiredAt: t0.Add(30 * time.Minute), ExpiresAt: t0.Add(40 * time.Minute)},
	} {
		if ok, _, err := s.AcquireLock(ctx, lk); err != nil || !ok {
			t.Fatalf("AcquireLock(%s) = (%v, %v)", lk.LockKey, ok, err)
		}
	}

	// ListLocks filters by hubRepoID and excludes expired locks.
	allLive, err := s.ListLocks(ctx, "", t0.Add(35*time.Minute))
	if err != nil || len(allLive) != 3 {
		t.Fatalf("ListLocks(all, 35m) = %+v, %v; want 3", allLive, err)
	}
	r1Live, err := s.ListLocks(ctx, "o/r1", t0.Add(35*time.Minute))
	if err != nil || len(r1Live) != 2 || r1Live[0].LockKey != "tf-dns" || r1Live[1].LockKey != "tf-homelab" {
		t.Fatalf("ListLocks(o/r1, 35m) = %+v, %v", r1Live, err)
	}
	afterExpiry, err := s.ListLocks(ctx, "", t0.Add(40*time.Minute))
	if err != nil || len(afterExpiry) != 2 {
		t.Fatalf("ListLocks(all, 40m) = %+v, %v; want 2 (tf-other expired)", afterExpiry, err)
	}

	// ReleaseLock ignores wrong owner and deletes matching owner.
	if err := s.ReleaseLock(ctx, "tf-homelab", LockOwnerLease, "lease-1"); err != nil {
		t.Fatalf("ReleaseLock(wrong owner): %v", err)
	}
	if still, err := s.ListLocks(ctx, "o/r1", t0.Add(35*time.Minute)); err != nil || len(still) != 2 {
		t.Fatalf("wrong-owner ReleaseLock removed lock: %+v, %v", still, err)
	}
	if err := s.ReleaseLock(ctx, "tf-homelab", LockOwnerDeploy, "deploy-1"); err != nil {
		t.Fatalf("ReleaseLock(owner): %v", err)
	}
	if left, err := s.ListLocks(ctx, "o/r1", t0.Add(35*time.Minute)); err != nil || len(left) != 1 || left[0].LockKey != "tf-dns" {
		t.Fatalf("after ReleaseLock = %+v, %v", left, err)
	}

	// ReleaseLocksByOwner removes remaining deploy-1 locks without touching lease-2.
	if err := s.ReleaseLocksByOwner(ctx, LockOwnerDeploy, "deploy-1"); err != nil {
		t.Fatalf("ReleaseLocksByOwner: %v", err)
	}
	if left, err := s.ListLocks(ctx, "", t0.Add(35*time.Minute)); err != nil || len(left) != 1 || left[0].OwnerID != "lease-2" {
		t.Fatalf("after ReleaseLocksByOwner = %+v, %v", left, err)
	}

	// DeleteRepo removes hub_locks belonging to that repo.
	if err := s.DeleteRepo(ctx, "o/r2"); err != nil {
		t.Fatalf("DeleteRepo(o/r2): %v", err)
	}
	if left, err := s.ListLocks(ctx, "", t0.Add(35*time.Minute)); err != nil || len(left) != 0 {
		t.Fatalf("DeleteRepo left hub_locks behind: %+v, %v", left, err)
	}
}

func testLocksConcurrentAcquire(t *testing.T, s Store) {
	ctx := context.Background()
	const workers = 16
	start := make(chan struct{})
	type result struct {
		owner    string
		acquired bool
		holder   Lock
		err      error
	}
	results := make([]result, workers)
	var wg sync.WaitGroup
	for i := range workers {
		owner := fmt.Sprintf("lease-%02d", i)
		wg.Go(func() {
			<-start
			ok, holder, err := s.AcquireLock(ctx, Lock{
				LockKey:    "tf-race",
				OwnerKind:  LockOwnerLease,
				OwnerID:    owner,
				HubRepoID:  "o/r",
				AcquiredAt: t0,
				ExpiresAt:  t0.Add(5 * time.Minute),
			})
			results[i] = result{owner: owner, acquired: ok, holder: holder, err: err}
		})
	}
	close(start)
	wg.Wait()

	var winner string
	wins := 0
	for _, r := range results {
		if r.err != nil {
			t.Fatalf("AcquireLock(%s) error: %v", r.owner, r.err)
		}
		if r.acquired {
			wins++
			winner = r.owner
		}
	}
	if wins != 1 {
		t.Fatalf("concurrent AcquireLock winners = %d, want exactly 1", wins)
	}
	for _, r := range results {
		if !r.acquired && r.holder.OwnerID != winner {
			t.Fatalf("loser %s saw holder %q, want %q", r.owner, r.holder.OwnerID, winner)
		}
	}
}

func TestDrainColsDowngradeSafe(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.sqlite")

	// 1. Seed a pre-2026122401 database with an existing drain, then upgrade.
	if err := MigrateTo(ctx, Config{DSN: path}, 2026122400); err != nil {
		t.Fatalf("MigrateTo(pre-ops-autonomy): %v", err)
	}
	db, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_repos (hub_repo_id, dolt_host, dolt_port, dolt_database, updated_at) VALUES ('o/r', 'h', 3306, 'd', ?)`, formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_drains (hub_repo_id, bead_id, kind, rank, set_at) VALUES ('o/r', 'ep-old', 'epic', 0, ?)`, formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	s, err := Open(ctx, Config{DSN: path})
	if err != nil {
		t.Fatalf("Open(upgrade): %v", err)
	}
	ds, err := s.ListDrains(ctx, "o/r")
	if err != nil || len(ds) != 1 || ds[0].BeadID != "ep-old" || ds[0].HoldCloseout || ds[0].HoldReason != "" || ds[0].HeldBy != "" {
		t.Fatalf("upgraded drain = %+v, %v", ds, err)
	}
	_ = s.Close()

	// 2. Add an extra future column to hub_drains and verify explicit drainCols
	// reads continue to succeed without scanning unknown columns.
	db, err = openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `ALTER TABLE hub_drains ADD COLUMN future_col TEXT NOT NULL DEFAULT 'x'`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	s, err = Open(ctx, Config{DSN: path})
	if err != nil {
		t.Fatalf("Open(with extra column): %v", err)
	}
	defer func() { _ = s.Close() }()
	ds, err = s.ListDrains(ctx, "o/r")
	if err != nil || len(ds) != 1 || ds[0].BeadID != "ep-old" {
		t.Fatalf("ListDrains with extra column = %+v, %v", ds, err)
	}
}
