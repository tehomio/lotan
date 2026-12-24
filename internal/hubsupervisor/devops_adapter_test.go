package hubsupervisor_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/devops"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/telemetry"
)

var devopsNow = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

func enabledSLO() lifecycleconfig.DevOps {
	return lifecycleconfig.DevOps{
		Enabled:               lifecycleconfig.Point[bool]{Value: true, Source: lifecycleconfig.Repo},
		MinSLOComplianceRatio: lifecycleconfig.Point[float64]{Value: 0.95, Source: lifecycleconfig.Core},
	}
}

func enabledPolicy() config.SupervisorDevOps {
	p := config.DefaultSupervisorDevOps()
	p.Enabled = true
	return p
}

func TestDevOpsIngestRegistryFollowsSymlinkRotationAndScopesByRepo(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	v1, v2, link := filepath.Join(dir, "v1"), filepath.Join(dir, "v2"), filepath.Join(dir, "token")
	for p, v := range map[string]string{v1: "ingest-one\n", v2: "ingest-two\n"} {
		if err := os.WriteFile(p, []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(v1, link); err != nil {
		t.Fatal(err)
	}
	reg := &hubsupervisor.DevOpsIngestRegistry{
		Repos: map[string]hubsupervisor.DevOpsIngestConfig{
			"org/app":   {Enabled: true, SecretFile: link},
			"org/other": {Enabled: true, SecretEnv: "OTHER_INGEST"},
			"org/off":   {Enabled: false, SecretEnv: "OTHER_INGEST"},
		},
		LookupEnv: func(k string) (string, bool) { return "other-secret", k == "OTHER_INGEST" },
	}
	check := func(repo, tok string, want bool) {
		t.Helper()
		got, err := reg.AuthenticateIngest(ctx, repo, tok)
		if err != nil || got != want {
			t.Fatalf("AuthenticateIngest(%s, %s) = %v, %v; want %v", repo, tok, got, err, want)
		}
	}
	check("Org/App", "ingest-one", true) // repo names match case-insensitively
	check("org/app", "other-secret", false)
	check("org/other", "ingest-one", false)
	check("org/other", "other-secret", true)
	check("org/off", "other-secret", false)
	check("org/unknown", "ingest-one", false)

	tmp := filepath.Join(dir, "token.tmp")
	if err := os.Symlink(v2, tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, link); err != nil {
		t.Fatal(err)
	}
	check("org/app", "ingest-two", true)
	check("org/app", "ingest-one", false)

	if err := os.WriteFile(v2, []byte("leaky secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.AuthenticateIngest(ctx, "org/app", "x"); err == nil || strings.Contains(err.Error(), "leaky") {
		t.Fatalf("unreadable secret err = %v, want a non-leaking error", err)
	}
}

// initLifecycleUpstream creates a bare repository whose main branch commits
// lifecycle (when non-empty) as .agents/lifecycle.toml.
func initLifecycleUpstream(t *testing.T, lifecycle string) string {
	t.Helper()
	root := t.TempDir()
	bare, work := filepath.Join(root, "upstream.git"), filepath.Join(root, "work")
	runGit(t, root, "init", "--bare", "--initial-branch=main", bare)
	runGit(t, root, "clone", bare, work)
	runGit(t, work, "checkout", "-b", "main")
	files := map[string]string{"README.md": "hello\n"}
	if lifecycle != "" {
		files[".agents/lifecycle.toml"] = lifecycle
	}
	for name, body := range files {
		p := filepath.Join(work, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit(t, work, "add", ".")
	runGit(t, work, "commit", "-m", "initial")
	runGit(t, work, "push", "-u", "origin", "main")
	return bare
}

func TestMirrorDevOpsSLOResolverLayersOverrideOverCommittedSLOs(t *testing.T) {
	ctx := context.Background()
	committed := "[devops]\nenabled = true\nci_wall_p50_seconds = 240\nci_wall_p90_seconds = 480\n" +
		"[devops.workflows.ci]\nwall_p90_seconds = 600\nqueue_p90_seconds = 60\n"
	resolver := &hubsupervisor.MirrorDevOpsSLOResolver{
		Mirrors: &hubcloseout.Mirrors{Dir: t.TempDir()},
		Override: func(repo hubstore.Repo) map[string]any {
			if repo.RepoName != "org/app" {
				return nil
			}
			return map[string]any{
				"ci_wall_p90_seconds": int64(900),
				"workflows":           map[string]any{"ci": map[string]any{"wall_p90_seconds": int64(700)}},
			}
		},
	}

	app := hubstore.Repo{HubRepoID: "org/app", RepoName: "org/app", GitRemoteURL: initLifecycleUpstream(t, committed), DefaultBranch: "main"}
	slo, err := resolver.ResolveDevOps(ctx, app)
	if err != nil {
		t.Fatal(err)
	}
	if !slo.Enabled.Value || slo.CIWallP50Seconds.Value != 240 || slo.CIWallP90Seconds.Value != 900 {
		t.Fatalf("resolved = enabled %v p50 %d p90 %d; want true 240 900", slo.Enabled.Value, slo.CIWallP50Seconds.Value, slo.CIWallP90Seconds.Value)
	}
	ci := slo.Workflows["ci"].Value
	if ci.WallP90Seconds == nil || *ci.WallP90Seconds != 700 || ci.QueueP90Seconds == nil || *ci.QueueP90Seconds != 60 {
		t.Fatalf("workflow ci = %+v; want wall_p90 700 (override) and queue_p90 60 (committed)", ci)
	}
	targets := hubsupervisor.DevOpsSLOTargets(slo)
	if len(targets) != 3 || targets[0].Indicator != devops.IndicatorCIWall || targets[0].P90Max != 900000 || targets[2].Subject != "ci" {
		t.Fatalf("SLO targets = %+v", targets)
	}

	// A repository that commits no lifecycle.toml reads as disabled.
	bare := hubstore.Repo{HubRepoID: "org/bare", RepoName: "org/bare", GitRemoteURL: initLifecycleUpstream(t, ""), DefaultBranch: "main"}
	if slo, err := resolver.ResolveDevOps(ctx, bare); err != nil || slo.Enabled.Value {
		t.Fatalf("no lifecycle.toml = enabled %v, %v; want disabled", slo.Enabled.Value, err)
	}

	// An oversized lifecycle.toml is refused without being decoded.
	huge := "[devops]\nenabled = true\n#" + strings.Repeat("x", hubsupervisor.MaxLifecycleTOMLBytes) + "\n"
	big := hubstore.Repo{HubRepoID: "org/big", RepoName: "org/big", GitRemoteURL: initLifecycleUpstream(t, huge), DefaultBranch: "main"}
	if _, err := resolver.ResolveDevOps(ctx, big); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("oversized lifecycle.toml err = %v, want a size refusal", err)
	}

	// A committed bound violation fails closed.
	bad := hubstore.Repo{HubRepoID: "org/bad", RepoName: "org/bad", GitRemoteURL: initLifecycleUpstream(t, "[devops]\nci_wall_p50_seconds = 999999\n"), DefaultBranch: "main"}
	if _, err := resolver.ResolveDevOps(ctx, bad); err == nil {
		t.Fatal("out-of-bounds committed [devops] resolved")
	}
	if err := hubsupervisor.ValidateDevOpsSLOOverride(map[string]any{"command": "rm -rf /"}); err == nil {
		t.Fatal("override with a non-SLO key validated")
	}
}

func TestHubForgeDevOpsSourceCollectsOnlyNewRunsWithinTheCallBudget(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	var runs []forge.ActionsRun
	for i := 5; i >= 1; i-- { // newest first, as GitHub lists them
		at := devopsNow.Add(time.Duration(i) * time.Minute)
		runs = append(runs, forge.ActionsRun{
			ID: int64(i), Attempt: 1, Workflow: "ci", Branch: "main", HeadSHA: fmt.Sprintf("%040x", i),
			Conclusion: "success", CreatedAt: at.Add(-3 * time.Minute), StartedAt: at.Add(-2 * time.Minute),
			CompletedAt: at, QueueMS: 60000, DurationMS: 120000,
		})
	}
	// A run past retention (pruned by the flow) must not be re-imported.
	stale := devopsNow.Add(-100 * 24 * time.Hour)
	runs = append(runs, forge.ActionsRun{ID: 99, Attempt: 1, Workflow: "ci", Conclusion: "success", StartedAt: stale, CompletedAt: stale})
	actions := &fakeActions{runs: runs, cacheHits: true}
	src := &hubsupervisor.HubForgeDevOpsSource{Repos: st, Actions: actions, MaxAPICallsPerTick: 4}
	target := supervisorflows.DevOpsTarget{Repo: repoID, HubRepoID: repoID, Store: st, SLO: enabledSLO(), DevOps: enabledPolicy()}

	col, err := src.Collect(ctx, target, devopsNow)
	if err != nil {
		t.Fatal(err)
	}
	if len(col.Runs) != 5 || col.Runs[0].RunID != "1" {
		t.Fatalf("collected %+v; want runs 1..5 oldest first (none past retention; runs past the job budget kept without jobs)", col.Runs)
	}
	if actions.jobCalls != 3 || len(col.Jobs) != 3 {
		t.Fatalf("job calls = %d, jobs = %d; want 3 within a budget of 4 calls", actions.jobCalls, len(col.Jobs))
	}
	newest := col.Runs[4]
	if newest.RunID != "5" || newest.DurationMS != 180000 || newest.QueueMS != 60000 || newest.CacheHit == nil || !*newest.CacheHit {
		t.Fatalf("newest run = %+v; want run 5 with jobs (budget spent newest first), total 180s including a 60s queue, cache hit", newest)
	}
	if col.Runs[0].CacheHit != nil {
		t.Fatalf("oldest run past the job budget has cache verdict %v, want unknown", *col.Runs[0].CacheHit)
	}

	// Persist what was collected (the flow does this); the next poll is empty.
	for _, r := range col.Runs {
		r.HubRepoID = repoID
		if err := st.UpsertDevOpsRun(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if col, err = src.Collect(ctx, target, devopsNow); err != nil || len(col.Runs) != 0 {
		t.Fatalf("second poll = %d runs, %v; want none", len(col.Runs), err)
	}

	// The rate-limit guard closing is an empty poll, not a source failure.
	actions.quotaLow = true
	if col, err = src.Collect(ctx, target, devopsNow); err != nil || len(col.Runs) != 0 {
		t.Fatalf("quota-low poll = %d runs, %v; want none and no error", len(col.Runs), err)
	}
}

func TestHubFactoryVelocityAndDoltDevOpsBeads(t *testing.T) {
	ctx := context.Background()
	start := devopsNow.Add(-time.Hour)
	lease := func(state hubstore.LeaseState, reason string, d time.Duration) hubstore.Lease {
		return hubstore.Lease{State: state, ReleaseReason: reason, ClaimedAt: start, UpdatedAt: start.Add(d)}
	}
	src := &hubsupervisor.HubFactoryVelocitySource{Store: fakeFactoryStore{
		leases: []hubstore.Lease{
			lease(hubstore.LeaseReleased, "completed", 10*time.Minute),
			lease(hubstore.LeaseReleased, "completed: merged", 20*time.Minute),
			lease(hubstore.LeaseReleased, "failed: tests", 10*time.Minute),
			lease(hubstore.LeaseExpired, "", 10*time.Minute),
			{State: hubstore.LeaseReleased, ReleaseReason: "completed", ClaimedAt: start.Add(-30 * 24 * time.Hour), UpdatedAt: start.Add(-29 * 24 * time.Hour)},
		},
		drains: []hubstore.Drain{{Closeout: &model.EpicCloseout{
			Stage: model.CloseoutPROpen, StartedAt: start.Format(time.RFC3339), UpdatedAt: start.Add(15 * time.Minute).Format(time.RFC3339),
		}}},
	}}
	v, err := src.Velocity(ctx, supervisorflows.DevOpsTarget{HubRepoID: repoID}, devopsNow)
	if err != nil {
		t.Fatal(err)
	}
	if v.Samples != 4 || v.BuildWallP90Seconds != 1200 || v.RetryWasteRatio != 0.4 || v.CIMergeWaitP90Seconds != 900 {
		t.Fatalf("velocity = %+v; want 4 samples, build p90 1200s, waste 0.4, merge wait 900s", v)
	}

	st := newStore(t)
	tracker := newFakeDoltTracker("dv",
		beads.Record{ID: "dv-1", Labels: []string{supervisorflows.DevOpsBeadLabel}},
		beads.Record{ID: "dv-2", Labels: []string{supervisorflows.DevOpsBeadLabel}, Status: beads.StatusClosed},
		beads.Record{ID: "dv-3", Labels: []string{"other"}},
	)
	b := &hubsupervisor.DoltDevOpsBeads{Repos: st, Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil }}
	if n, err := b.OpenVelocityBeads(ctx, supervisorflows.DevOpsTarget{HubRepoID: repoID}); err != nil || n != 1 {
		t.Fatalf("OpenVelocityBeads = %d, %v; want 1", n, err)
	}
}

func devopsTestSHA(i int) string { return fmt.Sprintf("%040x", i+1) }

// seedShiftedRuns stores 12 fast ci runs then 11 slow ones, so ingesting
// run-23 (slow) confirms a ci_latency regression at run 12.
func seedShiftedRuns(t *testing.T, st hubstore.DevOpsStore) {
	t.Helper()
	ctx := context.Background()
	sha := devopsTestSHA
	for i := range 23 {
		ms := int64(60000)
		if i >= 12 {
			ms = 120000
		}
		at := devopsNow.Add(-2 * time.Hour).Add(time.Duration(i) * time.Minute)
		if err := st.UpsertDevOpsRun(ctx, hubstore.DevOpsRun{
			HubRepoID: repoID, RunID: fmt.Sprintf("run-%02d", i), Attempt: 1, Workflow: "ci", HeadSHA: sha(i),
			Conclusion: devops.ConclusionSuccess, Source: devops.SourceGitHubActions, StartedAt: at, CompletedAt: at,
			DurationMS: ms, IngestedAt: at,
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestHostIngestDevOpsReportStoresEvaluatesAndRoutesTheWake(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	sha := devopsTestSHA
	seedShiftedRuns(t, st)
	targets := &hubsupervisor.ServerDevOpsTargets{Repos: st, Store: st, SLO: fakeSLO{enabledSLO()}, Policy: enabledPolicy()}
	flow := &supervisorflows.DevOpsFlow{Targets: targets.Targets, StateStore: &hubsupervisor.HubDevOpsStateStore{Store: st}}
	cfg := config.DefaultSupervisor()
	cfg.DevOps = enabledPolicy()
	sink := &fakeSink{}
	h := newHost(t, hubsupervisor.Options{
		Config: cfg, Flows: []supervisorflows.Flow{flow}, Sink: sink, DevOps: targets,
		Now: func() time.Time { return devopsNow },
	})

	rep := devops.Report{
		Schema: devops.ReportSchemaV1, RunID: "run-23", Attempt: 1, Workflow: "ci", HeadSHA: sha(23),
		Conclusion: devops.ConclusionSuccess, CompletedAt: devopsNow.Add(-time.Minute), DurationMS: 120000,
		Tests: []devops.TestCase{{Name: "TestSlow", Package: "pkg", Status: devops.StatusPass, DurationMS: 900}},
	}
	res, err := h.IngestDevOpsReport(ctx, repoID, rep)
	if err != nil {
		t.Fatal(err)
	}
	if res.RunID != "run-23" || res.TestsStored != 1 || res.RegressionsDetected != 1 || res.Wakes != 1 {
		t.Fatalf("ingest result = %+v; want run-23, 1 test, 1 regression, 1 wake", res)
	}
	tests, err := st.ListDevOpsTests(ctx, hubstore.DevOpsTestFilter{HubRepoID: repoID})
	if err != nil || len(tests) != 1 || tests[0].Suite != "default" || tests[0].TestName != "pkg/TestSlow" {
		t.Fatalf("stored tests = %+v, %v", tests, err)
	}
	wakes := sink.got()
	if len(wakes) != 1 || wakes[0].GetFlow() != supervisorflows.DevOpsFlowName || wakes[0].GetKind() != supervisorflows.DevOpsWakeCILatency {
		t.Fatalf("wakes = %v; want one devops ci-latency-regression", wakes)
	}
	if !strings.Contains(wakes[0].GetDetailsJson(), sha(12)) {
		t.Fatalf("wake does not attribute the first slow commit %s: %s", sha(12), wakes[0].GetDetailsJson())
	}

	// The same report again is idempotent and the cooldown holds the wake.
	if res, err = h.IngestDevOpsReport(ctx, repoID, rep); err != nil || res.Wakes != 0 || res.RegressionsDetected != 0 {
		t.Fatalf("repeat ingest = %+v, %v; want no new regression or wake", res, err)
	}

	rep.RunID = ""
	if _, err := h.IngestDevOpsReport(ctx, repoID, rep); !errors.Is(err, devops.ErrInvalidReport) {
		t.Fatalf("report without run_id err = %v, want ErrInvalidReport", err)
	}
}

// devopsIngestHost is a host whose DevOps flow (enabled per enabled) counts
// open beads with beads and records metrics on the returned fake.
func devopsIngestHost(t *testing.T, st hubstore.Store, enabled bool, beads supervisorflows.DevOpsBeads) (*hubsupervisor.Host, *supervisorflows.FakeDevOpsMetrics, *fakeSink) {
	t.Helper()
	targets := &hubsupervisor.ServerDevOpsTargets{Repos: st, Store: st, SLO: fakeSLO{enabledSLO()}, Policy: enabledPolicy()}
	metrics := &supervisorflows.FakeDevOpsMetrics{}
	flow := &supervisorflows.DevOpsFlow{
		Targets: targets.Targets, StateStore: &hubsupervisor.HubDevOpsStateStore{Store: st}, Beads: beads, Metrics: metrics,
	}
	cfg := config.DefaultSupervisor()
	cfg.DevOps = enabledPolicy()
	cfg.DevOps.Enabled = enabled
	sink := &fakeSink{}
	h := newHost(t, hubsupervisor.Options{
		Config: cfg, Flows: []supervisorflows.Flow{flow}, Sink: sink, DevOps: targets,
		Now: func() time.Time { return devopsNow },
	})
	return h, metrics, sink
}

func TestHostIngestDevOpsReportSucceedsOnceStoredWhenTheBeadCountFails(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	seedShiftedRuns(t, st)
	h, _, sink := devopsIngestHost(t, st, true, &supervisorflows.FakeDevOpsBeads{Err: errors.New("tracker unreachable")})
	rep := devops.Report{
		Schema: devops.ReportSchemaV1, RunID: "run-23", Attempt: 1, Workflow: "ci", HeadSHA: devopsTestSHA(23),
		Conclusion: devops.ConclusionSuccess, CompletedAt: devopsNow.Add(-time.Minute), DurationMS: 120000,
	}
	// The regression opens, its wake fails closed at the unknown bead count,
	// and the stored report is still a successful ingest, every time.
	for i := range 2 {
		res, err := h.IngestDevOpsReport(ctx, repoID, rep)
		if err != nil {
			t.Fatalf("ingest %d of a stored report failed: %v", i, err)
		}
		if res.RunID != "run-23" || res.Wakes != 0 {
			t.Fatalf("ingest %d = %+v; want run-23 and no wake past the unknown bead cap", i, res)
		}
	}
	runs, err := st.ListDevOpsRuns(ctx, hubstore.DevOpsRunFilter{HubRepoID: repoID})
	if err != nil || len(runs) != 24 {
		t.Fatalf("stored runs = %d, %v; want 24", len(runs), err)
	}
	if regs, err := st.ListDevOpsRegressions(ctx, hubstore.DevOpsRegressionFilter{HubRepoID: repoID, Status: "open"}); err != nil || len(regs) != 1 {
		t.Fatalf("open regressions = %+v, %v; want the one the report confirmed", regs, err)
	}
	if w := sink.got(); len(w) != 0 {
		t.Fatalf("wakes routed past an unknown bead count: %v", w)
	}
}

func TestHostIngestDevOpsReportRecordsRunAndSuiteMetricsOnce(t *testing.T) {
	ctx := context.Background()
	whole := devops.Report{
		Schema: devops.ReportSchemaV1, RunID: "r-1", Attempt: 2, Workflow: "ci", HeadSHA: devopsTestSHA(1),
		Conclusion: devops.ConclusionSuccess, CompletedAt: devopsNow.Add(-time.Minute), DurationMS: 90000, QueueMS: 30000,
	}
	suite := devops.Report{
		Schema: devops.ReportSchemaV1, RunID: "r-1", Attempt: 2, Suite: "tier1", HeadSHA: devopsTestSHA(1),
		CompletedAt: devopsNow.Add(-time.Minute),
		Tests: []devops.TestCase{
			{Name: "TestA", Status: devops.StatusPass, DurationMS: 1500},
			{Name: "TestB", Status: devops.StatusFail, DurationMS: 500},
			{Name: "TestC", Status: devops.StatusSkip, DurationMS: 9000},
		},
	}

	// The flow is off: the reports are stored and nothing is recorded.
	st := newStore(t)
	h, metrics, _ := devopsIngestHost(t, st, false, nil)
	for _, rep := range []devops.Report{whole, suite} {
		if _, err := h.IngestDevOpsReport(ctx, repoID, rep); err != nil {
			t.Fatal(err)
		}
	}
	if len(metrics.Events) != 0 || len(metrics.Snapshots) != 0 {
		t.Fatalf("a disabled flow recorded metrics: %+v %+v", metrics.Events, metrics.Snapshots)
	}

	st = newStore(t)
	h, metrics, _ = devopsIngestHost(t, st, true, nil)
	for range 2 { // the re-sent reports add no observation
		for _, rep := range []devops.Report{whole, suite} {
			if _, err := h.IngestDevOpsReport(ctx, repoID, rep); err != nil {
				t.Fatal(err)
			}
		}
	}
	var runs, suites []telemetry.DevOpsEvent
	for _, ev := range metrics.Events {
		if ev.CIRuns > 0 {
			runs = append(runs, ev)
		}
		if ev.TestSuiteDurSec > 0 {
			suites = append(suites, ev)
		}
	}
	if len(runs) != 1 || runs[0].Workflow != "ci" || runs[0].CIReruns != 1 || runs[0].CIRunDurationSec != 60 || runs[0].CIQueueDurationSec != 30 {
		t.Errorf("run events = %+v; want one ci rerun, 60s execution and 30s queue", runs)
	}
	if len(suites) != 1 || suites[0].Suite != "tier1" || suites[0].TestSuiteDurSec != 2 || suites[0].Outcome != devops.ConclusionFailure {
		t.Errorf("suite events = %+v; want one failed tier1 execution of 2s (the skipped test excluded)", suites)
	}
	var flakeWaste bool
	for _, s := range metrics.Snapshots {
		flakeWaste = flakeWaste || s.FlakeWasteMin != nil
	}
	if !flakeWaste {
		t.Error("the ingest evaluation recorded no rolling flake waste gauge")
	}
}

func TestHostIngestDevOpsReportRejectsAFarFutureCompletion(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	h, _, _ := devopsIngestHost(t, st, true, nil)
	rep := devops.Report{
		Schema: devops.ReportSchemaV1, RunID: "r-future", Attempt: 1, Workflow: "ci",
		Conclusion: devops.ConclusionSuccess, CompletedAt: time.Date(2999, 1, 1, 0, 0, 0, 0, time.UTC), DurationMS: 1000,
	}
	if _, err := h.IngestDevOpsReport(ctx, repoID, rep); !errors.Is(err, devops.ErrInvalidReport) || !strings.Contains(err.Error(), "completed_at") {
		t.Fatalf("a report completed in 2999: err = %v, want an invalid completed_at", err)
	}
	if runs, err := st.ListDevOpsRuns(ctx, hubstore.DevOpsRunFilter{HubRepoID: repoID}); err != nil || len(runs) != 0 {
		t.Fatalf("the far-future report was stored: %+v, %v", runs, err)
	}
	// Within the clock skew is still accepted.
	rep.CompletedAt = devopsNow.Add(devops.MaxClockSkew - time.Second)
	if _, err := h.IngestDevOpsReport(ctx, repoID, rep); err != nil {
		t.Fatalf("a report within the clock skew: %v", err)
	}
}

func TestHostIngestDevOpsReportRecordsEachSiblingSuiteOnce(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	h, metrics, _ := devopsIngestHost(t, st, true, nil)
	// One CI run posts a report per suite under the same run_id and attempt.
	for range 2 { // then re-sends them all
		for _, suite := range []string{"unit", "tier1-integration", "e2e"} {
			rep := devops.Report{
				Schema: devops.ReportSchemaV1, RunID: "gh-123", Attempt: 1, Suite: suite, CompletedAt: devopsNow.Add(-time.Minute),
				Tests: []devops.TestCase{{Name: "TestA", Status: devops.StatusPass, DurationMS: 1000}},
			}
			if _, err := h.IngestDevOpsReport(ctx, repoID, rep); err != nil {
				t.Fatal(err)
			}
		}
	}
	got := map[string]int{}
	for _, ev := range metrics.Events {
		if ev.TestSuiteDurSec > 0 {
			got[ev.Suite]++
		}
	}
	if len(got) != 3 || got["unit"] != 1 || got["tier1-integration"] != 1 || got["e2e"] != 1 {
		t.Fatalf("suite duration observations = %v; want exactly one per suite", got)
	}
}

func TestHostIngestDevOpsReportResentRunWithAnotherHeadCountsOnce(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	h, metrics, _ := devopsIngestHost(t, st, true, nil)
	rep := devops.Report{
		Schema: devops.ReportSchemaV1, RunID: "x1", Attempt: 1, Workflow: "ci", HeadSHA: devopsTestSHA(1),
		Conclusion: devops.ConclusionSuccess, CompletedAt: devopsNow.Add(-time.Minute), DurationMS: 60000,
	}
	for _, sha := range []string{devopsTestSHA(1), devopsTestSHA(2)} {
		rep.HeadSHA = sha
		if _, err := h.IngestDevOpsReport(ctx, repoID, rep); err != nil {
			t.Fatal(err)
		}
	}
	runs := 0
	for _, ev := range metrics.Events {
		runs += int(ev.CIRuns)
	}
	if runs != 1 {
		t.Fatalf("ci.runs observations = %d; want 1 for one (run_id, attempt)", runs)
	}
}
