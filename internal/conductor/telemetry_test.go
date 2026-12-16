package conductor

// End-to-end telemetry seams of a conductor serving its one fleet through ONE
// real scheduler over fake zellij/beads: a traced focus on an epic with two
// ready beads is drained by real rotations, and the focus span, the focus
// gauges, the host gauges and the run spans are read back from the in-memory
// exporters.

import (
	"reflect"
	"runtime"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

const (
	e2eEpic = "tevel-e1"
	e2eRunA = "tevel-a1"
	e2eRunB = "tevel-b1"
)

// e2eService is one service a rotation performed, observed around the real
// Scheduler.Tick it delegated to.
type e2eService struct {
	// focusSpans is how many focus spans the tick itself exported.
	focusSpans int
	// cleared is how many focus.cleared records the tick appended.
	cleared int
}

// e2eFocused is the conductor world under a traced focus.
type e2eFocused struct {
	*world
	rec      *telemetrytest.Recorder
	focus    trace.TraceID
	services []e2eService
	// probes is how many times the pinned fleetHostProbe has been called; it is
	// also the available_mb value the latest call reported.
	probes int
}

// e2eFocusedWorld installs telemetry, pins the host probe, builds a world whose
// one real scheduler is observed per service, registers the fleet, and focuses
// on an epic with two ready beads.
func e2eFocusedWorld(t *testing.T) *e2eFocused {
	t.Helper()
	f := &e2eFocused{rec: telemetrytest.Install(t)}
	old := fleetHostProbe
	t.Cleanup(func() { fleetHostProbe = old })
	total, some, full := 8192.0, 1.5, 0.25
	fleetHostProbe = func() *pressure.Snapshot {
		f.probes++
		avail := float64(f.probes)
		return &pressure.Snapshot{AvailableMB: &avail, TotalMB: &total, SomeAvg10: &some, FullAvg10: &full}
	}

	cfg := cycleRepo(t)
	// An allowance of one spawn per service takes the two epic beads over two
	// rotations, so the focus is still on after the first of them.
	cfg.Guardrails.MaxSpawnsPerTick = 1
	f.world = buildWorld(t, cfg, worldFleetSetup(func(stub *fleetStub) {
		stub.canned = func(c *scheduler.FleetContext, budget *int) (scheduler.TickReport, error) {
			spans, cleared := e2eFocusSpans(f.rec, f.focus), len(schedulerEvents(t, f.store, events.FocusCleared))
			report, err := stub.sched.Tick(c, budget)
			f.services = append(f.services, e2eService{
				focusSpans: e2eFocusSpans(f.rec, f.focus) - spans,
				cleared:    len(schedulerEvents(t, f.store, events.FocusCleared)) - cleared,
			})
			return report, err
		}
	}))
	registerTestFleet(t, cfg, nil, fleets.SourceServe)

	f.beads.Records[e2eEpic] = beads.Bead(e2eEpic, "The epic",
		beads.WithLabels(nil), beads.WithField("issue_type", selection.EpicIssueType))
	children := []beads.Record{cycleBead(e2eRunA), cycleBead(e2eRunB)}
	f.beads.ChildrenByParent[e2eEpic] = children
	f.beads.ReadyBeads = append([]beads.Record{}, children...)

	f.focus = telemetry.NewTraceID()
	if _, err := f.store.Record(config.SchedulerRunID, events.FocusSet,
		map[string]any{"epic": e2eEpic, "set_by": "aaron", "trace_id": f.focus.String()}, events.ActorHuman); err != nil {
		t.Fatalf("record focus.set: %v", err)
	}
	return f
}

// e2eFocusSpans counts the exported spans with the focus identity of tid.
func e2eFocusSpans(rec *telemetrytest.Recorder, tid trace.TraceID) int {
	return len(e2eFocusSpanStubs(rec, tid))
}

func e2eFocusSpanStubs(rec *telemetrytest.Recorder, tid trace.TraceID) tracetest.SpanStubs {
	var out tracetest.SpanStubs
	want := telemetry.DeriveSpanID(tid, telemetry.IdentityFocus)
	for _, sp := range rec.Spans.GetSpans() {
		if sp.SpanContext.TraceID() == tid && sp.SpanContext.SpanID() == want {
			out = append(out, sp)
		}
	}
	return out
}

func e2eAttr(sp tracetest.SpanStub, key string) string {
	for _, kv := range sp.Attributes {
		if string(kv.Key) == key {
			return kv.Value.String()
		}
	}
	return ""
}

// e2eFocusDurationPoints is the total count of lotan.focus.duration recordings.
func e2eFocusDurationPoints(t *testing.T, rec *telemetrytest.Recorder) uint64 {
	t.Helper()
	var n uint64
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricFocusDuration {
				continue
			}
			h, ok := m.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("%s data is %T", m.Name, m.Data)
			}
			for _, dp := range h.DataPoints {
				n += dp.Count
			}
		}
	}
	return n
}

// e2eAssertFleetGauges checks the host gauges have one series per instrument and
// report the pinned probe's latest reading — so they were set by exactly the
// rotations' own probes. It returns whether
// lotan.focus.active is present (and then that it names the epic).
func e2eAssertFleetGauges(t *testing.T, f *e2eFocused) bool {
	t.Helper()
	got := fleetGaugeFleetWide(t, f.rec)
	want := map[string]float64{
		telemetry.MetricHostMemoryAvailableMB:       float64(f.probes),
		telemetry.MetricHostMemoryTotalMB:           8192,
		telemetry.MetricHostMemoryPressureSomeAvg10: 1.5,
		telemetry.MetricHostMemoryPressureFullAvg10: 0.25,
	}
	for name, v := range want {
		if pts := got[name]; len(pts) != 1 || pts[0].Value != v {
			t.Errorf("%s = %v, want exactly one series of %v", name, pts, v)
		}
	}
	pts, focused := got[telemetry.MetricFocusActive]
	if !focused {
		return false
	}
	if len(pts) != 1 {
		t.Fatalf("%s = %v, want one series", telemetry.MetricFocusActive, pts)
	}
	if e, _ := pts[0].Attributes.Value(telemetry.AttrFocusEpic); e.AsString() != e2eEpic {
		t.Errorf("%s attrs = %v, want epic %s", telemetry.MetricFocusActive, pts[0].Attributes, e2eEpic)
	}
	return true
}

// e2eClaimTrace is the trace id of runID's latest claim.
func e2eClaimTrace(t *testing.T, f *e2eFocused, runID string) trace.TraceID {
	t.Helper()
	records, err := journal.Read(f.store.JournalPath(runID))
	if err != nil {
		t.Fatalf("read %s: %v", runID, err)
	}
	hex := ""
	for _, r := range records {
		if r.Event == events.RunClaimed {
			hex, _ = r.Data["trace_id"].(string)
		}
	}
	tid, err := trace.TraceIDFromHex(hex)
	if err != nil {
		t.Fatalf("%s run.claimed trace_id %q: %v", runID, hex, err)
	}
	return tid
}

// e2eRunSpan is the one exported run span of tid.
func e2eRunSpan(t *testing.T, rec *telemetrytest.Recorder, tid trace.TraceID) tracetest.SpanStub {
	t.Helper()
	want := telemetry.DeriveSpanID(tid, telemetry.IdentityRun)
	var out tracetest.SpanStubs
	for _, sp := range rec.Spans.GetSpans() {
		if sp.SpanContext.TraceID() == tid && sp.SpanContext.SpanID() == want {
			out = append(out, sp)
		}
	}
	if len(out) != 1 {
		t.Fatalf("run spans of %s = %d, want 1", tid, len(out))
	}
	return out[0]
}

// e2eSpawnBoth rotates until both epic beads are claimed, one per rotation.
func e2eSpawnBoth(t *testing.T, f *e2eFocused, c *Conductor) {
	t.Helper()
	claimed := func() bool {
		for _, runID := range []string{e2eRunA, e2eRunB} {
			if run, err := f.store.LoadRun(runID); err != nil || !run.Active() {
				return false
			}
		}
		return true
	}
	for i := 0; i < 4 && !claimed(); i++ {
		cycleRotate(t, c)
	}
	if !claimed() {
		t.Fatal("fixture: both epic beads were never claimed")
	}
	if got := e2eFocusSpans(f.rec, f.focus); got != 0 {
		t.Fatalf("focus spans while focused = %d, want 0", got)
	}
}

// e2eDrainingRotation closes both epic beads and rotates: the first service of
// it finds the subtree empty and ends the focus.
func e2eDrainingRotation(t *testing.T, f *e2eFocused, c *Conductor) {
	t.Helper()
	finishRun(f.world, e2eRunA)
	finishRun(f.world, e2eRunB)
	cycleRotate(t, c)
	cleared := schedulerEvents(t, f.store, events.FocusCleared)
	if len(cleared) != 1 || cleared[0]["kind"] != "drained" {
		t.Fatalf("fixture: focus.cleared records = %v, want one drained", cleared)
	}
}

// Acceptance 2.
func TestOneFleetUnderOneFocusEmitsOneFocusSpan(t *testing.T) {
	f := e2eFocusedWorld(t)
	c := cycleConductor(t, f.world)

	e2eSpawnBoth(t, f, c)
	e2eAssertFleetGauges(t, f)
	traces := []trace.TraceID{e2eClaimTrace(t, f, e2eRunA), e2eClaimTrace(t, f, e2eRunB)}

	e2eDrainingRotation(t, f, c)
	e2eAssertFleetGauges(t, f)

	spans := e2eFocusSpanStubs(f.rec, f.focus)
	if len(spans) != 1 {
		t.Fatalf("focus spans after the drain = %d, want 1", len(spans))
	}
	if got := e2eAttr(spans[0], "lotan.focus.outcome"); got != "drained" {
		t.Errorf("lotan.focus.outcome = %q, want drained", got)
	}
	if spans[0].Parent.IsValid() {
		t.Errorf("focus span parent = %v, want a root", spans[0].Parent)
	}
	if got := e2eFocusDurationPoints(t, f.rec); got != 1 {
		t.Errorf("focus duration points = %d, want 1", got)
	}

	// Each run's span ends reaped.
	for _, tid := range traces {
		sp := e2eRunSpan(t, f.rec, tid)
		if got := e2eAttr(sp, "lotan.session.outcome"); got != "reaped" {
			t.Errorf("run span %s outcome = %q, want reaped", tid, got)
		}
	}

	cycleRotate(t, c)
	e2eAssertFleetGauges(t, f)

	// Restart: a NEW conductor (and a new scheduler) over the same state dir.
	restarted := cycleConductor(t, f.world)
	if len(f.fleets) != 2 {
		t.Fatalf("fixture: schedulers built = %d, want a fresh one for the restart", len(f.fleets))
	}
	cycleRotate(t, restarted)
	e2eAssertFleetGauges(t, f)
	cycleRotate(t, restarted)
	e2eAssertFleetGauges(t, f)

	if got := e2eFocusSpans(f.rec, f.focus); got != 1 {
		t.Errorf("focus spans after more rotations and a restart = %d, want 1", got)
	}
	if got := e2eFocusDurationPoints(t, f.rec); got != 1 {
		t.Errorf("focus duration points after a restart = %d, want 1", got)
	}
	runtime.KeepAlive(c)
	runtime.KeepAlive(restarted)
}

// Acceptance 3.
func TestFocusSpanIsEmittedOnceWhenTheDrainEnds(t *testing.T) {
	f := e2eFocusedWorld(t)
	c := cycleConductor(t, f.world)

	e2eSpawnBoth(t, f, c)
	if !e2eAssertFleetGauges(t, f) {
		t.Fatalf("%s absent after a rotation while focused", telemetry.MetricFocusActive)
	}

	firstDrainService := len(f.services)
	e2eDrainingRotation(t, f, c)
	// The rotation's fleet-wide gauges were set before its service, while the
	// focus was still on; the service may not re-set them.
	if !e2eAssertFleetGauges(t, f) {
		t.Errorf("%s absent after the draining rotation, want it still set from that rotation's start",
			telemetry.MetricFocusActive)
	}

	cycleRotate(t, c)
	if e2eAssertFleetGauges(t, f) {
		t.Errorf("%s present after the rotation following the drain", telemetry.MetricFocusActive)
	}
	cycleRotate(t, c)
	e2eAssertFleetGauges(t, f)

	// Exactly one service appended the drained focus.cleared, and that service
	// alone exported the focus span.
	appending := -1
	inServices := 0
	for i, s := range f.services {
		inServices += s.focusSpans
		if s.cleared > 0 {
			if appending >= 0 {
				t.Errorf("services %d and %d both appended focus.cleared", appending, i)
			}
			appending = i
		}
	}
	if appending != firstDrainService {
		t.Fatalf("services = %+v; the appending service %d is not in the draining rotation", f.services, appending)
	}
	for i, s := range f.services {
		want := 0
		if i == appending {
			want = 1
		}
		if s.focusSpans != want {
			t.Errorf("service %d exported %d focus spans, want %d", i, s.focusSpans, want)
		}
	}
	if got := e2eFocusSpans(f.rec, f.focus); got != 1 || inServices != 1 {
		t.Errorf("focus spans = %d (%d inside services), want exactly 1, emitted by a service", got, inServices)
	}
	if got := e2eFocusDurationPoints(t, f.rec); got != 1 {
		t.Errorf("focus duration points = %d, want 1", got)
	}
	runtime.KeepAlive(c)
}

// fleetGaugeHostValues collects lotan.host.memory.available_mb points.
func fleetGaugeHostValues(t *testing.T, rec *telemetrytest.Recorder) []float64 {
	t.Helper()
	var out []float64
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricHostMemoryAvailableMB {
				continue
			}
			g, ok := m.Data.(metricdata.Gauge[float64])
			if !ok {
				t.Fatalf("%s data is %T", m.Name, m.Data)
			}
			for _, p := range g.DataPoints {
				out = append(out, p.Value)
			}
		}
	}
	return out
}

// fleetGaugeFleetWide collects every lotan.host.* and focus.active gauge point
// by metric name.
func fleetGaugeFleetWide(t *testing.T, rec *telemetrytest.Recorder) map[string][]metricdata.DataPoint[float64] {
	t.Helper()
	out := map[string][]metricdata.DataPoint[float64]{}
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if !strings.HasPrefix(m.Name, "lotan.host.") && m.Name != telemetry.MetricFocusActive {
				continue
			}
			switch g := m.Data.(type) {
			case metricdata.Gauge[float64]:
				out[m.Name] = append(out[m.Name], g.DataPoints...)
			case metricdata.Gauge[int64]:
				for _, p := range g.DataPoints {
					out[m.Name] = append(out[m.Name], metricdata.DataPoint[float64]{Attributes: p.Attributes, Value: float64(p.Value)})
				}
			default:
				t.Fatalf("%s data is %T", m.Name, m.Data)
			}
		}
	}
	return out
}

// TestRotationSetsFleetWideGaugesBeforeTheService: each rotation probes the
// host once and sets the fleet-wide gauges, then ticks the fleet.
func TestRotationSetsFleetWideGaugesBeforeTheService(t *testing.T) {
	rec := telemetrytest.Install(t)
	var order []string
	avail := 4096.0
	old := fleetHostProbe
	t.Cleanup(func() { fleetHostProbe = old })
	fleetHostProbe = func() *pressure.Snapshot {
		order = append(order, "probe")
		return &pressure.Snapshot{AvailableMB: &avail}
	}

	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldFleetSetup(func(f *fleetStub) {
		f.canned = func(c *scheduler.FleetContext, _ *int) (scheduler.TickReport, error) {
			order = append(order, "tick:"+c.Domain)
			return scheduler.TickReport{}, nil
		}
	}))
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	c := cycleConductor(t, w)

	cycleRotate(t, c)
	cycleRotate(t, c)

	want := []string{"probe", "tick:" + testFleet, "probe", "tick:" + testFleet}
	if !reflect.DeepEqual(order, want) {
		t.Fatalf("call order = %v, want %v", order, want)
	}
	if v := fleetGaugeHostValues(t, rec); !reflect.DeepEqual(v, []float64{4096}) {
		t.Fatalf("host available_mb = %v", v)
	}
	runtime.KeepAlive(c)
}

// TestRotationWithNoRegistrationDoesNotSetFleetWideGauges: a rotation that
// serves nothing probes nothing.
func TestRotationWithNoRegistrationDoesNotSetFleetWideGauges(t *testing.T) {
	rec := telemetrytest.Install(t)
	calls := 0
	old := fleetHostProbe
	t.Cleanup(func() { fleetHostProbe = old })
	fleetHostProbe = func() *pressure.Snapshot { calls++; return &pressure.Snapshot{} }

	w := buildWorld(t, cycleRepo(t))
	c := cycleConductor(t, w)
	cycleRotate(t, c)
	if calls != 0 {
		t.Fatalf("probe called %d times for an empty rotation", calls)
	}
	if v := fleetGaugeHostValues(t, rec); len(v) != 0 {
		t.Fatalf("host gauge = %v", v)
	}
	runtime.KeepAlive(c)
}
