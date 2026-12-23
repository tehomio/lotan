package bench_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/bench"
)

func openStore(t *testing.T) (*bench.Store, string) {
	t.Helper()
	state := filepath.Join(t.TempDir(), "state")
	s, err := bench.Open(state)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, state
}

// @spec-ref: openspec/specs/lotan/bench/spec.md#Local SQLite Store & Committed Compact Golden Snapshots
func TestOpenCreatesPrivateWALStoreAtSchemaV1(t *testing.T) {
	s, state := openStore(t)
	path := bench.StorePath(state)
	if filepath.Base(path) != "bench.sqlite" || filepath.Dir(path) != state {
		t.Fatalf("store path = %s", path)
	}
	for p, want := range map[string]os.FileMode{state: 0o700, path: 0o600} {
		if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != want {
			t.Fatalf("%s: stat = %v / %v, want mode %v", p, fi, err, want)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// The file itself carries the contract: WAL mode and schema_version = 1.
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var mode, version string
	if err := db.QueryRow(`PRAGMA journal_mode`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT value FROM bench_meta WHERE key = 'schema_version'`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	if mode != "wal" || version != "1" {
		t.Fatalf("journal_mode = %q, schema_version = %q", mode, version)
	}
}

// @spec-ref: openspec/specs/lotan/bench/spec.md#Local SQLite Store & Committed Compact Golden Snapshots
func TestSaveRunRoundTripsThroughListAndGet(t *testing.T) {
	ctx := context.Background()
	s, _ := openStore(t)
	older := fakeRun("run-old", time.Date(2025, 1, 2, 3, 4, 5, 123, time.UTC))
	newer := fakeRun("run-new", time.Date(2025, 6, 7, 8, 9, 10, 0, time.UTC))
	for _, r := range []bench.Run{older, newer} {
		if err := s.SaveRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	runs, err := s.ListRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 || runs[0].RunID != "run-new" || runs[1].RunID != "run-old" {
		t.Fatalf("ListRuns = %+v, want newest first", runs)
	}
	if !reflect.DeepEqual(runs[1], older.RunRecord) {
		t.Fatalf("header = %+v\nwant     %+v", runs[1], older.RunRecord)
	}

	got, err := s.GetRun(ctx, "run-old")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.RunRecord, older.RunRecord) {
		t.Fatalf("GetRun header = %+v", got.RunRecord)
	}
	wantArms := slices.Clone(older.Arms)
	slices.SortFunc(wantArms, func(x, y bench.ArmSummary) int { return strings.Compare(x.Arm, y.Arm) })
	if !reflect.DeepEqual(got.Arms, wantArms) {
		t.Fatalf("arms = %+v\nwant  %+v", got.Arms, wantArms)
	}
	if !reflect.DeepEqual(got.Trials, older.Trials) {
		t.Fatalf("trials = %+v\nwant    %+v", got.Trials, older.Trials)
	}
	if !reflect.DeepEqual(got.Graders, older.Graders) || !reflect.DeepEqual(got.Judgments, older.Judgments) {
		t.Fatalf("graders/judgments = %+v / %+v", got.Graders, got.Judgments)
	}

	if _, err := s.GetRun(ctx, "missing"); !errors.Is(err, bench.ErrRunNotFound) {
		t.Fatalf("GetRun(missing) = %v, want ErrRunNotFound", err)
	}
	if err := s.SaveRun(ctx, older); !errors.Is(err, bench.ErrRunExists) {
		t.Fatalf("SaveRun(duplicate) = %v, want ErrRunExists", err)
	}
}

func TestSaveRunRefusesTrialOnUnknownArm(t *testing.T) {
	ctx := context.Background()
	s, _ := openStore(t)
	bad := fakeRun("run-bad", time.Now())
	bad.Trials[0].Arm = "no-such-arm"
	if err := s.SaveRun(ctx, bad); err == nil {
		t.Fatal("SaveRun accepted a trial naming an unknown arm")
	}
	if runs, err := s.ListRuns(ctx); err != nil || len(runs) != 0 {
		t.Fatalf("ListRuns after refused save = %v, %v", runs, err)
	}
}

// @spec-ref: openspec/specs/lotan/bench/spec.md#Local SQLite Store & Committed Compact Golden Snapshots
func TestOpenReadOnlySeesRunsButRefusesWrites(t *testing.T) {
	ctx := context.Background()
	s, state := openStore(t)
	if err := s.SaveRun(ctx, fakeRun("run-1", time.Now())); err != nil {
		t.Fatal(err)
	}

	ro, err := bench.OpenReadOnly(state)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	if _, err := ro.GetRun(ctx, "run-1"); err != nil {
		t.Fatalf("read-only GetRun: %v", err)
	}
	if err := ro.SaveRun(ctx, fakeRun("run-2", time.Now())); !errors.Is(err, bench.ErrReadOnly) {
		t.Fatalf("read-only SaveRun = %v, want ErrReadOnly", err)
	}
	if runs, _ := s.ListRuns(ctx); len(runs) != 1 {
		t.Fatalf("store has %d runs after refused write, want 1", len(runs))
	}

	empty := t.TempDir()
	if _, err := bench.OpenReadOnly(empty); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenReadOnly(no store) = %v, want ErrNotExist", err)
	}
	if _, err := os.Stat(bench.StorePath(empty)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenReadOnly created a store: %v", err)
	}
}

func pruneIDs(t *testing.T, s *bench.Store) []string {
	t.Helper()
	runs, err := s.ListRuns(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(runs))
	for _, r := range runs {
		ids = append(ids, r.RunID)
	}
	return ids
}

func TestPruneKeepsNewestCompletedRuns(t *testing.T) {
	ctx := context.Background()
	s, _ := openStore(t)
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"run-a", "run-b", "run-c"} {
		if err := s.SaveRun(ctx, fakeRun(id, base.AddDate(0, 0, i))); err != nil {
			t.Fatal(err)
		}
	}
	res, err := s.Prune(ctx, bench.PruneOptions{MaxRuns: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.DeletedRunIDs, []string{"run-a"}) || res.DeletedRuns != 1 {
		t.Fatalf("deleted = %v (%d), want [run-a]", res.DeletedRunIDs, res.DeletedRuns)
	}
	if got := pruneIDs(t, s); !slices.Equal(got, []string{"run-c", "run-b"}) {
		t.Fatalf("remaining = %v", got)
	}
}

func TestPruneEvictsRunsOlderThanMaxDays(t *testing.T) {
	ctx := context.Background()
	s, _ := openStore(t)
	now := time.Date(2025, 3, 1, 0, 0, 0, 0, time.UTC)
	if err := s.SaveRun(ctx, fakeRun("run-old", now.AddDate(0, 0, -10))); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveRun(ctx, fakeRun("run-new", now.AddDate(0, 0, -1))); err != nil {
		t.Fatal(err)
	}
	res, err := s.Prune(ctx, bench.PruneOptions{MaxDays: 5, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.DeletedRunIDs, []string{"run-old"}) {
		t.Fatalf("deleted = %v", res.DeletedRunIDs)
	}
	if got := pruneIDs(t, s); !slices.Equal(got, []string{"run-new"}) {
		t.Fatalf("remaining = %v", got)
	}
}

func TestPruneEvictsOldestUntilBytesFit(t *testing.T) {
	ctx := context.Background()
	s, _ := openStore(t)
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"run-a", "run-b", "run-c"} {
		if err := s.SaveRun(ctx, fakeRun(id, base.AddDate(0, 0, i))); err != nil {
			t.Fatal(err)
		}
	}
	dry, err := s.Prune(ctx, bench.PruneOptions{MaxBytes: 1, DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if dry.BytesBefore <= 0 || dry.DeletedRuns != 3 {
		t.Fatalf("dry-run with 1-byte cap = %+v", dry)
	}
	// Each run carries the same payload, so a cap of two runs' worth keeps two.
	perRun := dry.BytesBefore / 3
	res, err := s.Prune(ctx, bench.PruneOptions{MaxBytes: 2 * perRun})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.DeletedRunIDs, []string{"run-a"}) {
		t.Fatalf("deleted = %v, want oldest run-a only", res.DeletedRunIDs)
	}
	if got := pruneIDs(t, s); !slices.Equal(got, []string{"run-c", "run-b"}) {
		t.Fatalf("remaining = %v", got)
	}
}

func TestPruneCascadesChildRowsAndSparesRunningRuns(t *testing.T) {
	ctx := context.Background()
	s, state := openStore(t)
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := s.SaveRun(ctx, fakeRun("run-old", base)); err != nil {
		t.Fatal(err)
	}
	running := fakeRun("run-live", base.AddDate(0, 0, -1))
	running.Status = "running"
	if err := s.SaveRun(ctx, running); err != nil {
		t.Fatal(err)
	}
	res, err := s.Prune(ctx, bench.PruneOptions{MaxRuns: 0, MaxDays: 1, Now: base.AddDate(0, 0, 30)})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.DeletedRunIDs, []string{"run-old"}) {
		t.Fatalf("deleted = %v", res.DeletedRunIDs)
	}
	if got := pruneIDs(t, s); !slices.Equal(got, []string{"run-live"}) {
		t.Fatalf("remaining = %v; running run must survive", got)
	}

	// Children of the pruned run are gone with it; the running run keeps its own.
	db, err := sql.Open("sqlite", "file:"+bench.StorePath(state)+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var orphans, live int
	if err := db.QueryRow(`SELECT COUNT(*) FROM bench_trials WHERE run_id = 'run-old'`).Scan(&orphans); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`SELECT COUNT(*) FROM bench_trials WHERE run_id = 'run-live'`).Scan(&live); err != nil {
		t.Fatal(err)
	}
	if orphans != 0 || live == 0 {
		t.Fatalf("trials of pruned run = %d, of running run = %d", orphans, live)
	}
}

func TestPruneVacuumIsGuarded(t *testing.T) {
	ctx := context.Background()
	s, _ := openStore(t)
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"run-a", "run-b"} {
		if err := s.SaveRun(ctx, fakeRun(id, base.AddDate(0, 0, i))); err != nil {
			t.Fatal(err)
		}
	}
	noVacuum, err := s.Prune(ctx, bench.PruneOptions{MaxRuns: 1})
	if err != nil {
		t.Fatal(err)
	}
	if noVacuum.DeletedRuns != 1 || noVacuum.Vacuumed || !noVacuum.Checkpointed {
		t.Fatalf("prune without AllowVacuum = %+v", noVacuum)
	}
	nothing, err := s.Prune(ctx, bench.PruneOptions{MaxRuns: 5, AllowVacuum: true})
	if err != nil {
		t.Fatal(err)
	}
	if nothing.DeletedRuns != 0 || nothing.Vacuumed {
		t.Fatalf("prune with nothing to delete = %+v; VACUUM must not run", nothing)
	}
	vacuumed, err := s.Prune(ctx, bench.PruneOptions{MaxRuns: 0, MaxDays: 1, AllowVacuum: true,
		Now: base.AddDate(0, 0, 100)})
	if err != nil {
		t.Fatal(err)
	}
	if vacuumed.DeletedRuns != 1 || !vacuumed.Vacuumed {
		t.Fatalf("guarded prune = %+v", vacuumed)
	}
}

func TestPruneDryRunChangesNothing(t *testing.T) {
	ctx := context.Background()
	s, _ := openStore(t)
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"run-a", "run-b"} {
		if err := s.SaveRun(ctx, fakeRun(id, base.AddDate(0, 0, i))); err != nil {
			t.Fatal(err)
		}
	}
	res, err := s.Prune(ctx, bench.PruneOptions{MaxRuns: 1, DryRun: true, AllowVacuum: true})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(res.DeletedRunIDs, []string{"run-a"}) || res.Checkpointed || res.Vacuumed {
		t.Fatalf("dry-run = %+v", res)
	}
	if got := pruneIDs(t, s); len(got) != 2 {
		t.Fatalf("dry run deleted runs: %v", got)
	}
}

func TestPruneDryRunOnReadOnlyStorePlansWithoutError(t *testing.T) {
	ctx := context.Background()
	s, state := openStore(t)
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"run-a", "run-b"} {
		if err := s.SaveRun(ctx, fakeRun(id, base.AddDate(0, 0, i))); err != nil {
			t.Fatal(err)
		}
	}
	ro, err := bench.OpenReadOnly(state)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ro.Close() }()
	res, err := ro.Prune(ctx, bench.PruneOptions{MaxRuns: 1, DryRun: true})
	if err != nil {
		t.Fatalf("dry-run Prune on read-only store = %v, want nil", err)
	}
	if !slices.Equal(res.DeletedRunIDs, []string{"run-a"}) {
		t.Fatalf("dry-run planned %v, want [run-a]", res.DeletedRunIDs)
	}
	if _, err := ro.Prune(ctx, bench.PruneOptions{MaxRuns: 1}); !errors.Is(err, bench.ErrReadOnly) {
		t.Fatalf("real Prune on read-only store = %v, want ErrReadOnly", err)
	}
}
