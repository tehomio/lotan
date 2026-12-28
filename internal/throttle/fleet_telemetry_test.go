package throttle_test

import (
	"path/filepath"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"github.com/tehomio/lotan/internal/throttle"
)

func TestFleetControllerAdvanceEmitsScaleMetricsAndAudit(t *testing.T) {
	rec := telemetrytest.Install(t)

	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	ledger := throttle.NewLedger(filepath.Join(t.TempDir(), "throttle.jsonl"), func() time.Time { return now })
	fc := throttle.NewFleetController(ledger, []throttle.FleetProvider{
		{
			Key:    "agy-gemini",
			Weight: 1,
			Observe: func() throttle.PooledObservation {
				return throttle.PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: 20, AnyPct: 20, At: now}
			},
		},
		{
			Key:        "agy-claude",
			Weight:     1,
			Discovered: func() bool { return true },
			Observe: func() throttle.PooledObservation {
				return throttle.PooledObservation{Known: true, Detected: true, Fresh: true, FreshPct: 96, AnyPct: 96, At: now}
			},
		},
	}, func() time.Time { return now }, nil)

	dec, err := fc.Advance(6)
	if err != nil {
		t.Fatalf("Advance: %v", err)
	}
	if dec.Halted || dec.Cap != 6 {
		t.Fatalf("decision = %+v, want non-halted with cap 6 redistributed to agy-gemini", dec)
	}

	rm := rec.Collect(t)
	var targetPoints int
	var decisionTotal int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch m.Name {
			case telemetry.MetricFleetScaleTarget:
				if g, ok := m.Data.(metricdata.Gauge[int64]); ok {
					targetPoints += len(g.DataPoints)
				}
			case telemetry.MetricFleetScaleDecisions:
				if s, ok := m.Data.(metricdata.Sum[int64]); ok {
					for _, dp := range s.DataPoints {
						decisionTotal += dp.Value
					}
				}
			}
		}
	}
	if targetPoints != 2 {
		t.Errorf("%s data points = %d, want 2 (agy-gemini + agy-claude)", telemetry.MetricFleetScaleTarget, targetPoints)
	}
	if decisionTotal != 2 {
		t.Errorf("%s total = %d, want 2", telemetry.MetricFleetScaleDecisions, decisionTotal)
	}

	var sawAdvance bool
	for _, lr := range rec.Logs.Records() {
		if lr.Body().AsString() == "audit.scale.advance" {
			sawAdvance = true
		}
	}
	if !sawAdvance {
		t.Errorf("missing audit.scale.advance log record in %d records", len(rec.Logs.Records()))
	}
}
