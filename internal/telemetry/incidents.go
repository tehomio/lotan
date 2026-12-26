package telemetry

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Incident metric names (unit-suffix-free OTel names so Prometheus exports
// canonical unit suffixes without double-suffixing).
const (
	MetricIncidentChecks           = "lotan.incident.checks"
	MetricIncidentCheckDuration    = "lotan.incident.check.duration"
	MetricIncidentOpen             = "lotan.incident.open"
	MetricIncidentRemediations     = "lotan.incident.remediations"
	MetricIncidentNotifications    = "lotan.incident.notifications"
	MetricIncidentRunnersConnected = "lotan.incident.runners.connected"
)

// Bounded-cardinality Incident metric attribute keys.
// High-cardinality identifiers (incident_id, job_id, fingerprint, pod,
// bead_id, commit SHAs) are intentionally excluded.
const (
	AttrIncidentRepo     attribute.Key = "lotan.incident.repo"
	AttrIncidentCheck    attribute.Key = "lotan.incident.check"
	AttrIncidentPlaybook attribute.Key = "lotan.incident.playbook"
	AttrIncidentNotifier attribute.Key = "lotan.incident.notifier"
	AttrIncidentSeverity attribute.Key = "lotan.incident.severity"
	AttrIncidentOutcome  attribute.Key = "lotan.incident.outcome"
	AttrIncidentState    attribute.Key = "lotan.incident.state"
)

// Per-repo cardinality caps before overflowing to IncidentOverflowLabel ("other").
const (
	MaxIncidentChecksPerRepo    = 32
	MaxIncidentPlaybooksPerRepo = 32
	MaxIncidentNotifiersPerRepo = 16
	IncidentOverflowLabel       = "other"
)

type incidentLabelKey struct {
	repo      string
	dimension string
}

// IncidentLabelLimiter bounds check, playbook, and notifier cardinality
// separately per repository.
type IncidentLabelLimiter struct {
	mu   sync.Mutex
	seen map[incidentLabelKey]map[string]struct{}
}

// NewIncidentLabelLimiter returns an initialized IncidentLabelLimiter.
func NewIncidentLabelLimiter() *IncidentLabelLimiter {
	return &IncidentLabelLimiter{seen: make(map[incidentLabelKey]map[string]struct{})}
}

// BoundCheck returns name if repo has fewer than MaxIncidentChecksPerRepo
// distinct checks recorded (or name was already seen), otherwise IncidentOverflowLabel.
func (l *IncidentLabelLimiter) BoundCheck(repo, name string) string {
	return l.bound(repo, "check", name, MaxIncidentChecksPerRepo)
}

// BoundPlaybook returns name if repo has fewer than MaxIncidentPlaybooksPerRepo
// distinct playbooks recorded (or name was already seen), otherwise IncidentOverflowLabel.
func (l *IncidentLabelLimiter) BoundPlaybook(repo, name string) string {
	return l.bound(repo, "playbook", name, MaxIncidentPlaybooksPerRepo)
}

// BoundNotifier returns name if repo has fewer than MaxIncidentNotifiersPerRepo
// distinct notifiers recorded (or name was already seen), otherwise IncidentOverflowLabel.
func (l *IncidentLabelLimiter) BoundNotifier(repo, name string) string {
	return l.bound(repo, "notifier", name, MaxIncidentNotifiersPerRepo)
}

func (l *IncidentLabelLimiter) bound(repo, dimension, name string, cap int) string {
	if name == "" {
		return IncidentOverflowLabel
	}
	if l == nil {
		return name
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = make(map[incidentLabelKey]map[string]struct{})
	}
	key := incidentLabelKey{repo: repo, dimension: dimension}
	set := l.seen[key]
	if set == nil {
		set = make(map[string]struct{})
		l.seen[key] = set
	}
	if _, ok := set[name]; ok {
		return name
	}
	if len(set) >= cap {
		return IncidentOverflowLabel
	}
	set[name] = struct{}{}
	return name
}

// IncidentRecorder records bounded-cardinality lotan.incident.* metrics.
// All methods are nil-safe.
type IncidentRecorder struct {
	limiter          *IncidentLabelLimiter
	checks           metric.Int64Counter
	checkDuration    metric.Float64Histogram
	open             metric.Int64Gauge
	remediations     metric.Int64Counter
	notifications    metric.Int64Counter
	runnersConnected metric.Int64Gauge
}

// NewIncidentRecorder constructs an IncidentRecorder from meter.
// Returns nil if meter is nil.
func NewIncidentRecorder(meter metric.Meter, limiter *IncidentLabelLimiter) *IncidentRecorder {
	if meter == nil {
		return nil
	}
	if limiter == nil {
		limiter = NewIncidentLabelLimiter()
	}
	checks, _ := meter.Int64Counter(
		MetricIncidentChecks,
		metric.WithUnit("{check}"),
		metric.WithDescription("Total incident watcher checks executed."),
	)
	checkDuration, _ := meter.Float64Histogram(
		MetricIncidentCheckDuration,
		metric.WithUnit("s"),
		metric.WithDescription("Duration of incident watcher checks in seconds."),
	)
	open, _ := meter.Int64Gauge(
		MetricIncidentOpen,
		metric.WithUnit("{incident}"),
		metric.WithDescription("Current number of open incidents."),
	)
	remediations, _ := meter.Int64Counter(
		MetricIncidentRemediations,
		metric.WithUnit("{remediation}"),
		metric.WithDescription("Total incident Tier 1 remediation attempts."),
	)
	notifications, _ := meter.Int64Counter(
		MetricIncidentNotifications,
		metric.WithUnit("{notification}"),
		metric.WithDescription("Total incident notifications dispatched."),
	)
	runnersConnected, _ := meter.Int64Gauge(
		MetricIncidentRunnersConnected,
		metric.WithUnit("{runner}"),
		metric.WithDescription("Current number of connected watcher runners."),
	)
	return &IncidentRecorder{
		limiter:          limiter,
		checks:           checks,
		checkDuration:    checkDuration,
		open:             open,
		remediations:     remediations,
		notifications:    notifications,
		runnersConnected: runnersConnected,
	}
}

// RecordCheck records a patrol check execution and its duration.
func (r *IncidentRecorder) RecordCheck(ctx context.Context, repo, check, outcome string, durationSec float64) {
	if r == nil {
		return
	}
	boundedCheck := r.limiter.BoundCheck(repo, check)
	attrs := metric.WithAttributes(
		AttrIncidentRepo.String(repo),
		AttrIncidentCheck.String(boundedCheck),
		AttrIncidentOutcome.String(outcome),
	)
	if r.checks != nil {
		r.checks.Add(ctx, 1, attrs)
	}
	if r.checkDuration != nil {
		r.checkDuration.Record(ctx, durationSec, attrs)
	}
}

// SetOpenIncidents records the current open incident count for a repo, severity, and state.
func (r *IncidentRecorder) SetOpenIncidents(ctx context.Context, repo, severity, state string, count int64) {
	if r == nil || r.open == nil {
		return
	}
	r.open.Record(ctx, count, metric.WithAttributes(
		AttrIncidentRepo.String(repo),
		AttrIncidentSeverity.String(severity),
		AttrIncidentState.String(state),
	))
}

// RecordRemediation records a Tier 1 remediation attempt.
func (r *IncidentRecorder) RecordRemediation(ctx context.Context, repo, playbook, outcome string) {
	if r == nil || r.remediations == nil {
		return
	}
	boundedPlaybook := r.limiter.BoundPlaybook(repo, playbook)
	r.remediations.Add(ctx, 1, metric.WithAttributes(
		AttrIncidentRepo.String(repo),
		AttrIncidentPlaybook.String(boundedPlaybook),
		AttrIncidentOutcome.String(outcome),
	))
}

// RecordNotification records an outbound notification attempt.
func (r *IncidentRecorder) RecordNotification(ctx context.Context, repo, notifier, outcome string) {
	if r == nil || r.notifications == nil {
		return
	}
	boundedNotifier := r.limiter.BoundNotifier(repo, notifier)
	r.notifications.Add(ctx, 1, metric.WithAttributes(
		AttrIncidentRepo.String(repo),
		AttrIncidentNotifier.String(boundedNotifier),
		AttrIncidentOutcome.String(outcome),
	))
}

// SetRunnersConnected records the current number of connected watcher runners.
func (r *IncidentRecorder) SetRunnersConnected(ctx context.Context, count int64) {
	if r == nil || r.runnersConnected == nil {
		return
	}
	r.runnersConnected.Record(ctx, count)
}
