package releasesoak_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/releasesoak"
)

func baseTime() time.Time {
	return time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
}

func standardBaseline(t0 time.Time) releasesoak.Baseline {
	return releasesoak.Baseline{
		StartedAt:     t0.Add(-60 * time.Minute),
		CompletedAt:   t0,
		WindowMinutes: 60,
		Samples:       60,
		Readings: map[releasesoak.SignalKind]int{
			releasesoak.SignalServerLog:          60,
			releasesoak.SignalWorkersSupervisors: 60,
			releasesoak.SignalStuckWork:          60,
			releasesoak.SignalAlerts:             60,
		},
		LogWarnErrorPerMin: 0.5,
		LiveClients:        []string{"supervisor-1", "worker-1"},
		StuckWork:          releasesoak.StuckWorkReading{Stalled: 1},
		ActiveAlertIDs:     []string{"existing-alert"},
	}
}

func hasWake(wakes []releasesoak.Wake, trigger releasesoak.WakeTrigger) bool {
	return slices.ContainsFunc(wakes, func(w releasesoak.Wake) bool {
		return w.Kind == releasesoak.WakeKindSoakCheck && w.Trigger == trigger
	})
}

func TestBaselineAccumulationAndRoundTrip(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t0 := baseTime()
	src := newHealthyFakeSources(t0)
	src.logRate = 1.0
	src.alerts = []releasesoak.AlertReading{{ID: "alert-old", Title: "pre-existing"}}

	acc := releasesoak.NewBaselineAccumulator(t0, releasesoak.DefaultBaselineWindow)
	if acc.Complete(t0.Add(59 * time.Minute)) {
		t.Fatalf("baseline should not be complete at 59m")
	}

	// Sample at t=0 (rate 1.0, stuck 1) and t=60m (rate 3.0, stuck 2).
	if errs := acc.Sample(ctx, src.Sources(), t0); len(errs) != 0 {
		t.Fatalf("unexpected sample errors: %v", errs)
	}
	src.logRate = 3.0
	src.stuck = releasesoak.StuckWorkReading{Stalled: 2}
	if errs := acc.Sample(ctx, src.Sources(), t0.Add(60*time.Minute)); len(errs) != 0 {
		t.Fatalf("unexpected sample errors: %v", errs)
	}
	if !acc.Complete(t0.Add(60 * time.Minute)) {
		t.Fatalf("baseline should be complete at 60m")
	}

	b := acc.Finalize(t0.Add(60 * time.Minute))
	if b.LogWarnErrorPerMin != 2.0 {
		t.Fatalf("LogWarnErrorPerMin = %v, want 2.0", b.LogWarnErrorPerMin)
	}
	if b.StuckWork.Stalled != 2 || b.StuckWork.OverdueAcceptance != 0 {
		t.Fatalf("StuckWork = %+v, want Stalled=2 OverdueAcceptance=0", b.StuckWork)
	}
	if !slices.Equal(b.ActiveAlertIDs, []string{"alert-old"}) {
		t.Fatalf("ActiveAlertIDs = %v, want [alert-old]", b.ActiveAlertIDs)
	}

	raw, err := releasesoak.MarshalBaseline(b)
	if err != nil {
		t.Fatalf("MarshalBaseline: %v", err)
	}
	got, err := releasesoak.UnmarshalBaseline(raw)
	if err != nil {
		t.Fatalf("UnmarshalBaseline: %v", err)
	}
	if got.LogWarnErrorPerMin != b.LogWarnErrorPerMin || !slices.Equal(got.LiveClients, b.LiveClients) {
		t.Fatalf("baseline round-trip mismatch: got %+v, want %+v", got, b)
	}
}

func TestHealthySoakEmitsMilestoneWakesAndSurvivesRestart(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t0 := baseTime()
	now := t0
	src := newHealthyFakeSources(t0)
	baseline := standardBaseline(t0)
	state := releasesoak.NewState(t0, 60, src.proc)
	eval := &releasesoak.Evaluator{Now: func() time.Time { return now }}

	// Minute 0: start wake.
	state, dec := eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("t=0 outcome = %s, want soaking", dec.Outcome)
	}
	if !hasWake(dec.Wakes, releasesoak.WakeStart) {
		t.Fatalf("t=0 expected start wake, got %+v", dec.Wakes)
	}

	// Simulate hub restart by round-tripping State through JSON.
	raw, err := releasesoak.MarshalState(state)
	if err != nil {
		t.Fatalf("MarshalState: %v", err)
	}
	state, err = releasesoak.UnmarshalState(raw)
	if err != nil {
		t.Fatalf("UnmarshalState: %v", err)
	}

	// Minute 30: halfway wake, no duplicate start wake.
	now = t0.Add(30 * time.Minute)
	state, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("t=30m outcome = %s, want soaking", dec.Outcome)
	}
	if hasWake(dec.Wakes, releasesoak.WakeStart) {
		t.Fatalf("t=30m emitted duplicate start wake after restart")
	}
	if !hasWake(dec.Wakes, releasesoak.WakeHalfway) {
		t.Fatalf("t=30m expected halfway wake, got %+v", dec.Wakes)
	}

	// Minute 60: healthy verdict + end wake.
	now = t0.Add(60 * time.Minute)
	state, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeHealthy {
		t.Fatalf("t=60m outcome = %s (%s), want healthy", dec.Outcome, dec.Reason)
	}
	if !hasWake(dec.Wakes, releasesoak.WakeEnd) {
		t.Fatalf("t=60m expected end wake, got %+v", dec.Wakes)
	}
	if state.Outcome != releasesoak.OutcomeHealthy {
		t.Fatalf("state.Outcome = %s, want healthy", state.Outcome)
	}
}

func TestServiceHealthTwoConsecutiveFailures(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t0 := baseTime()
	now := t0
	src := newHealthyFakeSources(t0)
	baseline := standardBaseline(t0)
	state := releasesoak.NewState(t0, 60, src.proc)
	eval := &releasesoak.Evaluator{Now: func() time.Time { return now }}

	// Single failure: borderline, not failed.
	src.health = releasesoak.HealthReading{Healthy: false, Detail: "503"}
	state, dec := eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("1st failure outcome = %s, want soaking", dec.Outcome)
	}
	if !hasWake(dec.Wakes, releasesoak.WakeBorderline) {
		t.Fatalf("1st failure expected borderline wake, got %+v", dec.Wakes)
	}

	// Recovery resets consecutive count.
	now = t0.Add(1 * time.Minute)
	src.health = releasesoak.HealthReading{Healthy: true}
	state, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("recovery outcome = %s, want soaking", dec.Outcome)
	}

	// First failure after recovery is still soaking with a borderline wake.
	now = t0.Add(2 * time.Minute)
	src.health = releasesoak.HealthReading{Healthy: false, Detail: "timeout"}
	state, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking || !hasWake(dec.Wakes, releasesoak.WakeBorderline) {
		t.Fatalf("1st failure after recovery: outcome=%s wakes=%+v, want soaking+borderline", dec.Outcome, dec.Wakes)
	}

	// Second consecutive failure fails the soak.
	now = t0.Add(3 * time.Minute)
	_, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeFailed || dec.FailedSignal != releasesoak.SignalServiceHealth {
		t.Fatalf("2nd consecutive failure: outcome=%s signal=%s, want failed/service_health", dec.Outcome, dec.FailedSignal)
	}
}

func TestRestartsAfterVerifiedRolloutFail(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t0 := baseTime()
	now := t0.Add(60 * time.Minute)
	src := newHealthyFakeSources(t0)
	baseline := standardBaseline(t0)
	state := releasesoak.NewState(t0, 60, src.proc)
	eval := &releasesoak.Evaluator{Now: func() time.Time { return now }}

	// An empty process reading (no error, empty BootID, zero StartedAt) is
	// missing data, never OK, so it blocks healthy completion.
	src.proc = releasesoak.ProcessReading{}
	missingState, dec := eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("empty process reading at soak end: outcome=%s, want soaking", dec.Outcome)
	}
	if ss := missingState.Signals[releasesoak.SignalRestarts]; ss == nil || ss.Status != releasesoak.StatusMissing {
		t.Fatalf("empty process reading signal state = %+v, want StatusMissing", ss)
	}

	now = t0.Add(5 * time.Minute)
	src.proc = releasesoak.ProcessReading{BootID: "boot-2", StartedAt: now}
	_, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeFailed || dec.FailedSignal != releasesoak.SignalRestarts {
		t.Fatalf("restart: outcome=%s signal=%s, want failed/restarts", dec.Outcome, dec.FailedSignal)
	}
}

func TestServerLogRateBorderlineAndFailure(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t0 := baseTime()
	now := t0
	src := newHealthyFakeSources(t0)
	baseline := standardBaseline(t0) // baseline 0.5/min; default allowance 1.0 -> limit 1.5/min
	state := releasesoak.NewState(t0, 60, src.proc)
	eval := &releasesoak.Evaluator{Now: func() time.Time { return now }}

	// 1.3/min is above 0.5 + 0.75*1.0 = 1.25 -> borderline.
	src.logRate = 1.3
	state, dec := eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking || !hasWake(dec.Wakes, releasesoak.WakeBorderline) {
		t.Fatalf("approaching log limit: outcome=%s wakes=%+v, want soaking+borderline", dec.Outcome, dec.Wakes)
	}

	// 1.6/min exceeds 1.5/min -> fail.
	now = t0.Add(1 * time.Minute)
	src.logRate = 1.6
	_, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeFailed || dec.FailedSignal != releasesoak.SignalServerLog {
		t.Fatalf("log rate breach: outcome=%s signal=%s, want failed/server_log", dec.Outcome, dec.FailedSignal)
	}
}

func TestWorkersAndSupervisorsGoneTenMinutesWithoutPlannedRestart(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t0 := baseTime()
	now := t0
	src := newHealthyFakeSources(t0)
	baseline := standardBaseline(t0)
	state := releasesoak.NewState(t0, 60, src.proc)
	eval := &releasesoak.Evaluator{Now: func() time.Time { return now }}

	// Planned restart does not fail even after 15 minutes.
	src.clients = releasesoak.ClientsReading{
		Live:           []string{"supervisor-1"},
		PlannedRestart: []string{"worker-1"},
	}
	state, _ = eval.Evaluate(ctx, state, baseline, src.Sources())
	now = t0.Add(15 * time.Minute)
	state, dec := eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("planned restart should not fail: outcome=%s (%s)", dec.Outcome, dec.Reason)
	}

	// Unplanned disappearance: starts at t=16m, borderline at t=21m, fails at t=26m.
	src.clients = releasesoak.ClientsReading{Live: []string{"supervisor-1"}}
	now = t0.Add(16 * time.Minute)
	state, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("t=16m outcome=%s, want soaking", dec.Outcome)
	}

	now = t0.Add(21 * time.Minute)
	state, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking || !hasWake(dec.Wakes, releasesoak.WakeBorderline) {
		t.Fatalf("t=21m expected borderline wake, got outcome=%s wakes=%+v", dec.Outcome, dec.Wakes)
	}

	now = t0.Add(26 * time.Minute)
	_, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeFailed || dec.FailedSignal != releasesoak.SignalWorkersSupervisors {
		t.Fatalf("t=26m outcome=%s signal=%s, want failed/workers_supervisors", dec.Outcome, dec.FailedSignal)
	}
}

func TestDrainsFailAtSoakEndWhenWorkableRepoMakesNoProgress(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t0 := baseTime()
	now := t0
	src := newHealthyFakeSources(t0)
	src.drains = []releasesoak.RepoDrainReading{
		{Repo: "tehomio/lotan", WorkableBeads: 3, BeadsClosed: 0, LeasesCompleted: 0},
	}
	baseline := standardBaseline(t0)
	state := releasesoak.NewState(t0, 60, src.proc)
	eval := &releasesoak.Evaluator{Now: func() time.Time { return now }}

	state, _ = eval.Evaluate(ctx, state, baseline, src.Sources())

	// At halfway, no progress yet triggers a borderline wake.
	now = t0.Add(30 * time.Minute)
	state, dec := eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking || !hasWake(dec.Wakes, releasesoak.WakeBorderline) {
		t.Fatalf("halfway stalled drain: outcome=%s wakes=%+v, want soaking+borderline", dec.Outcome, dec.Wakes)
	}

	// At soak end, zero progress fails the soak.
	now = t0.Add(60 * time.Minute)
	_, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeFailed || dec.FailedSignal != releasesoak.SignalDrains {
		t.Fatalf("end stalled drain: outcome=%s signal=%s, want failed/drains", dec.Outcome, dec.FailedSignal)
	}
}

func TestStuckWorkOverdueAcceptanceFailsEvenWhenServerHealthy(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t0 := baseTime()
	now := t0.Add(10 * time.Minute)
	src := newHealthyFakeSources(t0)
	src.logRate = 0
	src.stuck = releasesoak.StuckWorkReading{Stalled: 1, OverdueAcceptance: 1}
	baseline := standardBaseline(t0) // baseline OverdueAcceptance == 0
	state := releasesoak.NewState(t0, 60, src.proc)
	eval := &releasesoak.Evaluator{Now: func() time.Time { return now }}

	_, dec := eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeFailed || dec.FailedSignal != releasesoak.SignalStuckWork {
		t.Fatalf("overdue acceptance: outcome=%s signal=%s, want failed/stuck_work", dec.Outcome, dec.FailedSignal)
	}
}

func TestAlertsAndProbesSignals(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t0 := baseTime()
	now := t0.Add(5 * time.Minute)
	baseline := standardBaseline(t0)

	// Pre-existing alert is ignored; new alert fails.
	src := newHealthyFakeSources(t0)
	src.alerts = []releasesoak.AlertReading{{ID: "existing-alert"}}
	state := releasesoak.NewState(t0, 60, src.proc)
	eval := &releasesoak.Evaluator{Now: func() time.Time { return now }}

	state, dec := eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("pre-existing alert should not fail: outcome=%s (%s)", dec.Outcome, dec.Reason)
	}

	src.alerts = append(src.alerts, releasesoak.AlertReading{ID: "new-defect", Title: "500 spike"})
	_, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeFailed || dec.FailedSignal != releasesoak.SignalAlerts {
		t.Fatalf("new alert: outcome=%s signal=%s, want failed/alerts", dec.Outcome, dec.FailedSignal)
	}

	// Configured probe failure fails the soak after two consecutive failures.
	probeSrc := newHealthyFakeSources(t0)
	probeSrc.useProbes = true
	probeSrc.probes = []releasesoak.ProbeReading{
		{Name: "zaphon-smoke", OK: false, Detail: "HTTP 502"},
	}
	probeState := releasesoak.NewState(t0, 60, probeSrc.proc)
	probeState, dec = eval.Evaluate(ctx, probeState, baseline, probeSrc.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("1st failed probe: outcome=%s, want soaking (borderline)", dec.Outcome)
	}
	_, dec = eval.Evaluate(ctx, probeState, baseline, probeSrc.Sources())
	if dec.Outcome != releasesoak.OutcomeFailed || dec.FailedSignal != releasesoak.SignalProbes {
		t.Fatalf("2nd failed probe: outcome=%s signal=%s, want failed/probes", dec.Outcome, dec.FailedSignal)
	}

	// Empty probe readings are treated as missing data, never a silent pass.
	emptySrc := newHealthyFakeSources(t0)
	emptySrc.useProbes = true
	emptySrc.probes = nil
	emptyState := releasesoak.NewState(t0, 60, emptySrc.proc)
	emptyEval := &releasesoak.Evaluator{Now: func() time.Time { return t0.Add(60 * time.Minute) }}
	emptyState, dec = emptyEval.Evaluate(ctx, emptyState, baseline, emptySrc.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("empty probe readings at end: outcome=%s, want soaking (missing data never passes)", dec.Outcome)
	}
	if st := emptyState.Signals[releasesoak.SignalProbes]; st == nil || st.Status != releasesoak.StatusMissing {
		t.Fatalf("empty probe readings signal state = %+v, want missing", st)
	}
}

func TestProbesRequireTwoConsecutiveFailures(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t0 := baseTime()
	now := t0
	baseline := standardBaseline(t0)

	src := newHealthyFakeSources(t0)
	src.useProbes = true
	src.probes = []releasesoak.ProbeReading{
		{Name: "asherah", OK: false, Detail: "request timed out"},
	}
	state := releasesoak.NewState(t0, 60, src.proc)
	eval := &releasesoak.Evaluator{Now: func() time.Time { return now }}

	// 1st failure is borderline, not immediate failure.
	state, dec := eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("1st probe failure: outcome=%s, want soaking", dec.Outcome)
	}
	if st := state.Signals[releasesoak.SignalProbes]; st == nil || st.Status != releasesoak.StatusBorderline {
		t.Fatalf("1st probe failure signal = %+v, want borderline", st)
	}

	// A healthy sample resets the consecutive failure counter.
	now = t0.Add(time.Minute)
	src.probes = []releasesoak.ProbeReading{{Name: "asherah", OK: true, Detail: "HTTP 200"}}
	state, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("recovery sample: outcome=%s, want soaking", dec.Outcome)
	}

	// Another single failure is borderline again (counter was reset).
	now = t0.Add(2 * time.Minute)
	src.probes = []releasesoak.ProbeReading{{Name: "asherah", OK: false, Detail: "request timed out"}}
	state, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("single failure after recovery: outcome=%s, want soaking", dec.Outcome)
	}

	// 2nd consecutive failure fails the soak.
	now = t0.Add(3 * time.Minute)
	state, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeFailed || dec.FailedSignal != releasesoak.SignalProbes {
		t.Fatalf("2nd consecutive probe failure: outcome=%s signal=%s, want failed/probes", dec.Outcome, dec.FailedSignal)
	}
}

func TestUnreadableProbeDoesNotHideConsecutiveFailure(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t0 := baseTime()
	now := t0
	baseline := standardBaseline(t0)

	src := newHealthyFakeSources(t0)
	src.useProbes = true
	src.probes = []releasesoak.ProbeReading{{Name: "b-health", OK: false, Detail: "HTTP 503"}}
	src.probesErr = errors.New("probe a-smoke: forge 502")
	state := releasesoak.NewState(t0, 60, src.proc)
	eval := &releasesoak.Evaluator{Now: func() time.Time { return now }}

	// 1st sample: unreadable error + 1st failure -> soaking (borderline/missing), not failed yet.
	state, dec := eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("1st sample: outcome=%s, want soaking", dec.Outcome)
	}

	// 2nd consecutive failure of b-health must fail the soak even while a-smoke is still unreadable.
	now = t0.Add(time.Minute)
	_, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeFailed || dec.FailedSignal != releasesoak.SignalProbes {
		t.Fatalf("2nd sample with unreadable + failed probe: outcome=%s signal=%s, want failed/probes", dec.Outcome, dec.FailedSignal)
	}
}

func TestMissingDataNeverPassesExtendsAtTenMinutesAndEscalatesAtTwiceLength(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t0 := baseTime()
	now := t0
	src := newHealthyFakeSources(t0)
	baseline := standardBaseline(t0)
	state := releasesoak.NewState(t0, 60, src.proc)
	eval := &releasesoak.Evaluator{Now: func() time.Time { return now }}

	// Initial healthy sample.
	state, _ = eval.Evaluate(ctx, state, baseline, src.Sources())

	// Alerts reader becomes unreadable at t=5m (e.g. GitHub outage).
	src.alertsErr = errors.New("github 503")
	now = t0.Add(5 * time.Minute)
	state, dec := eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking || !state.EndAt.Equal(t0.Add(60*time.Minute)) {
		t.Fatalf("t=5m should not extend yet: outcome=%s endAt=%s", dec.Outcome, state.EndAt)
	}

	// At t=15m (10 minutes unreadable), EndAt extends by 10m to t=70m.
	now = t0.Add(15 * time.Minute)
	state, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("t=15m outcome=%s, want soaking", dec.Outcome)
	}
	if !state.EndAt.Equal(t0.Add(70 * time.Minute)) {
		t.Fatalf("t=15m EndAt=%s, want %s", state.EndAt, t0.Add(70*time.Minute))
	}

	// Recovery at t=20m: EndAt remains extended (70m) and soak passes at t=70m.
	src.alertsErr = nil
	now = t0.Add(20 * time.Minute)
	state, _ = eval.Evaluate(ctx, state, baseline, src.Sources())

	now = t0.Add(60 * time.Minute)
	state, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("t=60m should not pass before extended end: outcome=%s", dec.Outcome)
	}

	now = t0.Add(70 * time.Minute)
	_, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeHealthy {
		t.Fatalf("t=70m after recovery: outcome=%s (%s), want healthy", dec.Outcome, dec.Reason)
	}

	// Separate run: unreadable continuously through 2x planned length (120m) escalates.
	escState := releasesoak.NewState(t0, 60, src.proc)
	src.alertsErr = errors.New("outage")
	for m := 0; m <= 120; m += 10 {
		now = t0.Add(time.Duration(m) * time.Minute)
		escState, dec = eval.Evaluate(ctx, escState, baseline, src.Sources())
		if m < 120 && dec.Outcome != releasesoak.OutcomeSoaking {
			t.Fatalf("t=%dm outcome=%s, want soaking before 2x cap", m, dec.Outcome)
		}
	}
	if dec.Outcome != releasesoak.OutcomeEscalate {
		t.Fatalf("t=120m with missing data: outcome=%s, want escalate", dec.Outcome)
	}
}

func TestUnreadBaselineSignalNeverPassesExtendsAndEscalates(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	t0 := baseTime()
	src := newHealthyFakeSources(t0)
	src.clientsErr = errors.New("clients endpoint unavailable during baseline")

	baseline, errs := releasesoak.CaptureBaseline(ctx, src.Sources(), t0, releasesoak.DefaultBaselineWindow)
	if errs[releasesoak.SignalWorkersSupervisors] == nil {
		t.Fatalf("expected clients error during baseline capture")
	}

	raw, err := releasesoak.MarshalBaseline(baseline)
	if err != nil {
		t.Fatalf("MarshalBaseline: %v", err)
	}
	baseline, err = releasesoak.UnmarshalBaseline(raw)
	if err != nil {
		t.Fatalf("UnmarshalBaseline: %v", err)
	}

	// Clients are readable during the soak, but baseline had zero reads.
	src.clientsErr = nil
	now := t0
	state := releasesoak.NewState(t0, 60, src.proc)
	eval := &releasesoak.Evaluator{Now: func() time.Time { return now }}

	var dec releasesoak.Decision
	state, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking {
		t.Fatalf("t=0 outcome=%s, want soaking", dec.Outcome)
	}

	// At t=10m, unread baseline signal triggers the 10-minute missing-data extension.
	now = t0.Add(10 * time.Minute)
	state, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
	if dec.Outcome != releasesoak.OutcomeSoaking || !state.EndAt.Equal(t0.Add(70*time.Minute)) {
		t.Fatalf("t=10m expected extension to 70m: outcome=%s endAt=%s", dec.Outcome, state.EndAt)
	}

	// Stepping through the planned end and up to 2x planned length never passes,
	// then escalates at 120m.
	for m := 20; m <= 120; m += 10 {
		now = t0.Add(time.Duration(m) * time.Minute)
		state, dec = eval.Evaluate(ctx, state, baseline, src.Sources())
		if m < 120 && dec.Outcome != releasesoak.OutcomeSoaking {
			t.Fatalf("t=%dm outcome=%s, want soaking before 2x cap", m, dec.Outcome)
		}
	}
	if dec.Outcome != releasesoak.OutcomeEscalate {
		t.Fatalf("t=120m with unread baseline signal: outcome=%s, want escalate", dec.Outcome)
	}
}

func TestSupervisorExtendAndFailRules(t *testing.T) {
	t.Parallel()

	t0 := baseTime()
	state := releasesoak.NewState(t0, 60, releasesoak.ProcessReading{BootID: "b1"})

	// Empty reason or non-positive duration refused.
	if _, _, err := releasesoak.ApplyExtend(state, 15*time.Minute, "  ", "sup", t0); !errors.Is(err, releasesoak.ErrInvalidReason) {
		t.Fatalf("empty extend reason err = %v, want ErrInvalidReason", err)
	}
	if _, _, err := releasesoak.ApplyExtend(state, -5*time.Minute, "shorten", "sup", t0); !errors.Is(err, releasesoak.ErrInvalidExtension) {
		t.Fatalf("negative extend err = %v, want ErrInvalidExtension", err)
	}

	// Extend by 60m reaches the 2x cap (120m total).
	var dec releasesoak.Decision
	var err error
	state, dec, err = releasesoak.ApplyExtend(state, 60*time.Minute, "watch traffic peak", "sup-1", t0.Add(10*time.Minute))
	if err != nil {
		t.Fatalf("valid extend: %v", err)
	}
	if dec.Outcome != releasesoak.OutcomeSoaking || !state.EndAt.Equal(t0.Add(120*time.Minute)) {
		t.Fatalf("after 60m extend: outcome=%s endAt=%s", dec.Outcome, state.EndAt)
	}

	// Any further extension exceeds 2x planned length and is refused.
	if _, _, err := releasesoak.ApplyExtend(state, time.Minute, "more time", "sup-1", t0.Add(15*time.Minute)); !errors.Is(err, releasesoak.ErrExtendCapReached) {
		t.Fatalf("over-cap extend err = %v, want ErrExtendCapReached", err)
	}

	// Fail requires a reason; once failed, further actions are refused.
	if _, _, err := releasesoak.ApplyFail(state, "", "sup-1", t0.Add(20*time.Minute)); !errors.Is(err, releasesoak.ErrInvalidReason) {
		t.Fatalf("empty fail reason err = %v, want ErrInvalidReason", err)
	}
	state, dec, err = releasesoak.ApplyFail(state, "latency regression in dashboard", "sup-1", t0.Add(20*time.Minute))
	if err != nil {
		t.Fatalf("valid fail: %v", err)
	}
	if dec.Outcome != releasesoak.OutcomeFailed {
		t.Fatalf("fail outcome = %s, want failed", dec.Outcome)
	}
	if _, _, err := releasesoak.ApplyFail(state, "again", "sup-1", t0.Add(21*time.Minute)); !errors.Is(err, releasesoak.ErrSoakFinished) {
		t.Fatalf("second fail err = %v, want ErrSoakFinished", err)
	}
}

func TestEndOfSoakDoesNotPassWithPendingConsecutiveFailure(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	t.Run("probe first failure at soak end keeps soaking then fails on second failure", func(t *testing.T) {
		t0 := baseTime()
		now := t0
		src := newHealthyFakeSources(t0)
		src.useProbes = true
		src.probes = []releasesoak.ProbeReading{{Name: "asherah", OK: true, Detail: "HTTP 200"}}
		base := standardBaseline(t0)
		state := releasesoak.NewState(t0, 15, releasesoak.ProcessReading{BootID: "boot-1", StartedAt: t0})
		ev := &releasesoak.Evaluator{Config: releasesoak.Config{}, Now: func() time.Time { return now }}

		// Healthy sample midway through soak.
		now = t0.Add(5 * time.Minute)
		state, dec := ev.Evaluate(ctx, state, base, src.Sources())
		if dec.Outcome != releasesoak.OutcomeSoaking {
			t.Fatalf("mid-soak outcome = %s, want soaking", dec.Outcome)
		}

		// At EndAt (t0+15m), probe fails for the first time (1/2). Must NOT pass.
		src.probes = []releasesoak.ProbeReading{{Name: "asherah", OK: false, Detail: "HTTP 503"}}
		now = t0.Add(15 * time.Minute)
		state, dec = ev.Evaluate(ctx, state, base, src.Sources())
		if dec.Outcome != releasesoak.OutcomeSoaking {
			t.Fatalf("outcome on first probe failure at soak end = %s (%s), want soaking", dec.Outcome, dec.Reason)
		}

		// Confirming sample fails again (2/2) -> OutcomeFailed.
		now = t0.Add(16 * time.Minute)
		_, dec = ev.Evaluate(ctx, state, base, src.Sources())
		if dec.Outcome != releasesoak.OutcomeFailed || dec.FailedSignal != releasesoak.SignalProbes {
			t.Fatalf("outcome on second consecutive probe failure = %s (%s), want failed(probes)", dec.Outcome, dec.FailedSignal)
		}
	})

	t.Run("probe first failure at soak end requires two consecutive passes to recover", func(t *testing.T) {
		t0 := baseTime()
		now := t0
		src := newHealthyFakeSources(t0)
		src.useProbes = true
		src.probes = []releasesoak.ProbeReading{{Name: "asherah", OK: true, Detail: "HTTP 200"}}
		base := standardBaseline(t0)
		state := releasesoak.NewState(t0, 15, releasesoak.ProcessReading{BootID: "boot-1", StartedAt: t0})
		ev := &releasesoak.Evaluator{Config: releasesoak.Config{}, Now: func() time.Time { return now }}

		now = t0.Add(5 * time.Minute)
		state, _ = ev.Evaluate(ctx, state, base, src.Sources())
		src.probes = []releasesoak.ProbeReading{{Name: "asherah", OK: false, Detail: "HTTP 503"}}
		now = t0.Add(15 * time.Minute)
		state, dec := ev.Evaluate(ctx, state, base, src.Sources())
		if dec.Outcome != releasesoak.OutcomeSoaking {
			t.Fatalf("outcome on first probe failure at soak end = %s (%s), want soaking", dec.Outcome, dec.Reason)
		}

		// First pass after failure must still keep soaking (needs >= threshold consecutive passes).
		src.probes = []releasesoak.ProbeReading{{Name: "asherah", OK: true, Detail: "HTTP 200"}}
		now = t0.Add(16 * time.Minute)
		state, dec = ev.Evaluate(ctx, state, base, src.Sources())
		if dec.Outcome != releasesoak.OutcomeSoaking {
			t.Fatalf("outcome after only 1 pass following failure = %s (%s), want soaking", dec.Outcome, dec.Reason)
		}

		// Second consecutive pass completes recovery and allows soak to pass healthy.
		now = t0.Add(17 * time.Minute)
		_, dec = ev.Evaluate(ctx, state, base, src.Sources())
		if dec.Outcome != releasesoak.OutcomeHealthy {
			t.Fatalf("outcome after 2 consecutive passes = %s (%s), want healthy", dec.Outcome, dec.Reason)
		}
	})

	t.Run("alternating probe at soak end never passes healthy and escalates at MaxEndAt", func(t *testing.T) {
		t0 := baseTime()
		now := t0
		src := newHealthyFakeSources(t0)
		src.useProbes = true
		src.probes = []releasesoak.ProbeReading{{Name: "asherah", OK: true, Detail: "HTTP 200"}}
		base := standardBaseline(t0)
		state := releasesoak.NewState(t0, 15, releasesoak.ProcessReading{BootID: "boot-1", StartedAt: t0})
		ev := &releasesoak.Evaluator{Config: releasesoak.Config{}, Now: func() time.Time { return now }}

		now = t0.Add(5 * time.Minute)
		state, _ = ev.Evaluate(ctx, state, base, src.Sources())

		// Alternate fail, ok, fail, ok from EndAt (15m) through MaxEndAt (30m); 30m lands on ok.
		for m := 15; m <= 30; m++ {
			ok := m%2 == 0
			detail := "HTTP 503"
			if ok {
				detail = "HTTP 200"
			}
			src.probes = []releasesoak.ProbeReading{{Name: "asherah", OK: ok, Detail: detail}}
			now = t0.Add(time.Duration(m) * time.Minute)
			var dec releasesoak.Decision
			state, dec = ev.Evaluate(ctx, state, base, src.Sources())
			if m < 30 {
				if dec.Outcome != releasesoak.OutcomeSoaking {
					t.Fatalf("minute %d (ok=%v): outcome = %s (%s), want soaking", m, ok, dec.Outcome, dec.Reason)
				}
			} else if dec.Outcome != releasesoak.OutcomeEscalate {
				t.Fatalf("minute %d at MaxEndAt (ok=%v): outcome = %s (%s), want escalate", m, ok, dec.Outcome, dec.Reason)
			}
		}
	})

	t.Run("alternating service health at soak end never passes healthy and escalates at MaxEndAt", func(t *testing.T) {
		t0 := baseTime()
		now := t0
		src := newHealthyFakeSources(t0)
		base := standardBaseline(t0)
		state := releasesoak.NewState(t0, 15, releasesoak.ProcessReading{BootID: "boot-1", StartedAt: t0})
		ev := &releasesoak.Evaluator{Config: releasesoak.Config{}, Now: func() time.Time { return now }}

		now = t0.Add(5 * time.Minute)
		state, _ = ev.Evaluate(ctx, state, base, src.Sources())

		for m := 15; m <= 30; m++ {
			ok := m%2 == 0
			src.health = releasesoak.HealthReading{Healthy: ok, Detail: "flapping"}
			now = t0.Add(time.Duration(m) * time.Minute)
			var dec releasesoak.Decision
			state, dec = ev.Evaluate(ctx, state, base, src.Sources())
			if m < 30 {
				if dec.Outcome != releasesoak.OutcomeSoaking {
					t.Fatalf("minute %d (ok=%v): outcome = %s (%s), want soaking", m, ok, dec.Outcome, dec.Reason)
				}
			} else if dec.Outcome != releasesoak.OutcomeEscalate {
				t.Fatalf("minute %d at MaxEndAt (ok=%v): outcome = %s (%s), want escalate", m, ok, dec.Outcome, dec.Reason)
			}
		}
	})

	t.Run("service health first failure at soak end keeps soaking then fails on second failure", func(t *testing.T) {
		t0 := baseTime()
		now := t0
		src := newHealthyFakeSources(t0)
		base := standardBaseline(t0)
		state := releasesoak.NewState(t0, 15, releasesoak.ProcessReading{BootID: "boot-1", StartedAt: t0})
		ev := &releasesoak.Evaluator{Config: releasesoak.Config{}, Now: func() time.Time { return now }}

		now = t0.Add(5 * time.Minute)
		state, _ = ev.Evaluate(ctx, state, base, src.Sources())
		src.health = releasesoak.HealthReading{Healthy: false, Detail: "HTTP 503"}
		now = t0.Add(15 * time.Minute)
		state, dec := ev.Evaluate(ctx, state, base, src.Sources())
		if dec.Outcome != releasesoak.OutcomeSoaking {
			t.Fatalf("outcome on first health failure at soak end = %s (%s), want soaking", dec.Outcome, dec.Reason)
		}

		now = t0.Add(16 * time.Minute)
		_, dec = ev.Evaluate(ctx, state, base, src.Sources())
		if dec.Outcome != releasesoak.OutcomeFailed || dec.FailedSignal != releasesoak.SignalServiceHealth {
			t.Fatalf("outcome on second consecutive health failure = %s (%s), want failed(service_health)", dec.Outcome, dec.FailedSignal)
		}
	})

	t.Run("pending failure at MaxEndAt escalates instead of passing or soaking forever", func(t *testing.T) {
		t0 := baseTime()
		now := t0
		src := newHealthyFakeSources(t0)
		src.useProbes = true
		src.probes = []releasesoak.ProbeReading{{Name: "asherah", OK: true, Detail: "HTTP 200"}}
		base := standardBaseline(t0)
		state := releasesoak.NewState(t0, 15, releasesoak.ProcessReading{BootID: "boot-1", StartedAt: t0})
		ev := &releasesoak.Evaluator{Config: releasesoak.Config{}, Now: func() time.Time { return now }}

		now = t0.Add(5 * time.Minute)
		state, _ = ev.Evaluate(ctx, state, base, src.Sources())
		// At MaxEndAt (t0+30m), probe fails for the first time (1/2): cannot pass and cannot extend past MaxEndAt.
		src.probes = []releasesoak.ProbeReading{{Name: "asherah", OK: false, Detail: "HTTP 503"}}
		now = t0.Add(30 * time.Minute)
		_, dec := ev.Evaluate(ctx, state, base, src.Sources())
		if dec.Outcome != releasesoak.OutcomeEscalate {
			t.Fatalf("outcome with pending failure at MaxEndAt = %s (%s), want escalate", dec.Outcome, dec.Reason)
		}
	})
}

func TestMaxEndFirstUnreadableSampleGetsSecondLook(t *testing.T) {
	t.Parallel()

	setupMaxExtended := func(t *testing.T) (time.Time, *fakeSources, releasesoak.Baseline, releasesoak.State, *releasesoak.Evaluator) {
		t.Helper()
		t0 := baseTime()
		src := newHealthyFakeSources(t0)
		base := standardBaseline(t0)
		state := releasesoak.NewState(t0, 60, src.proc)
		var err error
		state, _, err = releasesoak.ApplyExtend(state, 60*time.Minute, "watch traffic", "sup-1", t0.Add(time.Minute))
		if err != nil {
			t.Fatalf("ApplyExtend: %v", err)
		}
		ev := &releasesoak.Evaluator{Now: func() time.Time { return t0 }}
		// Take one healthy sample earlier in the soak so every signal has EverRead=true.
		ev.Now = func() time.Time { return t0.Add(30 * time.Minute) }
		state, dec := ev.Evaluate(context.Background(), state, base, src.Sources())
		if dec.Outcome != releasesoak.OutcomeSoaking {
			t.Fatalf("mid-soak outcome = %s, want soaking", dec.Outcome)
		}
		return t0, src, base, state, ev
	}

	t.Run("recovers on second look and passes healthy", func(t *testing.T) {
		t.Parallel()
		t0, src, base, state, ev := setupMaxExtended(t)
		// First unreadable sample right at MaxEndAt (120m): must get a second look.
		src.logRateErr = errors.New("transient loki timeout")
		ev.Now = func() time.Time { return t0.Add(120 * time.Minute) }
		var dec releasesoak.Decision
		state, dec = ev.Evaluate(context.Background(), state, base, src.Sources())
		if dec.Outcome != releasesoak.OutcomeSoaking {
			t.Fatalf("at MaxEndAt first unreadable sample: outcome=%s (%s), want soaking for second look", dec.Outcome, dec.Reason)
		}
		// Next sample recovers: soak passes healthy.
		src.logRateErr = nil
		ev.Now = func() time.Time { return t0.Add(121 * time.Minute) }
		_, dec = ev.Evaluate(context.Background(), state, base, src.Sources())
		if dec.Outcome != releasesoak.OutcomeHealthy {
			t.Fatalf("after recovery on second look: outcome=%s (%s), want healthy", dec.Outcome, dec.Reason)
		}
	})

	t.Run("escalates when second look also fails", func(t *testing.T) {
		t.Parallel()
		t0, src, base, state, ev := setupMaxExtended(t)
		src.logRateErr = errors.New("loki down")
		ev.Now = func() time.Time { return t0.Add(120 * time.Minute) }
		var dec releasesoak.Decision
		state, dec = ev.Evaluate(context.Background(), state, base, src.Sources())
		if dec.Outcome != releasesoak.OutcomeSoaking {
			t.Fatalf("at MaxEndAt first unreadable sample: outcome=%s, want soaking for second look", dec.Outcome)
		}
		// Still unreadable on second look: escalates.
		ev.Now = func() time.Time { return t0.Add(121 * time.Minute) }
		_, dec = ev.Evaluate(context.Background(), state, base, src.Sources())
		if dec.Outcome != releasesoak.OutcomeEscalate {
			t.Fatalf("after failed second look: outcome=%s (%s), want escalate", dec.Outcome, dec.Reason)
		}
	})
}
