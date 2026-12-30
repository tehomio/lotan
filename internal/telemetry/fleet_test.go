package telemetry_test

import (
	"context"
	"math"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Dynamic fleet operational metrics
func TestFleetMetricsRecordAndBoundCardinality(t *testing.T) {
	rec := telemetrytest.Install(t)
	ctx := context.Background()
	m := rec.Providers.Meter()

	// Nil meter is a safe no-op.
	telemetry.RecordFleetOperation(ctx, nil, telemetry.FleetOperationEvent{Operation: "spawn"})
	telemetry.RecordHarnessSelection(ctx, nil, telemetry.HarnessSelectionEvent{Harness: "agy"})
	telemetry.RecordHarnessFailover(ctx, nil, telemetry.HarnessFailoverEvent{FromHarness: "agy", ToHarness: "pi"})
	telemetry.RecordFleetScale(ctx, nil, telemetry.FleetScaleEvent{Provider: "agy-gemini", Level: "none", TargetSlots: 4})
	telemetry.RecordThrottleDecision(ctx, nil, telemetry.ThrottleDecisionEvent{Decision: "deny"})
	telemetry.RecordWorkerRetry(ctx, nil, telemetry.WorkerRetryEvent{Decision: "retry"})
	telemetry.RecordACPLifecycle(ctx, nil, telemetry.ACPLifecycleEvent{Event: "start"})

	// Record valid and out-of-vocabulary values to verify closed-set bounding.
	telemetry.RecordFleetOperation(ctx, m, telemetry.FleetOperationEvent{
		Operation: "spawn",
		Harness:   "agy",
		Provider:  "agy-gemini",
		Outcome:   "ok",
		Reason:    "unbounded-secret-ghp_1234567890",
	})
	telemetry.RecordHarnessSelection(ctx, m, telemetry.HarnessSelectionEvent{
		Harness:  "unknown-harness-xyz",
		Provider: "custom-provider-xyz",
		Outcome:  "selected",
		Reason:   "provider_headroom",
	})
	telemetry.RecordHarnessFailover(ctx, m, telemetry.HarnessFailoverEvent{
		FromHarness: "agy",
		ToHarness:   "pi",
		Provider:    "anthropic",
		Reason:      "agy_fallback",
	})
	telemetry.RecordFleetScale(ctx, m, telemetry.FleetScaleEvent{
		Provider:    "agy-claude",
		Level:       "halted",
		TargetSlots: 0,
		Halted:      true,
	})
	telemetry.RecordWorkerRetry(ctx, m, telemetry.WorkerRetryEvent{
		Harness:        "agy",
		ErrorClass:     "transient",
		ErrorCategory:  "rate_limit",
		Decision:       "retry",
		BackoffSeconds: 1.5,
	})
	// Non-finite backoff must be ignored without panicking.
	telemetry.RecordWorkerRetry(ctx, m, telemetry.WorkerRetryEvent{
		Harness:        "agy",
		ErrorClass:     "fatal",
		ErrorCategory:  "auth",
		Decision:       "fatal",
		BackoffSeconds: math.NaN(),
	})
	telemetry.RecordACPLifecycle(ctx, m, telemetry.ACPLifecycleEvent{
		Harness:         "agy",
		Event:           "complete",
		Outcome:         "ok",
		DurationSeconds: 12.5,
	})

	rm := rec.Collect(t)
	byName := map[string]metricdata.Metrics{}
	for _, sm := range rm.ScopeMetrics {
		for _, met := range sm.Metrics {
			byName[met.Name] = met
		}
	}

	wantMetrics := []string{
		telemetry.MetricFleetOperations,
		telemetry.MetricFleetHarnessSelections,
		telemetry.MetricFleetHarnessFailovers,
		telemetry.MetricFleetScaleTarget,
		telemetry.MetricFleetScaleDecisions,
		telemetry.MetricFleetWorkerRetries,
		telemetry.MetricFleetWorkerRetryBackoff,
		telemetry.MetricFleetACPEvents,
		telemetry.MetricFleetACPDuration,
	}
	for _, name := range wantMetrics {
		if _, ok := byName[name]; !ok {
			t.Errorf("missing metric %q", name)
		}
	}

	// Verify unbounded reason was normalized to "other" on MetricFleetOperations.
	sum, ok := byName[telemetry.MetricFleetOperations].Data.(metricdata.Sum[int64])
	if !ok || len(sum.DataPoints) != 1 {
		t.Fatalf("%s data = %#v, want 1 sum point", telemetry.MetricFleetOperations, byName[telemetry.MetricFleetOperations].Data)
	}
	assertAttr(t, sum.DataPoints[0].Attributes, telemetry.AttrFleetReason, "other")
	assertAttr(t, sum.DataPoints[0].Attributes, telemetry.AttrHarnessName, "agy")
	assertAttr(t, sum.DataPoints[0].Attributes, telemetry.AttrUsageProvider, "agy-gemini")

	// Verify unknown harness/provider normalized to "other" on MetricFleetHarnessSelections.
	selSum, ok := byName[telemetry.MetricFleetHarnessSelections].Data.(metricdata.Sum[int64])
	if !ok || len(selSum.DataPoints) != 1 {
		t.Fatalf("%s data = %#v, want 1 sum point", telemetry.MetricFleetHarnessSelections, byName[telemetry.MetricFleetHarnessSelections].Data)
	}
	assertAttr(t, selSum.DataPoints[0].Attributes, telemetry.AttrHarnessName, "other")
	assertAttr(t, selSum.DataPoints[0].Attributes, telemetry.AttrUsageProvider, "other")

	// Verify halted scale event recorded decision=halt, reason=quota_halted.
	decSum, ok := byName[telemetry.MetricFleetScaleDecisions].Data.(metricdata.Sum[int64])
	if !ok || len(decSum.DataPoints) != 1 {
		t.Fatalf("%s data = %#v, want 1 sum point", telemetry.MetricFleetScaleDecisions, byName[telemetry.MetricFleetScaleDecisions].Data)
	}
	assertAttr(t, decSum.DataPoints[0].Attributes, telemetry.AttrFleetDecision, "halt")
	assertAttr(t, decSum.DataPoints[0].Attributes, telemetry.AttrFleetReason, "quota_halted")

	// Verify NaN backoff was dropped (only 1 histogram point from the 1.5s retry).
	backoffHist, ok := byName[telemetry.MetricFleetWorkerRetryBackoff].Data.(metricdata.Histogram[float64])
	if !ok || len(backoffHist.DataPoints) != 1 || backoffHist.DataPoints[0].Count != 1 {
		t.Fatalf("%s data = %#v, want 1 histogram sample", telemetry.MetricFleetWorkerRetryBackoff, byName[telemetry.MetricFleetWorkerRetryBackoff].Data)
	}
}

func assertAttr(t *testing.T, set attribute.Set, key attribute.Key, want string) {
	t.Helper()
	got, ok := set.Value(key)
	if !ok {
		t.Errorf("attribute %q missing from %v", key, set)
		return
	}
	if got.AsString() != want {
		t.Errorf("attribute %q = %q, want %q", key, got.AsString(), want)
	}
}
