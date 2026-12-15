// Zero baseline for the Final-fold aggregates, applied at metric export.

package telemetry

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// zeroBaselineMetrics names the Final-fold aggregates (internal/sessiontrace fold_metrics.go) and
// the run-end instruments (runend.go): recorded once at session or run end, so each series would otherwise be born at its final value and
// read 0 under Prometheus increase(). tevel.run.step.subagents is zero-seeded by its own
// observable counter (sessiontrace/subagents.go) and tevel.focus.duration is not a Final-fold
// aggregate; neither is listed.
var zeroBaselineMetrics = map[string]struct{}{
	MetricWorkflowDuration: {}, MetricRunStepDuration: {}, MetricRunStepRounds: {},
	MetricRunWaitDuration: {}, MetricRunExhaustions: {}, MetricRunDuration: {},
	MetricRunStalls: {}, MetricRunWallClock: {},
	MetricRunRecords: {}, MetricRunTime: {}, MetricRunPhaseActive: {},
	MetricRunTokens: {}, MetricRunReviewFindings: {},
}

// baselineKey identifies one cumulative series.
type baselineKey struct {
	scope  string             // instrumentation scope name
	metric string             // metric name
	attrs  attribute.Distinct // dp.Attributes.Equivalent()
}

// zeroBaselineExporter: for a cumulative series of zeroBaselineMetrics it has not yet exported
// successfully, it exports a zero point (histogram: count 0, sum 0, every bucket 0, no min/max,
// no exemplars; monotonic sum: 0) in place of the real one, and from the next export on passes
// the SDK's real point through, so increase() counts the first observation with no phantom one.
// It embeds the inner exporter, so Temporality, Aggregation, ForceFlush and Shutdown are the
// inner's.
//
// It assumes the exporter's default cumulative temporality: under
// OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE=delta (or lowmemory) it passes delta points
// through and the gateway's deltatocumulative processor rebuilds series born at their first
// value, so the baseline is silently lost.
//
// It covers only what this Go process exports: manual-origin series that the harness adapter
// (.shachar/harness/lotan) exports through its own exporter are not baselined.
//
// Memory: no cap of its own. seen grows in step with the SDK's retained cumulative series,
// which the SDK's per-instrument cardinality limit bounds (2000 by default, configurable via
// OTEL_GO_X_CARDINALITY_LIMIT, where <=0 means unlimited): at most
// len(zeroBaselineMetrics) x that limit keys per process.
type zeroBaselineExporter struct {
	sdkmetric.Exporter
	mu   sync.Mutex
	seen map[baselineKey]struct{}
}

func newZeroBaselineExporter(exp sdkmetric.Exporter) *zeroBaselineExporter {
	return &zeroBaselineExporter{Exporter: exp, seen: map[baselineKey]struct{}{}}
}

// Export forwards a copy of rm with the unseen Final-fold series zeroed, and marks those series
// seen only when the inner export succeeds. rm is never mutated.
func (e *zeroBaselineExporter) Export(ctx context.Context, rm *metricdata.ResourceMetrics) error {
	if rm == nil {
		return e.Exporter.Export(ctx, rm)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var pending []baselineKey
	out := *rm
	out.ScopeMetrics = make([]metricdata.ScopeMetrics, len(rm.ScopeMetrics))
	for i, sm := range rm.ScopeMetrics {
		outScope := sm
		outScope.Metrics = make([]metricdata.Metrics, len(sm.Metrics))
		for j, m := range sm.Metrics {
			if _, ok := zeroBaselineMetrics[canonicalMetric(m.Name)]; !ok {
				outScope.Metrics[j] = m
				continue
			}
			outMetric := m
			outMetric.Data = baselineData(e.seen, sm.Scope.Name, m.Name, m.Data, &pending)
			outScope.Metrics[j] = outMetric
		}
		out.ScopeMetrics[i] = outScope
	}
	err := e.Exporter.Export(ctx, &out)
	if err == nil {
		for _, k := range pending {
			e.seen[k] = struct{}{}
		}
	}
	return err
}

// baselineData zeroes the unseen series of data; other aggregations pass through.
func baselineData(seen map[baselineKey]struct{}, scope, name string,
	data metricdata.Aggregation, pending *[]baselineKey) metricdata.Aggregation {
	switch d := data.(type) {
	case metricdata.Histogram[float64]:
		return baselineHistogram(seen, scope, name, d, pending)
	case metricdata.Histogram[int64]:
		return baselineHistogram(seen, scope, name, d, pending)
	case metricdata.Sum[int64]:
		return baselineSum(seen, scope, name, d, pending)
	case metricdata.Sum[float64]:
		return baselineSum(seen, scope, name, d, pending)
	default:
		return data
	}
}

// baselineHistogram replaces each unseen cumulative point with a count-0 point and records its
// key in pending. It reads seen and never writes it.
func baselineHistogram[N int64 | float64](seen map[baselineKey]struct{}, scope, name string,
	h metricdata.Histogram[N], pending *[]baselineKey) metricdata.Histogram[N] {
	if h.Temporality != metricdata.CumulativeTemporality {
		return h
	}
	out := h
	out.DataPoints = make([]metricdata.HistogramDataPoint[N], len(h.DataPoints))
	for i, dp := range h.DataPoints {
		key := baselineKey{scope, name, dp.Attributes.Equivalent()}
		if _, ok := seen[key]; ok {
			out.DataPoints[i] = dp
			continue
		}
		out.DataPoints[i] = metricdata.HistogramDataPoint[N]{
			Attributes:   dp.Attributes,
			StartTime:    dp.StartTime,
			Time:         dp.Time,
			Count:        0,
			Bounds:       dp.Bounds,
			BucketCounts: make([]uint64, len(dp.BucketCounts)),
			Sum:          0,
		}
		*pending = append(*pending, key)
	}
	return out
}

// baselineSum replaces each unseen cumulative monotonic point with a zero point and records its
// key in pending. It reads seen and never writes it.
func baselineSum[N int64 | float64](seen map[baselineKey]struct{}, scope, name string,
	s metricdata.Sum[N], pending *[]baselineKey) metricdata.Sum[N] {
	if s.Temporality != metricdata.CumulativeTemporality || !s.IsMonotonic {
		return s
	}
	out := s
	out.DataPoints = make([]metricdata.DataPoint[N], len(s.DataPoints))
	for i, dp := range s.DataPoints {
		key := baselineKey{scope, name, dp.Attributes.Equivalent()}
		if _, ok := seen[key]; ok {
			out.DataPoints[i] = dp
			continue
		}
		out.DataPoints[i] = metricdata.DataPoint[N]{
			Attributes: dp.Attributes,
			StartTime:  dp.StartTime,
			Time:       dp.Time,
			Value:      0,
		}
		*pending = append(*pending, key)
	}
	return out
}
