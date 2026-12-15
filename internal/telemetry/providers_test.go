package telemetry_test

import (
	"context"
	"slices"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/log"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// wantSpan is the expected identity of one exported span; a zero field is
// not checked, and notSpan lists span ids the span must not have.
type wantSpan struct {
	name    string
	span    trace.SpanID
	notSpan []trace.SpanID
	trace   trace.TraceID
	parent  trace.SpanID
}

func checkSpan(t *testing.T, got tracetest.SpanStub, want wantSpan) {
	t.Helper()
	sc := got.SpanContext
	if want.span.IsValid() && sc.SpanID() != want.span {
		t.Errorf("%s span id = %v, want %v", want.name, sc.SpanID(), want.span)
	}
	if !sc.SpanID().IsValid() || slices.Contains(want.notSpan, sc.SpanID()) {
		t.Errorf("%s span id = %v, want a valid id not in %v", want.name, sc.SpanID(), want.notSpan)
	}
	if want.trace.IsValid() && sc.TraceID() != want.trace {
		t.Errorf("%s trace id = %v, want %v", want.name, sc.TraceID(), want.trace)
	}
	if got := got.Parent.SpanID(); got != want.parent {
		t.Errorf("%s parent span id = %v, want %v", want.name, got, want.parent)
	}
}

func TestWithSpanIDControlsTheGeneratedSpanID(t *testing.T) {
	rec := telemetrytest.Install(t)
	tracer := rec.Providers.Tracer()
	id := telemetry.DeriveSpanID(telemetry.NewTraceID(), telemetry.IdentityRun)

	rootCtx, root := tracer.Start(telemetry.WithSpanID(context.Background(), id), "root")
	// Spans started below the one that took id are its descendants, not
	// further holders of id, however deep.
	childCtx, child := tracer.Start(rootCtx, "child")
	_, grandchild := tracer.Start(childCtx, "grandchild")
	grandchild.End()
	child.End()
	root.End()

	parent := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    telemetry.NewTraceID(),
		SpanID:     telemetry.DeriveSpanID(telemetry.NewTraceID(), "parent"),
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	})
	ctx := trace.ContextWithRemoteSpanContext(context.Background(), parent)
	_, remote := tracer.Start(telemetry.WithSpanID(ctx, id), "remote")
	remote.End()

	_, plain := tracer.Start(context.Background(), "plain")
	plain.End()

	// Spans export in End order.
	spans := rec.Spans.GetSpans()
	if len(spans) != 5 {
		t.Fatalf("exported %d spans, want 5", len(spans))
	}
	childID := spans[1].SpanContext.SpanID()
	wants := []wantSpan{
		{name: "grandchild", notSpan: []trace.SpanID{id, childID}, parent: childID},
		{name: "child", notSpan: []trace.SpanID{id}, parent: id},
		{name: "root", span: id},
		{name: "remote-parented", span: id, trace: parent.TraceID(), parent: parent.SpanID()},
		{name: "plain", notSpan: []trace.SpanID{id}},
	}
	for i, w := range wants {
		checkSpan(t, spans[i], w)
	}
}

// TestWithRootIDsMakesARootUnderTheSessionTraceID pins the WithRootIDs
// contract: a root started directly from its context takes exactly the given
// trace and span id, its descendants stay in that trace with other span ids,
// and WithSpanID alone still leaves a root a fresh trace id.
func TestWithRootIDsMakesARootUnderTheSessionTraceID(t *testing.T) {
	rec := telemetrytest.Install(t)
	tracer := rec.Providers.Tracer()
	tid := telemetry.NewTraceID()
	sid := telemetry.DeriveSpanID(tid, telemetry.IdentityRun)

	rootCtx, root := tracer.Start(telemetry.WithRootIDs(context.Background(), tid, sid), "root")
	childCtx, child := tracer.Start(rootCtx, "child")
	_, grandchild := tracer.Start(childCtx, "grandchild")
	grandchild.End()
	child.End()
	root.End()

	// With a current span, a plain Start is a child and ignores both ids;
	// trace.WithNewRoot makes it the root that takes them.
	parentCtx, parent := tracer.Start(context.Background(), "parent")
	underParent := telemetry.WithRootIDs(parentCtx, tid, sid)
	_, nested := tracer.Start(underParent, "nested")
	nested.End()
	_, newRoot := tracer.Start(underParent, "new-root", trace.WithNewRoot())
	newRoot.End()
	parent.End()

	_, spanOnly := tracer.Start(telemetry.WithSpanID(context.Background(), sid), "span-only")
	spanOnly.End()

	spans := rec.Spans.GetSpans()
	if len(spans) != 7 {
		t.Fatalf("exported %d spans, want 7", len(spans))
	}
	childID := spans[1].SpanContext.SpanID()
	parentID := spans[5].SpanContext.SpanID()
	parentTrace := spans[5].SpanContext.TraceID()
	wants := []wantSpan{
		{name: "grandchild", notSpan: []trace.SpanID{sid, childID}, trace: tid, parent: childID},
		{name: "child", notSpan: []trace.SpanID{sid}, trace: tid, parent: sid},
		{name: "root", span: sid, trace: tid},
		{name: "nested", notSpan: []trace.SpanID{sid}, trace: parentTrace, parent: parentID},
		{name: "new-root", span: sid, trace: tid},
		{name: "parent", notSpan: []trace.SpanID{sid}},
		{name: "span-only", span: sid},
	}
	for i, w := range wants {
		checkSpan(t, spans[i], w)
	}
	if got := spans[2].Parent; got.IsValid() {
		t.Errorf("root parent = %v, want an invalid span context", got)
	}
	for _, i := range []int{5, 6} {
		if got := spans[i].SpanContext.TraceID(); got == tid || !got.IsValid() {
			t.Errorf("%s trace id = %v, want a fresh valid id, not %v", wants[i].name, got, tid)
		}
	}
}

// TestWithRootIDsFallsBackPerInvalidID pins WithRootIDs' fallback: an
// invalid trace or span id is ignored on its own, so the root takes the valid
// one and a fresh random value in place of the invalid one.
func TestWithRootIDsFallsBackPerInvalidID(t *testing.T) {
	tid := telemetry.NewTraceID()
	sid := telemetry.DeriveSpanID(tid, telemetry.IdentityRun)
	cases := []struct {
		name string
		tid  trace.TraceID
		sid  trace.SpanID
	}{
		{"zero trace id", trace.TraceID{}, sid},
		{"zero span id", tid, trace.SpanID{}},
		{"both zero", trace.TraceID{}, trace.SpanID{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := telemetrytest.Install(t)
			_, root := rec.Providers.Tracer().Start(telemetry.WithRootIDs(context.Background(), c.tid, c.sid), "root")
			root.End()
			spans := rec.Spans.GetSpans()
			if len(spans) != 1 {
				t.Fatalf("exported %d spans, want 1", len(spans))
			}
			checkRootIDs(t, spans[0].SpanContext, c.tid, c.sid, tid, sid)
		})
	}
}

// checkRootIDs asserts sc took each of give that is valid, and in place of
// each invalid one a fresh valid id other than the corresponding other.
func checkRootIDs(t *testing.T, sc trace.SpanContext, giveTrace trace.TraceID, giveSpan trace.SpanID, otherTrace trace.TraceID, otherSpan trace.SpanID) {
	t.Helper()
	gotTrace, gotSpan := sc.TraceID(), sc.SpanID()
	if giveTrace.IsValid() && gotTrace != giveTrace {
		t.Errorf("trace id = %v, want %v", gotTrace, giveTrace)
	}
	if !giveTrace.IsValid() && (!gotTrace.IsValid() || gotTrace == otherTrace) {
		t.Errorf("trace id = %v, want a fresh valid id", gotTrace)
	}
	if giveSpan.IsValid() && gotSpan != giveSpan {
		t.Errorf("span id = %v, want %v", gotSpan, giveSpan)
	}
	if !giveSpan.IsValid() && (!gotSpan.IsValid() || gotSpan == otherSpan) {
		t.Errorf("span id = %v, want a random valid id", gotSpan)
	}
}

func resourceValue(r *resource.Resource, k attribute.Key) (string, bool) {
	v, ok := r.Set().Value(k)
	return v.String(), ok
}

// dataPointAttrs returns the attribute set of every data point in rm.
func dataPointAttrs(t *testing.T, rm metricdata.ResourceMetrics) map[string][]attribute.Set {
	t.Helper()
	out := map[string][]attribute.Set{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					out[m.Name] = append(out[m.Name], p.Attributes)
				}
			case metricdata.Sum[float64]:
				for _, p := range d.DataPoints {
					out[m.Name] = append(out[m.Name], p.Attributes)
				}
			case metricdata.Gauge[int64]:
				for _, p := range d.DataPoints {
					out[m.Name] = append(out[m.Name], p.Attributes)
				}
			case metricdata.Gauge[float64]:
				for _, p := range d.DataPoints {
					out[m.Name] = append(out[m.Name], p.Attributes)
				}
			case metricdata.Histogram[int64]:
				for _, p := range d.DataPoints {
					out[m.Name] = append(out[m.Name], p.Attributes)
				}
			case metricdata.Histogram[float64]:
				for _, p := range d.DataPoints {
					out[m.Name] = append(out[m.Name], p.Attributes)
				}
			default:
				t.Fatalf("metric %s has unhandled data %T", m.Name, m.Data)
			}
		}
	}
	return out
}

// stampCase records one measurement through one instrument path of m, with
// opts as the caller's attributes.
type stampCase struct {
	name   string
	record func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption)
}

// stampCases covers every instrument constructor of metric.Meter plus both
// RegisterCallback observer methods.
var stampCases = []stampCase{
	{"Int64Counter", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		i, err := m.Int64Counter("t.instrument")
		stampMust(t, err)
		i.Add(context.Background(), 1, stampAdd(opts)...)
	}},
	{"Float64Counter", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		i, err := m.Float64Counter("t.instrument")
		stampMust(t, err)
		i.Add(context.Background(), 1.5, stampAdd(opts)...)
	}},
	{"Int64UpDownCounter", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		i, err := m.Int64UpDownCounter("t.instrument")
		stampMust(t, err)
		i.Add(context.Background(), -2, stampAdd(opts)...)
	}},
	{"Float64UpDownCounter", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		i, err := m.Float64UpDownCounter("t.instrument")
		stampMust(t, err)
		i.Add(context.Background(), -2.5, stampAdd(opts)...)
	}},
	{"Int64Histogram", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		i, err := m.Int64Histogram("t.instrument")
		stampMust(t, err)
		i.Record(context.Background(), 3, stampRecord(opts)...)
	}},
	{"Float64Histogram", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		i, err := m.Float64Histogram("t.instrument")
		stampMust(t, err)
		i.Record(context.Background(), 3.5, stampRecord(opts)...)
	}},
	{"Int64Gauge", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		i, err := m.Int64Gauge("t.instrument")
		stampMust(t, err)
		i.Record(context.Background(), 7, stampRecord(opts)...)
	}},
	{"Float64Gauge", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		i, err := m.Float64Gauge("t.instrument")
		stampMust(t, err)
		i.Record(context.Background(), 7.5, stampRecord(opts)...)
	}},
	{"Int64ObservableCounter", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		_, err := m.Int64ObservableCounter("t.instrument", metric.WithInt64Callback(stampInt64Callback(opts)))
		stampMust(t, err)
	}},
	{"Int64ObservableUpDownCounter", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		_, err := m.Int64ObservableUpDownCounter("t.instrument", metric.WithInt64Callback(stampInt64Callback(opts)))
		stampMust(t, err)
	}},
	{"Int64ObservableGauge", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		_, err := m.Int64ObservableGauge("t.instrument", metric.WithDescription("d"), metric.WithUnit("s"),
			metric.WithInt64Callback(stampInt64Callback(opts)))
		stampMust(t, err)
	}},
	{"Float64ObservableCounter", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		_, err := m.Float64ObservableCounter("t.instrument", metric.WithFloat64Callback(stampFloat64Callback(opts)))
		stampMust(t, err)
	}},
	{"Float64ObservableUpDownCounter", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		_, err := m.Float64ObservableUpDownCounter("t.instrument", metric.WithFloat64Callback(stampFloat64Callback(opts)))
		stampMust(t, err)
	}},
	{"Float64ObservableGauge", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		_, err := m.Float64ObservableGauge("t.instrument", metric.WithFloat64Callback(stampFloat64Callback(opts)))
		stampMust(t, err)
	}},
	{"RegisterCallback/ObserveInt64", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		i, err := m.Int64ObservableUpDownCounter("t.instrument")
		stampMust(t, err)
		_, err = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
			o.ObserveInt64(i, 4, stampObserve(opts)...)
			return nil
		}, i)
		stampMust(t, err)
	}},
	{"RegisterCallback/ObserveFloat64", func(t *testing.T, m metric.Meter, opts ...metric.MeasurementOption) {
		i, err := m.Float64ObservableCounter("t.instrument")
		stampMust(t, err)
		_, err = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
			o.ObserveFloat64(i, 4.5, stampObserve(opts)...)
			return nil
		}, i)
		stampMust(t, err)
	}},
}

func stampMust(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func stampAdd(opts []metric.MeasurementOption) []metric.AddOption {
	out := make([]metric.AddOption, 0, len(opts))
	for _, o := range opts {
		out = append(out, o)
	}
	return out
}

func stampRecord(opts []metric.MeasurementOption) []metric.RecordOption {
	out := make([]metric.RecordOption, 0, len(opts))
	for _, o := range opts {
		out = append(out, o)
	}
	return out
}

func stampObserve(opts []metric.MeasurementOption) []metric.ObserveOption {
	out := make([]metric.ObserveOption, 0, len(opts))
	for _, o := range opts {
		out = append(out, o)
	}
	return out
}

func stampInt64Callback(opts []metric.MeasurementOption) metric.Int64Callback {
	return func(_ context.Context, o metric.Int64Observer) error {
		o.Observe(5, stampObserve(opts)...)
		return nil
	}
}

func stampFloat64Callback(opts []metric.MeasurementOption) metric.Float64Callback {
	return func(_ context.Context, o metric.Float64Observer) error {
		o.Observe(5.5, stampObserve(opts)...)
		return nil
	}
}

func TestInstallStampsLotanVersion(t *testing.T) {
	const version = "9.9.9-test"
	opts := telemetry.Options{Mode: telemetry.ShortLived, Version: version}
	callers := []struct {
		name string
		opt  metric.MeasurementOption
	}{
		{"caller attrs", metric.WithAttributes(attribute.String("k", "v"))},
		{"caller spoofs version", metric.WithAttributes(attribute.String("k", "v"), telemetry.AttrLotanVersion.String("other"))},
	}
	for _, c := range stampCases {
		for _, caller := range callers {
			t.Run(c.name+"/"+caller.name, func(t *testing.T) {
				rec := telemetrytest.InstallWith(t, opts)
				c.record(t, rec.Providers.Meter(), caller.opt)
				rm := rec.Collect(t)
				points := dataPointAttrs(t, rm)
				sets := points["t.instrument"]
				if len(sets) == 0 {
					t.Fatalf("no data points for %s", c.name)
				}
				for _, s := range sets {
					if v, _ := s.Value(telemetry.AttrLotanVersion); v.AsString() != version {
						t.Errorf("point %s = %q, want %q", telemetry.AttrLotanVersion, v.AsString(), version)
					}
					if v, _ := s.Value("k"); v.AsString() != "v" {
						t.Errorf("point k = %q, want v", v.AsString())
					}
				}
			})
		}
	}

	rec := telemetrytest.InstallWith(t, opts)
	ctx := context.Background()
	ctr, err := rec.Providers.Meter().Int64Counter("t.counter")
	if err != nil {
		t.Fatal(err)
	}
	ctr.Add(ctx, 1)
	rm := rec.Collect(t)
	for _, k := range []attribute.Key{telemetry.AttrLotanVersion, telemetry.AttrServiceVersion} {
		if got, _ := resourceValue(rm.Resource, k); got != version {
			t.Errorf("metric resource %s = %q, want %q", k, got, version)
		}
	}

	_, span := rec.Providers.Tracer().Start(ctx, "s")
	span.End()
	spans := rec.Spans.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("exported %d spans, want 1", len(spans))
	}
	for _, k := range []attribute.Key{telemetry.AttrLotanVersion, telemetry.AttrServiceVersion} {
		if got, _ := resourceValue(spans[0].Resource, k); got != version {
			t.Errorf("span resource %s = %q, want %q", k, got, version)
		}
	}

	var lr log.Record
	lr.SetBody(attribute.StringValue("hello"))
	rec.Providers.Logger().Emit(ctx, lr)
	logs := rec.Logs.Records()
	if len(logs) != 1 {
		t.Fatalf("exported %d log records, want 1", len(logs))
	}
	if got, _ := resourceValue(logs[0].Resource(), telemetry.AttrLotanVersion); got != version {
		t.Errorf("log resource %s = %q, want %q", telemetry.AttrLotanVersion, got, version)
	}
}

func TestMeterResourceCarriesNoSessionIds(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "lotan.bead.id=b-1,lotan.run.id=r-1,lotan.drain.epic=agentic")
	rec := telemetrytest.Install(t)
	ctx := context.Background()
	ctr, err := rec.Providers.Meter().Int64Counter("t.counter")
	if err != nil {
		t.Fatal(err)
	}
	ctr.Add(ctx, 1)
	_, span := rec.Providers.Tracer().Start(ctx, "s")
	span.End()

	rm := rec.Collect(t)
	for _, k := range []attribute.Key{telemetry.AttrBeadID, telemetry.AttrRunID} {
		if v, ok := resourceValue(rm.Resource, k); ok {
			t.Errorf("metric resource carries %s=%q", k, v)
		}
	}
	if got, _ := resourceValue(rm.Resource, telemetry.AttrDrainEpic); got != "agentic" {
		t.Errorf("metric resource %s = %q, want agentic", telemetry.AttrDrainEpic, got)
	}
	if got, _ := resourceValue(rm.Resource, telemetry.AttrLotanVersion); got != telemetrytest.Version {
		t.Errorf("metric resource %s = %q, want %q", telemetry.AttrLotanVersion, got, telemetrytest.Version)
	}
	spans := rec.Spans.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("exported %d spans, want 1", len(spans))
	}
	want := map[attribute.Key]string{telemetry.AttrBeadID: "b-1", telemetry.AttrRunID: "r-1"}
	for k, v := range want {
		if got, _ := resourceValue(spans[0].Resource, k); got != v {
			t.Errorf("span resource %s = %q, want %q", k, got, v)
		}
	}
}

// The default resource names Lotan: service.name and service.namespace
// "lotan", and every custom name carries the lotan. prefix.
func TestInstallResourceNamesLotan(t *testing.T) {
	rec := telemetrytest.InstallWith(t, telemetry.Options{Mode: telemetry.ShortLived, Version: "1.2.3"})
	_, span := rec.Providers.Tracer().Start(context.Background(), "s")
	span.End()
	spans := rec.Spans.GetSpans()
	if len(spans) != 1 {
		t.Fatalf("spans = %d, want 1", len(spans))
	}
	for k, want := range map[attribute.Key]string{
		telemetry.AttrServiceName:      "lotan",
		telemetry.AttrServiceNamespace: "lotan",
		telemetry.AttrLotanVersion:     "1.2.3",
		telemetry.AttrComponent:        telemetry.ComponentCLI,
	} {
		if got, _ := resourceValue(spans[0].Resource, k); got != want {
			t.Errorf("resource %s = %q, want %q", k, got, want)
		}
	}
	if string(telemetry.AttrLotanVersion) != "lotan.version" {
		t.Errorf("AttrLotanVersion = %q, want lotan.version", telemetry.AttrLotanVersion)
	}
}
