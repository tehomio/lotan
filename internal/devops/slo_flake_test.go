package devops_test

import (
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/devops"
)

var now = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

func obs(ago time.Duration, v float64) devops.SLOObservation {
	return devops.SLOObservation{At: now.Add(-ago), Value: v}
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestEvaluateSLOLatencyPercentilesComplianceAndBudget(t *testing.T) {
	t.Parallel()
	var in []devops.SLOObservation
	for i := range 10 { // 100s..1000s; nearest-rank p50=500s, p90=900s
		in = append(in, obs(time.Duration(i+1)*time.Hour, float64(i+1)*100_000))
	}
	in = append(in, obs(8*24*time.Hour, 10_000_000)) // outside the 7d window

	ok, err := devops.EvaluateSLO(devops.SLOTarget{Indicator: devops.IndicatorCIWall, P90Max: 900_000}, in, now, 0)
	if err != nil {
		t.Fatal(err)
	}
	if ok.Samples != 10 || ok.P50 != 500_000 || ok.P90 != 900_000 || ok.Breached {
		t.Fatalf("EvaluateSLO(p90 met) = %+v, want 10 samples, p50 500s, p90 900s, not breached", ok)
	}
	if !near(ok.ComplianceRatio, 0.9) || !near(ok.TargetCompliance, 0.9) || !near(ok.ErrorBudgetRemaining, 0) {
		t.Fatalf("EvaluateSLO(p90 met) compliance %v target %v budget %v, want 0.9/0.9/0", ok.ComplianceRatio, ok.TargetCompliance, ok.ErrorBudgetRemaining)
	}

	bad, err := devops.EvaluateSLO(devops.SLOTarget{Indicator: devops.IndicatorCIWall, P50Max: 400_000, P90Max: 800_000}, in, now, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !bad.Breached || !reflect.DeepEqual(bad.Reasons, []string{devops.ReasonP50, devops.ReasonP90, devops.ReasonCompliance}) {
		t.Fatalf("EvaluateSLO(p50/p90 exceeded) = %+v, want breach on p50, p90, compliance", bad)
	}

	capped, err := devops.EvaluateSLO(devops.SLOTarget{Indicator: devops.IndicatorTestSuite, EventMax: 950_000, TargetCompliance: 0.8}, in, now, 0)
	if err != nil {
		t.Fatal(err)
	}
	// 9/10 good against an 0.8 target leaves half the budget.
	if capped.Breached || !near(capped.ErrorBudgetRemaining, 0.5) {
		t.Fatalf("EvaluateSLO(event cap) = %+v, want unbreached with budget 0.5", capped)
	}
}

func TestEvaluateSLOInsufficientSamplesNeverBreach(t *testing.T) {
	t.Parallel()
	in := []devops.SLOObservation{obs(time.Hour, 9e9), obs(2*time.Hour, 9e9), obs(3*time.Hour, 9e9), obs(4*time.Hour, 9e9)}
	res, err := devops.EvaluateSLO(devops.SLOTarget{Indicator: devops.IndicatorCIWall, P90Max: 1}, in, now, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Insufficient || res.Breached || res.ErrorBudgetRemaining != 1 {
		t.Fatalf("EvaluateSLO(4 samples) = %+v, want insufficient, unbreached, full budget", res)
	}
}

func TestEvaluateSLOCacheHitRatio(t *testing.T) {
	t.Parallel()
	var in []devops.SLOObservation
	for i := range 10 {
		v := 1.0
		if i < 3 {
			v = 0
		}
		in = append(in, obs(time.Duration(i+1)*time.Minute, v))
	}
	res, err := devops.EvaluateSLO(devops.SLOTarget{Indicator: devops.IndicatorCacheHit, MinRatio: 0.8}, in, now, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Breached || !near(res.Ratio, 0.7) || res.ErrorBudgetRemaining != 0 {
		t.Fatalf("EvaluateSLO(cache 70%% vs 80%%) = %+v, want breached with exhausted budget", res)
	}
	short, _ := devops.EvaluateSLO(devops.SLOTarget{Indicator: devops.IndicatorCacheHit, MinRatio: 0.8}, in[:9], now, 0)
	if !short.Insufficient || short.Breached {
		t.Fatalf("EvaluateSLO(9 cache samples) = %+v, want insufficient", short)
	}
}

func TestEvaluateSLORejectsUnusableTargets(t *testing.T) {
	t.Parallel()
	for _, tg := range []devops.SLOTarget{
		{Indicator: devops.IndicatorCIWall},
		{Indicator: devops.IndicatorCacheHit},
		{Indicator: devops.IndicatorCIWall, P90Max: -1},
		{Indicator: devops.IndicatorCacheHit, MinRatio: 1.5},
	} {
		if _, err := devops.EvaluateSLO(tg, nil, now, 0); err == nil {
			t.Errorf("EvaluateSLO(%+v) error = nil, want error", tg)
		}
	}
}

func TestEvaluateScalarSLOTreatsLimitAsBudget(t *testing.T) {
	t.Parallel()
	within := devops.EvaluateScalarSLO(devops.IndicatorFlakeWaste, "", 12, 30)
	if within.Breached || !near(within.ErrorBudgetRemaining, 0.6) {
		t.Fatalf("EvaluateScalarSLO(12 of 30) = %+v, want budget 0.6", within)
	}
	over := devops.EvaluateScalarSLO(devops.IndicatorFlakeWaste, "", 60, 30)
	if !over.Breached || over.ErrorBudgetRemaining != 0 || !near(over.ComplianceRatio, 0.5) {
		t.Fatalf("EvaluateScalarSLO(60 of 30) = %+v, want breached, compliance 0.5", over)
	}
	if unset := devops.EvaluateScalarSLO(devops.IndicatorFlakeRate, "", 1, 0); unset.Breached {
		t.Fatal("EvaluateScalarSLO(no limit) breached, want never")
	}
	for _, lim := range []float64{math.NaN(), math.Inf(1)} {
		if r := devops.EvaluateScalarSLO(devops.IndicatorFlakeWaste, "", 1e9, lim); r.Breached || r.ErrorBudgetRemaining != 1 {
			t.Fatalf("EvaluateScalarSLO(limit %v) = %+v, want unset", lim, r)
		}
	}
}

func TestQueueSpikeBreachesQueueSLONotRunSLO(t *testing.T) {
	t.Parallel()
	var runs []devops.RunRecord
	for i := range 10 {
		runs = append(runs, devops.RunRecord{
			RunID:       string(rune('a' + i)),
			CompletedAt: now.Add(-time.Duration(i+1) * time.Hour),
			DurationMS:  240_000 + 600_000, // 4 min of work behind 10 min of queue
			QueueMS:     600_000,
		})
	}
	runObs, queueObs := devops.SplitQueue(runs)
	wall, _ := devops.EvaluateSLO(devops.SLOTarget{Indicator: devops.IndicatorCIWall, P90Max: 480_000}, runObs, now, 0)
	queue, _ := devops.EvaluateSLO(devops.SLOTarget{Indicator: devops.IndicatorCIQueue, P90Max: 60_000}, queueObs, now, 0)
	if wall.Breached || wall.P90 != 240_000 {
		t.Fatalf("ci_wall = %+v, want unbreached p90 240s", wall)
	}
	if !queue.Breached || queue.P90 != 600_000 {
		t.Fatalf("ci_queue = %+v, want breached p90 600s", queue)
	}
}

func TestCacheObservationsSkipUnreportedRuns(t *testing.T) {
	t.Parallel()
	hit, miss := true, false
	got := devops.CacheObservations([]devops.RunRecord{{CacheHit: &hit}, {}, {CacheHit: &miss}})
	if len(got) != 2 || got[0].Value != 1 || got[1].Value != 0 {
		t.Fatalf("CacheObservations() = %+v, want hit then miss", got)
	}
}

func TestCheckReportFlagsHardCapsInStableOrder(t *testing.T) {
	t.Parallel()
	r := validReport()
	r.DurationMS, r.QueueMS = 70_000, 1_000
	r.Tests = []devops.TestCase{
		{Package: "p", Name: "TestFast", Status: devops.StatusPass, DurationMS: 1_000},
		{Package: "p", Name: "TestSlow", Status: devops.StatusPass, DurationMS: 31_000},
	}
	got := devops.CheckReport(r, devops.ReportLimits{MaxDurationMS: 60_000, MaxTestMS: 30_000, MaxQueueMS: 5_000})
	want := []devops.Violation{
		{Indicator: devops.IndicatorTestSuite, ValueMS: 70_000, LimitMS: 60_000},
		{Indicator: devops.IndicatorTestSuite, Test: "p/TestSlow", ValueMS: 31_000, LimitMS: 30_000},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("CheckReport() = %+v, want %+v", got, want)
	}
	if got := devops.CheckReport(r, devops.ReportLimits{}); len(got) != 0 {
		t.Fatalf("CheckReport(no limits) = %+v, want none", got)
	}
}

func TestScoreFlakesRanksRerunAndTestWaste(t *testing.T) {
	t.Parallel()
	runs := []devops.RunRecord{
		{RunID: "1", Attempt: 1, Workflow: "ci", HeadSHA: sha(1), Conclusion: devops.ConclusionFailure, DurationMS: 600_000},
		{RunID: "1", Attempt: 2, Workflow: "ci", HeadSHA: sha(1), Conclusion: devops.ConclusionSuccess, DurationMS: 540_000},
		{RunID: "1", Attempt: 2, Workflow: "ci", HeadSHA: sha(1), Conclusion: devops.ConclusionSuccess, DurationMS: 540_000}, // duplicate
		{RunID: "2", Attempt: 1, Workflow: "ci", HeadSHA: sha(2), Conclusion: devops.ConclusionFailure, DurationMS: 300_000}, // real failure
		{RunID: "3", Attempt: 1, Workflow: "docs", HeadSHA: sha(3), Conclusion: devops.ConclusionSuccess, DurationMS: 60_000},
		{RunID: "4", Attempt: 1, Workflow: "docs", HeadSHA: sha(3), Conclusion: devops.ConclusionTimedOut, DurationMS: 120_000},
	}
	tc := func(name, status string, ms int64, retries int) devops.TestCase {
		return devops.TestCase{Suite: "unit", Package: "p", Name: name, Status: status, DurationMS: ms, RetryCount: retries}
	}
	tests := []devops.TestRecord{
		{RunID: "1", Attempt: 1, HeadSHA: sha(1), RunDurationMS: 600_000, Test: tc("TestNet", devops.StatusFail, 5_000, 0)},
		{RunID: "1", Attempt: 2, HeadSHA: sha(1), RunDurationMS: 540_000, Test: tc("TestNet", devops.StatusPass, 5_000, 0)},
		{RunID: "5", Attempt: 1, HeadSHA: sha(4), Test: tc("TestRetry", devops.StatusFlaky, 120_000, 1)},
		{RunID: "6", Attempt: 1, HeadSHA: sha(5), Test: tc("TestRetry", devops.StatusPass, 60_000, 0)},
		{RunID: "2", Attempt: 1, HeadSHA: sha(2), Test: tc("TestBroken", devops.StatusFail, 1_000, 0)},
		{RunID: "2", Attempt: 1, HeadSHA: sha(2), Test: tc("TestSkipped", devops.StatusSkip, 0, 0)},
	}
	rep := devops.ScoreFlakes(runs, tests, devops.FlakeOptions{})

	if rep.Runs != 4 || rep.Reruns != 1 || rep.Flips != 2 || !near(rep.RerunRate, 0.25) || !near(rep.RerunWastedMinutes, 12) {
		t.Fatalf("Layer 1 = runs %d reruns %d flips %d rate %v waste %v; want 4, 1, 2, 0.25, 12",
			rep.Runs, rep.Reruns, rep.Flips, rep.RerunRate, rep.RerunWastedMinutes)
	}
	wantWF := []devops.WorkflowWaste{
		{Workflow: "ci", Runs: 2, Reruns: 1, Flips: 1, RerunRate: 0.5, WastedMinutes: 10},
		{Workflow: "docs", Runs: 2, Flips: 1, WastedMinutes: 2},
	}
	if !reflect.DeepEqual(rep.Workflows, wantWF) {
		t.Fatalf("Workflows = %+v, want %+v", rep.Workflows, wantWF)
	}

	if rep.TestExecutions != 5 || rep.FlakyExecutions != 2 || !near(rep.FlakeRate, 0.4) || !near(rep.TestWastedMinutes, 11) {
		t.Fatalf("Layer 2 = exec %d flaky %d rate %v waste %v; want 5, 2, 0.4, 11",
			rep.TestExecutions, rep.FlakyExecutions, rep.FlakeRate, rep.TestWastedMinutes)
	}
	if len(rep.Offenders) != 2 || rep.Offenders[0].Name != "TestNet" || rep.Offenders[1].Name != "TestRetry" {
		t.Fatalf("Offenders = %+v, want TestNet (10 min) then TestRetry (1 min)", rep.Offenders)
	}
	if !near(rep.Offenders[1].FlakeRate, 0.5) || !near(rep.TotalWastedMinutes(), 12) {
		t.Fatalf("TestRetry rate %v total %v, want 0.5 and 12", rep.Offenders[1].FlakeRate, rep.TotalWastedMinutes())
	}
	if top := devops.ScoreFlakes(runs, tests, devops.FlakeOptions{MaxOffenders: 1}); len(top.Offenders) != 1 {
		t.Fatalf("MaxOffenders=1 kept %d offenders", len(top.Offenders))
	}
}
