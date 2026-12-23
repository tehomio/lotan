package sessiontrace

import (
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/codes"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/telemetry"
)

// A clean reaped session with a still-open mol step: nothing is an error, and
// each disjunct of the "incomplete is allowed" rule is proven alone.
// @spec-ref: openspec/specs/lotan/observability/spec.md#Step and workflow span completion (R2)
func TestCleanSessionLastStepIsNotAnError(t *testing.T) {
	build := func(t *testing.T, exit int64, tail string) (*testJournal, Emission) {
		j := newTestJournal(t, foldRun)
		j.claim(nil)
		foldStarted(j, "s1")
		j.phase("build.implement", "step=tevel-mol-s1 mol=tevel-mol-b1")
		foldFinished(j, "s1", exit)
		j.add(tail, nil)
		return j, foldFinal(j, nil)
	}
	stepAndFlow := func(t *testing.T, j *testJournal, e Emission) (Span, Span) {
		return foldSpanByIdentity(t, e, telemetry.IdentityStep(j.recs[2].Seq)),
			foldSpanByIdentity(t, e, telemetry.IdentityWorkflow("tevel-mol-b1"))
	}

	t.Run("clean reaped", func(t *testing.T) {
		j, e := build(t, 0, events.RunReaped)
		step, flow := stepAndFlow(t, j, e)
		end := j.at(j.recs[len(j.recs)-1].Seq)
		for _, s := range []Span{step, flow} {
			if s.Status != codes.Ok || s.StatusDescription != "" || foldHasAttr(s.Attrs, telemetry.AttrSpanIncomplete) {
				t.Errorf("%s = %v %q %v", s.Name, s.Status, s.StatusDescription, foldAttrMap(s.Attrs))
			}
			if !s.End.Equal(end) {
				t.Errorf("%s ends %v, want run.reaped at %v", s.Name, s.End, end)
			}
		}
		pt := foldPoint1(t, e, telemetry.MetricRunStepDuration)
		if got := foldAttrMap(pt.Attrs)[string(telemetry.AttrOutcome)]; got != "ok" {
			t.Errorf("step duration outcome = %q, want ok", got)
		}
	})
	t.Run("run error makes the open spans incomplete", func(t *testing.T) {
		j, e := build(t, 1, events.RunReaped)
		step, flow := stepAndFlow(t, j, e)
		for _, s := range []Span{step, flow} {
			if s.Status != codes.Error || s.StatusDescription != statusIncomplete || !foldHasAttr(s.Attrs, telemetry.AttrSpanIncomplete) {
				t.Errorf("%s = %v %q", s.Name, s.Status, s.StatusDescription)
			}
		}
		pt := foldPoint1(t, e, telemetry.MetricRunStepDuration)
		if got := foldAttrMap(pt.Attrs)[string(telemetry.AttrOutcome)]; got != "incomplete" {
			t.Errorf("step duration outcome = %q, want incomplete", got)
		}
	})
	t.Run("release makes the open spans incomplete though the run is OK", func(t *testing.T) {
		j, e := build(t, 0, events.RunReleased)
		if run := foldSpanByIdentity(t, e, telemetry.IdentityRun); run.Status != codes.Ok {
			t.Fatalf("fixture: run status = %v, want OK", run.Status)
		}
		step, flow := stepAndFlow(t, j, e)
		for _, s := range []Span{step, flow} {
			if s.Status != codes.Error || !foldHasAttr(s.Attrs, telemetry.AttrSpanIncomplete) {
				t.Errorf("%s = %v", s.Name, s.Status)
			}
		}
	})
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#Run result (R2)
// @spec-ref: openspec/specs/lotan/observability/spec.md#Early exits report the workflow end (R9)
func TestRunResultTable(t *testing.T) {
	rows := []struct {
		name    string
		build   func(j *testJournal)
		want    string
		err     bool
		outcome string // Options.Outcome
	}{
		{"failed", func(j *testJournal) {
			j.add(events.WorkerFailed, map[string]any{"spawn": "s1"})
			j.add(events.RunReaped, nil)
		}, "failed", true, ""},
		{"released", func(j *testJournal) { j.add(events.RunReleased, nil) }, "released", false, ""},
		{"blocked", func(j *testJournal) {
			j.add(events.RunBlocked, map[string]any{"blocked_by": []any{"tevel-x1"}})
			foldFinished(j, "s1", 0)
		}, "blocked", false, ""},
		{"exhausted", func(j *testJournal) {
			j.add(events.RunExhausted, map[string]any{"reason": "out"})
			foldFinished(j, "s1", 0)
		}, "exhausted", false, ""},
		{"superseded", func(j *testJournal) {
			j.phase("build.end", "outcome=superseded")
			j.add(events.RunBeadClosed, nil)
			j.add(events.RunReaped, nil)
		}, "superseded", false, ""},
		{"landed", func(j *testJournal) {
			j.add(events.WorkerPR, nil)
			j.add(events.RunBeadClosed, nil)
			j.add(events.RunReaped, nil)
		}, "landed", false, ""},
		{"closed_without_pr", func(j *testJournal) {
			j.add(events.RunBeadClosed, nil)
			j.add(events.RunReaped, nil)
		}, "closed_without_pr", false, ""},
		{"abandoned", func(j *testJournal) { j.add(events.RunReaped, nil) }, "abandoned", false, ""},
		{"lost", func(j *testJournal) { j.add(events.RunLost, nil) }, "lost", true, OutcomeLost},
		{"failed before lost", func(j *testJournal) {
			j.add(events.WorkerFailed, map[string]any{"spawn": "s1"})
			j.add(events.RunLost, nil)
		}, "failed", true, OutcomeLost},
		{"lost then reaped", func(j *testJournal) {
			j.add(events.RunLost, nil)
			foldFinished(j, "s1", 0)
			j.add(events.RunReaped, nil)
		}, "abandoned", false, ""},
	}
	seen := map[string]bool{}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			j := newTestJournal(t, foldRun)
			j.claim(nil)
			foldStarted(j, "s1")
			r.build(j)
			e := foldFinal(j, func(o *Options) { o.Outcome = r.outcome })
			run := foldSpanByIdentity(t, e, telemetry.IdentityRun)
			a := foldAttrMap(run.Attrs)
			if a[string(telemetry.AttrRunResult)] != r.want || (run.Status == codes.Error) != r.err {
				t.Fatalf("run = %v result %q, want %q (error %v)", run.Status, a[string(telemetry.AttrRunResult)], r.want, r.err)
			}
			pt := foldPoint1(t, e, telemetry.MetricRunDuration)
			if got := foldAttrMap(pt.Attrs)[string(telemetry.AttrRunResult)]; got != r.want {
				t.Errorf("duration result = %q, want %q", got, r.want)
			}
			if want := seconds(run.Start, run.End); pt.Value != want || want <= 0 {
				t.Errorf("duration = %v, want %v (> 0)", pt.Value, want)
			}
			if r.want == "blocked" {
				var by []string
				for _, kv := range run.Attrs {
					if kv.Key == telemetry.AttrRunBlockedBy {
						by = kv.Value.AsStringSlice()
					}
				}
				if !slices.Equal(by, []string{"tevel-x1"}) {
					t.Errorf("blocked_by = %v", by)
				}
			}
		})
		seen[r.want] = true
	}
	if len(seen) != 9 {
		t.Fatalf("table covers %d results, want all nine", len(seen))
	}
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#A parked worker's exit ends its session (R1)
func TestParkedSessionEndsAtWorkerExit(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	j.add(events.RunWorktreeReady, nil)
	foldStarted(j, "s1")
	j.phase("build.implement", "step=tevel-mol-s1 mol=tevel-mol-b1")
	j.add(events.RunBlocked, map[string]any{"blocked_by": []any{"tevel-x1"}})
	parkSeq := foldFinished(j, "s1", 0)
	late := j.add(events.RunReleased, nil) // after the park: not the ending
	_ = late

	if !Parked(j.records()) {
		t.Fatal("Parked = false for a block followed by the worker's exit")
	}
	e := foldFinal(j, nil)
	park := j.at(parkSeq)
	if len(e.Spans) < 6 {
		t.Fatalf("fixture honesty: %v", foldSpanNames(e))
	}
	for _, s := range e.Spans {
		if !s.End.Equal(park) {
			// Spans that closed on their own milestone end earlier; none may end later.
			if s.End.After(park) {
				t.Errorf("%s ends %v, after the park at %v", s.Name, s.End, park)
			}
		}
	}
	run := foldSpanByIdentity(t, e, telemetry.IdentityRun)
	if !run.End.Equal(park) {
		t.Errorf("run ends %v, want %v", run.End, park)
	}
	if got := foldAttrMap(run.Attrs)[string(telemetry.AttrSessionOutcome)]; got != "parked" {
		t.Errorf("session outcome = %q", got)
	}
	if got := foldAttrMap(run.Attrs)[string(telemetry.AttrRunResult)]; got != "blocked" {
		t.Errorf("result = %q", got)
	}
	wait := foldSpansWithPrefix(e, "wait ")
	if len(wait) != 1 || wait[0].Status != codes.Ok || foldHasAttr(wait[0].Attrs, telemetry.AttrSpanIncomplete) || !wait[0].End.Equal(park) {
		t.Fatalf("blocked wait = %+v", wait)
	}
	// The open stage ends at the park too, but is incomplete.
	if s := foldSpanByIdentity(t, e, telemetry.IdentityStage("worktree_to_spawn")); s.Status != codes.Error {
		t.Errorf("stage opened before the park and never closed must stay incomplete, got %v", s.Status)
	}

	// A later revival opens a new session whose run span links the parked one.
	prevSpan := "00f067aa0ba902b7"
	j.add(events.RunRevived, map[string]any{
		"trace_id": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "prev_trace_id": testTraceHex, "prev_span_id": prevSpan,
	})
	j.add(events.RunReaped, nil)
	e2 := foldFinal(j, nil)
	if e2.TraceID.String() != "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" {
		t.Fatalf("second session trace = %s", e2.TraceID)
	}
	links := foldSpanByIdentity(t, e2, telemetry.IdentityRun).Links
	if len(links) != 1 || links[0].TraceID().String() != testTraceHex || links[0].SpanID().String() != prevSpan {
		t.Fatalf("revived run links = %v", links)
	}
	if Parked(j.records()) {
		t.Error("Parked leaked across the revival")
	}
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#Workflow end report closes the workflow (R2)
// @spec-ref: openspec/specs/lotan/observability/spec.md#Terminal steps report the workflow end (R9)
func TestWorkflowOutcomeFromEndReport(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	foldStarted(j, "s1")
	for _, c := range []struct{ wf, mol, outcome string }{
		{"wfa", "tevel-mol-a", "outcome=superseded"},
		{"wfb", "tevel-mol-b", ""},
		{"wfc", "tevel-mol-c", "outcome=wedged"}, // a token, but not a workflow outcome
	} {
		j.phase(c.wf+".work", "step=tevel-mol-"+c.wf+" mol="+c.mol)
		j.phase(c.wf+".end", "step=tevel-mol-e mol="+c.mol+" "+c.outcome)
	}
	j.phase("wfd.work", "step=tevel-mol-wfd mol=tevel-mol-d") // no end report
	foldFinished(j, "s1", 0)
	j.add(events.RunReaped, nil)
	e := foldFinal(j, nil)

	want := map[string]string{"wfa": "superseded", "wfb": "completed", "wfc": "completed", "wfd": "abandoned"}
	for wf, outcome := range want {
		var span Span
		for _, s := range foldSpansWithPrefix(e, "workflow ") {
			if s.Name == "workflow "+wf {
				span = s
			}
		}
		if got := foldAttrMap(span.Attrs)[string(telemetry.AttrWorkflowOutcome)]; got != outcome {
			t.Errorf("%s span outcome = %q, want %q", wf, got, outcome)
		}
		found := false
		for _, m := range foldPointsNamed(e, telemetry.MetricWorkflowDuration) {
			a := foldAttrMap(m.Attrs)
			if a[string(telemetry.AttrWorkflow)] == wf {
				found = true
				if a[string(telemetry.AttrOutcome)] != outcome {
					t.Errorf("%s duration outcome = %q, want %q", wf, a[string(telemetry.AttrOutcome)], outcome)
				}
			}
		}
		if !found {
			t.Errorf("no workflow duration point for %s", wf)
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#Step envelope spans (R2)
func TestThreeRoundsOfOneStepCountThreeAndTheirVerifierInvocations(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	foldStarted(j, "s1")
	var seqs []int64
	for i := range 3 {
		seqs = append(seqs, j.phase("build.verify", fmt.Sprintf("step=tevel-mol-v%d mol=tevel-mol-b1", i)))
	}
	sub := func(round any, arm, persona string, count any, step string) any {
		m := map[string]any{"workflow": "build", "step": step, "persona": persona}
		if round != nil {
			m["round"] = round
		}
		if arm != "" {
			m["arm"] = arm
		}
		if count != nil {
			m["count"] = count
		}
		return m
	}
	j.add(telemetry.WorkerUsageEvent, map[string]any{"spawn": "s1", "subagents": []any{
		sub(int64(1), "", "verifier", int64(2), "verify"),
		sub(int64(2), "", "verifier", int64(3), "verify"),
		sub(int64(3), "", "verifier", int64(4), "verify"),
		// None of these may reach a step span: other arm, a round no step has, no count.
		sub(int64(1), "pkg-a", "other", int64(100), "verify"),
		sub(int64(4), "", "other", int64(50), "verify"),
		sub(int64(2), "", "verifier", nil, "verify"),
		sub(nil, "", "other", int64(7), "verify"),
		sub(int64(1), "", "other", int64(9), "end"), // an end report is no step
	}})
	foldFinished(j, "s1", 0)
	j.add(events.RunReaped, nil)
	e := foldFinal(j, nil)

	for i, seq := range seqs {
		a := foldAttrMap(foldSpanByIdentity(t, e, telemetry.IdentityStep(seq)).Attrs)
		wantCalls := []string{"2", "3", "4"}[i]
		if a[string(telemetry.AttrStepRound)] != fmt.Sprint(i+1) || a[string(telemetry.AttrStepSubagentCalls)] != wantCalls {
			t.Errorf("round %d: round=%s calls=%s, want calls %s", i+1, a[string(telemetry.AttrStepRound)], a[string(telemetry.AttrStepSubagentCalls)], wantCalls)
		}
	}
	rounds := foldPoint1(t, e, telemetry.MetricRunStepRounds)
	if rounds.Value != 3 {
		t.Errorf("rounds = %v, want 3", rounds.Value)
	}
	got := map[string]float64{}
	for _, m := range foldPointsNamed(e, telemetry.MetricRunStepSubagents) {
		a := foldAttrMap(m.Attrs)
		got[a[string(telemetry.AttrGenAIAgentName)]] = m.Value
	}
	if len(got) != 2 || got["verifier"] != 9 || got["other"] != 157 {
		t.Errorf("subagents points = %v, want verifier 9 (2+3+4) and other 157, nothing for the end report", got)
	}
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#Step and worker spans are emitted at session end (R2)
func TestStepAndWorkerSpansWaitForFinal(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	j.add(events.RunWorktreeReady, nil)
	j.add(events.RunSpawned, nil)
	foldStarted(j, "s1")
	var after int64
	var steps []int64
	for i := range 3 {
		steps = append(steps, j.phase("build.verify", fmt.Sprintf("step=tevel-mol-v%d mol=tevel-mol-b1", i)))
		e := Fold(foldRun, j.records(), Options{Now: j.at(steps[i]), AfterSeq: after})
		after = e.Watermark
		for _, s := range e.Spans {
			if s.Name == "worker" || s.Name == "run" || strings.HasPrefix(s.Name, "step ") || strings.HasPrefix(s.Name, "workflow ") {
				t.Fatalf("incremental fold %d emitted %q", i, s.Name)
			}
		}
		if len(e.Metrics) != 0 {
			t.Fatalf("incremental fold %d emitted metrics", i)
		}
	}
	j.add(telemetry.WorkerUsageEvent, map[string]any{"spawn": "s1", "subagents": []any{
		map[string]any{"workflow": "build", "step": "verify", "round": int64(1), "count": int64(5)},
		map[string]any{"workflow": "build", "step": "verify", "round": int64(2), "count": int64(6)},
		map[string]any{"workflow": "build", "step": "verify", "round": int64(3), "count": int64(7)},
	}})
	foldFinished(j, "s1", 0)
	j.add(events.RunReaped, nil)
	e := Fold(foldRun, j.records(), Options{Now: j.at(1).Add(time.Hour), Final: true, AfterSeq: after})
	foldSpanByIdentity(t, e, telemetry.IdentityWorker("s1"))
	for i, seq := range steps {
		a := foldAttrMap(foldSpanByIdentity(t, e, telemetry.IdentityStep(seq)).Attrs)
		if a[string(telemetry.AttrStepSubagentCalls)] != fmt.Sprint(5+i) {
			t.Errorf("step %d calls = %s, want %d", i, a[string(telemetry.AttrStepSubagentCalls)], 5+i)
		}
	}
}

func TestPositionAfterEndReportIsTheInvokingStep(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.claim(map[string]any{"epic": "tevel-e1", "epic_root": "tevel-r1"})
	foldStarted(j, "s1")
	j.phase("build.review-gate", "step=tevel-mol-s2 mol=tevel-mol-b1")
	j.phase("review-panel.scope", "step=tevel-mol-p1 mol=tevel-mol-ra parent=tevel-mol-s2")
	j.phase("review-panel.end", "step=tevel-mol-p2 mol=tevel-mol-ra outcome=completed")
	j.add(events.InputRequested, map[string]any{"question_id": "q1"}) // a wait opened after the end report
	j.add(events.RunExhausted, map[string]any{"reason": "out"})       // no "at" at all
	recs := j.records()
	run := model.Replay(foldRun, recs)
	g := RunGaugeFor(run, recs, j.at(1).Add(time.Hour), false)
	if g.Workflow != "build" || g.Step != "review-gate" {
		t.Fatalf("gauge position = %s.%s", g.Workflow, g.Step)
	}
	j.add(events.RunResumed, nil)
	j.add(events.InputAnswered, map[string]any{"question_id": "q1"})
	foldFinished(j, "s1", 0)
	j.add(events.RunReaped, nil)
	e := foldFinal(j, nil)

	for _, name := range []string{telemetry.MetricRunWaitDuration, telemetry.MetricRunExhaustions} {
		pt := foldPoint1(t, e, name)
		a := foldAttrMap(pt.Attrs)
		if a[string(telemetry.AttrWorkflow)] != "build" || a[string(telemetry.AttrWorkflowStep)] != "review-gate" {
			t.Errorf("%s position = %v", name, a)
		}
	}
	for _, m := range e.Metrics {
		if foldAttrMap(m.Attrs)[string(telemetry.AttrWorkflowStep)] == "end" {
			t.Errorf("%s carries step end", m.Name)
		}
	}
}

// foldVector mirrors one entry of testdata/workflow-trees.json.
type foldVector struct {
	Name    string `json:"name"`
	Reports []struct {
		Phase  string `json:"phase"`
		Detail string `json:"detail"`
	} `json:"reports"`
	Spans []struct {
		Key    string         `json:"key"`
		Name   string         `json:"name"`
		Parent string         `json:"parent"`
		Start  int            `json:"start"`
		End    any            `json:"end"`
		Attrs  map[string]any `json:"attrs"`
	} `json:"spans"`
	Current []*string `json:"current"`
	Metrics []struct {
		Name  string            `json:"name"`
		Attrs map[string]string `json:"attrs"`
		Value float64           `json:"value"`
	} `json:"metrics"`
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#Step spans are keyed by phase and arm (R2)
// @spec-ref: openspec/specs/lotan/observability/spec.md#Step span end (R2)
func TestWorkflowTreeVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/workflow-trees.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Vectors []foldVector `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Vectors) < 7 {
		t.Fatalf("fixture has %d vectors, want >= 7", len(f.Vectors))
	}
	for _, v := range f.Vectors {
		t.Run(v.Name, func(t *testing.T) { foldCheckVector(t, v) })
	}
}

// foldVectorRun is one vector's reports journaled inside a single clean worker
// session and folded Final: the journal, the seq of each report and of the
// closing run.reaped, and the Emission.
type foldVectorRun struct {
	j      *testJournal
	seqOf  []int64
	endSeq int64
	e      Emission
}

// foldVectorSpan is a step or workflow span in the fixture's vocabulary.
type foldVectorSpan struct {
	Name, Parent, Start, End string
	Attrs                    map[string]string
}

// foldCheckVector folds v and checks its spans, current steps and metrics.
func foldCheckVector(t *testing.T, v foldVector) {
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	foldStarted(j, "s1")
	run := foldVectorRun{j: j, seqOf: make([]int64, len(v.Reports))}
	for i, r := range v.Reports {
		run.seqOf[i] = j.phase(r.Phase, r.Detail)
	}
	foldFinished(j, "s1", 0)
	run.endSeq = j.add(events.RunReaped, nil)
	run.e = foldFinal(j, func(o *Options) { o.Outcome = OutcomeReaped })

	want := foldVectorWantSpans(v)
	if len(want) == 0 {
		t.Fatal("vector expects no spans")
	}
	treeDiffSpans(t, "fold", run.gotSpans(t), want, func(g, w foldVectorSpan) bool {
		return fmt.Sprint(g) == fmt.Sprint(w)
	})

	// Current step after each report, via the same function the live gauge uses.
	recs := j.records()
	tr := treeBuild(treeReportsOf(recs, recordTimes(recs, time.Time{})))
	if len(v.Current) != len(v.Reports) {
		t.Fatalf("fixture current has %d entries for %d reports", len(v.Current), len(v.Reports))
	}
	treeCheckCurrent(t, v.Current, func(i int) string {
		if cur := tr.currentBefore(run.seqOf[i] + 1); cur >= 0 {
			return run.keyOf(telemetry.IdentityStep(tr.Steps[cur].Seq))
		}
		return "null"
	})

	// Metrics: rounds are compared by value, durations by point count.
	gotM := foldVectorGotMetrics(t, run.e)
	var wantM []string
	for _, m := range v.Metrics {
		wantM = append(wantM, fmt.Sprintf("%s %v = %v", m.Name, m.Attrs, m.Value))
	}
	slices.Sort(wantM)
	if !slices.Equal(gotM, wantM) {
		t.Errorf("metrics:\n got  %q\n want %q", gotM, wantM)
	}
}

// keyOf maps a span identity to the fixture's span key.
func (r foldVectorRun) keyOf(id string) string {
	if id == telemetry.IdentityWorker("s1") || id == telemetry.IdentityRun {
		return "worker"
	}
	for i, s := range r.seqOf {
		if id == telemetry.IdentityStep(s) {
			return fmt.Sprintf("step:%d", i)
		}
	}
	return id // workflow:<mol> is already the fixture's key
}

// timeKey maps a span time to the fixture's report index or "session_end".
func (r foldVectorRun) timeKey(t *testing.T, ts time.Time) string {
	if ts.Equal(r.j.at(r.endSeq)) {
		return "session_end"
	}
	for i, s := range r.seqOf {
		if ts.Equal(r.j.at(s)) {
			return fmt.Sprint(i)
		}
	}
	t.Fatalf("time %v is neither a report nor the session end", ts)
	return ""
}

// gotSpans is the folded step and workflow spans in the fixture vocabulary,
// keeping only the attributes the fixture pins.
func (r foldVectorRun) gotSpans(t *testing.T) map[string]foldVectorSpan {
	got := map[string]foldVectorSpan{}
	for _, s := range r.e.Spans {
		if !strings.HasPrefix(s.Name, "step ") && !strings.HasPrefix(s.Name, "workflow ") {
			continue
		}
		attrs := map[string]string{}
		for k, val := range foldAttrMap(s.Attrs) {
			switch k {
			case string(telemetry.AttrStepRound), string(telemetry.AttrStepArm),
				string(telemetry.AttrStepBead), string(telemetry.AttrWorkflowSteps):
				attrs[k] = val
			}
		}
		got[r.keyOf(s.Identity)] = foldVectorSpan{
			s.Name, r.keyOf(s.ParentIdentity), r.timeKey(t, s.Start), r.timeKey(t, s.End), attrs,
		}
	}
	return got
}

// foldVectorWantSpans is v's expected spans with numbers rendered as integers.
func foldVectorWantSpans(v foldVector) map[string]foldVectorSpan {
	want := map[string]foldVectorSpan{}
	for _, s := range v.Spans {
		end := fmt.Sprint(s.End)
		if fl, ok := s.End.(float64); ok {
			end = fmt.Sprint(int(fl))
		}
		attrs := map[string]string{}
		for k, val := range s.Attrs {
			if fl, ok := val.(float64); ok {
				val = int(fl)
			}
			attrs[k] = fmt.Sprint(val)
		}
		want[s.Key] = foldVectorSpan{s.Name, s.Parent, fmt.Sprint(s.Start), end, attrs}
	}
	return want
}

// foldVectorGotMetrics canonicalizes e's rounds points by value and its step
// and workflow duration points by count, sorted; every one must carry the
// scheduler origin.
func foldVectorGotMetrics(t *testing.T, e Emission) []string {
	var gotM []string
	counts := map[string]float64{}
	for _, m := range e.Metrics {
		switch m.Name {
		case telemetry.MetricRunStepRounds:
			if foldAttrMap(m.Attrs)[string(telemetry.AttrWorkflowOrigin)] != "scheduler" {
				t.Errorf("rounds point lacks the origin")
			}
			gotM = append(gotM, fmt.Sprintf("%s %v = %v", m.Name, foldVectorStrip(foldAttrMap(m.Attrs)), m.Value))
		case telemetry.MetricRunStepDuration, telemetry.MetricWorkflowDuration:
			if foldAttrMap(m.Attrs)[string(telemetry.AttrWorkflowOrigin)] != "scheduler" {
				t.Errorf("%s point lacks the origin", m.Name)
			}
			counts[fmt.Sprintf("%s %v", m.Name, foldVectorStrip(foldAttrMap(m.Attrs)))]++
		}
	}
	for k, n := range counts {
		gotM = append(gotM, fmt.Sprintf("%s = %v", k, n))
	}
	slices.Sort(gotM)
	return gotM
}

// foldVectorStrip drops the attributes the fixture does not pin: the origin and epic ids.
func foldVectorStrip(attrs map[string]string) map[string]string {
	out := map[string]string{}
	for k, val := range attrs {
		switch k {
		case string(telemetry.AttrWorkflowOrigin),
			string(telemetry.AttrEpicID), string(telemetry.AttrEpicRoot):
		default:
			out[k] = val
		}
	}
	return out
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#A revive ends the lost session (R1)
// @spec-ref: openspec/specs/lotan/observability/spec.md#Envelope spans are always closed (R2)
func TestLostSessionEndsAtItsLastRunLost(t *testing.T) {
	j := newTestJournal(t, foldRun)
	claim := j.claim(nil)
	j.add(events.RunWorktreeReady, nil)
	j.add(events.RunSpawned, nil)
	foldStarted(j, "s1")
	stepSeq := j.phase("build.implement", "step=tevel-s mol=tevel-m domain=agentic bead=tevel-b")
	stall := j.add(events.RunStalled, map[string]any{"reason": "quiet"})
	l1 := j.add(events.RunLost, map[string]any{"reason": "gone"})
	l2 := j.add(events.RunLost, map[string]any{"reason": "gone"})

	tClaim, tLast := j.at(claim), j.at(l2)
	now := tLast.Add(10 * time.Second)
	if j.at(l1).Equal(tLast) {
		t.Fatal("fixture: the two run.lost records share a timestamp")
	}
	e := Fold(j.runID, j.records(), Options{Now: now, Final: true, Outcome: OutcomeLost})

	run := foldSpanByIdentity(t, e, telemetry.IdentityRun)
	a := foldAttrMap(run.Attrs)
	if !run.End.Equal(tLast) || run.Status != codes.Error || run.StatusDescription != statusRunLost {
		t.Fatalf("run = end %v %v %q, want %v Error %q", run.End, run.Status, run.StatusDescription, tLast, statusRunLost)
	}
	if a[string(telemetry.AttrSessionOutcome)] != "lost" || a[string(telemetry.AttrRunResult)] != "lost" {
		t.Errorf("outcome/result = %q/%q, want lost/lost", a[string(telemetry.AttrSessionOutcome)], a[string(telemetry.AttrRunResult)])
	}
	if foldHasAttr(run.Attrs, telemetry.AttrSessionReleaseReason) {
		t.Error("a lost session carries a release_reason")
	}
	if a[string(telemetry.AttrRunIncidentsLost)] != "2" || a[string(telemetry.AttrRunIncidentsRevives)] != "0" {
		t.Errorf("incidents lost/revives = %q/%q, want 2/0", a[string(telemetry.AttrRunIncidentsLost)], a[string(telemetry.AttrRunIncidentsRevives)])
	}

	closed := []Span{
		foldSpanByIdentity(t, e, telemetry.IdentityStage("agent_to_pr")),
		foldSpanByIdentity(t, e, telemetry.IdentityWorker("s1")),
		foldSpanByIdentity(t, e, telemetry.IdentityStep(stepSeq)),
		foldSpanByIdentity(t, e, telemetry.IdentityWorkflow("tevel-m")),
		foldSpanByIdentity(t, e, telemetry.IdentityWait("stalled", stall)),
	}
	if w := foldSpansWithPrefix(e, "wait stalled"); len(w) != 1 {
		t.Fatalf("want one wait stalled span, got %v", foldSpanNames(e))
	}
	for _, s := range closed {
		if !s.End.Equal(tLast) || s.Status != codes.Error || !foldHasAttr(s.Attrs, telemetry.AttrSpanIncomplete) {
			t.Errorf("%s = end %v %v incomplete=%v, want %v Error incomplete", s.Name, s.End, s.Status,
				foldHasAttr(s.Attrs, telemetry.AttrSpanIncomplete), tLast)
		}
	}
	if got := foldAttrMap(foldPoint1(t, e, telemetry.MetricRunStepDuration).Attrs)[string(telemetry.AttrOutcome)]; got != "incomplete" {
		t.Errorf("step duration outcome = %q, want incomplete", got)
	}
	pt := foldPoint1(t, e, telemetry.MetricRunDuration)
	if got := foldAttrMap(pt.Attrs)[string(telemetry.AttrRunResult)]; got != "lost" {
		t.Errorf("duration result = %q, want lost", got)
	}
	if want := seconds(tClaim, tLast); pt.Value != want {
		t.Errorf("duration = %v, want %v", pt.Value, want)
	}

	t.Run("without the outcome the session is not lost", func(t *testing.T) {
		c := Fold(j.runID, j.records(), Options{Now: now, Final: true})
		run := foldSpanByIdentity(t, c, telemetry.IdentityRun)
		if run.Status != codes.Ok || !run.End.Equal(now) || run.End.Equal(tLast) {
			t.Errorf("control run = %v end %v, want Ok at %v", run.Status, run.End, now)
		}
		if foldAttrMap(run.Attrs)[string(telemetry.AttrRunResult)] == "lost" || foldHasAttr(run.Attrs, telemetry.AttrSessionOutcome) {
			t.Errorf("control carries lost: %v", foldAttrMap(run.Attrs))
		}
	})
}

// @spec-ref: openspec/specs/lotan/observability/spec.md#A lost run that is not revived ends as before (R1)
func TestLostOutcomeKeepsAnEarlierEnding(t *testing.T) {
	t.Run("parked", func(t *testing.T) {
		j := newTestJournal(t, foldRun)
		j.claim(nil)
		foldStarted(j, "s1")
		j.add(events.RunBlocked, map[string]any{"blocked_by": []any{"tevel-x1"}})
		fin := foldFinished(j, "s1", 0)
		j.add(events.RunLost, nil)
		now := j.at(1).Add(time.Hour)

		lost := Fold(j.runID, j.records(), Options{Now: now, Final: true, Outcome: OutcomeLost})
		parked := Fold(j.runID, j.records(), Options{Now: now, Final: true, Outcome: OutcomeParked})
		run := foldSpanByIdentity(t, lost, telemetry.IdentityRun)
		a := foldAttrMap(run.Attrs)
		if a[string(telemetry.AttrSessionOutcome)] != "parked" || run.Status != codes.Ok || a[string(telemetry.AttrRunResult)] != "blocked" || !run.End.Equal(j.at(fin)) {
			t.Fatalf("run = %v end %v %v", run.Status, run.End, a)
		}
		w := foldSpansWithPrefix(lost, "wait blocked")
		if len(w) != 1 || !w[0].End.Equal(j.at(fin)) || w[0].Status != codes.Ok || foldHasAttr(w[0].Attrs, telemetry.AttrSpanIncomplete) {
			t.Fatalf("blocked wait = %+v", w)
		}
		if !reflect.DeepEqual(lost, parked) {
			t.Errorf("lost fold differs from the parked fold:\n%v\n%v", foldSpanNames(lost), foldSpanNames(parked))
		}
	})
	t.Run("no run.lost", func(t *testing.T) {
		j := newTestJournal(t, foldRun)
		j.claim(nil)
		foldStarted(j, "s1")
		now := j.at(1).Add(time.Hour)
		e := Fold(j.runID, j.records(), Options{Now: now, Final: true, Outcome: OutcomeLost})
		run := foldSpanByIdentity(t, e, telemetry.IdentityRun)
		a := foldAttrMap(run.Attrs)
		if !run.End.Equal(now) || a[string(telemetry.AttrSessionOutcome)] != "lost" ||
			run.Status != codes.Error || run.StatusDescription != statusRunLost || a[string(telemetry.AttrRunResult)] != "lost" {
			t.Fatalf("run = end %v %v %q %v", run.End, run.Status, run.StatusDescription, a)
		}
	})
}

// A Final lost fold cuts the session at its last run.lost, but a stage or wait
// span an earlier incremental fold already exported closed (by a record past
// that run.lost, at or below the watermark) is not emitted a second time as an
// incomplete ERROR span ending at the run.lost.
func TestLostFinalFoldDoesNotReEmitSpansExportedPastTheRunLost(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	j.add(events.RunWorktreeReady, nil)
	j.add(events.RunSpawned, nil)
	blocked := j.add(events.RunBlocked, map[string]any{"reason": "x"})
	lost := j.add(events.RunLost, map[string]any{"reason": "gone"})
	started := foldStarted(j, "s1")
	unblocked := j.add(events.RunUnblocked, nil)

	stageID := telemetry.IdentityStage("spawn_to_agent")
	waitID := telemetry.IdentityWait("blocked", blocked)
	tLost := j.at(lost)
	now := j.at(unblocked).Add(time.Minute)

	inc := Fold(j.runID, j.records(), Options{Now: now, AfterSeq: 0})
	stage := foldSpanByIdentity(t, inc, stageID)
	if stage.Status != codes.Ok || !stage.End.Equal(j.at(started)) {
		t.Fatalf("incremental stage = %v end %v, want Ok at %v", stage.Status, stage.End, j.at(started))
	}
	if wait := foldSpanByIdentity(t, inc, waitID); wait.Status != codes.Ok {
		t.Fatalf("incremental wait = %v, want Ok", wait.Status)
	}

	t.Run("watermark past the closers", func(t *testing.T) {
		final := Fold(j.runID, j.records(), Options{Now: now.Add(time.Minute), Final: true, Outcome: OutcomeLost, AfterSeq: inc.Watermark})
		for _, s := range final.Spans {
			if s.Identity == stageID || s.Identity == waitID {
				t.Errorf("re-emitted %s (%v, end %v)", s.Name, s.Status, s.End)
			}
			if s.End.After(tLost) {
				t.Errorf("%s ends %v, after the run.lost %v", s.Name, s.End, tLost)
			}
		}
		run := foldSpanByIdentity(t, final, telemetry.IdentityRun)
		if !run.End.Equal(tLost) || run.Status != codes.Error || run.StatusDescription != statusRunLost {
			t.Errorf("run = end %v %v %q, want %v Error %q", run.End, run.Status, run.StatusDescription, tLost, statusRunLost)
		}
		if got := foldAttrMap(run.Attrs)[string(telemetry.AttrSessionOutcome)]; got != "lost" {
			t.Errorf("outcome = %q, want lost", got)
		}
		if got := len(foldPointsNamed(final, telemetry.MetricRunWaitDuration)); got != 1 {
			t.Errorf("wait duration points = %d, want 1", got)
		}
	})

	t.Run("watermark at the run.lost", func(t *testing.T) {
		final := Fold(j.runID, j.records(), Options{Now: now.Add(time.Minute), Final: true, Outcome: OutcomeLost, AfterSeq: lost})
		for _, id := range []string{stageID, waitID} {
			s := foldSpanByIdentity(t, final, id)
			if !s.End.Equal(tLost) || s.Status != codes.Error || !foldHasAttr(s.Attrs, telemetry.AttrSpanIncomplete) {
				t.Errorf("%s = end %v %v incomplete=%v, want %v Error incomplete", s.Name, s.End, s.Status,
					foldHasAttr(s.Attrs, telemetry.AttrSpanIncomplete), tLost)
			}
		}
		if got := len(foldPointsNamed(final, telemetry.MetricRunWaitDuration)); got != 1 {
			t.Errorf("wait duration points = %d, want 1", got)
		}
	})
}

func TestFoldImmediateDuplicateRound(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	foldStarted(j, "s1")
	first := j.phase("build.verify", "step=s1 mol=m1")
	usage := func(count int64) {
		j.add(telemetry.WorkerUsageEvent, map[string]any{"spawn": "s1", "subagents": []any{map[string]any{"workflow": "build", "step": "verify", "round": int64(1), "persona": "verifier", "count": count}}})
	}
	usage(2)
	j.phase("build.verify", "step=s1 mol=m1")
	usage(3)
	end := j.phase("build.end", "mol=m1")
	foldFinished(j, "s1", 0)
	j.add(events.RunReaped, nil)
	e := foldFinal(j, nil)
	spans := foldSpansWithPrefix(e, "step build.verify")
	if len(spans) != 1 {
		t.Fatalf("verify spans = %d, want 1", len(spans))
	}
	s := spans[0]
	a := foldAttrMap(s.Attrs)
	if !s.Start.Equal(j.at(first)) || !s.End.Equal(j.at(end)) || a[string(telemetry.AttrStepRound)] != "1" || a[string(telemetry.AttrStepSubagentCalls)] != "5" {
		t.Errorf("span timing/attrs = %v %v %v", s.Start, s.End, a)
	}
	if got := foldPoint1(t, e, telemetry.MetricRunStepRounds).Value; got != 1 {
		t.Errorf("rounds = %v, want 1", got)
	}
}

func TestFoldDistinctReportsOpenRounds(t *testing.T) {
	cases := []struct {
		name, phase, detail, middle string
		want                        int
	}{
		{"different bead", "build.verify", "step=s2 mol=m1", "", 2},
		{"different arm", "build.verify", "step=s1 mol=m1 arm=a", "", 2},
		{"different phase", "build.check", "step=s1 mol=m1", "", 2},
		{"intervening report", "build.verify", "step=s1 mol=m1", "build.check", 3},
		{"intervening invalid report", "build.verify", "step=s1 mol=m1", "invalid", 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			j := newTestJournal(t, foldRun)
			j.claim(nil)
			foldStarted(j, "s1")
			j.phase("build.verify", "step=s1 mol=m1")
			if tc.middle != "" {
				j.phase(tc.middle, "step=s2 mol=m1")
			}
			j.phase(tc.phase, tc.detail)
			j.phase("build.end", "mol=m1")
			foldFinished(j, "s1", 0)
			j.add(events.RunReaped, nil)
			e := foldFinal(j, nil)
			spans := foldSpansWithPrefix(e, "step build.")
			if len(spans) != tc.want {
				t.Errorf("spans = %d, want %d", len(spans), tc.want)
			}
		})
	}
}
