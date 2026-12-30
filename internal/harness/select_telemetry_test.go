package harness_test

import (
	"testing"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/harness"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Dynamic fleet operational metrics
// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Structured fleet audit log records (lotan.fleet.audit/v1)
func TestSelectEmitsMetricsAndAuditOnSelectionFailoverAndDenial(t *testing.T) {
	rec := telemetrytest.Install(t)

	w := config.Worker{
		Harness:   config.WorkerHarnessAgy,
		Harnesses: []string{config.WorkerHarnessAgy, config.WorkerHarnessPi},
	}

	// Primary selection: agy-gemini -> agy (no failover).
	if _, err := harness.Select(w, events.ProviderAgyGemini, nil); err != nil {
		t.Fatalf("Select(agy-gemini): %v", err)
	}
	// Secondary failover: anthropic -> pi (failover from agy).
	if _, err := harness.Select(w, events.ProviderAnthropic, nil); err != nil {
		t.Fatalf("Select(anthropic): %v", err)
	}
	// Denial: conflicting requirement.
	if _, err := harness.Select(w, events.ProviderAgyGemini, []string{config.WorkerHarnessPi}); err == nil {
		t.Fatal("Select(conflicting) succeeded, want error")
	}

	rm := rec.Collect(t)
	var selTotal, failoverTotal int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				switch m.Name {
				case telemetry.MetricFleetHarnessSelections:
					selTotal += dp.Value
				case telemetry.MetricFleetHarnessFailovers:
					failoverTotal += dp.Value
				}
			}
		}
	}
	if selTotal != 3 {
		t.Errorf("%s total = %d, want 3", telemetry.MetricFleetHarnessSelections, selTotal)
	}
	if failoverTotal != 1 {
		t.Errorf("%s total = %d, want 1", telemetry.MetricFleetHarnessFailovers, failoverTotal)
	}

	// Expect 4 audit records: select(ok), select(ok), failover(ok), select(denied).
	var actions []string
	for _, lr := range rec.Logs.Records() {
		actions = append(actions, lr.Body().AsString())
	}
	if len(actions) != 4 {
		t.Fatalf("audit records = %v, want 4", actions)
	}
	want := []string{"audit.harness.select", "audit.harness.select", "audit.harness.failover", "audit.harness.select"}
	for i := range want {
		if actions[i] != want[i] {
			t.Errorf("audit[%d] = %q, want %q", i, actions[i], want[i])
		}
	}
}
