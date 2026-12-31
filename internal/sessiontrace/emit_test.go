package sessiontrace

import (
	"context"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

func emitTrace(t *testing.T) trace.TraceID {
	t.Helper()
	id, err := trace.TraceIDFromHex("0102030405060708090a0b0c0d0e0f10")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func emitFindMetric(t *testing.T, rec *telemetrytest.Recorder, name string) metricdata.Metrics {
	t.Helper()
	rm := rec.Collect(t)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == name {
				return m
			}
		}
	}
	t.Fatalf("metric %q not recorded", name)
	return metricdata.Metrics{}
}

// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#Previous-session link (R1)
func TestEmitSpanIdsAndParents(t *testing.T) {
	rec := telemetrytest.Install(t)
	tid := emitTrace(t)
	t0 := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	linkSC := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{9}, SpanID: trace.SpanID{8}, TraceFlags: trace.FlagsSampled, Remote: true})
	e := Emission{TraceID: tid, Root: telemetry.IdentityRun, Spans: []Span{
		{Name: "run", Identity: telemetry.IdentityRun, Start: t0, End: t0.Add(10 * time.Second),
			Attrs:  []attribute.KeyValue{attribute.String("k", "v")},
			Events: []SpanEvent{{Name: "ev", Time: t0.Add(time.Second), Attrs: []attribute.KeyValue{attribute.Int("n", 3)}}},
			Links:  []trace.SpanContext{linkSC}, Status: codes.Error, StatusDescription: "boom"},
		{Name: "stage", Identity: telemetry.IdentityStage("claimed"), ParentIdentity: telemetry.IdentityRun,
			Start: t0.Add(2 * time.Second), End: t0.Add(4 * time.Second), Status: codes.Ok},
		{Name: "step", Identity: telemetry.IdentityStep(7), ParentIdentity: telemetry.IdentityStage("claimed"),
			Start: t0.Add(3 * time.Second), End: t0.Add(4 * time.Second), Status: codes.Ok},
	}}
	// Another trace's span is current in ctx; the root must ignore it.
	other := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID: trace.TraceID{0xee}, SpanID: trace.SpanID{0xdd}, TraceFlags: trace.FlagsSampled})
	ctx := trace.ContextWithSpanContext(context.Background(), other)
	Emit(ctx, rec.Providers, e)

	spans := rec.Spans.GetSpans()
	if len(spans) != 3 {
		t.Fatalf("spans = %d, want 3", len(spans))
	}
	by := map[string]int{}
	for i, s := range spans {
		by[s.Name] = i
	}
	root := spans[by["run"]]
	if root.SpanContext.TraceID() != tid {
		t.Errorf("root trace = %s", root.SpanContext.TraceID())
	}
	if root.SpanContext.SpanID() != telemetry.DeriveSpanID(tid, "run") {
		t.Errorf("root span id = %s", root.SpanContext.SpanID())
	}
	if root.Parent.IsValid() {
		t.Errorf("root parent = %v, want invalid", root.Parent)
	}
	if !root.StartTime.Equal(t0) || !root.EndTime.Equal(t0.Add(10*time.Second)) {
		t.Errorf("root times = %v %v", root.StartTime, root.EndTime)
	}
	if len(root.Attributes) != 1 || root.Attributes[0].Key != "k" || root.Attributes[0].Value.AsString() != "v" {
		t.Errorf("root attrs = %v", root.Attributes)
	}
	if len(root.Events) != 1 || root.Events[0].Name != "ev" || !root.Events[0].Time.Equal(t0.Add(time.Second)) ||
		len(root.Events[0].Attributes) != 1 || root.Events[0].Attributes[0].Value.AsInt64() != 3 {
		t.Errorf("root events = %v", root.Events)
	}
	if len(root.Links) != 1 || root.Links[0].SpanContext.SpanID() != linkSC.SpanID() ||
		root.Links[0].SpanContext.TraceID() != linkSC.TraceID() {
		t.Errorf("root links = %v", root.Links)
	}
	if root.Status.Code != codes.Error || root.Status.Description != "boom" {
		t.Errorf("root status = %v", root.Status)
	}

	stage := spans[by["stage"]]
	if stage.SpanContext.TraceID() != tid ||
		stage.SpanContext.SpanID() != telemetry.DeriveSpanID(tid, telemetry.IdentityStage("claimed")) ||
		stage.Parent.SpanID() != telemetry.DeriveSpanID(tid, "run") {
		t.Errorf("stage ids: span %s parent %s", stage.SpanContext.SpanID(), stage.Parent.SpanID())
	}
	step := spans[by["step"]]
	if step.SpanContext.TraceID() != tid ||
		step.SpanContext.SpanID() != telemetry.DeriveSpanID(tid, telemetry.IdentityStep(7)) ||
		step.Parent.SpanID() != telemetry.DeriveSpanID(tid, telemetry.IdentityStage("claimed")) {
		t.Errorf("step ids: span %s parent %s", step.SpanContext.SpanID(), step.Parent.SpanID())
	}
	if stage.Status.Code != codes.Ok {
		t.Errorf("stage status = %v", stage.Status)
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Scheduler aggregate metrics (R5)
func TestEmitMetricKinds(t *testing.T) {
	rec := telemetrytest.Install(t)
	tid := emitTrace(t)
	attrs := []attribute.KeyValue{attribute.String("lotan.workflow", "build")}
	e := Emission{TraceID: tid, Root: "focus", Metrics: []Metric{
		{Name: telemetry.MetricRunDuration, Value: 2.5, Attrs: attrs},
		{Name: telemetry.MetricRunStepRounds, Value: 3, Attrs: attrs},
		{Name: telemetry.MetricRunExhaustions, Value: 1, Attrs: attrs},
		{Name: "lotan.unknown", Value: 9, Attrs: attrs},
	}}
	Emit(context.Background(), rec.Providers, e)

	wantAttrs := func(set attribute.Set) {
		t.Helper()
		if v, _ := set.Value("lotan.workflow"); v.AsString() != "build" {
			t.Errorf("attrs = %v", set)
		}
		if v, ok := set.Value(telemetry.AttrLotanVersion); !ok || v.AsString() != telemetrytest.Version {
			t.Errorf("version attr missing in %v", set)
		}
	}

	d, ok := emitFindMetric(t, rec, telemetry.MetricRunDuration).Data.(metricdata.Histogram[float64])
	if !ok || len(d.DataPoints) != 1 || d.DataPoints[0].Sum != 2.5 {
		t.Fatalf("duration = %#v", d)
	}
	wantAttrs(d.DataPoints[0].Attributes)
	if u := emitFindMetric(t, rec, telemetry.MetricRunDuration).Unit; u != "s" {
		t.Errorf("duration unit = %q", u)
	}

	r := emitFindMetric(t, rec, telemetry.MetricRunStepRounds)
	rd, ok := r.Data.(metricdata.Histogram[int64])
	if !ok || len(rd.DataPoints) != 1 || rd.DataPoints[0].Sum != 3 || r.Unit != "{round}" {
		t.Fatalf("rounds = %#v", r)
	}
	wantAttrs(rd.DataPoints[0].Attributes)

	x := emitFindMetric(t, rec, telemetry.MetricRunExhaustions)
	xd, ok := x.Data.(metricdata.Sum[int64])
	if !ok || !xd.IsMonotonic || len(xd.DataPoints) != 1 || xd.DataPoints[0].Value != 1 || x.Unit != "{exhaustion}" {
		t.Fatalf("exhaustions = %#v", x)
	}
	wantAttrs(xd.DataPoints[0].Attributes)

	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name == "lotan.unknown" {
				t.Errorf("unknown metric was recorded")
			}
		}
	}

	// Exemplar: Root "focus" is honoured.
	if len(d.DataPoints[0].Exemplars) != 1 {
		t.Fatalf("exemplars = %v", d.DataPoints[0].Exemplars)
	}
	ex := d.DataPoints[0].Exemplars[0]
	if !emitEqualBytes(ex.TraceID, tid[:]) {
		t.Errorf("exemplar trace = %x", ex.TraceID)
	}
	want := telemetry.DeriveSpanID(tid, "focus")
	if !emitEqualBytes(ex.SpanID, want[:]) {
		t.Errorf("exemplar span = %x, want %x", ex.SpanID, want)
	}
}

func TestEmitExemplarDefaultsToRunRoot(t *testing.T) {
	rec := telemetrytest.Install(t)
	tid := emitTrace(t)
	Emit(context.Background(), rec.Providers, Emission{TraceID: tid, Metrics: []Metric{
		{Name: telemetry.MetricFocusDuration, Value: 1}}})
	d := emitFindMetric(t, rec, telemetry.MetricFocusDuration).Data.(metricdata.Histogram[float64])
	if len(d.DataPoints[0].Exemplars) != 1 {
		t.Fatalf("exemplars = %v", d.DataPoints[0].Exemplars)
	}
	want := telemetry.DeriveSpanID(tid, telemetry.IdentityRun)
	if !emitEqualBytes(d.DataPoints[0].Exemplars[0].SpanID, want[:]) {
		t.Errorf("exemplar span = %x", d.DataPoints[0].Exemplars[0].SpanID)
	}
}

func TestEmitNilProvidersAndInvalidTrace(t *testing.T) {
	rec := telemetrytest.Install(t)
	e := Emission{TraceID: emitTrace(t), Spans: []Span{{Name: "run", Identity: "run", Status: codes.Ok}},
		Metrics: []Metric{{Name: telemetry.MetricRunDuration, Value: 1}}}
	Emit(context.Background(), nil, e)
	if n := len(rec.Spans.GetSpans()); n != 0 {
		t.Fatalf("nil providers exported %d spans", n)
	}

	e.TraceID = trace.TraceID{}
	Emit(context.Background(), rec.Providers, e)
	if n := len(rec.Spans.GetSpans()); n != 0 {
		t.Errorf("invalid trace id exported %d spans", n)
	}
	d, ok := emitFindMetric(t, rec, telemetry.MetricRunDuration).Data.(metricdata.Histogram[float64])
	if !ok || d.DataPoints[0].Count != 1 {
		t.Errorf("metric not recorded without a trace id: %#v", d)
	}
}

func emitEqualBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
