package scheduler

import (
	"context"
	"strings"

	"go.opentelemetry.io/otel/metric"

	"github.com/tehomio/lotan/internal/audit"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/harness"
	"github.com/tehomio/lotan/internal/telemetry"
)

// Bounded closed-set reasons for fleet.release telemetry and audit records.
const (
	releaseReasonSpawnFailed = "spawn_failed"
	releaseReasonDeferred    = "deferred"
	releaseReasonDeadWorker  = "dead_worker"
	releaseReasonParked      = "parked"
	releaseReasonAborted     = "aborted"
	releaseReasonOther       = "other"
)

func (s *Scheduler) fleetMeter() metric.Meter {
	if s != nil && s.Telemetry != nil && s.Telemetry.Enabled() {
		return s.Telemetry.Meter()
	}
	return telemetry.Current().Meter()
}

// effectiveHarness returns the harness actually launched for a run: runHarness
// when recorded on the run, otherwise the resolved [worker] harness adapter
// kind (defaulting "" to "pi" via harness.For).
func (s *Scheduler) effectiveHarness(runHarness string) string {
	if runHarness != "" {
		return runHarness
	}
	if s == nil {
		return ""
	}
	if a, err := harness.For(s.Config.Worker.Harness); err == nil {
		return string(a.Kind())
	}
	return s.Config.Worker.Harness
}

func (s *Scheduler) auditFleet(ev audit.Event) {
	if ev.Actor == "" {
		ev.Actor = events.ActorScheduler
	}
	audit.Record(context.Background(), ev)
}

func (s *Scheduler) recordFleetOp(op, harnessName, provider, outcome, reason string) {
	telemetry.RecordFleetOperation(context.Background(), s.fleetMeter(), telemetry.FleetOperationEvent{
		Operation: op,
		Harness:   harnessName,
		Provider:  provider,
		Outcome:   outcome,
		Reason:    reason,
	})
}

func (s *Scheduler) recordFleetRelease(runID, beadID, runHarness, provider, reasonClass, detail string) {
	if beadID == "" {
		beadID = runID
	}
	if reasonClass == "" {
		reasonClass = releaseReasonOther
	}
	harnessName := s.effectiveHarness(runHarness)
	s.recordFleetOp("release", harnessName, provider, "ok", reasonClass)
	s.auditFleet(audit.Event{
		Category: audit.CategoryFleet,
		Action:   "fleet.release",
		Outcome:  audit.OutcomeOK,
		RunID:    runID,
		BeadID:   beadID,
		Harness:  harnessName,
		Provider: provider,
		Reason:   reasonClass,
		Detail:   detail,
	})
}

func (s *Scheduler) recordThrottleAdmission(provider, level, decision, reason string) {
	telemetry.RecordThrottleDecision(context.Background(), s.fleetMeter(), telemetry.ThrottleDecisionEvent{
		Provider: provider,
		Level:    level,
		Decision: decision,
		Reason:   reason,
	})
}

// holdReasonClass maps a human-readable admission hold string to a bounded
// telemetry reason token.
func holdReasonClass(hold string) string {
	lower := strings.ToLower(hold)
	switch {
	case strings.Contains(lower, "budget"):
		return "api_budget"
	case strings.Contains(lower, "disk"):
		return "disk_hold"
	case strings.Contains(lower, "memory") || strings.Contains(lower, "pressure"):
		return "memory_pressure"
	case strings.Contains(lower, "provider") || strings.Contains(lower, "rate") || strings.Contains(lower, "quota") || strings.Contains(lower, "halt"):
		return "provider_hold"
	default:
		return "guardrail"
	}
}
