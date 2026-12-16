package telemetry

import (
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	"go.opentelemetry.io/otel/trace"
)

// snapPoint is a copy, taken at Export time, of one exported data point.
type snapPoint struct {
	attrs      attribute.Set
	hist       bool
	count      uint64
	sum        float64
	bounds     int
	buckets    []uint64
	minDefined bool
	maxDefined bool
	exemplars  int
	value      float64
}

// snapExport is a copy of one Export call's payload.
type snapExport struct {
	res    map[string]string
	points map[string][]snapPoint
}

// recordingMetricExporter is an in-memory sdkmetric.Exporter that snapshots
// every export (the SDK reuses the passed data after Export returns).
type recordingMetricExporter struct {
	mu      sync.Mutex
	exports []snapExport
	failNxt error
}

func (*recordingMetricExporter) Temporality(k sdkmetric.InstrumentKind) metricdata.Temporality {
	return sdkmetric.DefaultTemporalitySelector(k)
}

func (*recordingMetricExporter) Aggregation(k sdkmetric.InstrumentKind) sdkmetric.Aggregation {
	return sdkmetric.DefaultAggregationSelector(k)
}

func (*recordingMetricExporter) ForceFlush(context.Context) error { return nil }
func (*recordingMetricExporter) Shutdown(context.Context) error   { return nil }

func snapHist[N int64 | float64](dps []metricdata.HistogramDataPoint[N]) []snapPoint {
	var out []snapPoint
	for _, dp := range dps {
		_, minOK := dp.Min.Value()
		_, maxOK := dp.Max.Value()
		out = append(out, snapPoint{
			attrs: dp.Attributes, hist: true, count: dp.Count, sum: float64(dp.Sum),
			bounds: len(dp.Bounds), buckets: append([]uint64(nil), dp.BucketCounts...),
			minDefined: minOK, maxDefined: maxOK, exemplars: len(dp.Exemplars),
		})
	}
	return out
}

func snapSum[N int64 | float64](dps []metricdata.DataPoint[N]) []snapPoint {
	var out []snapPoint
	for _, dp := range dps {
		out = append(out, snapPoint{attrs: dp.Attributes, value: float64(dp.Value), exemplars: len(dp.Exemplars)})
	}
	return out
}

func (e *recordingMetricExporter) Export(_ context.Context, rm *metricdata.ResourceMetrics) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if err := e.failNxt; err != nil {
		e.failNxt = nil
		return err
	}
	s := snapExport{res: map[string]string{}, points: map[string][]snapPoint{}}
	if rm.Resource != nil {
		for _, kv := range rm.Resource.Attributes() {
			s.res[string(kv.Key)] = kv.Value.String()
		}
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Histogram[float64]:
				s.points[m.Name] = append(s.points[m.Name], snapHist(d.DataPoints)...)
			case metricdata.Histogram[int64]:
				s.points[m.Name] = append(s.points[m.Name], snapHist(d.DataPoints)...)
			case metricdata.Sum[int64]:
				s.points[m.Name] = append(s.points[m.Name], snapSum(d.DataPoints)...)
			case metricdata.Sum[float64]:
				s.points[m.Name] = append(s.points[m.Name], snapSum(d.DataPoints)...)
			}
		}
	}
	e.exports = append(e.exports, s)
	return nil
}

// baselineHarness drives a real SDK through a zeroBaselineExporter.
type baselineHarness struct {
	t     *testing.T
	ctx   context.Context
	mr    *sdkmetric.ManualReader
	meter metric.Meter
	rec   *recordingMetricExporter
	exp   sdkmetric.Exporter
}

func newBaselineHarness(t *testing.T, wrap func(sdkmetric.Exporter) sdkmetric.Exporter) *baselineHarness {
	t.Helper()
	mr := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(mr))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    trace.TraceID{1},
		SpanID:     trace.SpanID{1},
		TraceFlags: trace.FlagsSampled,
	})
	rec := &recordingMetricExporter{}
	return &baselineHarness{
		t: t, ctx: trace.ContextWithSpanContext(context.Background(), sc),
		mr: mr, meter: mp.Meter("test"), rec: rec, exp: wrap(rec),
	}
}

func newZeroHarness(t *testing.T) *baselineHarness {
	return newBaselineHarness(t, func(e sdkmetric.Exporter) sdkmetric.Exporter { return newZeroBaselineExporter(e) })
}

// export collects once and exports through the wrapper.
func (h *baselineHarness) export() error {
	h.t.Helper()
	var rm metricdata.ResourceMetrics
	if err := h.mr.Collect(h.ctx, &rm); err != nil {
		h.t.Fatalf("Collect: %v", err)
	}
	return h.exp.Export(h.ctx, &rm)
}

func (h *baselineHarness) mustExport() snapExport {
	h.t.Helper()
	if err := h.export(); err != nil {
		h.t.Fatalf("Export: %v", err)
	}
	h.rec.mu.Lock()
	defer h.rec.mu.Unlock()
	return h.rec.exports[len(h.rec.exports)-1]
}

func (h *baselineHarness) f64hist(name string) metric.Float64Histogram {
	h.t.Helper()
	i, err := h.meter.Float64Histogram(name, metric.WithUnit("s"))
	if err != nil {
		h.t.Fatal(err)
	}
	return i
}

func (h *baselineHarness) i64hist(name string) metric.Int64Histogram {
	h.t.Helper()
	i, err := h.meter.Int64Histogram(name, metric.WithUnit("{round}"))
	if err != nil {
		h.t.Fatal(err)
	}
	return i
}

func (h *baselineHarness) i64ctr(name string) metric.Int64Counter {
	h.t.Helper()
	i, err := h.meter.Int64Counter(name, metric.WithUnit("{exhaustion}"))
	if err != nil {
		h.t.Fatal(err)
	}
	return i
}

// onePoint returns the single point of metric name in s.
func onePoint(t *testing.T, s snapExport, name string) snapPoint {
	t.Helper()
	pts := s.points[name]
	if len(pts) != 1 {
		t.Fatalf("%s: %d points, want 1", name, len(pts))
	}
	return pts[0]
}

func sumBuckets(b []uint64) uint64 {
	var n uint64
	for _, v := range b {
		n += v
	}
	return n
}

func assertZeroPoint(t *testing.T, name string, p snapPoint) {
	t.Helper()
	if p.hist {
		if p.count != 0 || p.sum != 0 {
			t.Errorf("%s zero point count=%d sum=%v, want 0/0", name, p.count, p.sum)
		}
		if len(p.buckets) != p.bounds+1 || sumBuckets(p.buckets) != 0 {
			t.Errorf("%s zero point buckets=%v bounds=%d", name, p.buckets, p.bounds)
		}
		if p.minDefined || p.maxDefined {
			t.Errorf("%s zero point has min/max", name)
		}
	} else if p.value != 0 {
		t.Errorf("%s zero point value=%v, want 0", name, p.value)
	}
	if p.exemplars != 0 {
		t.Errorf("%s zero point has %d exemplars", name, p.exemplars)
	}
}

func assertRealPoint(t *testing.T, name string, p snapPoint, want float64) {
	t.Helper()
	if p.hist {
		if p.count != 1 || p.sum != want || sumBuckets(p.buckets) != 1 {
			t.Errorf("%s real point count=%d sum=%v buckets=%v, want 1/%v/sum 1", name, p.count, p.sum, p.buckets, want)
		}
		if p.exemplars < 1 {
			t.Errorf("%s real point lost its exemplars", name)
		}
	} else if p.value != want {
		t.Errorf("%s real point value=%v, want %v", name, p.value, want)
	}
}

func TestZeroBaselineFinalFoldAggregates(t *testing.T) {
	rows := []struct {
		name string
		kind string
		val  float64
	}{
		{MetricWorkflowDuration, "f64hist", 2.5},
		{MetricRunStepDuration, "f64hist", 2.5},
		{MetricRunWaitDuration, "f64hist", 2.5},
		{MetricRunDuration, "f64hist", 2.5},
		{MetricRunStepRounds, "i64hist", 7},
		{MetricRunExhaustions, "i64ctr", 1},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			h := newZeroHarness(t)
			switch row.kind {
			case "f64hist":
				h.f64hist(row.name).Record(h.ctx, row.val)
			case "i64hist":
				h.i64hist(row.name).Record(h.ctx, int64(row.val))
			default:
				h.i64ctr(row.name).Add(h.ctx, int64(row.val))
			}
			assertZeroPoint(t, row.name, onePoint(t, h.mustExport(), row.name))
			second := onePoint(t, h.mustExport(), row.name)
			assertRealPoint(t, row.name, second, row.val)
			if row.kind != "i64ctr" {
				// The single observation is counted once across the buckets.
				if sumBuckets(second.buckets) != 1 {
					t.Errorf("buckets %v do not sum to 1", second.buckets)
				}
			}
			assertRealPoint(t, row.name, onePoint(t, h.mustExport(), row.name), row.val)
		})
	}
}

func TestZeroBaselinePassesThroughOtherMetrics(t *testing.T) {
	h := newZeroHarness(t)
	h.f64hist("lotan.focus.duration").Record(h.ctx, 2.5)
	h.i64ctr("lotan.run.step.subagents").Add(h.ctx, 3)
	h.i64ctr("lotan.agent.tool.calls").Add(h.ctx, 4)
	s := h.mustExport()
	assertRealPoint(t, "lotan.focus.duration", onePoint(t, s, "lotan.focus.duration"), 2.5)
	assertRealPoint(t, "lotan.run.step.subagents", onePoint(t, s, "lotan.run.step.subagents"), 3)
	assertRealPoint(t, "lotan.agent.tool.calls", onePoint(t, s, "lotan.agent.tool.calls"), 4)
}

func TestZeroBaselineNewSeriesLater(t *testing.T) {
	h := newZeroHarness(t)
	hist := h.f64hist(MetricRunDuration)
	a := metric.WithAttributes(attribute.String("k", "a"))
	b := metric.WithAttributes(attribute.String("k", "b"))
	hist.Record(h.ctx, 1, a)
	h.mustExport()
	h.mustExport()
	hist.Record(h.ctx, 2, b)
	s := h.mustExport()
	if len(s.points[MetricRunDuration]) != 2 {
		t.Fatalf("points = %d, want 2", len(s.points[MetricRunDuration]))
	}
	for _, p := range s.points[MetricRunDuration] {
		v, _ := p.attrs.Value("k")
		switch v.AsString() {
		case "a":
			assertRealPoint(t, "series a", p, 1)
		case "b":
			assertZeroPoint(t, "series b", p)
		default:
			t.Fatalf("unexpected series %v", p.attrs)
		}
	}
	for _, p := range h.mustExport().points[MetricRunDuration] {
		v, _ := p.attrs.Value("k")
		want := map[string]float64{"a": 1, "b": 2}[v.AsString()]
		assertRealPoint(t, "series "+v.AsString(), p, want)
	}
}

func TestZeroBaselineRetriesAfterFailedExport(t *testing.T) {
	h := newZeroHarness(t)
	h.f64hist(MetricRunDuration).Record(h.ctx, 2.5)
	boom := errors.New("boom")
	h.rec.failNxt = boom
	if err := h.export(); !errors.Is(err, boom) {
		t.Fatalf("Export error = %v, want %v", err, boom)
	}
	assertZeroPoint(t, MetricRunDuration, onePoint(t, h.mustExport(), MetricRunDuration))
	assertRealPoint(t, MetricRunDuration, onePoint(t, h.mustExport(), MetricRunDuration), 2.5)
}

func TestZeroBaselineDoesNotMutateInput(t *testing.T) {
	h := newZeroHarness(t)
	h.f64hist(MetricRunDuration).Record(h.ctx, 2.5)
	h.i64ctr(MetricRunExhaustions).Add(h.ctx, 1)
	var rm metricdata.ResourceMetrics
	if err := h.mr.Collect(h.ctx, &rm); err != nil {
		t.Fatal(err)
	}
	if err := h.exp.Export(h.ctx, &rm); err != nil {
		t.Fatal(err)
	}
	seenMetrics := 0
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Histogram[float64]:
				seenMetrics++
				if d.DataPoints[0].Count != 1 || sumBuckets(d.DataPoints[0].BucketCounts) != 1 {
					t.Errorf("input histogram mutated: %+v", d.DataPoints[0])
				}
			case metricdata.Sum[int64]:
				seenMetrics++
				if d.DataPoints[0].Value != 1 {
					t.Errorf("input sum mutated: %+v", d.DataPoints[0])
				}
			}
		}
	}
	if seenMetrics != 2 {
		t.Fatalf("saw %d metrics, want 2", seenMetrics)
	}
}

func TestZeroBaselineSkipsDeltaAndNonMonotonic(t *testing.T) {
	now := time.Now()
	attrs := attribute.NewSet(attribute.String("k", "v"))
	rm := &metricdata.ResourceMetrics{
		Resource: resource.Empty(),
		ScopeMetrics: []metricdata.ScopeMetrics{{Metrics: []metricdata.Metrics{
			{Name: MetricRunDuration, Data: metricdata.Histogram[float64]{
				Temporality: metricdata.DeltaTemporality,
				DataPoints: []metricdata.HistogramDataPoint[float64]{{
					Attributes: attrs, StartTime: now, Time: now, Count: 1, Sum: 2.5,
					Bounds: []float64{1, 5}, BucketCounts: []uint64{0, 1, 0},
				}},
			}},
			{Name: MetricRunDuration, Data: metricdata.Sum[int64]{
				Temporality: metricdata.CumulativeTemporality, IsMonotonic: false,
				DataPoints: []metricdata.DataPoint[int64]{{Attributes: attrs, StartTime: now, Time: now, Value: 5}},
			}},
		}}},
	}
	rec := &recordingMetricExporter{}
	if err := newZeroBaselineExporter(rec).Export(context.Background(), rm); err != nil {
		t.Fatal(err)
	}
	pts := rec.exports[0].points[MetricRunDuration]
	if len(pts) != 2 {
		t.Fatalf("points = %d, want 2", len(pts))
	}
	if pts[0].count != 1 || pts[0].sum != 2.5 || sumBuckets(pts[0].buckets) != 1 {
		t.Errorf("delta histogram changed: %+v", pts[0])
	}
	if pts[1].value != 5 {
		t.Errorf("non-monotonic sum changed: %+v", pts[1])
	}
}

func TestMetricExporterChainBaselinesAndStripsSessionIDs(t *testing.T) {
	h := newBaselineHarness(t, metricExporterChain)
	h.f64hist(MetricRunDuration).Record(h.ctx, 2.5)
	var rm metricdata.ResourceMetrics
	if err := h.mr.Collect(h.ctx, &rm); err != nil {
		t.Fatal(err)
	}
	rm.Resource = resource.NewSchemaless(
		attribute.String(string(AttrBeadID), "b-1"),
		attribute.String(string(AttrRunID), "r-1"),
		attribute.String(string(AttrDrainEpic), "agentic"),
	)
	if err := h.exp.Export(h.ctx, &rm); err != nil {
		t.Fatal(err)
	}
	first := h.rec.exports[0]
	for _, k := range []attribute.Key{AttrBeadID, AttrRunID} {
		if v, ok := first.res[string(k)]; ok {
			t.Errorf("exported resource carries %s=%q", k, v)
		}
	}
	if first.res[string(AttrDrainEpic)] != "agentic" {
		t.Errorf("exported resource lost %s: %v", AttrDrainEpic, first.res)
	}
	assertZeroPoint(t, MetricRunDuration, onePoint(t, first, MetricRunDuration))
	assertRealPoint(t, MetricRunDuration, onePoint(t, h.mustExport(), MetricRunDuration), 2.5)
}

// otlpFixed64Field returns the little-endian value of the first fixed64
// (wire type 1) field numbered num in the protobuf message b.
func otlpFixed64Field(b []byte, num uint64) (uint64, bool, error) {
	for len(b) > 0 {
		tag, n, err := otlpVarint(b)
		if err != nil {
			return 0, false, err
		}
		b = b[n:]
		switch tag & 7 {
		case 0:
			_, n, err = otlpVarint(b)
			if err != nil {
				return 0, false, err
			}
			b = b[n:]
		case 1:
			if len(b) < 8 {
				return 0, false, errors.New("truncated fixed64")
			}
			if tag>>3 == num {
				return binary.LittleEndian.Uint64(b[:8]), true, nil
			}
			b = b[8:]
		case 5:
			if len(b) < 4 {
				return 0, false, errors.New("truncated fixed32")
			}
			b = b[4:]
		case 2:
			l, n, err := otlpVarint(b)
			if err != nil {
				return 0, false, err
			}
			b = b[n:]
			if uint64(len(b)) < l {
				return 0, false, errors.New("truncated length-delimited field")
			}
			b = b[l:]
		default:
			return 0, false, fmt.Errorf("unsupported wire type %d", tag&7)
		}
	}
	return 0, false, nil
}

// runDurationPoint is the count and sum of one decoded histogram data point.
type runDurationPoint struct {
	count uint64
	sum   float64
}

// runDurationPoints decodes an ExportMetricsServiceRequest body and returns
// the count and sum of every lotan.run.duration histogram data point in it.
func runDurationPoints(body []byte) ([]runDurationPoint, error) {
	children := func(msgs [][]byte, num uint64) ([][]byte, error) {
		var out [][]byte
		for _, m := range msgs {
			fs, err := otlpLenFields(m)
			if err != nil {
				return nil, err
			}
			for _, f := range fs {
				if f.num == num {
					out = append(out, f.data)
				}
			}
		}
		return out, nil
	}
	rms, err := children([][]byte{body}, 1) // resource_metrics
	if err != nil {
		return nil, err
	}
	sms, err := children(rms, 2) // scope_metrics
	if err != nil {
		return nil, err
	}
	ms, err := children(sms, 2) // metrics
	if err != nil {
		return nil, err
	}
	var pts []runDurationPoint
	for _, m := range ms {
		fs, err := otlpLenFields(m)
		if err != nil {
			return nil, err
		}
		var isRun bool
		for _, f := range fs {
			if f.num == 1 && string(f.data) == MetricRunDuration {
				isRun = true
			}
		}
		if !isRun {
			continue
		}
		hists, err := children([][]byte{m}, 9) // histogram
		if err != nil {
			return nil, err
		}
		dps, err := children(hists, 1) // data_points
		if err != nil {
			return nil, err
		}
		for _, dp := range dps {
			c, _, err := otlpFixed64Field(dp, 4) // count; absent means 0
			if err != nil {
				return nil, err
			}
			bits, _, err := otlpFixed64Field(dp, 5) // sum; absent means 0
			if err != nil {
				return nil, err
			}
			pts = append(pts, runDurationPoint{c, math.Float64frombits(bits)})
		}
	}
	return pts, nil
}

func TestShortLivedProvidersExportZeroThenRealRunDuration(t *testing.T) {
	isolate(t)
	var (
		mu     sync.Mutex
		bodies [][]byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var rd io.Reader = r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			gz, err := gzip.NewReader(r.Body)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			rd = gz
		}
		b, err := io.ReadAll(rd)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if r.Method == http.MethodPost && r.URL.Path == "/v1/metrics" {
			mu.Lock()
			bodies = append(bodies, b)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", srv.URL+"/v1/metrics")
	p, err := Install(context.Background(), Options{Mode: ShortLived, Version: "1"})
	if err != nil || !p.Enabled() {
		t.Fatalf("Install = enabled %v, %v", p.Enabled(), err)
	}
	hist, err := p.Meter().Float64Histogram(MetricRunDuration, metric.WithUnit("s"))
	if err != nil {
		t.Fatal(err)
	}
	hist.Record(context.Background(), 2.5)
	if err := p.Shutdown(context.Background()); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(bodies) < 2 {
		t.Fatalf("got %d /v1/metrics bodies, want >= 2", len(bodies))
	}
	var all [][]runDurationPoint
	for i, body := range bodies {
		counts, err := runDurationPoints(body)
		if err != nil {
			t.Fatalf("decode body %d: %v", i, err)
		}
		all = append(all, counts)
	}
	want := func(i int, c uint64, sum float64) {
		t.Helper()
		if len(all[i]) != 1 || all[i][0].count != c || all[i][0].sum != sum {
			t.Errorf("body %d lotan.run.duration points = %+v, want [{%d %v}]", i, all[i], c, sum)
		}
	}
	want(0, 0, 0)
	for i := 1; i < len(all); i++ {
		want(i, 1, 2.5)
	}
}
