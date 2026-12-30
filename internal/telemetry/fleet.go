package telemetry

import (
	"context"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Closed-set vocabularies for dynamic fleet metric attributes. Any value outside
// its closed set is normalized to valueUnknown (or valueOther / valueNone), so
// series cardinality stays strictly bounded regardless of caller input.
var (
	fleetOperations = []string{
		"spawn", "reap", "revive", "release",
		"handoff_request", "handoff_force", "handoff_drop", "handoff_skip",
		"harness_select", "harness_failover",
		"scale_advance", "throttle_admit",
		"worker_retry", "acp_lifecycle",
	}
	fleetDecisions = []string{
		"allow", "deny", "defer", "failover", "throttle", "halt",
		"handoff", "retry", "recovered", "exhausted", "fatal", "canceled",
	}
	fleetOutcomes = []string{
		"ok", "selected", "denied", "deferred", "failed", "skipped", "retried",
	}
	fleetHarnesses = []string{
		"pi", "claude", "codex", "agy", "generic", valueNone,
	}
	fleetProviders = []string{
		"anthropic", "google-ai-ultra", "openai-codex", "agy-gemini", "agy-claude", valueNone,
	}
	fleetThrottleLevels = []string{
		valueNone, "75%", "80%", "90%", "halted", "full", "soft", "hard", "halt",
	}
	fleetErrorClasses = []string{
		"transient", "fatal", valueNone,
	}
	fleetErrorCategories = []string{
		"rate_limit", "overloaded", "timeout", "connection", "startup_eof",
		"auth", "config", "invalid_argv", "sandbox_refusal", "canceled",
		valueUnknown, valueNone,
	}
	fleetACPEvents = []string{
		"start", "complete", "error", "crash", "abort", "signal",
		"steer_delivered", "steer_rejected", "steer_error", "rate_limited",
	}
	fleetReasons = []string{
		valueNone, "provider_headroom", "required_harness", "no_compatible_harness",
		"quota_halted", "quota_throttled", "agy_fallback", "usage_throttle",
		"rate_limit", "overloaded", "timeout", "connection", "startup_eof",
		"auth", "config", "invalid_argv", "sandbox_refusal", "canceled",
		"memory_pressure", "disk_hold", "api_budget", "provider_hold", "guardrail",
		"completed", "crashed", "aborted", "signal",
		"steer_rejected", "steer_error", "parked", "kept", "bead_closed",
		"reap_hold_expired", "spawn_failed", "deferred", "dead_worker", "revive_failed",
	}
)

func normalizeFleetValue(v string, set []string, fallback string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return fallback
	}
	v = strings.ReplaceAll(v, "-", "_")
	if set != nil {
		return closedSet(v, set, fallback)
	}
	return fallback
}

func normalizeFleetHarness(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return valueNone
	}
	return closedSet(v, fleetHarnesses, valueOther)
}

func normalizeFleetProvider(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return valueNone
	}
	return closedSet(v, fleetProviders, valueOther)
}

func normalizeFleetReason(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	if v == "" {
		return valueNone
	}
	v = strings.ReplaceAll(v, "-", "_")
	return closedSet(v, fleetReasons, valueOther)
}

// FleetOperationEvent describes one fleet lifecycle operation (spawn, reap,
// handoff, etc.) recorded on MetricFleetOperations.
type FleetOperationEvent struct {
	Operation string
	Harness   string
	Provider  string
	Outcome   string
	Reason    string
}

// RecordFleetOperation increments lotan.fleet.operations with bounded
// attributes. It is a no-op when m is nil and never panics.
func RecordFleetOperation(ctx context.Context, m metric.Meter, e FleetOperationEvent) {
	defer func() { _ = recover() }()
	if m == nil {
		return
	}
	c, err := m.Int64Counter(MetricFleetOperations, metric.WithUnit("{operation}"),
		metric.WithDescription("Dynamic fleet lifecycle operations"))
	if err != nil {
		return
	}
	c.Add(ctx, 1, metric.WithAttributeSet(attribute.NewSet(
		AttrFleetOperation.String(normalizeFleetValue(e.Operation, fleetOperations, valueUnknown)),
		AttrHarnessName.String(normalizeFleetHarness(e.Harness)),
		AttrUsageProvider.String(normalizeFleetProvider(e.Provider)),
		AttrOutcome.String(normalizeFleetValue(e.Outcome, fleetOutcomes, valueUnknown)),
		AttrFleetReason.String(normalizeFleetReason(e.Reason)),
	)))
}

// HarnessSelectionEvent describes one dynamic harness selection decision.
type HarnessSelectionEvent struct {
	Harness  string
	Provider string
	Outcome  string
	Reason   string
}

// RecordHarnessSelection increments lotan.fleet.harness.selections with bounded
// attributes. It is a no-op when m is nil and never panics.
func RecordHarnessSelection(ctx context.Context, m metric.Meter, e HarnessSelectionEvent) {
	defer func() { _ = recover() }()
	if m == nil {
		return
	}
	c, err := m.Int64Counter(MetricFleetHarnessSelections, metric.WithUnit("{selection}"),
		metric.WithDescription("Dynamic harness selection decisions"))
	if err != nil {
		return
	}
	c.Add(ctx, 1, metric.WithAttributeSet(attribute.NewSet(
		AttrHarnessName.String(normalizeFleetHarness(e.Harness)),
		AttrUsageProvider.String(normalizeFleetProvider(e.Provider)),
		AttrOutcome.String(normalizeFleetValue(e.Outcome, fleetOutcomes, valueUnknown)),
		AttrFleetReason.String(normalizeFleetReason(e.Reason)),
	)))
}

// HarnessFailoverEvent describes a failover from one harness to another.
type HarnessFailoverEvent struct {
	FromHarness string
	ToHarness   string
	Provider    string
	Reason      string
}

// RecordHarnessFailover increments lotan.fleet.harness.failovers with bounded
// attributes. It is a no-op when m is nil and never panics.
func RecordHarnessFailover(ctx context.Context, m metric.Meter, e HarnessFailoverEvent) {
	defer func() { _ = recover() }()
	if m == nil {
		return
	}
	c, err := m.Int64Counter(MetricFleetHarnessFailovers, metric.WithUnit("{failover}"),
		metric.WithDescription("Dynamic harness failover transitions"))
	if err != nil {
		return
	}
	c.Add(ctx, 1, metric.WithAttributeSet(attribute.NewSet(
		AttrFleetFromHarness.String(normalizeFleetHarness(e.FromHarness)),
		AttrFleetToHarness.String(normalizeFleetHarness(e.ToHarness)),
		AttrUsageProvider.String(normalizeFleetProvider(e.Provider)),
		AttrFleetReason.String(normalizeFleetReason(e.Reason)),
	)))
}

// FleetScaleEvent describes one provider's slot target produced by the fleet
// throttle controller.
type FleetScaleEvent struct {
	Provider    string
	Level       string
	TargetSlots int
	Halted      bool
}

// RecordFleetScale records lotan.fleet.scale.target for one provider and, when
// the provider is halted or throttled below full speed, increments
// lotan.fleet.scale.decisions. It is a no-op when m is nil and never panics.
func RecordFleetScale(ctx context.Context, m metric.Meter, e FleetScaleEvent) {
	defer func() { _ = recover() }()
	if m == nil {
		return
	}
	provider := normalizeFleetProvider(e.Provider)
	level := normalizeFleetValue(e.Level, fleetThrottleLevels, valueUnknown)
	slots := int64(max(0, e.TargetSlots))

	if g, err := m.Int64Gauge(MetricFleetScaleTarget, metric.WithUnit("{slot}"),
		metric.WithDescription("Dynamic fleet slot target per provider")); err == nil {
		g.Record(ctx, slots, metric.WithAttributeSet(attribute.NewSet(
			AttrUsageProvider.String(provider),
			AttrFleetThrottleLevel.String(level),
		)))
	}

	decision := "allow"
	reason := "provider_headroom"
	if e.Halted || level == "halted" || level == "halt" {
		decision = "halt"
		reason = "quota_halted"
	} else if level != valueNone && level != "full" && level != valueUnknown {
		decision = "throttle"
		reason = "quota_throttled"
	}
	RecordThrottleDecision(ctx, m, ThrottleDecisionEvent{
		Provider: provider,
		Level:    level,
		Decision: decision,
		Reason:   reason,
	})
}

// ThrottleDecisionEvent describes one fleet scaling or admission decision.
type ThrottleDecisionEvent struct {
	Provider string
	Level    string
	Decision string
	Reason   string
}

// RecordThrottleDecision increments lotan.fleet.scale.decisions with bounded
// attributes. It is a no-op when m is nil and never panics.
func RecordThrottleDecision(ctx context.Context, m metric.Meter, e ThrottleDecisionEvent) {
	defer func() { _ = recover() }()
	if m == nil {
		return
	}
	c, err := m.Int64Counter(MetricFleetScaleDecisions, metric.WithUnit("{decision}"),
		metric.WithDescription("Fleet scaling and throttle admission decisions"))
	if err != nil {
		return
	}
	c.Add(ctx, 1, metric.WithAttributeSet(attribute.NewSet(
		AttrUsageProvider.String(normalizeFleetProvider(e.Provider)),
		AttrFleetThrottleLevel.String(normalizeFleetValue(e.Level, fleetThrottleLevels, valueUnknown)),
		AttrFleetDecision.String(normalizeFleetValue(e.Decision, fleetDecisions, valueUnknown)),
		AttrFleetReason.String(normalizeFleetReason(e.Reason)),
	)))
}

// WorkerRetryEvent describes a worker retry attempt or terminal retry outcome.
type WorkerRetryEvent struct {
	Harness        string
	ErrorClass     string
	ErrorCategory  string
	Decision       string
	BackoffSeconds float64
}

// RecordWorkerRetry increments lotan.fleet.worker.retries and, when
// BackoffSeconds > 0, records lotan.fleet.worker.retry.backoff_seconds. It is a
// no-op when m is nil and never panics.
func RecordWorkerRetry(ctx context.Context, m metric.Meter, e WorkerRetryEvent) {
	defer func() { _ = recover() }()
	if m == nil {
		return
	}
	harness := normalizeFleetHarness(e.Harness)
	errClass := normalizeFleetValue(e.ErrorClass, fleetErrorClasses, valueUnknown)
	errCat := normalizeFleetValue(e.ErrorCategory, fleetErrorCategories, valueUnknown)
	decision := normalizeFleetValue(e.Decision, fleetDecisions, valueUnknown)

	if c, err := m.Int64Counter(MetricFleetWorkerRetries, metric.WithUnit("{retry}"),
		metric.WithDescription("Worker error classification and retry decisions")); err == nil {
		c.Add(ctx, 1, metric.WithAttributeSet(attribute.NewSet(
			AttrHarnessName.String(harness),
			AttrFleetErrorClass.String(errClass),
			AttrFleetErrorCategory.String(errCat),
			AttrFleetDecision.String(decision),
		)))
	}
	if validSeconds(e.BackoffSeconds) && e.BackoffSeconds > 0 {
		if h, err := m.Float64Histogram(MetricFleetWorkerRetryBackoff, metric.WithUnit("s"),
			metric.WithDescription("Worker retry backoff duration")); err == nil {
			h.Record(ctx, e.BackoffSeconds, metric.WithAttributeSet(attribute.NewSet(
				AttrHarnessName.String(harness),
				AttrFleetErrorCategory.String(errCat),
			)))
		}
	}
}

// ACPLifecycleEvent describes an ACP worker lifecycle transition.
type ACPLifecycleEvent struct {
	Harness         string
	Event           string
	Outcome         string
	DurationSeconds float64
}

// RecordACPLifecycle increments lotan.fleet.acp.events and, when
// DurationSeconds > 0, records lotan.fleet.acp.duration. It is a no-op when m
// is nil and never panics.
func RecordACPLifecycle(ctx context.Context, m metric.Meter, e ACPLifecycleEvent) {
	defer func() { _ = recover() }()
	if m == nil {
		return
	}
	harness := normalizeFleetHarness(e.Harness)
	event := normalizeFleetValue(e.Event, fleetACPEvents, valueUnknown)
	outcome := normalizeFleetValue(e.Outcome, fleetOutcomes, valueUnknown)

	if c, err := m.Int64Counter(MetricFleetACPEvents, metric.WithUnit("{event}"),
		metric.WithDescription("ACP worker lifecycle events")); err == nil {
		c.Add(ctx, 1, metric.WithAttributeSet(attribute.NewSet(
			AttrHarnessName.String(harness),
			AttrFleetACPEvent.String(event),
			AttrOutcome.String(outcome),
		)))
	}
	if validSeconds(e.DurationSeconds) && e.DurationSeconds > 0 {
		if h, err := m.Float64Histogram(MetricFleetACPDuration, metric.WithUnit("s"),
			metric.WithDescription("ACP worker session duration")); err == nil {
			h.Record(ctx, e.DurationSeconds, metric.WithAttributeSet(attribute.NewSet(
				AttrHarnessName.String(harness),
				AttrOutcome.String(outcome),
			)))
		}
	}
}
