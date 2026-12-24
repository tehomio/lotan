package devops

import (
	"fmt"
	"math"
	"time"
)

// SLO indicators evaluated by EvaluateSLO / EvaluateScalarSLO.
const (
	IndicatorCIWall           = "ci_wall"
	IndicatorCIQueue          = "ci_queue"
	IndicatorTestSuite        = "test_suite"
	IndicatorCacheHit         = "cache_hit"
	IndicatorFlakeWaste       = "flake_waste"
	IndicatorFlakeRate        = "flake_rate"
	IndicatorFactoryCIWait    = "factory_ci_wait"
	IndicatorFactoryBuildWall = "factory_build_wall"
)

// SLO evaluation defaults.
const (
	// DefaultSLOWindow is the rolling evaluation window.
	DefaultSLOWindow = 7 * 24 * time.Hour
	// MinLatencySamples is the fewest in-window observations for a latency
	// verdict (p50/p90/compliance).
	MinLatencySamples = 5
	// MinCacheSamples is the fewest in-window observations for a cache verdict.
	MinCacheSamples = 10
	// DefaultTargetCompliance is the good-event objective for an explicit
	// per-observation cap (lifecycle min_slo_compliance_ratio default).
	DefaultTargetCompliance = 0.95
)

// Breach reasons reported in SLOResult.Reasons.
const (
	ReasonP50        = "p50"
	ReasonP90        = "p90"
	ReasonCompliance = "compliance"
	ReasonCacheRatio = "cache_hit_ratio"
	ReasonOverLimit  = "over_limit"
)

// SLOTarget is one objective. Latency indicators use P50Max/P90Max/EventMax
// (series units, normally ms); IndicatorCacheHit uses MinRatio. Zero fields
// are unset.
type SLOTarget struct {
	Indicator string
	Subject   string
	// P50Max and P90Max bound the rolling nearest-rank percentiles.
	P50Max float64
	P90Max float64
	// EventMax is the per-observation good-event bound. When 0 it falls back
	// to P90Max, then P50Max.
	EventMax float64
	// MinRatio is the cache-hit ratio floor (cache_hit only).
	MinRatio float64
	// TargetCompliance is the good-event objective. When 0 it is
	// DefaultTargetCompliance for an explicit EventMax, 0.90 when the bound
	// falls back to P90Max and 0.50 when it falls back to P50Max, so a
	// percentile target and its compliance objective agree exactly.
	TargetCompliance float64
}

// SLOObservation is one timestamped value. For cache_hit, Value is 1 for a
// hit and 0 for a miss (or a per-run ratio in [0,1]).
type SLOObservation struct {
	At    time.Time
	Value float64
}

// SLOResult is an objective's verdict over the window.
type SLOResult struct {
	Indicator string
	Subject   string
	// Samples counts in-window observations; Insufficient is set below the
	// minimum, in which case nothing is breached and the budget is full.
	Samples      int
	Insufficient bool
	P50          float64
	P90          float64
	// Ratio is the cache hit ratio (cache_hit only).
	Ratio float64
	// ComplianceRatio is the fraction of good observations (cache_hit: the
	// hit ratio; scalar: limit/observed capped at 1).
	ComplianceRatio float64
	// TargetCompliance is the objective ComplianceRatio is held to.
	TargetCompliance float64
	// ErrorBudgetRemaining is clamp01(1-(1-compliance)/(1-target)).
	ErrorBudgetRemaining float64
	Breached             bool
	Reasons              []string
}

// ErrorBudgetRemaining returns clamp01(1 - (1-compliance)/(1-target)).
func ErrorBudgetRemaining(compliance, target float64) float64 {
	if target >= 1 {
		if compliance >= 1 {
			return 1
		}
		return 0
	}
	return clamp01(1 - (1-compliance)/(1-target))
}

func clamp01(v float64) float64 {
	switch {
	case math.IsNaN(v) || v < 0:
		return 0
	case v > 1:
		return 1
	}
	return v
}

// EvaluateSLO evaluates target over the observations in (now-window, now]
// (window 0 means DefaultSLOWindow). Latency objectives need
// MinLatencySamples observations and breach when the p50 or p90 exceeds its
// bound or compliance falls below the target; cache_hit needs
// MinCacheSamples and breaches when the hit ratio is below MinRatio.
func EvaluateSLO(target SLOTarget, obs []SLOObservation, now time.Time, window time.Duration) (SLOResult, error) {
	if window <= 0 {
		window = DefaultSLOWindow
	}
	if err := target.validate(); err != nil {
		return SLOResult{}, err
	}
	var vals []float64
	start := now.Add(-window)
	for _, o := range obs {
		if o.At.After(start) && !o.At.After(now) && !math.IsNaN(o.Value) && !math.IsInf(o.Value, 0) {
			vals = append(vals, o.Value)
		}
	}
	res := SLOResult{Indicator: target.Indicator, Subject: target.Subject, Samples: len(vals), ComplianceRatio: 1, ErrorBudgetRemaining: 1}
	if target.Indicator == IndicatorCacheHit {
		return evalCache(res, target, vals), nil
	}
	return evalLatency(res, target, vals), nil
}

func (t SLOTarget) validate() error {
	fields := []struct {
		name string
		v    float64
	}{{"p50_max", t.P50Max}, {"p90_max", t.P90Max}, {"event_max", t.EventMax}, {"min_ratio", t.MinRatio}, {"target_compliance", t.TargetCompliance}}
	for _, f := range fields {
		if math.IsNaN(f.v) || math.IsInf(f.v, 0) || f.v < 0 {
			return fmt.Errorf("devops: slo %s %s must be a finite value >= 0", t.Indicator, f.name)
		}
	}
	if t.MinRatio > 1 || t.TargetCompliance > 1 {
		return fmt.Errorf("devops: slo %s ratios must be <= 1", t.Indicator)
	}
	if t.Indicator == IndicatorCacheHit && t.MinRatio == 0 {
		return fmt.Errorf("devops: slo %s needs min_ratio", t.Indicator)
	}
	if t.Indicator != IndicatorCacheHit && t.P50Max == 0 && t.P90Max == 0 && t.EventMax == 0 {
		return fmt.Errorf("devops: slo %s needs p50_max, p90_max or event_max", t.Indicator)
	}
	return nil
}

func evalCache(res SLOResult, t SLOTarget, vals []float64) SLOResult {
	res.TargetCompliance = t.MinRatio
	if len(vals) < MinCacheSamples {
		res.Insufficient = true
		return res
	}
	var sum float64
	for _, v := range vals {
		sum += clamp01(v)
	}
	res.Ratio = sum / float64(len(vals))
	res.ComplianceRatio = res.Ratio
	res.ErrorBudgetRemaining = ErrorBudgetRemaining(res.Ratio, t.MinRatio)
	if res.Ratio < t.MinRatio {
		res.Breached = true
		res.Reasons = append(res.Reasons, ReasonCacheRatio)
	}
	return res
}

func evalLatency(res SLOResult, t SLOTarget, vals []float64) SLOResult {
	bound, target := t.EventMax, t.TargetCompliance
	switch {
	case bound > 0:
		if target == 0 {
			target = DefaultTargetCompliance
		}
	case t.P90Max > 0:
		bound = t.P90Max
		if target == 0 {
			target = 0.90
		}
	default:
		bound = t.P50Max
		if target == 0 {
			target = 0.50
		}
	}
	res.TargetCompliance = target
	if len(vals) < MinLatencySamples {
		res.Insufficient = true
		return res
	}
	res.P50 = Percentile(vals, 0.5)
	res.P90 = Percentile(vals, 0.9)
	good := 0
	for _, v := range vals {
		if v <= bound {
			good++
		}
	}
	res.ComplianceRatio = float64(good) / float64(len(vals))
	res.ErrorBudgetRemaining = ErrorBudgetRemaining(res.ComplianceRatio, target)
	if t.P50Max > 0 && res.P50 > t.P50Max {
		res.Reasons = append(res.Reasons, ReasonP50)
	}
	if t.P90Max > 0 && res.P90 > t.P90Max {
		res.Reasons = append(res.Reasons, ReasonP90)
	}
	if res.ComplianceRatio < target {
		res.Reasons = append(res.Reasons, ReasonCompliance)
	}
	res.Breached = len(res.Reasons) > 0
	return res
}

// EvaluateScalarSLO evaluates an aggregate against an upper limit, such as
// flake waste minutes per week or a flake rate. The limit is the whole error
// budget: ErrorBudgetRemaining is clamp01(1-observed/limit),
// ComplianceRatio is min(1, limit/observed) and the objective breaches when
// observed exceeds limit. A limit <= 0, NaN or Inf is unset and never
// breaches.
func EvaluateScalarSLO(indicator, subject string, observed, limit float64) SLOResult {
	res := SLOResult{Indicator: indicator, Subject: subject, Samples: 1, ComplianceRatio: 1, TargetCompliance: 1, ErrorBudgetRemaining: 1}
	if !(limit > 0) || math.IsInf(limit, 0) || math.IsNaN(observed) {
		return res
	}
	res.ErrorBudgetRemaining = clamp01(1 - observed/limit)
	if observed > limit {
		res.ComplianceRatio = limit / observed
		res.Breached = true
		res.Reasons = []string{ReasonOverLimit}
	}
	return res
}

// RunRecord is one Layer 1 CI run attempt. DurationMS is the total
// wall-clock including QueueMS, matching Report.
type RunRecord struct {
	RunID       string
	Attempt     int
	Workflow    string
	Branch      string
	HeadSHA     string
	Conclusion  string
	CompletedAt time.Time
	DurationMS  int64
	QueueMS     int64
	CacheHit    *bool
}

// RunMS is the attempt's execution time without queue wait.
func (r RunRecord) RunMS() int64 { return RunMS(r.DurationMS, r.QueueMS) }

// SplitQueue separates runs into execution-time (ci_wall) and queue-wait
// (ci_queue) observations stamped at CompletedAt, so runner congestion never
// reads as a code latency regression.
func SplitQueue(runs []RunRecord) (run, queue []SLOObservation) {
	run = make([]SLOObservation, 0, len(runs))
	queue = make([]SLOObservation, 0, len(runs))
	for _, r := range runs {
		run = append(run, SLOObservation{At: r.CompletedAt, Value: float64(r.RunMS())})
		queue = append(queue, SLOObservation{At: r.CompletedAt, Value: float64(max(0, r.QueueMS))})
	}
	return run, queue
}

// CacheObservations returns cache_hit observations (1 hit, 0 miss) for runs
// that reported a cache result; unreported runs are skipped, not misses.
func CacheObservations(runs []RunRecord) []SLOObservation {
	var out []SLOObservation
	for _, r := range runs {
		if r.CacheHit == nil {
			continue
		}
		v := 0.0
		if *r.CacheHit {
			v = 1
		}
		out = append(out, SLOObservation{At: r.CompletedAt, Value: v})
	}
	return out
}

// ReportLimits are per-run hard caps checked by CheckReport, in milliseconds;
// zero disables a cap.
type ReportLimits struct {
	// MaxDurationMS caps the run's total duration (suite max_duration_seconds).
	MaxDurationMS int64
	// MaxRunMS caps execution time without queue wait.
	MaxRunMS int64
	// MaxQueueMS caps runner queue wait.
	MaxQueueMS int64
	// MaxTestMS caps any single test (suite max_test_seconds).
	MaxTestMS int64
}

// Violation is one CheckReport breach. Test is the QualifiedName for a
// per-test breach and empty otherwise.
type Violation struct {
	Indicator string
	Test      string
	ValueMS   int64
	LimitMS   int64
}

// CheckReport applies single-run hard caps to a report, in a stable order:
// duration, run, queue, then tests in report order.
func CheckReport(r Report, lim ReportLimits) []Violation {
	var out []Violation
	check := func(ind string, v, limit int64) {
		if limit > 0 && v > limit {
			out = append(out, Violation{Indicator: ind, ValueMS: v, LimitMS: limit})
		}
	}
	check(IndicatorTestSuite, r.DurationMS, lim.MaxDurationMS)
	check(IndicatorCIWall, r.RunMS(), lim.MaxRunMS)
	check(IndicatorCIQueue, r.QueueMS, lim.MaxQueueMS)
	if lim.MaxTestMS > 0 {
		for _, t := range r.Tests {
			if t.DurationMS > lim.MaxTestMS {
				out = append(out, Violation{Indicator: IndicatorTestSuite, Test: t.QualifiedName(), ValueMS: t.DurationMS, LimitMS: lim.MaxTestMS})
			}
		}
	}
	return out
}
