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
