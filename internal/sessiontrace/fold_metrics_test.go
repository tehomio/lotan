package sessiontrace

import (
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Metrics carry no session identifiers (R5)
func TestAggregateMetricsCarryNoBeadId(t *testing.T) {
	j := foldRich(t, map[string]any{"epic": "tevel-e1", "epic_root": "tevel-r1"})
	j.add(events.RunExhausted, nil) // an exhaustion point too (after the reap: ignored by the session)
	e := foldFinal(j, nil)

	names := map[string]bool{}
	for _, m := range e.Metrics {
		names[m.Name] = true
		for _, kv := range m.Attrs {
			switch kv.Key {
			case telemetry.AttrBeadID, telemetry.AttrRunID:
				t.Errorf("%s carries %s", m.Name, kv.Key)
			}
			if v := kv.Value.String(); v == foldRun || v == testTraceHex {
				t.Errorf("%s attribute %s = %q is a run or trace id", m.Name, kv.Key, v)
			}
		}
	}
	// Fixture honesty: the families that could leak an id are all present.
	for _, n := range []string{
		telemetry.MetricRunStepDuration, telemetry.MetricRunStepRounds, telemetry.MetricWorkflowDuration,
		telemetry.MetricRunStepSubagents, telemetry.MetricRunWaitDuration, telemetry.MetricRunDuration,
	} {
		if !names[n] {
			t.Errorf("fixture produced no %s point", n)
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Scheduler aggregate metrics (R5)
func TestExhaustionStepFromAtOrCurrentPosition(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	foldStarted(j, "s1")
	j.add(events.RunExhausted, map[string]any{"at": "build.verify"}) // 1: no step yet, but "at" names one
	j.phase("build.implement", "step=tevel-mol-s1 mol=tevel-mol-b1")
	j.add(events.RunExhausted, map[string]any{"at": "review-panel.scope"}) // 2: "at" beats the current step
	j.add(events.RunExhausted, map[string]any{"at": "build.end"})          // 3: an end report is no position
	j.add(events.RunExhausted, map[string]any{"at": "not a phase"})        // 4: no grammar match
	j.add(events.RunExhausted, nil)                                        // 5: no "at"
	j.add(events.RunResumed, nil)
	foldFinished(j, "s1", 0)
	j.add(events.RunReaped, nil)
	e := foldFinal(j, nil)

	got := []string{}
	for _, p := range foldPointsNamed(e, telemetry.MetricRunExhaustions) {
		a := foldAttrMap(p.Attrs)
		got = append(got, a[string(telemetry.AttrWorkflow)]+"."+a[string(telemetry.AttrWorkflowStep)])
		if p.Value != 1 {
			t.Errorf("exhaustion value = %v", p.Value)
		}
	}
	want := []string{"build.verify", "review-panel.scope", "build.implement", "build.implement", "build.implement"}
	if !slices.Equal(got, want) {
		t.Fatalf("exhaustion positions = %v, want %v", got, want)
	}

	// With no step at all and no usable "at", the point carries neither key.
	k := newTestJournal(t, foldRun)
	k.claim(nil)
	foldStarted(k, "s1")
	k.add(events.RunExhausted, nil)
	k.add(events.RunResumed, nil)
	foldFinished(k, "s1", 0)
	k.add(events.RunReaped, nil)
	p := foldPoint1(t, foldFinal(k, nil), telemetry.MetricRunExhaustions)
	if foldHasAttr(p.Attrs, telemetry.AttrWorkflow) || foldHasAttr(p.Attrs, telemetry.AttrWorkflowStep) {
		t.Fatalf("positionless exhaustion carries %v", foldAttrMap(p.Attrs))
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Scheduler aggregate metrics (R5)
func TestWaitAndStepDurationMetrics(t *testing.T) {
	build := func(t *testing.T, tail string) (*testJournal, Emission) {
		j := newTestJournal(t, foldRun)
		j.claim(nil)
		foldStarted(j, "s1")
		j.add(events.InputRequested, map[string]any{"question_id": "q0"}) // before any step
		j.add(events.InputAnswered, map[string]any{"question_id": "q0"})
		j.phase("build.implement", "step=tevel-mol-s1 mol=tevel-mol-b1")
		j.add(events.InputRequested, map[string]any{"question_id": "q1"})
		j.add(events.InputAnswered, map[string]any{"question_id": "q1"})
		j.phase("build.verify", "step=tevel-mol-s2 mol=tevel-mol-b1")
		foldFinished(j, "s1", 0)
		j.add(tail, nil)
		// AfterSeq past every wait: waits are not re-emitted as spans, but their
		// durations are still counted.
		return j, foldFinal(j, func(o *Options) { o.AfterSeq = 1000 })
	}

	j, e := build(t, events.RunReaped)
	waits := foldPointsNamed(e, telemetry.MetricRunWaitDuration)
	if len(waits) != 2 || len(foldSpansWithPrefix(e, "wait ")) != 0 {
		t.Fatalf("waits = %d points, %d spans", len(waits), len(foldSpansWithPrefix(e, "wait ")))
	}
	first, second := foldAttrMap(waits[0].Attrs), foldAttrMap(waits[1].Attrs)
	if first[string(telemetry.AttrWaitKind)] != "input" || foldHasAttr(waits[0].Attrs, telemetry.AttrWorkflow) ||
		foldHasAttr(waits[0].Attrs, telemetry.AttrWorkflowStep) {
		t.Errorf("wait before any step = %v", first)
	}
	if second[string(telemetry.AttrWorkflow)] != "build" || second[string(telemetry.AttrWorkflowStep)] != "implement" {
		t.Errorf("wait inside build.implement = %v", second)
	}
	if waits[0].Value != 1 || waits[1].Value != 1 { // answered one second after being asked
		t.Errorf("wait durations = %v, %v", waits[0].Value, waits[1].Value)
	}
	outcomes := func(e Emission) []string {
		var out []string
		for _, p := range foldPointsNamed(e, telemetry.MetricRunStepDuration) {
			out = append(out, foldAttrMap(p.Attrs)[string(telemetry.AttrOutcome)])
		}
		return out
	}
	if got := outcomes(e); !slices.Equal(got, []string{"ok", "ok"}) {
		t.Errorf("clean outcomes = %v", got)
	}
	// build.implement ran from its report to the next one (build.verify).
	impl := foldPointsNamed(e, telemetry.MetricRunStepDuration)[0]
	if want := seconds(j.at(j.recs[4].Seq), j.at(j.recs[7].Seq)); impl.Value != want || want != 3 {
		t.Errorf("step duration = %v, want %v (= 3)", impl.Value, want)
	}

	_, released := build(t, events.RunReleased)
	if got := outcomes(released); !slices.Equal(got, []string{"ok", "incomplete"}) {
		t.Errorf("released outcomes = %v, want only the open step incomplete", got)
	}
}

// foldCollected is one exported series or point: its metric name and attribute keys.
type foldCollected struct {
	name string
	keys []string
}

func foldCollect(t *testing.T, rec *telemetrytest.Recorder) []foldCollected {
	t.Helper()
	var out []foldCollected
	add := func(name string, set attribute.Set) {
		var keys []string
		for _, kv := range set.ToSlice() {
			keys = append(keys, string(kv.Key))
		}
		sort.Strings(keys)
		out = append(out, foldCollected{name, keys})
	}
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Gauge[int64]:
				for _, p := range d.DataPoints {
					add(m.Name, p.Attributes)
				}
			case metricdata.Gauge[float64]:
				for _, p := range d.DataPoints {
					add(m.Name, p.Attributes)
				}
			case metricdata.Histogram[float64]:
				for _, p := range d.DataPoints {
					add(m.Name, p.Attributes)
				}
			case metricdata.Histogram[int64]:
				for _, p := range d.DataPoints {
					add(m.Name, p.Attributes)
				}
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					add(m.Name, p.Attributes)
				}
			}
		}
	}
	return out
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Scheduler metric attribute keys (R5)
func TestSchedulerMetricAttributeKeysAreNamespaced(t *testing.T) {
	for _, c := range []struct {
		name  string
		claim map[string]any
		epics bool
	}{
		{"with epics", map[string]any{"epic": "tevel-e1", "epic_root": "tevel-r1"}, true},
		{"without epics", nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := telemetrytest.Install(t) // mutates telemetry.Current: never parallel
			foldEmitEverySeries(t, rec, c.claim)
			want := foldNamespacedWant(c.epics)
			seen := map[string]bool{}
			for _, s := range foldCollect(t, rec) {
				w, listed := want[s.name]
				if !listed {
					continue // e.g. memory pressure, candidates, subagents and wait series: not in this contract list
				}
				seen[s.name] = true
				if !reflect.DeepEqual(s.keys, w) {
					t.Errorf("%s keys = %v, want exactly %v", s.name, s.keys, w)
				}
				foldAssertNoForbiddenKeys(t, s.name, s.keys)
			}
			for n := range want {
				if !seen[n] {
					t.Errorf("no series or point exported for %s", n)
				}
			}
		})
	}
}

// foldVersionKey is the service version key every live series carries.
const foldVersionKey = "lotan.version"

// foldEmitEverySeries drives every live gauge from a rich journal claimed with
// claim, then emits that journal's Final fold and a closed focus through rec.
func foldEmitEverySeries(t *testing.T, rec *telemetrytest.Recorder, claim map[string]any) {
	t.Helper()
	j := foldRich(t, claim)
	recs := j.records()
	now := j.at(1).Add(time.Hour)

	live := NewLive(rec.Providers.Meter())
	g := RunGaugeFor(model.Replay(foldRun, recs[:len(recs)-1]), recs[:len(recs)-1], now, false)
	g.Domain = "agentic"
	if g.Workflow == "" || g.Step == "" {
		t.Fatalf("fixture honesty: gauge has no position: %+v", g)
	}
	live.SetRuns("agentic", []RunGauge{g})
	avail, total, some, full := 1.0, 2.0, 3.0, 4.0
	live.SetHost(HostSample{AvailableMB: &avail, TotalMB: &total, SomeAvg10: &some, FullAvg10: &full})
	live.SetUsageSeries([]UsageSeries{{Account: "anthropic", Window: "five_hour", Ratio: 0.5}})
	live.SetFocuses([]FocusSample{{Epic: "tevel-e1", Since: now}})

	Emit(t.Context(), rec.Providers, foldFinal(j, nil))
	fj := newTestJournal(t, config.SchedulerRunID)
	fj.add(events.FocusSet, focusSetData("tevel-e1"))
	cl := fj.add(events.FocusCleared, map[string]any{"kind": "drained"})
	fe, ok := closedBy(FoldFocus(fj.records(), now), cl)
	if !ok {
		t.Fatal("no focus emission")
	}
	Emit(t.Context(), rec.Providers, fe)
}

// foldNamespacedWant is the exact, sorted attribute key set of each contract
// series; the aggregate points and run.active carry the epic ids when epics.
func foldNamespacedWant(epics bool) map[string][]string {
	epicKeys := func(keys ...string) []string {
		if epics {
			keys = append(keys, string(telemetry.AttrEpicID), string(telemetry.AttrEpicRoot))
		}
		return append(keys, foldVersionKey)
	}
	version := foldVersionKey
	bead := string(telemetry.AttrBeadID)
	wf, step := string(telemetry.AttrWorkflow), string(telemetry.AttrWorkflowStep)
	origin, outcome := string(telemetry.AttrWorkflowOrigin), string(telemetry.AttrOutcome)
	want := map[string][]string{
		telemetry.MetricRunActive:              epicKeys(bead, string(telemetry.AttrRunState), wf, step),
		telemetry.MetricRunStepAgeSeconds:      {bead, version, step, wf},
		telemetry.MetricRunStepRound:           {bead, version, step, wf},
		telemetry.MetricRunIdleSeconds:         {bead, version},
		telemetry.MetricSubscriptionUsageRatio: {string(telemetry.AttrUsageAccount), string(telemetry.AttrUsageWindow), version},
		telemetry.MetricHostMemoryAvailableMB:  {version},
		telemetry.MetricHostMemoryTotalMB:      {version},
		telemetry.MetricRunStepDuration:        epicKeys(wf, step, outcome, origin),
		telemetry.MetricRunStepRounds:          epicKeys(wf, step, origin),
		telemetry.MetricWorkflowDuration:       epicKeys(wf, outcome, origin),
		telemetry.MetricRunDuration:            epicKeys(string(telemetry.AttrRunResult)),
		telemetry.MetricFocusDuration:          {string(telemetry.AttrFocusOutcome), version},
		telemetry.MetricFocusActive:            {string(telemetry.AttrFocusEpic), version},
	}
	for _, k := range want {
		sort.Strings(k)
	}
	return want
}

// foldForbiddenKeys are the bare or identifying keys no series may carry.
var foldForbiddenKeys = []string{string(telemetry.AttrRunID), "bead", "workflow", "step", "trace_id"}

// foldAssertNoForbiddenKeys fails for every forbidden key among keys.
func foldAssertNoForbiddenKeys(t *testing.T, name string, keys []string) {
	t.Helper()
	for _, k := range keys {
		if slices.Contains(foldForbiddenKeys, k) {
			t.Errorf("%s carries the bare/forbidden key %q", name, k)
		}
	}
}

// foldExhaustionFixture is a session of n run.exhausted records: the first
// 256 name "build.x", any later one names "ship.late".
func foldExhaustionFixture(t *testing.T, n int) foldOutputs {
	t.Helper()
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	foldStarted(j, "s1")
	for i := range n {
		at := "build.x"
		if i >= foldMaxExhaustionPoints {
			at = "ship.late"
		}
		j.add(events.RunExhausted, map[string]any{"at": at})
	}
	sv := envView(t, j, Options{Final: true})
	tr := treeBuild(treeReportsOf(sv.Records, sv.Times))
	return foldOutputs{sv: sv, t: tr}
}

func TestFoldExhaustionPointsCap(t *testing.T) {
	for _, tc := range []struct {
		n         int
		wantPts   int
		wantTrunc bool
	}{
		{foldMaxExhaustionPoints, foldMaxExhaustionPoints, false},
		{foldMaxExhaustionPoints + 1, foldMaxExhaustionPoints, true},
	} {
		f := foldExhaustionFixture(t, tc.n)
		pts, trunc := foldExhaustionPoints(f.sv, f.t)
		if len(pts) != tc.wantPts || trunc != tc.wantTrunc {
			t.Fatalf("n=%d: %d points, truncated=%v; want %d, %v", tc.n, len(pts), trunc, tc.wantPts, tc.wantTrunc)
		}
		for i, p := range pts {
			if got := foldAttrMap(p.Attrs)[string(telemetry.AttrWorkflow)]; got != "build" {
				t.Fatalf("n=%d: point %d workflow = %q, want build (the first 256 are kept)", tc.n, i, got)
			}
		}
		// foldMetrics reports the exhaustion cap (no other cap fires here).
		_, mtrunc := foldMetrics(f)
		if mtrunc != tc.wantTrunc {
			t.Errorf("n=%d: foldMetrics truncated = %v, want %v", tc.n, mtrunc, tc.wantTrunc)
		}
	}
}

func TestFoldStepOnlyInvalidPositionAtFoldLevel(t *testing.T) {
	var seq int64
	e := foldBoundSession(t, func(j *testJournal) {
		seq = j.phase("build."+strings.Repeat("s", 200), "step=tevel-mol-s1 mol=tevel-mol-m1")
	})
	steps := foldSpansWithPrefix(e, "step")
	if len(steps) != 1 || steps[0].Name != "step" || steps[0].Identity != telemetry.IdentityStep(seq) {
		t.Fatalf("want exactly one span named \"step\", got %d (%v)", len(steps), foldSpanNames(e))
	}
	check := func(what string, attrs []attribute.KeyValue) {
		a := foldAttrMap(attrs)
		if a[string(telemetry.AttrWorkflow)] != "build" || foldHasAttr(attrs, telemetry.AttrWorkflowStep) {
			t.Errorf("%s attrs = %v, want lotan.workflow=build and no step", what, a)
		}
	}
	check("step span", steps[0].Attrs)
	for _, name := range []string{telemetry.MetricRunStepDuration, telemetry.MetricRunStepRounds} {
		pts := foldPointsNamed(e, name)
		if len(pts) != 1 {
			t.Fatalf("%s points = %d, want 1", name, len(pts))
		}
		check(name, pts[0].Attrs)
	}
}

// TestFoldSubagentEntriesBoundary: worker.usage is not an incident, so the
// run span's truncated marker comes only from foldMaxSubagentsPerUsage. All
// entries share one series key, so foldMaxSubagentKeys never fires.
func TestFoldSubagentEntriesBoundary(t *testing.T) {
	for _, tc := range []struct {
		n         int
		wantTrunc bool
	}{
		{foldMaxSubagentsPerUsage, false},
		{foldMaxSubagentsPerUsage + 1, true},
	} {
		var subs []any
		for range tc.n {
			subs = append(subs, foldBoundSub("verify", "verifier"))
		}
		var seq int64
		e := foldBoundSession(t, func(j *testJournal) {
			seq = j.phase("build.verify", "step=tevel-mol-s1 mol=tevel-mol-m1")
			j.add(telemetry.WorkerUsageEvent, map[string]any{"spawn": "s1", "subagents": subs})
		})
		a := foldAttrMap(foldSpanByIdentity(t, e, telemetry.IdentityStep(seq)).Attrs)
		if a[string(telemetry.AttrStepSubagentCalls)] != "256" {
			t.Errorf("n=%d: subagent_calls = %s, want 256", tc.n, a[string(telemetry.AttrStepSubagentCalls)])
		}
		v, ok := foldBoundRunAttr(t, e, telemetry.AttrRunTruncated)
		if got := ok && v.AsBool(); got != tc.wantTrunc {
			t.Errorf("n=%d: run truncated = %v, want %v", tc.n, got, tc.wantTrunc)
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Direct-lane run summary and step stall metric
// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Build run summary carries its lane
func TestStallAndWallClockPoints(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	foldStarted(j, "s1")
	j.add(events.RunStalled, nil) // no step yet
	j.phase("build.implement", "step=tevel-mol-s1 mol=tevel-mol-b1")
	j.add(events.RunStalled, nil)
	j.add(events.RunSummary, map[string]any{"lane": "direct", "wall_clock_seconds": 12.5})
	j.add(events.RunSummary, map[string]any{"lane": "Bad Lane!", "wall_clock_seconds": 3})
	j.add(events.RunSummary, map[string]any{"lane": "fleet"}) // no wall clock: skipped
	j.add(events.RunResumed, nil)
	foldFinished(j, "s1", 0)
	j.add(events.RunReaped, nil)
	e := foldFinal(j, nil)

	stalls := foldPointsNamed(e, telemetry.MetricRunStalls)
	if len(stalls) != 2 || stalls[0].Value != 1 {
		t.Fatalf("stall points = %v", stalls)
	}
	if foldHasAttr(stalls[0].Attrs, telemetry.AttrWorkflowStep) {
		t.Errorf("first stall carries a step: %v", foldAttrMap(stalls[0].Attrs))
	}
	if got := foldAttrMap(stalls[1].Attrs)[string(telemetry.AttrWorkflowStep)]; got != "implement" {
		t.Errorf("second stall step = %q", got)
	}
	wc := foldPointsNamed(e, telemetry.MetricRunWallClock)
	if len(wc) != 2 || wc[0].Value != 12.5 || wc[1].Value != 3 {
		t.Fatalf("wall clock points = %v", wc)
	}
	if got := foldAttrMap(wc[0].Attrs)[string(telemetry.AttrBuildLane)]; got != "direct" {
		t.Errorf("lane = %q", got)
	}
	if foldHasAttr(wc[1].Attrs, telemetry.AttrBuildLane) {
		t.Errorf("unsafe lane was attributed")
	}
}

func TestFoldStallPointsCap(t *testing.T) {
	j := newTestJournal(t, foldRun)
	j.claim(nil)
	foldStarted(j, "s1")
	for range foldMaxStallPoints + 1 {
		j.add(events.RunStalled, nil)
	}
	sv := envView(t, j, Options{Final: true})
	tr := treeBuild(treeReportsOf(sv.Records, sv.Times))
	pts, trunc := foldStallPoints(sv, tr)
	if len(pts) != foldMaxStallPoints || !trunc {
		t.Fatalf("%d points, truncated=%v", len(pts), trunc)
	}
}
