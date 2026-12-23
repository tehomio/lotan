package hubstore

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func testDevOps(t *testing.T, st Store) {
	ctx := context.Background()

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	old := now.Add(-48 * time.Hour)
	cutoff := now.Add(-24 * time.Hour)

	const repoID = "devops-repo-1"
	if err := st.UpsertRepo(ctx, Repo{
		HubRepoID:     repoID,
		DefaultBranch: "main",
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}

	// 1. Upsert idempotency & list ordering for runs, jobs, tests.
	hit := true
	for _, conclusion := range []string{"failure", "success"} {
		if err := st.UpsertDevOpsRun(ctx, DevOpsRun{
			HubRepoID:   repoID,
			RunID:       "devops-run-new",
			Attempt:     1,
			Workflow:    "ci",
			Branch:      "main",
			HeadSHA:     "sha-new",
			Conclusion:  conclusion,
			StartedAt:   now.Add(-5 * time.Minute),
			CompletedAt: now,
			DurationMS:  300000,
			CacheHit:    &hit,
			IngestedAt:  now,
		}); err != nil {
			t.Fatalf("UpsertDevOpsRun: %v", err)
		}
	}
	if err := st.UpsertDevOpsRun(ctx, DevOpsRun{
		HubRepoID:   repoID,
		RunID:       "devops-run-old",
		Attempt:     1,
		Workflow:    "ci",
		StartedAt:   old.Add(-5 * time.Minute),
		CompletedAt: old,
		IngestedAt:  old,
	}); err != nil {
		t.Fatalf("UpsertDevOpsRun old: %v", err)
	}

	runs, err := st.ListDevOpsRuns(ctx, DevOpsRunFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatalf("ListDevOpsRuns: %v", err)
	}
	if len(runs) != 2 || runs[0].RunID != "devops-run-new" || runs[0].Conclusion != "success" || runs[1].RunID != "devops-run-old" {
		t.Fatalf("unexpected runs: %+v", runs)
	}

	if err := st.UpsertDevOpsJobs(ctx, []DevOpsJob{
		{HubRepoID: repoID, RunID: "devops-run-new", Attempt: 1, JobID: "devops-j1", JobName: "test", StartedAt: now, CompletedAt: now, RunMS: 1000},
		{HubRepoID: repoID, RunID: "devops-run-old", Attempt: 1, JobID: "devops-j0", JobName: "test", StartedAt: old, CompletedAt: old, RunMS: 1000},
	}); err != nil {
		t.Fatalf("UpsertDevOpsJobs: %v", err)
	}
	jobs, err := st.ListDevOpsJobs(ctx, DevOpsJobFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatalf("ListDevOpsJobs: %v", err)
	}
	if len(jobs) != 2 || jobs[0].JobID != "devops-j1" {
		t.Fatalf("unexpected jobs: %+v", jobs)
	}

	if err := st.UpsertDevOpsTests(ctx, []DevOpsTest{
		{HubRepoID: repoID, RunID: "devops-run-new", Attempt: 1, Suite: "unit", TestName: "TestA", Status: "pass", RecordedAt: now},
		{HubRepoID: repoID, RunID: "devops-run-old", Attempt: 1, Suite: "unit", TestName: "TestA", Status: "fail", RecordedAt: old},
	}); err != nil {
		t.Fatalf("UpsertDevOpsTests: %v", err)
	}
	tests, err := st.ListDevOpsTests(ctx, DevOpsTestFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatalf("ListDevOpsTests: %v", err)
	}
	if len(tests) != 2 || tests[0].Status != "pass" {
		t.Fatalf("unexpected tests: %+v", tests)
	}

	// 2. Regression fingerprint upsert & resolve.
	if err := st.UpsertDevOpsRegression(ctx, DevOpsRegression{
		RegressionID: "devops-reg-old",
		HubRepoID:    repoID,
		Fingerprint:  "devops-fp-old",
		Kind:         "duration",
		Subject:      "ci",
		Status:       "open",
		Severity:     "warn",
		DetectedAt:   old,
		LastSeenAt:   old,
	}); err != nil {
		t.Fatalf("UpsertDevOpsRegression old: %v", err)
	}
	later := old.Add(30 * time.Minute)
	if err := st.UpsertDevOpsRegression(ctx, DevOpsRegression{
		RegressionID: "devops-reg-old-dup",
		HubRepoID:    repoID,
		Fingerprint:  "devops-fp-old",
		Kind:         "duration",
		Subject:      "ci",
		Status:       "open",
		Severity:     "warn",
		DetectedAt:   later,
		LastSeenAt:   later,
	}); err != nil {
		t.Fatalf("UpsertDevOpsRegression old dup: %v", err)
	}
	regs, err := st.ListDevOpsRegressions(ctx, DevOpsRegressionFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatalf("ListDevOpsRegressions after dup upsert: %v", err)
	}
	if len(regs) != 1 || regs[0].RegressionID != "devops-reg-old" || !regs[0].DetectedAt.Equal(old) || !regs[0].LastSeenAt.Equal(later) {
		t.Fatalf("unexpected regression after fingerprint upsert: %+v", regs)
	}

	if err := st.UpsertDevOpsRegression(ctx, DevOpsRegression{
		RegressionID: "devops-reg-open",
		HubRepoID:    repoID,
		Fingerprint:  "devops-fp-open",
		Kind:         "flake",
		Subject:      "TestA",
		Status:       "open",
		Severity:     "critical",
		DetectedAt:   now,
		LastSeenAt:   now,
	}); err != nil {
		t.Fatalf("UpsertDevOpsRegression open: %v", err)
	}
	if err := st.UpsertDevOpsRegression(ctx, DevOpsRegression{
		RegressionID: "devops-reg-open-old",
		HubRepoID:    repoID,
		Fingerprint:  "devops-fp-open-old",
		Kind:         "flake",
		Subject:      "TestB",
		Status:       "open",
		Severity:     "warn",
		DetectedAt:   old,
		LastSeenAt:   old,
	}); err != nil {
		t.Fatalf("UpsertDevOpsRegression open old: %v", err)
	}

	resolvedAt := old.Add(time.Hour)
	if err := st.ResolveDevOpsRegression(ctx, "devops-reg-old", resolvedAt); err != nil {
		t.Fatalf("ResolveDevOpsRegression: %v", err)
	}
	resolvedRegs, err := st.ListDevOpsRegressions(ctx, DevOpsRegressionFilter{HubRepoID: repoID, Status: "resolved"})
	if err != nil {
		t.Fatalf("ListDevOpsRegressions resolved: %v", err)
	}
	if len(resolvedRegs) != 1 || resolvedRegs[0].RegressionID != "devops-reg-old" || resolvedRegs[0].Status != "resolved" || resolvedRegs[0].ResolvedAt == nil || !resolvedRegs[0].ResolvedAt.Equal(resolvedAt) {
		t.Fatalf("unexpected resolved regression: %+v", resolvedRegs)
	}
	if err := st.ResolveDevOpsRegression(ctx, "missing", now); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// 3. PruneDevOps removes only old rows and resolved old regressions (keeps old open regressions).
	stats, err := st.PruneDevOps(ctx, cutoff)
	if err != nil {
		t.Fatalf("PruneDevOps: %v", err)
	}
	if stats.RunsDeleted != 1 || stats.JobsDeleted != 1 || stats.TestsDeleted != 1 || stats.RegressionsDeleted != 1 {
		t.Fatalf("unexpected prune stats: %+v", stats)
	}
	regs, err = st.ListDevOpsRegressions(ctx, DevOpsRegressionFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatalf("ListDevOpsRegressions: %v", err)
	}
	if len(regs) != 2 || regs[0].RegressionID != "devops-reg-open" || regs[1].RegressionID != "devops-reg-open-old" {
		t.Fatalf("unexpected regressions after prune: %+v", regs)
	}

	// 4. DeleteRepo cleans up remaining hub_devops_* rows.
	if err := st.DeleteRepo(ctx, repoID); err != nil {
		t.Fatalf("DeleteRepo: %v", err)
	}
	if runs, err := st.ListDevOpsRuns(ctx, DevOpsRunFilter{HubRepoID: repoID}); err != nil || len(runs) != 0 {
		t.Fatalf("expected 0 runs after DeleteRepo, got %d (err=%v)", len(runs), err)
	}
	if jobs, err := st.ListDevOpsJobs(ctx, DevOpsJobFilter{HubRepoID: repoID}); err != nil || len(jobs) != 0 {
		t.Fatalf("expected 0 jobs after DeleteRepo, got %d (err=%v)", len(jobs), err)
	}
	if tests, err := st.ListDevOpsTests(ctx, DevOpsTestFilter{HubRepoID: repoID}); err != nil || len(tests) != 0 {
		t.Fatalf("expected 0 tests after DeleteRepo, got %d (err=%v)", len(tests), err)
	}
	if regs, err := st.ListDevOpsRegressions(ctx, DevOpsRegressionFilter{HubRepoID: repoID}); err != nil || len(regs) != 0 {
		t.Fatalf("expected 0 regressions after DeleteRepo, got %d (err=%v)", len(regs), err)
	}
}

func TestOpenDevOpsSQLite(t *testing.T) {
	ctx := context.Background()
	st, err := OpenDevOpsSQLite(ctx, filepath.Join(t.TempDir(), "devops.sqlite"))
	if err != nil {
		t.Fatalf("OpenDevOpsSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	if err := st.UpsertDevOpsRun(ctx, DevOpsRun{
		HubRepoID:   "local",
		RunID:       "r1",
		Workflow:    "ci",
		StartedAt:   now,
		CompletedAt: now,
		IngestedAt:  now,
	}); err != nil {
		t.Fatalf("UpsertDevOpsRun: %v", err)
	}
	runs, err := st.ListDevOpsRuns(ctx, DevOpsRunFilter{HubRepoID: "local"})
	if err != nil || len(runs) != 1 || runs[0].RunID != "r1" {
		t.Fatalf("unexpected runs: %+v (err=%v)", runs, err)
	}
}

// TestMigrateV9ToV10AddsDevOpsKeepingData upgrades a hub store frozen at v9
// (main's release pipeline schema) to the v10 DevOps tables without touching
// the rows already there.
func TestMigrateV9ToV10AddsDevOpsKeepingData(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hub.sqlite")
	cfg := Config{Driver: DriverSQLite, DSN: path}
	if err := MigrateTo(ctx, cfg, 9); err != nil {
		t.Fatalf("MigrateTo(9): %v", err)
	}
	db, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_repos (hub_repo_id, dolt_host, dolt_port, dolt_database, updated_at)
VALUES ('o/kept', 'h', 1, 'd', ?)`, formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	s, err := Open(ctx, cfg)
	if err != nil {
		t.Fatalf("Open (v9 -> v10): %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.GetRepo(ctx, "o/kept"); err != nil {
		t.Fatalf("v9 row after upgrade: %v", err)
	}
	if err := s.UpsertDevOpsRun(ctx, DevOpsRun{HubRepoID: "o/kept", RunID: "r1", Workflow: "ci",
		StartedAt: t0, CompletedAt: t0, IngestedAt: t0}); err != nil {
		t.Fatalf("UpsertDevOpsRun after upgrade: %v", err)
	}
	if LatestSchemaVersion() != devopsMigrationVersion {
		t.Fatalf("LatestSchemaVersion = %d, want the DevOps migration v%d last", LatestSchemaVersion(), devopsMigrationVersion)
	}
}

// TestOpenDevOpsSQLiteAdoptsLegacyV5File reopens a standalone devops.sqlite a
// pre-renumber build wrote (the DevOps schema recorded as v5): the rows stay
// and the file is recorded as v10 without re-running the DDL.
func TestOpenDevOpsSQLiteAdoptsLegacyV5File(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "devops.sqlite")
	db, err := openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.version == devopsMigrationVersion {
			m.version = legacyDevOpsMigrationVersion
			if err := applyMigration(ctx, db, dialect{}, m, t0); err != nil {
				t.Fatal(err)
			}
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO hub_devops_runs (hub_repo_id, run_id, workflow, started_at, completed_at, ingested_at)
VALUES ('local', 'old', 'ci', ?, ?, ?)`, formatTime(t0), formatTime(t0), formatTime(t0)); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	for range 2 {
		st, err := OpenDevOpsSQLite(ctx, path)
		if err != nil {
			t.Fatalf("OpenDevOpsSQLite(legacy v5 file): %v", err)
		}
		runs, err := st.ListDevOpsRuns(ctx, DevOpsRunFilter{HubRepoID: "local"})
		_ = st.Close()
		if err != nil || len(runs) != 1 || runs[0].RunID != "old" {
			t.Fatalf("runs after reopen = %+v (err=%v), want the legacy row", runs, err)
		}
	}
	db, err = openSQLite(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = ?`, devopsMigrationVersion).Scan(&n); err != nil || n != 1 {
		t.Fatalf("v10 rows = %d (err=%v), want 1", n, err)
	}
}
