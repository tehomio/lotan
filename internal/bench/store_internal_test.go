package bench

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

// insertBareRun writes a header-only run row directly; it skips validation so
// the busy-lock test needs no full fixture.
func insertBareRun(t *testing.T, s *Store, id string, created time.Time) {
	t.Helper()
	_, err := s.db.ExecContext(context.Background(),
		`INSERT INTO bench_runs (run_id, dataset_id, dataset_version, matrix_name, git_sha, harness,
			model, tier, repeats, created_at, status, verdict, verdict_reason, config_json)
		 VALUES (?, 'golden', '1', 'm', '', 'pi', 'model', 'balanced', 1, ?, 'complete', 'keep', '', '{}')`,
		id, created.UTC().Format(storeTimeLayout))
	if err != nil {
		t.Fatal(err)
	}
}

func TestPruneReportsBusyWhenAnotherWriterHoldsTheLock(t *testing.T) {
	ctx := context.Background()
	state := filepath.Join(t.TempDir(), "state")
	s, err := openWithBusyTimeout(state, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	insertBareRun(t, s, "run-a", base)
	insertBareRun(t, s, "run-b", base.AddDate(0, 0, 1))

	// A second connection takes the write lock and keeps it for the prune.
	other, err := sql.Open("sqlite", "file:"+StorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = other.Close() }()
	conn, err := other.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		t.Fatal(err)
	}

	res, err := s.Prune(ctx, PruneOptions{MaxRuns: 1})
	if err != nil {
		t.Fatalf("Prune under lock = %v, want nil error", err)
	}
	if !res.SkippedBusy || res.DeletedRuns != 0 {
		t.Fatalf("Prune under lock = %+v, want SkippedBusy with no deletions", res)
	}
	if _, err := conn.ExecContext(ctx, `ROLLBACK`); err != nil {
		t.Fatal(err)
	}
	runs, err := s.ListRuns(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 2 {
		t.Fatalf("store has %d runs after busy prune, want 2", len(runs))
	}
}
