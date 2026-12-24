package telemetry

import (
	"context"
	"sync"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// DevOps metric names (unit-suffix-free OTel names so Prometheus exports
// canonical unit suffixes without double-suffixing).
const (
	MetricDevOpsCIRunDuration           = "lotan.devops.ci.run.duration"
	MetricDevOpsCIQueueDuration         = "lotan.devops.ci.queue.duration"
	MetricDevOpsCIRuns                  = "lotan.devops.ci.runs"
	MetricDevOpsCIReruns                = "lotan.devops.ci.reruns"
	MetricDevOpsCICacheHitRatio         = "lotan.devops.ci.cache_hit_ratio"
	MetricDevOpsTestSuiteDuration       = "lotan.devops.test.suite.duration"
	MetricDevOpsTestFlakeRate           = "lotan.devops.test.flake_rate"
	MetricDevOpsFlakeWaste              = "lotan.devops.flake.waste"
	MetricDevOpsSLOComplianceRatio      = "lotan.devops.slo.compliance_ratio"
	MetricDevOpsSLOErrorBudgetRemaining = "lotan.devops.slo.error_budget_remaining"
	MetricDevOpsSLOTarget               = "lotan.devops.slo.target"
	MetricDevOpsRegressionsOpen         = "lotan.devops.regressions.open"
	MetricDevOpsRegressionsDetected     = "lotan.devops.regressions.detected"
	MetricDevOpsSelfHealWakes           = "lotan.devops.self_heal.wakes"
	MetricDevOpsSelfHealOpenBeads       = "lotan.devops.self_heal.open_beads"
	MetricDevOpsFactoryCIMergeWaitP90   = "lotan.devops.factory.ci_merge_wait_p90"
	MetricDevOpsFactoryBuildWallP90     = "lotan.devops.factory.build_wall_p90"
	MetricDevOpsFactoryRetryWasteRatio  = "lotan.devops.factory.retry_waste_ratio"
)

// Bounded-cardinality DevOps metric attribute keys.
// High-cardinality labels (head_sha, run_id, pr_number, bead_id, test_name)
// are intentionally excluded.
const (
	AttrDevOpsRepo     attribute.Key = "lotan.devops.repo"
	AttrDevOpsWorkflow attribute.Key = "lotan.devops.workflow"
	AttrDevOpsSuite    attribute.Key = "lotan.devops.suite"
	AttrDevOpsOutcome  attribute.Key = "lotan.devops.outcome"
	AttrDevOpsSignal   attribute.Key = "lotan.devops.signal"
	// AttrDevOpsSLOKind is the SLO indicator (ci_wall, ci_queue, cache_hit,
	// test_suite, flake_rate, flake_waste, factory_*) a slo.* gauge measures:
	// a closed set, so it is bounded.
	AttrDevOpsSLOKind attribute.Key = "lotan.devops.slo_kind"
)

// MaxDevOpsLabelsPerRepo caps distinct workflow or suite label values per repo
// before overflowing to DevOpsOverflowLabel ("other").
const MaxDevOpsLabelsPerRepo = 32

// DevOpsOverflowLabel is the fallback label value when a repo exceeds
// MaxDevOpsLabelsPerRepo distinct workflows or suites.
const DevOpsOverflowLabel = "other"

type devOpsLabelKey struct {
	repo      string
	dimension string
}

// DevOpsLabelLimiter bounds workflow and suite cardinality separately per repo.
type DevOpsLabelLimiter struct {
	mu   sync.Mutex
	seen map[devOpsLabelKey]map[string]struct{}
}

// NewDevOpsLabelLimiter returns an initialized DevOpsLabelLimiter.
func NewDevOpsLabelLimiter() *DevOpsLabelLimiter {
	return &DevOpsLabelLimiter{seen: make(map[devOpsLabelKey]map[string]struct{})}
}

// BoundWorkflow returns name if repo has fewer than MaxDevOpsLabelsPerRepo
// distinct workflows recorded (or name was already seen), otherwise DevOpsOverflowLabel.
func (l *DevOpsLabelLimiter) BoundWorkflow(repo, name string) string {
	return l.bound(repo, "workflow", name)
}

// BoundSuite returns name if repo has fewer than MaxDevOpsLabelsPerRepo
// distinct suites recorded (or name was already seen), otherwise DevOpsOverflowLabel.
func (l *DevOpsLabelLimiter) BoundSuite(repo, name string) string {
	return l.bound(repo, "suite", name)
}

func (l *DevOpsLabelLimiter) bound(repo, dimension, name string) string {
	if name == "" {
		return DevOpsOverflowLabel
	}
	if l == nil {
		return name
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.seen == nil {
		l.seen = make(map[devOpsLabelKey]map[string]struct{})
	}
	key := devOpsLabelKey{repo: repo, dimension: dimension}
	set := l.seen[key]
	if set == nil {
		set = make(map[string]struct{})
		l.seen[key] = set
	}
	if _, ok := set[name]; ok {
		return name
	}
	if len(set) >= MaxDevOpsLabelsPerRepo {
		return DevOpsOverflowLabel
	}
	set[name] = struct{}{}
	return name
}

var defaultDevOpsLimiter = NewDevOpsLabelLimiter()

// DevOpsEvent carries a single CI/test/regression/self-heal event observation.
type DevOpsEvent struct {
	Repo               string
	Workflow           string
	Suite              string
	Outcome            string
	Signal             string
	CIRunDurationSec   float64
	CIQueueDurationSec float64
	CIRuns             int64
	CIReruns           int64
	TestSuiteDurSec    float64
	RegressionsDetect  int64
	SelfHealWakes      int64
}

// DevOpsSnapshot carries point-in-time gauge observations for a repo/workflow/suite.
// The slo.* gauges carry SLOKind and, when set, the bounded Workflow and Suite
// their SLO is scoped to; FlakeWasteMin is the repository's rolling wasted
// minutes (a gauge, not a running total).
type DevOpsSnapshot struct {
	Repo                    string
	Workflow                string
	Suite                   string
	SLOKind                 string
	CICacheHitRatio         *float64
	TestFlakeRate           *float64
	FlakeWasteMin           *float64
	SLOComplianceRatio      *float64
	SLOErrorBudgetRemaining *float64
	SLOTargetSec            *float64
	RegressionsOpen         *int64
	SelfHealOpenBeads       *int64
	FactoryCIMergeWaitP90   *float64
	FactoryBuildWallP90     *float64
	FactoryRetryWasteRatio  *float64
}

// RecordDevOpsEvent records event-based lotan.devops.* metrics on m.
// It is never-fatal: a nil meter or instrument error is silently ignored.
func RecordDevOpsEvent(ctx context.Context, m metric.Meter, ev DevOpsEvent, limiter *DevOpsLabelLimiter) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if limiter == nil {
		limiter = defaultDevOpsLimiter
	}

	if ev.CIRunDurationSec > 0 || ev.CIQueueDurationSec > 0 || ev.CIRuns > 0 || ev.CIReruns > 0 {
		wf := limiter.BoundWorkflow(ev.Repo, ev.Workflow)
		ciAttrs := metric.WithAttributes(
			AttrDevOpsRepo.String(ev.Repo),
			AttrDevOpsWorkflow.String(wf),
			AttrDevOpsOutcome.String(ev.Outcome),
		)
		if ev.CIRunDurationSec > 0 {
			if h, err := m.Float64Histogram(MetricDevOpsCIRunDuration, metric.WithUnit("s")); err == nil {
				h.Record(ctx, ev.CIRunDurationSec, ciAttrs)
			}
		}
		if ev.CIQueueDurationSec > 0 {
			if h, err := m.Float64Histogram(MetricDevOpsCIQueueDuration, metric.WithUnit("s")); err == nil {
				h.Record(ctx, ev.CIQueueDurationSec, ciAttrs)
			}
		}
		if ev.CIRuns > 0 {
			if c, err := m.Int64Counter(MetricDevOpsCIRuns, metric.WithUnit("{run}")); err == nil {
				c.Add(ctx, ev.CIRuns, ciAttrs)
			}
		}
		if ev.CIReruns > 0 {
			if c, err := m.Int64Counter(MetricDevOpsCIReruns, metric.WithUnit("{run}")); err == nil {
				c.Add(ctx, ev.CIReruns, ciAttrs)
			}
		}
	}
	if ev.TestSuiteDurSec > 0 {
		suiteAttrs := metric.WithAttributes(
			AttrDevOpsRepo.String(ev.Repo),
			AttrDevOpsSuite.String(limiter.BoundSuite(ev.Repo, ev.Suite)),
			AttrDevOpsOutcome.String(ev.Outcome),
		)
		if h, err := m.Float64Histogram(MetricDevOpsTestSuiteDuration, metric.WithUnit("s")); err == nil {
			h.Record(ctx, ev.TestSuiteDurSec, suiteAttrs)
		}
	}
	if ev.RegressionsDetect > 0 {
		regAttrs := metric.WithAttributes(
			AttrDevOpsRepo.String(ev.Repo),
			AttrDevOpsSignal.String(ev.Signal),
		)
		if c, err := m.Int64Counter(MetricDevOpsRegressionsDetected, metric.WithUnit("{regression}")); err == nil {
			c.Add(ctx, ev.RegressionsDetect, regAttrs)
		}
	}
	if ev.SelfHealWakes > 0 {
		wakeAttrs := metric.WithAttributes(
			AttrDevOpsRepo.String(ev.Repo),
			AttrDevOpsSignal.String(ev.Signal),
		)
		if c, err := m.Int64Counter(MetricDevOpsSelfHealWakes, metric.WithUnit("{wake}")); err == nil {
			c.Add(ctx, ev.SelfHealWakes, wakeAttrs)
		}
	}
}

// RecordDevOpsSnapshot records gauge-based lotan.devops.* metrics on m.
// It is never-fatal: a nil meter or instrument error is silently ignored.
func RecordDevOpsSnapshot(ctx context.Context, m metric.Meter, snap DevOpsSnapshot, limiter *DevOpsLabelLimiter) {
	if m == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if limiter == nil {
		limiter = defaultDevOpsLimiter
	}

	repoOpt := metric.WithAttributes(AttrDevOpsRepo.String(snap.Repo))
	if snap.CICacheHitRatio != nil {
		wf := limiter.BoundWorkflow(snap.Repo, snap.Workflow)
		wfOpt := metric.WithAttributes(AttrDevOpsRepo.String(snap.Repo), AttrDevOpsWorkflow.String(wf))
		recordF64Gauge(ctx, m, MetricDevOpsCICacheHitRatio, "1", snap.CICacheHitRatio, wfOpt)
	}
	if snap.SLOComplianceRatio != nil || snap.SLOErrorBudgetRemaining != nil || snap.SLOTargetSec != nil {
		attrs := []attribute.KeyValue{AttrDevOpsRepo.String(snap.Repo), AttrDevOpsSLOKind.String(snap.SLOKind)}
		if snap.Workflow != "" {
			attrs = append(attrs, AttrDevOpsWorkflow.String(limiter.BoundWorkflow(snap.Repo, snap.Workflow)))
		}
		if snap.Suite != "" {
			attrs = append(attrs, AttrDevOpsSuite.String(limiter.BoundSuite(snap.Repo, snap.Suite)))
		}
		sloOpt := metric.WithAttributes(attrs...)
		recordF64Gauge(ctx, m, MetricDevOpsSLOComplianceRatio, "1", snap.SLOComplianceRatio, sloOpt)
		recordF64Gauge(ctx, m, MetricDevOpsSLOErrorBudgetRemaining, "1", snap.SLOErrorBudgetRemaining, sloOpt)
		recordF64Gauge(ctx, m, MetricDevOpsSLOTarget, "s", snap.SLOTargetSec, sloOpt)
	}
	if snap.TestFlakeRate != nil {
		suite := limiter.BoundSuite(snap.Repo, snap.Suite)
		suiteOpt := metric.WithAttributes(AttrDevOpsRepo.String(snap.Repo), AttrDevOpsSuite.String(suite))
		recordF64Gauge(ctx, m, MetricDevOpsTestFlakeRate, "1", snap.TestFlakeRate, suiteOpt)
	}
	recordF64Gauge(ctx, m, MetricDevOpsFlakeWaste, "min", snap.FlakeWasteMin, repoOpt)
	recordI64Gauge(ctx, m, MetricDevOpsRegressionsOpen, "{regression}", snap.RegressionsOpen, repoOpt)
	recordI64Gauge(ctx, m, MetricDevOpsSelfHealOpenBeads, "{bead}", snap.SelfHealOpenBeads, repoOpt)
	recordF64Gauge(ctx, m, MetricDevOpsFactoryCIMergeWaitP90, "s", snap.FactoryCIMergeWaitP90, repoOpt)
	recordF64Gauge(ctx, m, MetricDevOpsFactoryBuildWallP90, "s", snap.FactoryBuildWallP90, repoOpt)
	recordF64Gauge(ctx, m, MetricDevOpsFactoryRetryWasteRatio, "1", snap.FactoryRetryWasteRatio, repoOpt)
}

func recordF64Gauge(ctx context.Context, m metric.Meter, name, unit string, val *float64, opt metric.RecordOption) {
	if val == nil {
		return
	}
	if g, err := m.Float64Gauge(name, metric.WithUnit(unit)); err == nil {
		g.Record(ctx, *val, opt)
	}
}

func recordI64Gauge(ctx context.Context, m metric.Meter, name, unit string, val *int64, opt metric.RecordOption) {
	if val == nil {
		return
	}
	if g, err := m.Int64Gauge(name, metric.WithUnit(unit)); err == nil {
		g.Record(ctx, *val, opt)
	}
}
