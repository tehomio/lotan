package disk

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/bench"
	"github.com/tehomio/lotan/internal/config"
)

func seedBenchRuns(t *testing.T, stateDir string, now time.Time) {
	t.Helper()
	st, err := bench.Open(stateDir)
	if err != nil {
		t.Fatalf("bench.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	save := func(id, status string, created time.Time) {
		t.Helper()
		r := bench.Run{
			RunRecord: bench.RunRecord{
				RunID:          id,
				DatasetID:      "ds",
				DatasetVersion: "1",
				MatrixName:     "m",
				GitSHA:         "deadbeef",
				Harness:        "pi",
				Model:          "m1",
				Tier:           "t1",
				Repeats:        1,
				CreatedAt:      created,
				Status:         status,
				ConfigJSON:     strings.Repeat("x", 4096),
			},
			Arms: []bench.ArmSummary{{Arm: "a", Trials: 1, Valid: 1, Passed: 1}},
		}
		if err := st.SaveRun(context.Background(), r); err != nil {
			t.Fatalf("SaveRun(%s): %v", id, err)
		}
	}
	save("run-1", "completed", now.Add(-3*time.Hour))
	save("run-2", "completed", now.Add(-2*time.Hour))
	save("run-3", "completed", now.Add(-1*time.Hour))
	save("run-live", "running", now.Add(-4*time.Hour))
}

func TestManagerInspectIsReadOnlyAndGCExecutesTieredOrder(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(home, ".lotan", "repos", "repo1")
	repoDir := filepath.Join(root, "repo")
	tmpDir := filepath.Join(root, "tmp")
	goCache := filepath.Join(home, ".cache", "go-build")
	for _, d := range []string{stateDir, repoDir, tmpDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	writeSizedFile(t, filepath.Join(goCache, "00", "old"), 2000, now.Add(-20*24*time.Hour))
	writeSizedFile(t, filepath.Join(tmpDir, "lotan-old", "f"), 500, now.Add(-5*time.Hour))
	_ = os.Chtimes(filepath.Join(tmpDir, "lotan-old"), now.Add(-5*time.Hour), now.Add(-5*time.Hour))
	seedBenchRuns(t, stateDir, now)
	handoffs := filepath.Join(home, ".lotan", "handoffs", "proj")
	agedArchived := filepath.Join(handoffs, "archive", "old.md")
	agedActive := filepath.Join(handoffs, "active-old.md")
	writeSizedFile(t, agedArchived, 300, now.Add(-45*24*time.Hour))
	writeSizedFile(t, agedActive, 300, now.Add(-60*24*time.Hour))

	cfg := config.DefaultDisk()
	cfg.TmpDir = tmpDir
	cfg.BenchMaxRuns = 1
	cfg.GitMaintenanceEnabled = false

	var order []string
	mgr := NewManager(ManagerConfig{
		Disk:     cfg,
		RepoRoot: repoDir,
		StateDir: stateDir,
		HomeDir:  home,
		Env:      func(string) string { return "" },
		Clock:    func() time.Time { return now },
		Runner:   &fakeCmdRunner{},
		StatFS: func(path string) (MountInfo, error) {
			return MountInfo{
				Path:           path,
				Device:         1,
				TotalBytes:     500 * GiB,
				AvailBytes:     200 * GiB,
				FreeBytes:      200 * GiB,
				TotalInodes:    100000,
				FreeInodes:     90000,
				InodesMeasured: true,
			}, nil
		},
		SweepWorktrees: func(_ context.Context, dryRun bool) (CategoryReport, error) {
			if !dryRun {
				order = append(order, CategoryWorktree)
			}
			return CategoryReport{Category: CategoryWorktree, ReclaimedBytes: 100, ItemsRemoved: 1}, nil
		},
		StripArtifacts: func(_ context.Context, dryRun bool) (CategoryReport, error) {
			if !dryRun {
				order = append(order, CategoryArtifacts)
			}
			return CategoryReport{Category: CategoryArtifacts, ReclaimedBytes: 200, ItemsRemoved: 1}, nil
		},
	})

	// Inspect is read-only.
	insp, err := mgr.Inspect(context.Background())
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if insp.Schema != InspectSchema {
		t.Errorf("Inspect.Schema = %q, want %q", insp.Schema, InspectSchema)
	}
	if _, err := os.Stat(filepath.Join(goCache, "00", "old")); err != nil {
		t.Errorf("Inspect mutated GOCACHE: %v", err)
	}
	var inspHandoff CategoryReport
	for _, c := range insp.Categories {
		if c.Category == CategoryHandoffArchive {
			inspHandoff = c
		}
	}
	if inspHandoff.BytesBefore != 300 || inspHandoff.ReclaimedBytes != 0 {
		t.Errorf("Inspect handoff_archive = %+v, want 300 bytes measured and none reclaimed", inspHandoff)
	}
	if _, err := os.Stat(agedArchived); err != nil {
		t.Errorf("Inspect removed the archived handoff: %v", err)
	}

	// GC dry-run plans without mutating disk.
	plan, err := mgr.GC(context.Background(), GCOptions{Apply: false})
	if err != nil {
		t.Fatalf("GC dry-run: %v", err)
	}
	if plan.Schema != GCSchema || plan.Applied {
		t.Fatalf("GC dry-run = schema:%q applied:%v", plan.Schema, plan.Applied)
	}
	if _, err := os.Stat(filepath.Join(goCache, "00", "old")); err != nil {
		t.Errorf("GC dry-run mutated GOCACHE: %v", err)
	}
	if _, err := os.Stat(agedArchived); err != nil {
		t.Errorf("GC dry-run removed the archived handoff: %v", err)
	}

	// GC --apply runs tiered order and writes 0600 disk-state.json.
	applied, err := mgr.GC(context.Background(), GCOptions{Apply: true})
	if err != nil {
		t.Fatalf("GC apply: %v", err)
	}
	if !applied.Applied || applied.TotalReclaimedBytes <= 0 {
		t.Fatalf("GC apply = %+v, want Applied=true and reclaimed bytes > 0", applied)
	}
	if !slices.Equal(order, []string{CategoryWorktree, CategoryArtifacts}) {
		t.Errorf("hook order = %v, want [worktree artifacts]", order)
	}

	if _, err := os.Stat(agedArchived); !os.IsNotExist(err) {
		t.Errorf("GC apply left the aged archived handoff: %v", err)
	}
	if _, err := os.Stat(agedActive); err != nil {
		t.Errorf("GC apply touched the active handoff: %v", err)
	}

	// Verify category order in report: worktree -> artifacts -> caches -> archive -> handoff archive -> bench -> tmp.
	var catNames []string
	for _, c := range applied.Categories {
		catNames = append(catNames, c.Category)
	}
	wantOrder := []string{
		CategoryWorktree, CategoryArtifacts,
		CategoryGoCache, CategoryGolangCILint, CategoryUV, CategoryNPM, CategoryCargo,
		CategoryArchive, CategoryHandoffArchive, CategoryBench, CategoryTmp,
	}
	if !slices.Equal(catNames, wantOrder) {
		t.Errorf("category order = %v, want %v", catNames, wantOrder)
	}

	// Verify disk-state.json exists with mode 0600.
	fi, err := os.Stat(StatePath(stateDir))
	if err != nil {
		t.Fatalf("stat disk-state.json: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("disk-state.json mode = %o, want 0600", perm)
	}

	// Verify bench store kept running run and newest 1 completed run.
	st, err := bench.OpenReadOnly(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	runs, err := st.ListRuns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("remaining bench runs = %d, want 2 (run-live + run-3)", len(runs))
	}
}

func TestManagerCheckAndReclaimHoldTransitionsAndLockSkip(t *testing.T) {
	root := t.TempDir()
	home := filepath.Join(root, "home")
	stateDir := filepath.Join(home, ".lotan", "repos", "repo1")
	tmpDir := filepath.Join(root, "tmp")
	for _, d := range []string{stateDir, tmpDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	availGiB := 10.0 // below 15 GiB hard floor
	agedArchived := filepath.Join(home, ".lotan", "handoffs", "proj", "archive", "old.md")
	writeSizedFile(t, agedArchived, 100, now.Add(-45*24*time.Hour))

	cfg := config.DefaultDisk()
	cfg.TmpDir = tmpDir
	cfg.GitMaintenanceEnabled = false

	mgr := NewManager(ManagerConfig{
		Disk:     cfg,
		StateDir: stateDir,
		HomeDir:  home,
		Env:      func(string) string { return "" },
		Clock:    func() time.Time { return now },
		Runner:   &fakeCmdRunner{},
		StatFS: func(path string) (MountInfo, error) {
			return MountInfo{
				Path:           path,
				Device:         1,
				TotalBytes:     500 * GiB,
				AvailBytes:     uint64(availGiB * float64(GiB)),
				FreeBytes:      uint64(availGiB * float64(GiB)),
				TotalInodes:    100000,
				FreeInodes:     90000,
				InodesMeasured: true,
			}, nil
		},
	})

	// 1. Hard pressure -> runs emergency reclaim, enters hold, persists state.
	res1, err := mgr.CheckAndReclaim(context.Background())
	if err != nil {
		t.Fatalf("hard CheckAndReclaim: %v", err)
	}
	if !res1.RanReclaim || res1.Tier != "hard" || !res1.HoldEntered || !res1.Decision.HoldActive {
		t.Fatalf("res1 = %+v, want RanReclaim=true Tier=hard HoldEntered=true HoldActive=true", res1)
	}
	if _, err := os.Stat(agedArchived); !os.IsNotExist(err) {
		t.Errorf("CheckAndReclaim left the aged archived handoff: %v", err)
	}

	// 2. Free space rises to 16 GiB (above 15 GiB hard floor, below 17 GiB hysteresis) -> stays held.
	availGiB = 16.0
	now = now.Add(time.Minute)
	res2, err := mgr.CheckAndReclaim(context.Background())
	if err != nil {
		t.Fatalf("hysteresis CheckAndReclaim: %v", err)
	}
	if !res2.Decision.HoldActive || res2.HoldCleared || res2.HoldEntered {
		t.Fatalf("res2 = %+v, want HoldActive=true HoldCleared=false HoldEntered=false", res2)
	}

	// 3. Free space rises to 17.5 GiB -> hold clears.
	availGiB = 17.5
	now = now.Add(time.Minute)
	res3, err := mgr.CheckAndReclaim(context.Background())
	if err != nil {
		t.Fatalf("clear CheckAndReclaim: %v", err)
	}
	if res3.Decision.HoldActive || !res3.HoldCleared {
		t.Fatalf("res3 = %+v, want HoldActive=false HoldCleared=true", res3)
	}

	// 4. Healthy within hygiene interval -> skips reclaim cleanly.
	availGiB = 100.0
	now = now.Add(time.Minute)
	res4, err := mgr.CheckAndReclaim(context.Background())
	if err != nil {
		t.Fatalf("healthy CheckAndReclaim: %v", err)
	}
	if res4.RanReclaim {
		t.Fatalf("res4.RanReclaim = true, want false when healthy within interval")
	}

	// 5. Scheduled interval elapsed while host lock is held -> skips cleanly with SkippedLockBusy.
	now = now.Add(30 * time.Minute)
	unlock, err := AcquireLock(context.Background(), HostLockPath(home), false)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	res5, err := mgr.CheckAndReclaim(context.Background())
	if err != nil {
		t.Fatalf("busy CheckAndReclaim: %v", err)
	}
	if !res5.SkippedLockBusy || res5.Outcome != "skipped_busy" || res5.RanReclaim {
		t.Fatalf("res5 = %+v, want SkippedLockBusy=true Outcome=skipped_busy", res5)
	}
}

func TestCanVacuumFreeSpaceGuard(t *testing.T) {
	const hardFloor = 15 * GiB
	const dbSize = 1 * int64(GiB)
	// Needs 2*dbSize + hardFloor = 17 GiB.
	if canVacuum(16*GiB, hardFloor, dbSize) {
		t.Errorf("canVacuum(16 GiB) = true, want false")
	}
	if !canVacuum(17*GiB, hardFloor, dbSize) {
		t.Errorf("canVacuum(17 GiB) = false, want true")
	}
}

func TestManagerStatusReadsPersistedHoldWithoutWriting(t *testing.T) {
	root := t.TempDir()
	stateDir := filepath.Join(root, "state")
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	entered := time.Date(2026, 6, 1, 11, 0, 0, 0, time.UTC)
	if err := SaveState(stateDir, State{HoldActive: true, HoldReason: "repo below hard floor", HoldEnteredAt: &entered, Tier: TierHard}); err != nil {
		t.Fatal(err)
	}
	cfg := config.DefaultDisk()
	cfg.TmpDir = filepath.Join(root, "tmp")
	mgr := NewManager(ManagerConfig{
		Disk:     cfg,
		StateDir: stateDir,
		HomeDir:  root,
		Env:      func(string) string { return "" },
		Clock:    func() time.Time { return entered.Add(time.Hour) },
		StatFS: func(path string) (MountInfo, error) {
			return MountInfo{Path: path, Device: 1, TotalBytes: 500 * GiB, AvailBytes: 100 * GiB, FreeBytes: 100 * GiB}, nil
		},
	})
	before, err := os.ReadFile(StatePath(stateDir))
	if err != nil {
		t.Fatal(err)
	}
	rep, err := mgr.Status()
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if !rep.State.HoldActive || rep.State.HoldReason != "repo below hard floor" {
		t.Errorf("State = %+v, want the persisted hold", rep.State)
	}
	if len(rep.Mounts) != 1 || rep.Mounts[0].AvailBytes != 100*GiB {
		t.Errorf("Mounts = %+v, want one deduplicated 100 GiB mount", rep.Mounts)
	}
	after, err := os.ReadFile(StatePath(stateDir))
	if err != nil || string(after) != string(before) {
		t.Errorf("Status rewrote disk-state.json (err %v)", err)
	}
}
