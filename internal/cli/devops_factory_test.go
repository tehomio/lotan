package cli

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/devops"
	"github.com/tehomio/lotan/internal/runrecord"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

func writeArchivedRun(t *testing.T, root, name string, rec runrecord.Record) string {
	t.Helper()
	dir := filepath.Join(root, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	rec.SchemaVersion = runrecord.SchemaVersion
	body, err := runrecord.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, archive.RecordFilename), body, 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func buildRecord(run, outcome string, ended time.Time, wall float64, ciWait *float64) runrecord.Record {
	return runrecord.Record{
		Run: run, Origin: runrecord.OriginScheduler, Workflow: runrecord.WorkflowBuild, Lane: runrecord.LaneDirect,
		Outcome: outcome, StartedAt: ended.Add(-time.Duration(wall) * time.Second), EndedAt: ended, WallSeconds: wall,
		Time: runrecord.TimeClasses{CIMergeWait: ciWait},
	}
}

func TestArchivedFactorySourceMirrorsHubVelocity(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	root := filepath.Join(t.TempDir(), "archive")
	f := func(v float64) *float64 { return &v }
	// Five completed builds (wall 100..500s, ci wait 10..50s), one exhausted
	// (200s) and one blocked (300s) build, plus runs that must not count: a
	// completed build older than the 7d window, and a research run.
	for i, wall := range []float64{100, 200, 300, 400, 500} {
		writeArchivedRun(t, root, "done-"+string(rune('a'+i)), buildRecord("b", runrecord.OutcomeCompleted, now.Add(-time.Duration(i+1)*time.Hour), wall, f(wall/10)))
	}
	writeArchivedRun(t, root, "exhausted", buildRecord("x", runrecord.OutcomeExhausted, now.Add(-time.Hour), 200, nil))
	writeArchivedRun(t, root, "blocked", buildRecord("y", runrecord.OutcomeBlocked, now.Add(-2*time.Hour), 300, nil))
	writeArchivedRun(t, root, "stale", buildRecord("z", runrecord.OutcomeCompleted, now.Add(-8*24*time.Hour), 9999, f(9999)))
	research := buildRecord("r", runrecord.OutcomeCompleted, now.Add(-time.Hour), 7777, f(7777))
	research.Workflow, research.Lane = runrecord.WorkflowResearch, runrecord.LaneNone
	writeArchivedRun(t, root, "research", research)
	if err := os.MkdirAll(filepath.Join(root, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}

	src := &archivedFactorySource{
		archiveDir: func(supervisorflows.DevOpsTarget) string { return root },
		phases:     func() (runrecord.PhaseMap, error) { return runrecord.PhaseMap{}, nil },
	}
	got, err := src.Velocity(context.Background(), supervisorflows.DevOpsTarget{}, now)
	if err != nil {
		t.Fatal(err)
	}
	want := supervisorflows.DevOpsFactoryVelocity{
		CIMergeWaitP90Seconds: devops.Percentile([]float64{10, 20, 30, 40, 50}, 0.9),
		BuildWallP90Seconds:   devops.Percentile([]float64{100, 200, 300, 400, 500}, 0.9),
		RetryWasteRatio:       500.0 / 2000.0,
		Samples:               7,
	}
	if got.Samples != want.Samples || math.Abs(got.CIMergeWaitP90Seconds-want.CIMergeWaitP90Seconds) > 1e-9 ||
		math.Abs(got.BuildWallP90Seconds-want.BuildWallP90Seconds) > 1e-9 || math.Abs(got.RetryWasteRatio-want.RetryWasteRatio) > 1e-9 {
		t.Fatalf("Velocity = %+v, want %+v", got, want)
	}
}

func TestArchivedFactorySourceMissingArchiveAndNoConfig(t *testing.T) {
	now := time.Now().UTC()
	src := &archivedFactorySource{archiveDir: func(supervisorflows.DevOpsTarget) string { return filepath.Join(t.TempDir(), "absent") }}
	got, err := src.Velocity(context.Background(), supervisorflows.DevOpsTarget{}, now)
	if err != nil || got != (supervisorflows.DevOpsFactoryVelocity{}) {
		t.Fatalf("missing archive = %+v, %v; want zero velocity", got, err)
	}
	src = &archivedFactorySource{archiveDir: func(supervisorflows.DevOpsTarget) string { return "" }}
	if _, err := src.Velocity(context.Background(), supervisorflows.DevOpsTarget{}, now); err == nil {
		t.Fatal("want an error for a target without an archive directory")
	}
}

func TestArchivedFactorySourceFoldsAnArchiveWithoutRecordAndWritesNothing(t *testing.T) {
	now := time.Now().UTC()
	root := filepath.Join(t.TempDir(), "archive")
	dir := filepath.Join(root, "run-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	ts := func(d time.Duration) string { return now.Add(d).Format(time.RFC3339) }
	journal := `{"seq":1,"ts":"` + ts(-3*time.Hour) + `","event":"run.spawned","run":"run-1","actor":"scheduler","data":{"spawn":"spawn-1"}}` + "\n" +
		`{"seq":2,"ts":"` + ts(-2*time.Hour) + `","event":"worker.phase","run":"run-1","actor":"worker","data":{"phase":"build-direct.implement"}}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "journal.jsonl"), []byte(journal), 0o644); err != nil {
		t.Fatal(err)
	}
	src := &archivedFactorySource{
		archiveDir: func(supervisorflows.DevOpsTarget) string { return root },
		phases:     func() (runrecord.PhaseMap, error) { return runrecord.PhaseMap{}, nil },
	}
	got, err := src.Velocity(context.Background(), supervisorflows.DevOpsTarget{}, now)
	// No summary.json: the folded run did not complete, so all of its wall
	// time is waste and there is no completed build to take a p90 of.
	if err != nil || got.Samples != 1 || got.RetryWasteRatio != 1 || got.BuildWallP90Seconds != 0 {
		t.Fatalf("Velocity = %+v, %v; want the folded run counted as one wasted, uncompleted build", got, err)
	}
	if _, err := os.Stat(filepath.Join(dir, archive.RecordFilename)); !os.IsNotExist(err) {
		t.Fatalf("the fold wrote record.json (stat err %v); the supervisor tick must not modify the archive", err)
	}
}

func TestStandaloneDevOpsFlowReadsArchivedFactoryVelocity(t *testing.T) {
	repo, home := homeGitRepo(t)
	writeLifecycleDevOps(t, repo, "[devops]\nenabled = true\n")
	cfg := config.DefaultConfig(repo)
	cfg.StateDir = t.TempDir()
	cfg.Supervisor.DevOps.Enabled = true
	now := time.Now().UTC()
	writeArchivedRun(t, cfg.ArchiveDir(), "run-1", buildRecord("run-1", runrecord.OutcomeCompleted, now.Add(-time.Hour), 120, nil))

	targets := staticTargets{{RepoRoot: repo, Local: true, Config: cfg}}
	kit, err := newSupervisorFlowKitWithStore(cfg, home, config.Server{}, nil, supervisorrun.NewStore(home), targets, nil)
	if err != nil {
		t.Fatal(err)
	}
	f, ok := kit.Registry.Get("devops")
	if !ok {
		t.Fatal("devops flow is not registered")
	}
	flow, ok := f.(*supervisorflows.DevOpsFlow)
	if !ok || flow.Factory == nil {
		t.Fatalf("devops flow = %T with Factory %v; want a DevOpsFlow wired with a factory velocity source", f, flow)
	}
	ctx := context.Background()
	resolved, err := flow.Targets(ctx)
	if err != nil || len(resolved) != 1 {
		t.Fatalf("Targets = %+v, %v; want the one enabled repository", resolved, err)
	}
	got, err := flow.Factory.Velocity(ctx, resolved[0], now)
	if err != nil || got.Samples != 1 || got.BuildWallP90Seconds != 120 {
		t.Fatalf("Velocity = %+v, %v; want one 120s build from the repo's archive", got, err)
	}
	unresolved := resolved[0]
	unresolved.HubRepoID = "not-a-resolved-repo"
	if _, err := flow.Factory.Velocity(ctx, unresolved, now); err == nil {
		t.Fatal("want an error for a repository the supervisor did not resolve")
	}
}

func TestArchivedFactorySourceSkipsInvalidAndFutureRuns(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	root := filepath.Join(t.TempDir(), "archive")
	neg := -30.0
	writeArchivedRun(t, root, "good", buildRecord("g", runrecord.OutcomeCompleted, now.Add(-time.Hour), 100, nil))
	writeArchivedRun(t, root, "neg-wall", buildRecord("a", runrecord.OutcomeExhausted, now.Add(-time.Hour), -50, nil))
	writeArchivedRun(t, root, "neg-ci", buildRecord("b", runrecord.OutcomeCompleted, now.Add(-time.Hour), 100, &neg))
	writeArchivedRun(t, root, "future", buildRecord("c", runrecord.OutcomeExhausted, now.Add(time.Hour), 900, nil))
	src := &archivedFactorySource{archiveDir: func(supervisorflows.DevOpsTarget) string { return root }}
	got, err := src.Velocity(context.Background(), supervisorflows.DevOpsTarget{}, now)
	if err != nil || got.Samples != 1 || got.BuildWallP90Seconds != 100 || got.RetryWasteRatio != 0 {
		t.Fatalf("Velocity = %+v, %v; want only the one valid, past build counted", got, err)
	}
}

func TestArchivedFactorySourceRetriesTransientReadErrors(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable files")
	}
	now := time.Now().UTC()
	root := filepath.Join(t.TempDir(), "archive")
	dir := writeArchivedRun(t, root, "run-1", buildRecord("run-1", runrecord.OutcomeCompleted, now.Add(-time.Hour), 60, nil))
	path := filepath.Join(dir, archive.RecordFilename)
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	src := &archivedFactorySource{archiveDir: func(supervisorflows.DevOpsTarget) string { return root }}
	if got, err := src.Velocity(context.Background(), supervisorflows.DevOpsTarget{}, now); err != nil || got.Samples != 0 {
		t.Fatalf("unreadable record: Velocity = %+v, %v; want no samples", got, err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := src.Velocity(context.Background(), supervisorflows.DevOpsTarget{}, now); err != nil || got.Samples != 1 {
		t.Fatalf("after the read error cleared: Velocity = %+v, %v; want the run counted (not cached as unusable)", got, err)
	}
}
