package scheduler

import (
	"testing"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

func TestSchedulerEmitsFleetSpawnAndReapMetricsAndAudit(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newDrainsWorld(t, worldHeadless())
	w.S.Telemetry = rec.Providers

	const beadID = "fleet-1"
	b := seniorBead(beadID)
	w.Beads.Records[beadID] = b
	w.ready(b)
	seedWorktree(t, w, beadID)

	// Tick 1: spawn the bead.
	if report := w.tickAs(headlessContext(), nil); !hasAction(report, SpawnedKind) {
		t.Fatalf("expected spawn: actions=%v errors=%v", report.Actions, report.Errors)
	}

	// Close the bead and tick again to reap it.
	b.Status = "closed"
	w.Beads.Records[beadID] = b
	w.Beads.Statuses[beadID] = "closed"
	w.Beads.ReadyBeads = nil
	w.tickAs(headlessContext(), nil)

	rm := rec.Collect(t)
	ops := map[string]int64{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricFleetOperations {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				continue
			}
			for _, dp := range sum.DataPoints {
				if op, ok := dp.Attributes.Value(telemetry.AttrFleetOperation); ok {
					ops[op.AsString()] += dp.Value
				}
			}
		}
	}
	if ops["spawn"] < 1 {
		t.Errorf("%s[spawn] = %d, want >= 1", telemetry.MetricFleetOperations, ops["spawn"])
	}
	if ops["reap"] < 1 {
		t.Errorf("%s[reap] = %d, want >= 1", telemetry.MetricFleetOperations, ops["reap"])
	}

	seen := map[string]bool{}
	for _, lr := range rec.Logs.Records() {
		seen[lr.Body().AsString()] = true
	}
	for _, want := range []string{"audit.fleet.spawn", "audit.fleet.reap"} {
		if !seen[want] {
			t.Errorf("missing audit record %q (saw %v)", want, seen)
		}
	}
}
