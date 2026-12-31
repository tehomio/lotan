package sessiontrace

import (
	"strconv"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

// gaugeCond is one run condition, applied to a journal as real events.
type gaugeCond struct {
	name      string
	state     string
	throttled bool
	apply     func(j *testJournal)
}

var (
	gaugeExhausted = gaugeCond{"exhausted", StateExhausted, false, func(j *testJournal) {
		j.add(events.RunExhausted, map[string]any{"reason": "out of rounds"})
	}}
	gaugeBlocked = gaugeCond{"blocked", StateBlocked, false, func(j *testJournal) {
		j.add(events.RunBlocked, map[string]any{"reason": "bead open"})
	}}
	gaugeInput = gaugeCond{"waiting_input", StateWaitingInput, false, func(j *testJournal) {
		j.add(events.InputRequested, map[string]any{"question_id": "q1", "question": "which?"})
	}}
	gaugeWedged = gaugeCond{"memory_wedged", StateMemoryWedged, false, func(j *testJournal) {
		j.add(events.RunMemoryWedged, map[string]any{"detail": "ceiling"})
	}}
	gaugeStalled = gaugeCond{"stalled", StateStalled, false, func(j *testJournal) {
		j.add(events.RunStalled, map[string]any{"reason": "silent"})
	}}
	gaugeThrottled = gaugeCond{"throttled", StateThrottled, true, func(j *testJournal) {}}
	gaugeWorking   = gaugeCond{"working", StateWorking, false, func(j *testJournal) {}}
)

// gaugeFor replays a fresh journal with the conditions applied and gauges it.
func gaugeFor(t *testing.T, conds ...gaugeCond) RunGauge {
	t.Helper()
	j := newTestJournal(t, "tevel-g1")
	j.claim(nil)
	throttled := false
	for _, c := range conds {
		c.apply(j)
		throttled = throttled || c.throttled
	}
	recs := j.records()
	run := model.Replay(j.runID, recs)
	return RunGaugeFor(run, recs, j.base.Add(time.Hour), throttled)
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Live run state precedence (R5)
func TestRunGaugeStatePrecedence(t *testing.T) {
	rows := []struct{ hi, lo gaugeCond }{
		{gaugeExhausted, gaugeBlocked},
		{gaugeBlocked, gaugeInput}, // the named row: blocked plus an unanswered question
		{gaugeInput, gaugeWedged},
		{gaugeWedged, gaugeStalled},
		{gaugeStalled, gaugeThrottled},
		{gaugeThrottled, gaugeWorking},
	}
	for _, r := range rows {
		t.Run(r.hi.name+">"+r.lo.name, func(t *testing.T) {
			// Fixture honesty: each condition alone yields its own state.
			if got := gaugeFor(t, r.hi).State; got != r.hi.state {
				t.Fatalf("%s alone = %q, want %q", r.hi.name, got, r.hi.state)
			}
			if got := gaugeFor(t, r.lo).State; got != r.lo.state {
				t.Fatalf("%s alone = %q, want %q", r.lo.name, got, r.lo.state)
			}
			// Both, in either journal order, give the higher.
			if got := gaugeFor(t, r.hi, r.lo).State; got != r.hi.state {
				t.Errorf("%s then %s = %q, want %q", r.hi.name, r.lo.name, got, r.hi.state)
			}
			if got := gaugeFor(t, r.lo, r.hi).State; got != r.hi.state {
				t.Errorf("%s then %s = %q, want %q", r.lo.name, r.hi.name, got, r.hi.state)
			}
		})
	}
}

func TestRunGaugePositionIsTheInvokingStepAfterAnEndReport(t *testing.T) {
	j := newTestJournal(t, "tevel-g2")
	j.claim(nil)
	j.phase("build.intake", "step=tevel-mol-s1 mol=tevel-mol-b1")
	j.phase("build.review-gate", "step=tevel-mol-s2 mol=tevel-mol-b1")
	j.phase("build.review-gate", "step=tevel-mol-s2 mol=tevel-mol-b1") // duplicate
	rev := j.phase("review-panel.scope", "step=tevel-mol-p1 mol=tevel-mol-ra parent=tevel-mol-s2")
	end := j.phase("review-panel.end", "step=tevel-mol-p2 mol=tevel-mol-ra outcome=done")
	recs := j.records()
	run := model.Replay(j.runID, recs)
	now := j.base.Add(time.Hour)

	// Fixture honesty: mid-panel the gauge is in the panel, so the end report is
	// what moves it back.
	mid := RunGaugeFor(run, recs[:rev], now, false)
	if mid.Workflow != "review-panel" || mid.Step != "scope" {
		t.Fatalf("mid-panel position = %s.%s, want review-panel.scope", mid.Workflow, mid.Step)
	}
	if recs[len(recs)-1].Seq != end {
		t.Fatalf("last record seq = %d, want the end report %d", recs[len(recs)-1].Seq, end)
	}

	g := RunGaugeFor(run, recs, now, false)
	if g.Workflow != "build" || g.Step != "review-gate" {
		t.Fatalf("position = %s.%s, want build.review-gate", g.Workflow, g.Step)
	}
	if g.Round != 1 {
		t.Errorf("round = %d, want 1", g.Round)
	}
	if g.Step == "end" {
		t.Errorf("gauge reports step end")
	}
}

func TestRunGaugeStepAgeAndIdle(t *testing.T) {
	j := newTestJournal(t, "tevel-g3")
	j.claim(nil)
	step := j.phase("build.intake", "step=tevel-mol-s1 mol=tevel-mol-b1")
	last := j.add(events.WorkerPhase, map[string]any{"phase": "heartbeat", "detail": ""})
	recs := j.records()
	run := model.Replay(j.runID, recs)
	now := j.base.Add(100 * time.Second)

	g := RunGaugeFor(run, recs, now, false)
	if want := now.Sub(j.at(step)).Seconds(); g.StepAge != want || want != 100-float64(step) {
		t.Errorf("StepAge = %v, want %v", g.StepAge, want)
	}
	if want := now.Sub(j.at(last)).Seconds(); g.Idle != want || want != 100-float64(last) {
		t.Errorf("Idle = %v, want %v", g.Idle, want)
	}

	run.LastWorkerEventTS = "not a timestamp"
	if g := RunGaugeFor(run, recs, now, false); g.Idle != 0 {
		t.Errorf("Idle with unparseable LastWorkerEventTS = %v, want 0", g.Idle)
	}
}

func TestRunGaugeEpicsComeFromTheOpeningRecord(t *testing.T) {
	j := newTestJournal(t, "tevel-g4")
	j.claim(map[string]any{"epic": "tevel-e1", "epic_root": "tevel-r1", "domain": "d"})
	recs := j.records()
	run := model.Replay(j.runID, recs)
	g := RunGaugeFor(run, recs, j.base.Add(time.Minute), false)
	if g.Epic != "tevel-e1" || g.EpicRoot != "tevel-r1" {
		t.Errorf("epics = %q/%q, want tevel-e1/tevel-r1", g.Epic, g.EpicRoot)
	}
	if g.Bead != run.BeadID || g.Bead == "" {
		t.Errorf("Bead = %q, want %q", g.Bead, run.BeadID)
	}

	k := newTestJournal(t, "tevel-g5")
	k.claim(map[string]any{"epic": "bad token!", "epic_root": "has space"})
	krecs := k.records()
	g = RunGaugeFor(model.Replay(k.runID, krecs), krecs, k.base.Add(time.Minute), false)
	if g.Epic != "" || g.EpicRoot != "" {
		t.Errorf("invalid tokens gave %q/%q, want empty", g.Epic, g.EpicRoot)
	}
}

func TestRunGaugeScopesToTheLatestSession(t *testing.T) {
	j := newTestJournal(t, "tevel-g6")
	j.claim(map[string]any{"epic": "tevel-old"})
	j.phase("build.intake", "step=tevel-mol-s1 mol=tevel-mol-b1")
	j.add(events.RunRevived, map[string]any{"epic": "tevel-new", "trace_id": testTraceHex})
	recs := j.records()
	g := RunGaugeFor(model.Replay(j.runID, recs), recs, j.base.Add(time.Minute), false)
	if g.Epic != "tevel-new" {
		t.Errorf("Epic = %q, want the latest opening's", g.Epic)
	}
	if g.Workflow != "" || g.Step != "" || g.StepAge != 0 {
		t.Errorf("position %s.%s age %v leaked from the previous session", g.Workflow, g.Step, g.StepAge)
	}
}

func TestRunGaugeWithoutATraceIdStillHasAPosition(t *testing.T) {
	j := newTestJournal(t, "tevel-g7")
	j.add(events.RunClaimed, map[string]any{"bead": j.runID}) // no trace_id
	j.phase("build.intake", "step=tevel-mol-s1 mol=tevel-mol-b1")
	recs := j.records()
	g := RunGaugeFor(model.Replay(j.runID, recs), recs, j.base.Add(time.Minute), false)
	if g.Workflow != "build" || g.Step != "intake" || g.Round != 1 {
		t.Errorf("position = %s.%s round %d, want build.intake round 1", g.Workflow, g.Step, g.Round)
	}
}

func TestGaugeCapTruncatedTreeHasNoPosition(t *testing.T) {
	gauge := func(n int) RunGauge {
		j := newTestJournal(t, "tevel-g1")
		j.claim(nil)
		for i := 0; i < n; i++ {
			j.add(events.WorkerPhase, map[string]any{"phase": []string{"build.a", "build.b"}[i%2], "detail": ""})
		}
		j.add(events.RunBlocked, map[string]any{"reason": "bead open"})
		recs := j.records()
		return RunGaugeFor(model.Replay(j.runID, recs), recs, j.base.Add(time.Hour), false)
	}
	if g := gauge(10); g.Workflow != "build" || g.Step != "b" || g.Round == 0 || g.StepAge == 0 {
		t.Fatalf("10 reports: %+v", g)
	}
	g := gauge(treeMaxSteps + 1)
	if g.Workflow != "" || g.Step != "" || g.Round != 0 || g.StepAge != 0 || g.State != StateBlocked {
		t.Fatalf("truncated: %+v", g)
	}
}

// A step report for a workflow the workflow cap dropped would, uncapped, have
// become the current step, so from it on no position is reported; before it the
// workflow-cap drop alone leaves the position exact.
func TestGaugeStepOfADroppedWorkflowHasNoPosition(t *testing.T) {
	j := newTestJournal(t, "tevel-g1")
	j.claim(nil)
	for i := range treeMaxWorkflows + 1 {
		j.phase("w.end", "mol=m"+strconv.Itoa(i))
	}
	j.phase("build.a", "")
	before := j.records()
	j.phase("w.a", "mol=m"+strconv.Itoa(treeMaxWorkflows))
	after := j.records()
	now := j.base.Add(time.Hour)
	if g := RunGaugeFor(model.Replay(j.runID, before), before, now, false); g.Workflow != "build" || g.Step != "a" {
		t.Fatalf("before the dropped workflow's step: position = %s.%s, want build.a", g.Workflow, g.Step)
	}
	if g := RunGaugeFor(model.Replay(j.runID, after), after, now, false); g.Workflow != "" || g.Step != "" || g.Round != 0 {
		t.Fatalf("after the dropped workflow's step: position = %s.%s round %d, want none", g.Workflow, g.Step, g.Round)
	}
}
