package supervisorflows

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/telemetry"
)

const devopsRepo = "tehomio/lotan"

// devopsHarness drives DevOpsFlow over a real SQLite time-series store.
type devopsHarness struct {
	t       *testing.T
	store   hubstore.DevOpsStore
	state   *FakeDevOpsStateStore
	source  *FakeDevOpsSource
	beads   *FakeDevOpsBeads
	metrics *FakeDevOpsMetrics
	target  DevOpsTarget
	now     time.Time
}

func newDevOpsHarness(t *testing.T) *devopsHarness {
	t.Helper()
	store, err := hubstore.OpenDevOpsSQLite(context.Background(), filepath.Join(t.TempDir(), "devops.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	cfg := config.DefaultSupervisorDevOps()
	cfg.Enabled = true
	slo := lifecycleconfig.DevOps{}
	slo.Enabled.Value = true
	return &devopsHarness{
		t: t, store: store, state: &FakeDevOpsStateStore{}, beads: &FakeDevOpsBeads{}, metrics: &FakeDevOpsMetrics{}, now: testNow,
		target: DevOpsTarget{Repo: devopsRepo, HubRepoID: "repo-1", ClientID: "client-1", Store: store, DevOps: cfg, SLO: slo},
	}
}

// flow builds a fresh flow over the shared state, as a restarted supervisor
// would.
func (h *devopsHarness) flow() *DevOpsFlow {
	f := &DevOpsFlow{
		Targets:    func(context.Context) ([]DevOpsTarget, error) { return []DevOpsTarget{h.target}, nil },
		StateStore: h.state, Beads: h.beads, Metrics: h.metrics,
	}
	if h.source != nil {
		f.Source = h.source
	}
	return f
}

func (h *devopsHarness) tick() []WakeException {
	h.t.Helper()
	wakes, err := h.flow().Tick(context.Background(), Env{Now: h.now, Trigger: TriggerPeriodic})
	if err != nil {
		h.t.Fatalf("Tick: %v", err)
	}
	return wakes
}

func (h *devopsHarness) advance(d time.Duration) { h.now = h.now.Add(d) }

// stepMS is n1 samples near v1 followed by n2 near v2, with a little jitter.
func stepMS(n1 int, v1 int64, n2 int, v2 int64) []int64 {
	var out []int64
	for i := range n1 + n2 {
		v := v1
		if i >= n1 {
			v = v2
		}
		out = append(out, v+int64(i%3)*500)
	}
	return out
}

func devopsSHA(i int) string { return fmt.Sprintf("%07x", i+1) }

// seedRuns stores one successful hourly run per run time, the last an hour
// before now. queueMS may be nil.
func (h *devopsHarness) seedRuns(workflow string, runMS, queueMS []int64) {
	h.t.Helper()
	for i, rm := range runMS {
		var q int64
		if queueMS != nil {
			q = queueMS[i]
		}
		done := h.now.Add(-time.Duration(len(runMS)-i) * time.Hour)
		err := h.store.UpsertDevOpsRun(context.Background(), hubstore.DevOpsRun{
			HubRepoID: "repo-1", RunID: fmt.Sprintf("%s-%d-%d", workflow, h.now.Unix(), i), Attempt: 1, Workflow: workflow,
			Branch: "main", HeadSHA: devopsSHA(i), Conclusion: "success",
			StartedAt: done.Add(-time.Minute), CompletedAt: done, DurationMS: rm + q, QueueMS: q, IngestedAt: done,
		})
		if err != nil {
			h.t.Fatal(err)
		}
	}
}

func (h *devopsHarness) regressions(status string) []hubstore.DevOpsRegression {
	h.t.Helper()
	regs, err := h.store.ListDevOpsRegressions(context.Background(), hubstore.DevOpsRegressionFilter{HubRepoID: "repo-1", Status: status})
	if err != nil {
		h.t.Fatal(err)
	}
	return regs
}

func kinds(wakes []WakeException) []string {
	var out []string
	for _, w := range wakes {
		out = append(out, w.Kind)
	}
	return out
}

func TestDevOpsHealthyTicksEmitNoWakes(t *testing.T) {
	h := newDevOpsHarness(t)
	h.seedRuns("ci", stepMS(40, 100000, 0, 0), nil)
	for i := range 3 {
		if wakes := h.tick(); len(wakes) != 0 {
			t.Fatalf("tick %d woke %v on a steady series", i, kinds(wakes))
		}
		h.advance(30 * time.Minute)
	}
	if regs := h.regressions(""); len(regs) != 0 {
		t.Fatalf("steady series stored regressions %+v", regs)
	}
}

func TestDevOpsExecutionRegressionWakesOnceAndAutoResolves(t *testing.T) {
	h := newDevOpsHarness(t)
	h.seedRuns("ci", stepMS(30, 100000, 10, 160000), nil)

	wakes := h.tick()
	if len(wakes) != 1 || wakes[0].Kind != DevOpsWakeCILatency {
		t.Fatalf("wakes = %v, want one %s", kinds(wakes), DevOpsWakeCILatency)
	}
	w := wakes[0]
	if w.Facts["first_bad_sha"] != devopsSHA(30) || w.Facts["last_good_sha"] != devopsSHA(29) || w.Facts["needs_human"] != false ||
		w.Facts["drain_mode"] != "auto" || w.Repo != devopsRepo || w.Severity != WakeActionable {
		t.Errorf("wake = %+v, want it attributed to %s..%s and drainable", w, devopsSHA(29), devopsSHA(30))
	}
	if open := h.regressions("open"); len(open) != 1 || open[0].FirstBadSHA != devopsSHA(30) || open[0].Kind != "ci_latency" {
		t.Fatalf("open regressions = %+v, want the persisted ci_latency regression", open)
	}
	var detected, woken int64
	for _, ev := range h.metrics.Events {
		detected += ev.RegressionsDetect
		woken += ev.SelfHealWakes
	}
	if detected != 1 || woken != 1 {
		t.Errorf("OTel regressions detected = %d, wakes = %d; want 1 and 1", detected, woken)
	}

	// A restarted flow honours the persisted cooldown.
	h.advance(30 * time.Minute)
	if wakes := h.tick(); len(wakes) != 0 {
		t.Fatalf("repeat tick inside the cooldown woke %v", kinds(wakes))
	}
	// Past the cooldown an unresolved regression wakes again.
	h.advance(25 * time.Hour)
	if wakes := h.tick(); len(wakes) != 1 {
		t.Fatalf("tick past the cooldown woke %v, want one reminder", kinds(wakes))
	}

	// Healthy runs resolve it, and a resolved regression never wakes again.
	h.advance(25 * time.Hour)
	h.seedRuns("ci", stepMS(10, 100000, 0, 0), nil)
	if wakes := h.tick(); len(wakes) != 0 {
		t.Fatalf("recovered tick woke %v", kinds(wakes))
	}
	if len(h.regressions("open")) != 0 || len(h.regressions("resolved")) != 1 {
		t.Fatalf("regressions open=%+v resolved=%+v, want the one resolved", h.regressions("open"), h.regressions("resolved"))
	}
}

func TestDevOpsQueueSpikeIsRunnerInfrastructureNotACodeRegression(t *testing.T) {
	h := newDevOpsHarness(t)
	run := stepMS(40, 100000, 0, 0)
	queue := make([]int64, 40)
	for i := range queue {
		queue[i] = 5000
		if i >= 30 {
			queue[i] = 60000 + int64(i%3)*500
		}
	}
	h.seedRuns("ci", run, queue)
	wakes := h.tick()
	if len(wakes) != 1 || wakes[0].Facts["series"] != "ci_queue" || wakes[0].Facts["needs_human"] != true || wakes[0].Severity != WakeEscalate {
		t.Fatalf("wakes = %+v, want one needs_human ci_queue wake and no ci_latency wake", wakes)
	}
	for _, r := range h.regressions("") {
		if r.Kind == "ci_latency" {
			t.Fatalf("queue wait was recorded as a code latency regression: %+v", r)
		}
	}
}

func TestDevOpsOpenBeadCapSuppressesDrainWakesUntilThereIsRoom(t *testing.T) {
	h := newDevOpsHarness(t)
	h.seedRuns("ci", stepMS(30, 100000, 10, 160000), nil)
	h.beads.Open = h.target.DevOps.MaxOpenBeadsPerRepo
	if wakes := h.tick(); len(wakes) != 0 {
		t.Fatalf("tick at the open-bead cap woke %v", kinds(wakes))
	}
	h.beads.Open = 0
	h.advance(30 * time.Minute)
	if wakes := h.tick(); len(wakes) != 1 {
		t.Fatalf("tick with room woke %v, want the suppressed regression to wake", kinds(wakes))
	}
}

func TestDevOpsNeverUnattendedWakesNeedHumanEvenAtTheCap(t *testing.T) {
	h := newDevOpsHarness(t)
	h.target.Guardrails = config.Guardrails{NeverUnattended: config.StringList{"release"}}
	h.seedRuns("release-train", stepMS(30, 100000, 10, 160000), nil)
	h.beads.Open = h.target.DevOps.MaxOpenBeadsPerRepo
	wakes := h.tick()
	if len(wakes) != 1 {
		t.Fatalf("wakes = %v, want one guardrailed wake", kinds(wakes))
	}
	w := wakes[0]
	if w.Facts["needs_human"] != true || w.Facts["never_unattended_hit"] != "release" || w.Facts["drain_mode"] != config.AlertDrainBeadOnly || w.Severity != WakeEscalate {
		t.Fatalf("wake = %+v, want needs_human, bead-only and escalated", w)
	}
}

func TestDevOpsExhaustedSLOBudgetWakes(t *testing.T) {
	h := newDevOpsHarness(t)
	h.target.SLO.CIWallP90Seconds.Value = 80
	h.seedRuns("ci", stepMS(40, 100000, 0, 0), nil)
	wakes := h.tick()
	if len(wakes) != 1 || wakes[0].Kind != DevOpsWakeSLOBudget || wakes[0].Facts["indicator"] != "ci_wall" {
		t.Fatalf("wakes = %+v, want one %s for ci_wall", wakes, DevOpsWakeSLOBudget)
	}
	if len(h.metrics.Snapshots) == 0 {
		t.Error("no OTel snapshot recorded")
	}
}

func TestDevOpsSuiteRegressionFromLayer2Tests(t *testing.T) {
	h := newDevOpsHarness(t)
	var tests []hubstore.DevOpsTest
	for i := range 40 {
		at := h.now.Add(-time.Duration(40-i) * time.Hour)
		per := int64(10000)
		if i >= 30 {
			per = 20000
		}
		for _, name := range []string{"TestA", "TestB", "TestC"} {
			tests = append(tests, hubstore.DevOpsTest{
				HubRepoID: "repo-1", RunID: fmt.Sprintf("it-%d", i), Attempt: 1, Suite: "tier1", TestName: name, Status: "pass",
				DurationMS: per + int64(i%3)*100, HeadSHA: devopsSHA(i), RecordedAt: at,
			})
		}
	}
	if err := h.store.UpsertDevOpsTests(context.Background(), tests); err != nil {
		t.Fatal(err)
	}
	wakes := h.tick()
	if len(wakes) != 1 || wakes[0].Kind != DevOpsWakeTestLatency || wakes[0].Facts["subject"] != "tier1" || wakes[0].Facts["first_bad_sha"] != devopsSHA(30) {
		t.Fatalf("wakes = %+v, want one %s for suite tier1 at %s", wakes, DevOpsWakeTestLatency, devopsSHA(30))
	}
}

func TestDevOpsSourceUnavailableWakesAfterRepeatedFailuresAndClears(t *testing.T) {
	h := newDevOpsHarness(t)
	h.source = &FakeDevOpsSource{Err: errors.New("github: 502")}
	for i := range 2 {
		if wakes := h.tick(); len(wakes) != 0 {
			t.Fatalf("failure %d woke %v before the threshold", i+1, kinds(wakes))
		}
	}
	wakes := h.tick()
	if len(wakes) != 1 || wakes[0].Kind != DevOpsWakeSourceUnavailable || wakes[0].Facts["needs_human"] != true {
		t.Fatalf("wakes = %+v, want one %s", wakes, DevOpsWakeSourceUnavailable)
	}
	if wakes := h.tick(); len(wakes) != 1 {
		t.Fatalf("level wake must be re-emitted while the source stays down, got %v", kinds(wakes))
	}
	if !slices.Equal(h.flow().LevelKinds(), []string{DevOpsWakeSourceUnavailable}) {
		t.Fatalf("LevelKinds() = %v, want [%s]", h.flow().LevelKinds(), DevOpsWakeSourceUnavailable)
	}
	h.source.Err = nil
	if wakes := h.tick(); len(wakes) != 0 {
		t.Fatalf("recovered source still woke %v", kinds(wakes))
	}
}

func TestDevOpsCollectedRunsAreStoredAndPrunedDaily(t *testing.T) {
	h := newDevOpsHarness(t)
	h.target.DevOps.RetentionDays = 30
	old := h.now.Add(-40 * 24 * time.Hour)
	run := func(id string, done time.Time) hubstore.DevOpsRun {
		return hubstore.DevOpsRun{RunID: id, Attempt: 1, Workflow: "ci", Branch: "main", Conclusion: "success", StartedAt: done, CompletedAt: done, DurationMS: 100000}
	}
	h.source = &FakeDevOpsSource{Batches: []DevOpsCollection{
		{Runs: []hubstore.DevOpsRun{run("old-1", old), run("new-1", h.now.Add(-time.Hour))}},
		{Runs: []hubstore.DevOpsRun{run("old-2", old)}},
		{Runs: []hubstore.DevOpsRun{run("old-3", old)}},
	}}
	ids := func() []string {
		runs, err := h.store.ListDevOpsRuns(context.Background(), hubstore.DevOpsRunFilter{HubRepoID: "repo-1"})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range runs {
			out = append(out, r.RunID)
		}
		slices.Sort(out)
		return out
	}
	h.tick() // the first prune runs before collection, so old-1 is stored after it
	if got := ids(); !slices.Equal(got, []string{"new-1", "old-1"}) {
		t.Fatalf("after tick 1 runs = %v, want the collected rows stored", got)
	}
	h.advance(time.Hour)
	h.tick() // inside the day: no second prune
	if got := ids(); !slices.Equal(got, []string{"new-1", "old-1", "old-2"}) {
		t.Fatalf("after tick 2 runs = %v, want no prune within a day", got)
	}
	h.advance(25 * time.Hour)
	h.tick()
	if got := ids(); slices.Contains(got, "old-1") || slices.Contains(got, "old-2") || !slices.Contains(got, "new-1") {
		t.Fatalf("after the daily prune runs = %v, want rows past retention gone", got)
	}
}

func TestDevOpsHealthyP90WorkflowDoesNotBreachItsBudget(t *testing.T) {
	h := newDevOpsHarness(t)
	// 92% of runs are within the p90 bound: a p90 SLO is met, though a p95
	// objective would not be.
	h.target.SLO.CIWallP90Seconds.Value = 110
	runMS := make([]int64, 50)
	for i := range runMS {
		runMS[i] = 100000
		if i%12 == 0 {
			runMS[i] = 150000
		}
	}
	h.seedRuns("ci", runMS, nil)
	for i := range 3 {
		if wakes := h.tick(); len(wakes) != 0 {
			t.Fatalf("tick %d woke %v on a workflow meeting its p90 bound", i, kinds(wakes))
		}
		h.advance(30 * time.Minute)
	}
}

func TestDevOpsGuardedSubjectFoldedIntoAnotherStillNeedsAHuman(t *testing.T) {
	h := newDevOpsHarness(t)
	h.target.Guardrails = config.Guardrails{NeverUnattended: config.StringList{"release"}}
	var tests []hubstore.DevOpsTest
	for i := range 40 {
		at := h.now.Add(-time.Duration(40-i) * time.Hour)
		per := int64(10000)
		if i >= 30 {
			per = 20000
		}
		// "alpha" sorts first, so the guarded suite folds into it.
		for _, suite := range []string{"alpha", "release"} {
			for _, name := range []string{"TestA", "TestB", "TestC"} {
				tests = append(tests, hubstore.DevOpsTest{
					HubRepoID: "repo-1", RunID: fmt.Sprintf("it-%d", i), Attempt: 1, Suite: suite, TestName: name, Status: "pass",
					DurationMS: per + int64(i%3)*100, HeadSHA: devopsSHA(i), RecordedAt: at,
				})
			}
		}
	}
	if err := h.store.UpsertDevOpsTests(context.Background(), tests); err != nil {
		t.Fatal(err)
	}
	var human, drainable int
	for _, w := range h.tick() {
		if w.Facts["needs_human"] == true && w.Facts["drain_mode"] == config.AlertDrainBeadOnly && w.Facts["subject"] == "release" {
			human++
		} else if w.Facts["needs_human"] == false && w.Facts["subject"] == "alpha" {
			drainable++
		}
	}
	if human != 1 || drainable != 1 {
		t.Fatalf("human release wakes = %d, drainable alpha wakes = %d; want the guarded suite kept bead-only and apart from alpha", human, drainable)
	}
}

func TestDevOpsAlreadyRecoveredChangePointDoesNotWake(t *testing.T) {
	h := newDevOpsHarness(t)
	// The regression began and healed before the flow first ran.
	runMS := slices.Concat(stepMS(30, 100000, 10, 160000), stepMS(15, 100000, 0, 0))
	h.seedRuns("ci", runMS, nil)
	if wakes := h.tick(); len(wakes) != 0 {
		t.Fatalf("backfilled, already-recovered regression woke %v", kinds(wakes))
	}
	if open := h.regressions("open"); len(open) != 0 {
		t.Fatalf("open regressions = %+v, want none", open)
	}
}

func TestDevOpsTickRecordsEverySLOKindTargetAndFlakeGauge(t *testing.T) {
	h := newDevOpsHarness(t)
	h.target.SLO.CIWallP90Seconds.Value = 300
	h.target.SLO.CIQueueP90Seconds.Value = 120
	h.target.SLO.MaxFlakeWasteMinutesPerWeek.Value = 60
	p90 := 90
	h.target.SLO.Suites = map[string]lifecycleconfig.Point[lifecycleconfig.DevOpsSuite]{"tier1": {Value: lifecycleconfig.DevOpsSuite{P90Seconds: &p90}}}
	h.seedRuns("ci", stepMS(20, 100000, 0, 0), stepMS(20, 5000, 0, 0))
	var tests []hubstore.DevOpsTest
	for i := range 10 {
		tc := hubstore.DevOpsTest{
			HubRepoID: "repo-1", RunID: fmt.Sprintf("it-%d", i), Attempt: 1, Suite: "tier1", TestName: "TestA", Status: "pass",
			DurationMS: 30000, HeadSHA: devopsSHA(i), RecordedAt: h.now.Add(-time.Duration(10-i) * time.Hour),
		}
		if i == 3 {
			tc.Status, tc.RetryCount = "flaky", 1
		}
		tests = append(tests, tc)
	}
	if err := h.store.UpsertDevOpsTests(context.Background(), tests); err != nil {
		t.Fatal(err)
	}
	h.tick()

	slo := map[string]telemetry.DevOpsSnapshot{}
	var flakeRate, waste *float64
	for _, s := range h.metrics.Snapshots {
		if s.SLOKind != "" {
			slo[s.SLOKind+"/"+s.Workflow+"/"+s.Suite] = s
		}
		if s.TestFlakeRate != nil && s.Suite == "tier1" {
			flakeRate = s.TestFlakeRate
		}
		if s.FlakeWasteMin != nil {
			waste = s.FlakeWasteMin
		}
	}
	for key, target := range map[string]float64{"ci_wall/ci/": 300, "ci_queue/ci/": 120, "test_suite//tier1": 90} {
		s, ok := slo[key]
		if !ok || s.SLOComplianceRatio == nil || s.SLOErrorBudgetRemaining == nil || s.SLOTargetSec == nil || *s.SLOTargetSec != target {
			t.Errorf("slo gauge %s = %+v (present %v), want compliance, budget and a %vs target", key, s, ok, target)
		}
	}
	if s, ok := slo["flake_waste//"]; !ok || s.SLOComplianceRatio == nil {
		t.Errorf("flake_waste slo gauge = %+v (present %v), want compliance", s, ok)
	}
	if flakeRate == nil || *flakeRate <= 0 {
		t.Errorf("tier1 flake rate gauge = %v, want > 0", flakeRate)
	}
	if waste == nil || *waste <= 0 {
		t.Errorf("rolling flake waste gauge = %v, want > 0 minutes", waste)
	}
}
