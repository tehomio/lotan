package scheduler

import (
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Dynamic fleet operational metrics
// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Structured fleet audit log records (lotan.fleet.audit/v1)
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

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Dynamic fleet operational metrics
// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Structured fleet audit log records (lotan.fleet.audit/v1)
func TestSchedulerEmitsFleetReviveAndReleaseMetricsAndAudit(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newDrainsWorld(t)
	w.S.Telemetry = rec.Providers

	const beadID = "fleet-revive-1"
	w.ready(drainBead(beadID, "revive and release"))

	// Tick 1: spawn the bead.
	if report := w.tick(); !hasAction(report, SpawnedKind) {
		t.Fatalf("expected spawn: actions=%v errors=%v", report.Actions, report.Errors)
	}
	lostPane := w.workerPanes(worldSlavesTab)[0].PaneID

	// Tick 2: drop the pane and fail NewPane to exercise revive failure.
	w.Zellij.RemovePane(lostPane)
	w.S.Mux = adaptFake(&spawnFailingZellij{Fake: w.Zellij, err: errs.Zellijf("zellij wedged")})
	if report := w.tick(); len(report.Errors) == 0 {
		t.Fatalf("expected revive failure error, got actions=%v", report.Actions)
	}

	// Tick 3: restore multiplexer and revive the lost run.
	w.S.Mux = adaptFake(w.Zellij)
	if report := w.tick(); !hasAction(report, "revived") {
		t.Fatalf("expected revive: actions=%v errors=%v", report.Actions, report.Errors)
	}

	// Tick 4: mark worker exited non-zero, advance past grace, release dead worker.
	w.record(beadID, events.WorkerFinished,
		map[string]any{"exit_code": 1, "spawn": w.run(beadID).SpawnToken}, events.ActorWorker)
	w.advance(10 * time.Minute)
	w.Beads.ReadyBeads = nil
	if report := w.tick(); !hasAction(report, "released-dead-worker") {
		t.Fatalf("expected released-dead-worker: actions=%v errors=%v", report.Actions, report.Errors)
	}

	// Tick 5: spawn failure releases the claim with spawn_failed.
	const failBead = "fleet-fail-1"
	w.ready(drainBead(failBead, "spawn fails"))
	w.S.Mux = adaptFake(&spawnFailingZellij{Fake: w.Zellij, err: errs.Zellijf("pane refused")})
	w.tick()

	rm := rec.Collect(t)
	type opKey struct{ op, outcome, reason string }
	counts := map[opKey]int64{}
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
				op, _ := dp.Attributes.Value(telemetry.AttrFleetOperation)
				outcome, _ := dp.Attributes.Value(telemetry.AttrOutcome)
				reason, _ := dp.Attributes.Value(telemetry.AttrFleetReason)
				counts[opKey{op.AsString(), outcome.AsString(), reason.AsString()}] += dp.Value
			}
		}
	}

	wantOps := []opKey{
		{op: "revive", outcome: "failed", reason: "revive_failed"},
		{op: "revive", outcome: "ok", reason: "none"},
		{op: "release", outcome: "ok", reason: "dead_worker"},
		{op: "release", outcome: "ok", reason: "spawn_failed"},
	}
	for _, want := range wantOps {
		if counts[want] < 1 {
			t.Errorf("%s[%+v] = %d, want >= 1 (all=%v)", telemetry.MetricFleetOperations, want, counts[want], counts)
		}
	}

	auditCounts := map[string]int{}
	for _, lr := range rec.Logs.Records() {
		auditCounts[lr.Body().AsString()]++
	}
	if auditCounts["audit.fleet.revive"] < 2 {
		t.Errorf("audit.fleet.revive count = %d, want >= 2 (failed + ok)", auditCounts["audit.fleet.revive"])
	}
	if auditCounts["audit.fleet.release"] < 2 {
		t.Errorf("audit.fleet.release count = %d, want >= 2 (dead_worker + spawn_failed)", auditCounts["audit.fleet.release"])
	}
}
