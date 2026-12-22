package hubstore_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

func TestDevOpsStoreBehavior(t *testing.T) {
	ctx := context.Background()
	st, err := hubstore.Open(ctx, hubstore.Config{
		Driver: "sqlite",
		DSN:    filepath.Join(t.TempDir(), "hub.sqlite"),
	})
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	old := now.Add(-48 * time.Hour)
	cutoff := now.Add(-24 * time.Hour)

	if err := st.UpsertRepo(ctx, hubstore.Repo{
		HubRepoID:     "repo-1",
		DefaultBranch: "main",
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("UpsertRepo: %v", err)
	}

	// 1. Upsert idempotency & list ordering for runs, jobs, tests.
	hit := true
	for _, conclusion := range []string{"failure", "success"} {
		if err := st.UpsertDevOpsRun(ctx, hubstore.DevOpsRun{
			HubRepoID:   "repo-1",
			RunID:       "run-new",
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
	if err := st.UpsertDevOpsRun(ctx, hubstore.DevOpsRun{
		HubRepoID:   "repo-1",
		RunID:       "run-old",
		Attempt:     1,
		Workflow:    "ci",
		StartedAt:   old.Add(-5 * time.Minute),
		CompletedAt: old,
		IngestedAt:  old,
	}); err != nil {
		t.Fatalf("UpsertDevOpsRun old: %v", err)
	}

	runs, err := st.ListDevOpsRuns(ctx, hubstore.DevOpsRunFilter{HubRepoID: "repo-1"})
	if err != nil {
		t.Fatalf("ListDevOpsRuns: %v", err)
	}
	if len(runs) != 2 || runs[0].RunID != "run-new" || runs[0].Conclusion != "success" || runs[1].RunID != "run-old" {
		t.Fatalf("unexpected runs: %+v", runs)
	}

	if err := st.UpsertDevOpsJobs(ctx, []hubstore.DevOpsJob{
		{HubRepoID: "repo-1", RunID: "run-new", Attempt: 1, JobID: "j1", JobName: "test", StartedAt: now, CompletedAt: now, RunMS: 1000},
		{HubRepoID: "repo-1", RunID: "run-old", Attempt: 1, JobID: "j0", JobName: "test", StartedAt: old, CompletedAt: old, RunMS: 1000},
	}); err != nil {
		t.Fatalf("UpsertDevOpsJobs: %v", err)
	}
	jobs, err := st.ListDevOpsJobs(ctx, hubstore.DevOpsJobFilter{HubRepoID: "repo-1"})
	if err != nil {
		t.Fatalf("ListDevOpsJobs: %v", err)
	}
	if len(jobs) != 2 || jobs[0].JobID != "j1" {
		t.Fatalf("unexpected jobs: %+v", jobs)
	}

	if err := st.UpsertDevOpsTests(ctx, []hubstore.DevOpsTest{
		{HubRepoID: "repo-1", RunID: "run-new", Attempt: 1, Suite: "unit", TestName: "TestA", Status: "pass", RecordedAt: now},
		{HubRepoID: "repo-1", RunID: "run-old", Attempt: 1, Suite: "unit", TestName: "TestA", Status: "fail", RecordedAt: old},
	}); err != nil {
		t.Fatalf("UpsertDevOpsTests: %v", err)
	}
	tests, err := st.ListDevOpsTests(ctx, hubstore.DevOpsTestFilter{HubRepoID: "repo-1"})
	if err != nil {
		t.Fatalf("ListDevOpsTests: %v", err)
	}
	if len(tests) != 2 || tests[0].Status != "pass" {
		t.Fatalf("unexpected tests: %+v", tests)
	}

	// 2. Regression upsert & resolve.
	if err := st.UpsertDevOpsRegression(ctx, hubstore.DevOpsRegression{
		RegressionID: "reg-old",
		HubRepoID:    "repo-1",
		Fingerprint:  "fp-old",
		Kind:         "duration",
		Subject:      "ci",
		Status:       "open",
		Severity:     "warn",
		DetectedAt:   old,
		LastSeenAt:   old,
	}); err != nil {
		t.Fatalf("UpsertDevOpsRegression old: %v", err)
	}
	if err := st.UpsertDevOpsRegression(ctx, hubstore.DevOpsRegression{
		RegressionID: "reg-open",
		HubRepoID:    "repo-1",
		Fingerprint:  "fp-open",
		Kind:         "flake",
		Subject:      "TestA",
		Status:       "open",
		Severity:     "critical",
		DetectedAt:   now,
		LastSeenAt:   now,
	}); err != nil {
		t.Fatalf("UpsertDevOpsRegression open: %v", err)
	}
	if err := st.ResolveDevOpsRegression(ctx, "reg-old", old.Add(time.Hour)); err != nil {
		t.Fatalf("ResolveDevOpsRegression: %v", err)
	}
	if err := st.ResolveDevOpsRegression(ctx, "missing", now); !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// 3. PruneDevOps removes only old rows and resolved old regressions.
	stats, err := st.PruneDevOps(ctx, cutoff)
	if err != nil {
		t.Fatalf("PruneDevOps: %v", err)
	}
	if stats.RunsDeleted != 1 || stats.JobsDeleted != 1 || stats.TestsDeleted != 1 || stats.RegressionsDeleted != 1 {
		t.Fatalf("unexpected prune stats: %+v", stats)
	}
	regs, err := st.ListDevOpsRegressions(ctx, hubstore.DevOpsRegressionFilter{HubRepoID: "repo-1"})
	if err != nil {
		t.Fatalf("ListDevOpsRegressions: %v", err)
	}
	if len(regs) != 1 || regs[0].RegressionID != "reg-open" {
		t.Fatalf("unexpected regressions after prune: %+v", regs)
	}

	// 4. DeleteRepo cleans up remaining hub_devops_* rows.
	if err := st.DeleteRepo(ctx, "repo-1"); err != nil {
		t.Fatalf("DeleteRepo: %v", err)
	}
	if runs, err := st.ListDevOpsRuns(ctx, hubstore.DevOpsRunFilter{HubRepoID: "repo-1"}); err != nil || len(runs) != 0 {
		t.Fatalf("expected 0 runs after DeleteRepo, got %d (err=%v)", len(runs), err)
	}
	if regs, err := st.ListDevOpsRegressions(ctx, hubstore.DevOpsRegressionFilter{HubRepoID: "repo-1"}); err != nil || len(regs) != 0 {
		t.Fatalf("expected 0 regressions after DeleteRepo, got %d (err=%v)", len(regs), err)
	}
}

func TestOpenDevOpsSQLite(t *testing.T) {
	ctx := context.Background()
	st, err := OpenDevOpsSQLiteForTest(ctx, filepath.Join(t.TempDir(), "devops.sqlite"))
	if err != nil {
		t.Fatalf("OpenDevOpsSQLite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	if err := st.UpsertDevOpsRun(ctx, hubstore.DevOpsRun{
		HubRepoID:   "local",
		RunID:       "r1",
		Workflow:    "ci",
		StartedAt:   now,
		CompletedAt: now,
		IngestedAt:  now,
	}); err != nil {
		t.Fatalf("UpsertDevOpsRun: %v", err)
	}
	runs, err := st.ListDevOpsRuns(ctx, hubstore.DevOpsRunFilter{HubRepoID: "local"})
	if err != nil || len(runs) != 1 || runs[0].RunID != "r1" {
		t.Fatalf("unexpected runs: %+v (err=%v)", runs, err)
	}
}

func OpenDevOpsSQLiteForTest(ctx context.Context, path string) (hubstore.DevOpsStore, error) {
	return hubstore.OpenDevOpsSQLite(ctx, path)
}
