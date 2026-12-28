package scheduler

import (
	"context"
	"strings"

	"go.opentelemetry.io/otel/metric"

	"github.com/tehomio/lotan/internal/audit"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
)

func (s *Scheduler) fleetMeter() metric.Meter {
	if s != nil && s.Telemetry != nil && s.Telemetry.Enabled() {
		return s.Telemetry.Meter()
	}
	return telemetry.Current().Meter()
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
