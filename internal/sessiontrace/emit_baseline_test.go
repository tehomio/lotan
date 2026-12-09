package sessiontrace

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// TestEmitFinalFoldAggregatesUseBaselinedAggregationKinds drives the real Emit
// path for each Final-fold aggregate and pins the aggregation kind that comes
// out. internal/telemetry's zero-baseline exporter (baselineData in
// zerobaseline.go) zeroes only cumulative Histogram[float64|int64] and
// cumulative monotonic Sum[int64|float64]; any other kind falls through to its
// default branch and silently loses the baseline. If emitPoint moves one of
// these metrics to another instrument kind, this test fails before that
// happens; keep the accepted kinds here in step with baselineData's switch.
func TestEmitFinalFoldAggregatesUseBaselinedAggregationKinds(t *testing.T) {
	rec := telemetrytest.Install(t)
	names := []string{
		telemetry.MetricWorkflowDuration, telemetry.MetricRunStepDuration,
		telemetry.MetricRunStepRounds, telemetry.MetricRunWaitDuration,
		telemetry.MetricRunExhaustions, telemetry.MetricRunDuration,
		telemetry.MetricRunStalls, telemetry.MetricRunWallClock,
	}
	var pts []Metric
	for _, n := range names {
		pts = append(pts, Metric{Name: n, Value: 2})
	}
	Emit(context.Background(), rec.Providers, Emission{Metrics: pts})

	got := map[string]metricdata.Aggregation{}
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			got[m.Name] = m.Data
		}
	}
	for _, n := range names {
		data, ok := got[n]
		if !ok {
			t.Errorf("%s: not emitted by Emit", n)
			continue
		}
		switch d := data.(type) {
		case metricdata.Histogram[float64]:
			if d.Temporality != metricdata.CumulativeTemporality {
				t.Errorf("%s: histogram temporality %v, want cumulative", n, d.Temporality)
			}
		case metricdata.Histogram[int64]:
			if d.Temporality != metricdata.CumulativeTemporality {
				t.Errorf("%s: histogram temporality %v, want cumulative", n, d.Temporality)
			}
		case metricdata.Sum[int64]:
			if d.Temporality != metricdata.CumulativeTemporality || !d.IsMonotonic {
				t.Errorf("%s: sum cumulative=%v monotonic=%v, want both", n,
					d.Temporality == metricdata.CumulativeTemporality, d.IsMonotonic)
			}
		case metricdata.Sum[float64]:
			if d.Temporality != metricdata.CumulativeTemporality || !d.IsMonotonic {
				t.Errorf("%s: sum cumulative=%v monotonic=%v, want both", n,
					d.Temporality == metricdata.CumulativeTemporality, d.IsMonotonic)
			}
		default:
			t.Errorf("%s: aggregation %T is not one the zero baseline handles", n, data)
		}
	}
}
