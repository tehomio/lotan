package scheduler

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/disk"
	"github.com/tehomio/lotan/internal/events"
)

// Rows for phase 10.6, disk hygiene. Most use a fake DiskHygiene answering
// canned passes; the reclaim-ordering row drives the real *disk.Manager over a
// scripted statfs and a temporary HOME, so nothing touches the host's disk.

// fakeDiskHygiene answers each CheckAndReclaim with the next scripted pass
// (repeating the last), counting calls.
type fakeDiskHygiene struct {
	calls  int
	passes []diskPass
}

type diskPass struct {
	res disk.ReclaimResult
	err error
}

func (f *fakeDiskHygiene) CheckAndReclaim(context.Context) (disk.ReclaimResult, error) {
	f.calls++
	i := min(f.calls, len(f.passes)) - 1
	return f.passes[i].res, f.passes[i].err
}

const diskTestReason = "disk hard floor on repo: 10.00 GiB free (< 15.00 GiB)"

func heldPass(entered bool) diskPass {
	return diskPass{res: disk.ReclaimResult{
		Tier: "hard", Outcome: "ok", RanReclaim: true, HoldEntered: entered, TotalReclaimedBytes: 3 << 30,
		Decision: disk.PolicyDecision{HoldActive: true, HardPressure: true, Reason: diskTestReason},
	}}
}

func clearPass(cleared bool) diskPass {
	return diskPass{res: disk.ReclaimResult{
		Tier: "ok", Outcome: "ok", HoldCleared: cleared,
		Decision: disk.PolicyDecision{},
	}}
}

// diskEvents is every disk.hold_* event journalled on _scheduler, by name.
func diskEvents(w *world) []string {
	w.t.Helper()
	var got []string
	for _, e := range w.journal(config.SchedulerRunID) {
		if e.Event == events.DiskHoldEntered || e.Event == events.DiskHoldCleared {
			got = append(got, e.Event)
		}
	}
	return got
}

func TestDiskPhaseDisabledHoldsNothing(t *testing.T) {
	w := newDrainsWorld(t, worldConfig(func(c *config.Config) { c.Disk.Enabled = false }))
	fake := &fakeDiskHygiene{passes: []diskPass{heldPass(true)}}
	w.S.Disk = fake
	w.ready(drainBead("tevel-a1", "one"))
	w.tick()
	if fake.calls != 0 {
		t.Errorf("CheckAndReclaim called %d times with [disk] enabled = false, want 0", fake.calls)
	}
	if got := w.Beads.Claimed; len(got) != 1 {
		t.Errorf("Claimed = %v, want tevel-a1 spawned", got)
	}
}

func TestDiskHoldBlocksNewSpawnsButLeavesTheRunningWorker(t *testing.T) {
	w := newDrainsWorld(t)
	fake := &fakeDiskHygiene{passes: []diskPass{clearPass(false), heldPass(true), heldPass(false)}}
	w.S.Disk = fake
	w.ready(drainBead("tevel-a1", "running before the hold"))
	w.tick()
	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Fatalf("Claimed = %v, want tevel-a1 running before the hold", got)
	}

	w.ready(drainBead("tevel-a1", "running before the hold"), drainBead("tevel-b2", "held"))
	report := w.tick()

	if report.ReadyCandidates != 1 {
		t.Fatalf("ReadyCandidates = %d, want 1 — tevel-b2 must reach the gate for this to test a hold", report.ReadyCandidates)
	}
	if got := w.Beads.Claimed; len(got) != 1 {
		t.Errorf("Claimed = %v, want no new claim under the disk hold", got)
	}
	if why := rejectionFor(report, "tevel-b2"); !strings.Contains(why, "disk hold") || !strings.Contains(why, diskTestReason) {
		t.Errorf("tevel-b2 rejection = %q, want the disk hold naming the mount", why)
	}
	if !hasAction(report, DiskHoldEnteredKind) || !hasAction(report, DiskReclaimedKind) {
		t.Errorf("actions = %v, want disk-reclaimed and disk-hold-entered", report.Actions)
	}
	if !w.run("tevel-a1").Active() || len(w.terminated()) != 0 || len(w.workerPanes(worldSlavesTab)) != 1 {
		t.Errorf("running worker disturbed: active=%v terminated=%v panes=%d",
			w.run("tevel-a1").Active(), w.terminated(), len(w.workerPanes(worldSlavesTab)))
	}

	// The hold continues: still held, journalled once only.
	report = w.tick()
	if why := rejectionFor(report, "tevel-b2"); !strings.Contains(why, "disk hold") {
		t.Errorf("second held tick: tevel-b2 rejection = %q, want the disk hold", why)
	}
	if got := diskEvents(w); len(got) != 1 || got[0] != events.DiskHoldEntered {
		t.Errorf("disk events = %v, want exactly one disk.hold_entered", got)
	}
}

func TestDiskHoldClearedJournalsOnceAndSpawnsResume(t *testing.T) {
	w := newDrainsWorld(t)
	w.S.Disk = &fakeDiskHygiene{passes: []diskPass{heldPass(true), clearPass(true), clearPass(false)}}
	w.ready(drainBead("tevel-a1", "one"))

	w.tick()
	if len(w.Beads.Claimed) != 0 {
		t.Fatalf("Claimed = %v under the hold, want none", w.Beads.Claimed)
	}
	report := w.tick()
	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Errorf("Claimed = %v after the hold cleared, want tevel-a1", got)
	}
	if !hasAction(report, DiskHoldClearedKind) {
		t.Errorf("actions = %v, want disk-hold-cleared", report.Actions)
	}
	w.tick()
	want := []string{events.DiskHoldEntered, events.DiskHoldCleared}
	if got := diskEvents(w); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("disk events = %v, want %v", got, want)
	}
}

func TestDiskPassThatCannotProbeKeepsThePreviousHold(t *testing.T) {
	w := newDrainsWorld(t)
	w.S.Disk = &fakeDiskHygiene{passes: []diskPass{heldPass(true), {err: errors.New("statfs: boom")}}}
	w.ready(drainBead("tevel-a1", "one"))

	w.tick()
	report := w.tick()

	if len(w.Beads.Claimed) != 0 {
		t.Errorf("Claimed = %v, want the hold to stand when the disk cannot be measured", w.Beads.Claimed)
	}
	found := false
	for _, e := range report.Errors {
		found = found || strings.Contains(e, "disk hygiene could not run: statfs: boom")
	}
	if !found {
		t.Errorf("errors = %v, want the failed pass reported", report.Errors)
	}
}

func TestDiskHoldRefusesHubWorkerLeases(t *testing.T) {
	w, hw, counting := newWorkerWorld(t)
	w.S.Disk = &fakeDiskHygiene{passes: []diskPass{heldPass(true)}}
	hw.Lease(lease("lease-1", "tevel-h1"))

	w.tick()

	got := acks(hw.TakeOutbox())
	if len(got) != 1 || got[0].GetAccepted() || !strings.Contains(got[0].GetReason(), "disk hold") {
		t.Fatalf("acks = %v, want one refusal naming the disk hold", got)
	}
	assertNoLocalTrackerWrites(t, w, counting)
	if c := hw.Capacity(); !strings.Contains(c.GetHoldReason(), "disk hold") {
		t.Errorf("capacity hold = %q, want the disk hold published", c.GetHoldReason())
	}
}

// -- the real engine ----------------------------------------------------

// diskNoExec is a disk.CmdRunner that finds no tool and runs nothing, so an
// emergency pass never reaches the host's real caches.
type diskNoExec struct{}

func (diskNoExec) Run(context.Context, string, []string, string, ...string) ([]byte, []byte, error) {
	return nil, nil, errors.New("no exec in tests")
}
func (diskNoExec) LookPath(string) (string, error) { return "", errors.New("not found") }

const gib = uint64(1) << 30

// realDiskManager is a *disk.Manager confined to temporary directories over
// one scripted 1000 GiB filesystem whose free space is *avail: hard floor
// min(15 GiB, 5%) = 15 GiB, soft 30 GiB, 2 GiB recovery hysteresis. strip,
// when set, is the idle artifact strip hook.
func realDiskManager(t *testing.T, w *world, avail *uint64, strip disk.WorktreeReclaimFunc) *disk.Manager {
	t.Helper()
	home, tmp := t.TempDir(), t.TempDir()
	cfg := w.S.Config.Disk
	cfg.Enabled = true
	cfg.GitMaintenanceEnabled = false
	cfg.TmpDir = tmp
	w.S.Config.Disk = cfg
	if err := os.MkdirAll(filepath.Join(home, ".lotan"), 0o700); err != nil {
		t.Fatal(err)
	}
	return disk.NewManager(disk.ManagerConfig{
		Disk:           cfg,
		RepoRoot:       w.S.Config.RepoRoot,
		WorktreeParent: filepath.Dir(w.S.Config.RepoRoot),
		StateDir:       w.S.Config.StateDir,
		HomeDir:        home,
		Env:            func(string) string { return "" },
		StatFS: func(string) (disk.MountInfo, error) {
			return disk.MountInfo{Device: 1, TotalBytes: 1000 * gib, AvailBytes: *avail, FreeBytes: *avail}, nil
		},
		Clock:          func() time.Time { return w.clock.now },
		Runner:         diskNoExec{},
		StripArtifacts: strip,
	})
}

func TestDiskReclaimRunsBeforeTheHoldIsDecided(t *testing.T) {
	w := newDrainsWorld(t)
	avail := 10 * gib
	stripped := 0
	w.S.Disk = realDiskManager(t, w, &avail, func(_ context.Context, dryRun bool) (disk.CategoryReport, error) {
		if !dryRun {
			stripped++
			avail = 40 * gib // the strip freed enough to clear every floor
		}
		return disk.CategoryReport{ReclaimedBytes: int64(30 * gib)}, nil
	})
	w.ready(drainBead("tevel-a1", "one"))

	report := w.tick()

	if stripped != 1 {
		t.Fatalf("artifact strip ran %d times, want once on the hard-floor pass", stripped)
	}
	if got := w.Beads.Claimed; len(got) != 1 {
		t.Errorf("Claimed = %v, want tevel-a1 spawned: reclaim recovered the disk before any hold", got)
	}
	if got := diskEvents(w); len(got) != 0 {
		t.Errorf("disk events = %v, want none", got)
	}
	if !hasAction(report, DiskReclaimedKind) {
		t.Errorf("actions = %v, want disk-reclaimed", report.Actions)
	}
	st, err := disk.LoadState(w.S.Config.StateDir)
	if err != nil || st.HoldActive {
		t.Errorf("disk-state.json = %+v, %v; want no hold persisted", st, err)
	}
}

type fakeUVLockRunner struct {
	sawLockBusy    bool
	sawLockTimeout bool
}

func (f *fakeUVLockRunner) LookPath(file string) (string, error) {
	if file == "uv" {
		return "/usr/bin/uv", nil
	}
	return "", errors.New("not found")
}

func (f *fakeUVLockRunner) Run(_ context.Context, _ string, env []string, name string, args ...string) ([]byte, []byte, error) {
	if name != "uv" || len(args) != 2 || args[0] != "cache" || args[1] != "prune" {
		return nil, nil, errors.New("unexpected command")
	}
	var cacheDir string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "UV_CACHE_DIR="); ok {
			cacheDir = v
		}
		if v, ok := strings.CutPrefix(kv, "UV_LOCK_TIMEOUT="); ok && v != "" {
			f.sawLockTimeout = true
		}
	}
	lf, err := os.OpenFile(filepath.Join(cacheDir, ".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = lf.Close() }()
	if err := unix.Flock(int(lf.Fd()), unix.LOCK_EX|unix.LOCK_NB); errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		f.sawLockBusy = true
		return nil, []byte("error: Timeout when waiting for lock"), errors.New("exit status 2")
	}
	return nil, nil, nil
}

func TestTickWithHeldUVLockReclaimsAndAcknowledgesHubLease(t *testing.T) {
	w, hw, _ := newWorkerWorld(t)
	home, tmp := t.TempDir(), t.TempDir()
	uvDir := filepath.Join(home, ".cache", "uv")
	oldPkg := filepath.Join(uvDir, "archive-v0", "old-pkg")
	if err := os.MkdirAll(oldPkg, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldPkg, "a.whl"), make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := w.clock.now.Add(-3 * time.Hour)
	_ = os.Chtimes(filepath.Join(oldPkg, "a.whl"), oldTime, oldTime)
	_ = os.Chtimes(oldPkg, oldTime, oldTime)

	// Hold a real shared flock on ~/.cache/uv/.lock, simulating a live uvx session.
	lockFile, err := os.OpenFile(filepath.Join(uvDir, ".lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.Flock(int(lockFile.Fd()), unix.LOCK_SH|unix.LOCK_NB); err != nil {
		_ = lockFile.Close()
		t.Fatalf("acquire shared uv lock: %v", err)
	}
	t.Cleanup(func() {
		_ = unix.Flock(int(lockFile.Fd()), unix.LOCK_UN)
		_ = lockFile.Close()
	})

	cfg := w.S.Config.Disk
	cfg.Enabled = true
	cfg.GitMaintenanceEnabled = false
	cfg.TmpDir = tmp
	cfg.CacheMaxAgeDays = 0
	cfg.UVCacheMaxGiB = 1000.0 / float64(gib)
	w.S.Config.Disk = cfg

	runner := &fakeUVLockRunner{}
	w.S.Disk = disk.NewManager(disk.ManagerConfig{
		Disk:           cfg,
		RepoRoot:       w.S.Config.RepoRoot,
		WorktreeParent: filepath.Dir(w.S.Config.RepoRoot),
		StateDir:       w.S.Config.StateDir,
		HomeDir:        home,
		Env:            func(string) string { return "" },
		StatFS: func(string) (disk.MountInfo, error) {
			return disk.MountInfo{Device: 1, TotalBytes: 1000 * gib, AvailBytes: 500 * gib, FreeBytes: 500 * gib}, nil
		},
		Clock:  func() time.Time { return w.clock.now },
		Runner: runner,
	})

	hw.Lease(lease("lease-1", "tevel-h1"))
	w.tick()

	if !runner.sawLockBusy || !runner.sawLockTimeout {
		t.Fatalf("fake uv state: sawLockBusy=%v sawLockTimeout=%v, want both true", runner.sawLockBusy, runner.sawLockTimeout)
	}
	if _, err := os.Stat(oldPkg); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("aged uv cache entry %s should be evicted even when uv lock is held", oldPkg)
	}
	got := acks(hw.TakeOutbox())
	if len(got) != 1 || !got[0].GetAccepted() || got[0].GetLeaseId() != "lease-1" {
		t.Fatalf("acks = %v, want lease-1 accepted", got)
	}
}

type blockingDiskHygiene struct {
	sawDeadline bool
}

func (b *blockingDiskHygiene) CheckAndReclaim(ctx context.Context) (disk.ReclaimResult, error) {
	_, b.sawDeadline = ctx.Deadline()
	<-ctx.Done()
	return disk.ReclaimResult{}, ctx.Err()
}

func TestDiskReclaimTimeoutCannotBlockHubLeaseAcknowledgement(t *testing.T) {
	w, hw, _ := newWorkerWorld(t)
	blocker := &blockingDiskHygiene{}
	w.S.Disk = blocker
	w.S.diskReclaimTimeout = 30 * time.Millisecond
	hw.Lease(lease("lease-1", "tevel-h1"))

	report := w.tick()

	if !blocker.sawDeadline {
		t.Fatal("CheckAndReclaim received a context without a deadline")
	}
	got := acks(hw.TakeOutbox())
	if len(got) != 1 || !got[0].GetAccepted() || got[0].GetLeaseId() != "lease-1" {
		t.Fatalf("acks = %v, want lease-1 accepted after disk reclaim deadline", got)
	}
	found := false
	for _, e := range report.Errors {
		found = found || strings.Contains(e, context.DeadlineExceeded.Error())
	}
	if !found {
		t.Errorf("report.Errors = %v, want deadline error recorded", report.Errors)
	}
}
