package telemetry

import (
	"context"
	"math"
	"regexp"
	"slices"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// RunEnd is what one finished run contributes to the run-end instruments. It
// is independent of the runrecord package: the finalizer maps a record onto it.
// A nil map records nothing for its instrument.
type RunEnd struct {
	// Workflow is research, build or deploy; anything else is exported as unknown.
	Workflow string
	// Lane is the Build lane (direct, single or multi; else unknown). It is
	// exported as none for research and deploy.
	Lane string
	// Outcome is the run's outcome token; a value that is not a bounded token
	// is exported as unknown.
	Outcome string
	// Fingerprint is the composite12 config fingerprint; a value that is not
	// 12 lowercase hex digits is exported as unknown.
	Fingerprint string
	// TimeSeconds is the run's seconds by time class.
	TimeSeconds map[string]float64
	// PhaseActiveSeconds is the agent-active seconds by workflow phase.
	PhaseActiveSeconds map[string]float64
	// TokensByPhase is the token count by workflow phase, then token type.
	TokensByPhase map[string]map[string]int64
	// Findings is the review finding count by severity. A key of the form
	// <source>:<severity> counts under its severity part.
	Findings map[string]int64
}

const (
	valueUnknown = "unknown"
	valueOther   = "other"
	valueNone    = "none"
)

var (
	runEndWorkflows   = []string{"research", "build", "deploy"}
	runEndBuildLanes  = []string{"direct", "single", "multi"}
	runEndTimeClasses = []string{"human_wait", "ci_merge_wait", "scheduler_overhead", "agent_active", "unattributed"}
	runEndPhases      = []string{"intake", "plan", "implement", "review", "ship", "deploy", "close", valueUnknown}
	runEndTokenTypes  = []string{"input", "output", "cache_read", "cache_write", "reasoning"}
	runEndSeverities  = []string{"must-fix", "should-fix", "nit", "critical", "material", "advisory"}

	runEndFingerprint = regexp.MustCompile(`^[0-9a-f]{12}$`)
)

// closedSet returns v when it is in set, else fallback.
func closedSet(v string, set []string, fallback string) string {
	if slices.Contains(set, v) {
		return v
	}
	return fallback
}

// RecordRunEnd records e on the run-end instruments of m: lotan.run.records,
// lotan.run.time, lotan.run.phase.active, lotan.run.tokens and
// lotan.run.review.findings. Every point carries lotan.workflow,
// lotan.build.lane, outcome and lotan.config.fingerprint, and no run, bead,
// pull-request or session identifier. A value outside its closed set is
// exported as other (severity) or unknown (everything else), never passed
// through. It never returns an error and never panics: telemetry is never
// fatal.
func RecordRunEnd(ctx context.Context, m metric.Meter, e RunEnd) {
	defer func() { _ = recover() }()
	if m == nil {
		return
	}
	attrs := e.attrBuilder()
	recordRecords(ctx, m, attrs)
	recordTime(ctx, m, e.TimeSeconds, attrs)
	recordPhaseActive(ctx, m, e.PhaseActiveSeconds, attrs)
	recordTokens(ctx, m, e.TokensByPhase, attrs)
	recordFindings(ctx, m, e.Findings, attrs)
}

// attrFn builds the measurement options for one point: the base attributes
// plus extra.
type attrFn func(extra ...attribute.KeyValue) metric.MeasurementOption

// attrBuilder normalises the base attributes (workflow, lane, outcome and
// fingerprint) of e into closed values and returns the point attribute builder.
func (e RunEnd) attrBuilder() attrFn {
	workflow := closedSet(e.Workflow, runEndWorkflows, valueUnknown)
	lane := valueNone
	switch workflow {
	case "build":
		lane = closedSet(e.Lane, runEndBuildLanes, valueUnknown)
	case valueUnknown:
		lane = valueUnknown
	}
	outcome := valueUnknown
	if v, ok := SafeToken(e.Outcome); ok {
		outcome = v
	}
	fingerprint := valueUnknown
	if runEndFingerprint.MatchString(e.Fingerprint) {
		fingerprint = e.Fingerprint
	}
	base := []attribute.KeyValue{
		AttrWorkflow.String(workflow),
		AttrBuildLane.String(lane),
		AttrOutcome.String(outcome),
		AttrConfigFingerprint.String(fingerprint),
	}
	return func(extra ...attribute.KeyValue) metric.MeasurementOption {
		all := make([]attribute.KeyValue, 0, len(base)+len(extra))
		return metric.WithAttributeSet(attribute.NewSet(append(append(all, base...), extra...)...))
	}
}

func recordRecords(ctx context.Context, m metric.Meter, attrs attrFn) {
	c, err := m.Int64Counter(MetricRunRecords, metric.WithUnit("{run}"),
		metric.WithDescription("Finished runs"))
	if err != nil {
		return
	}
	c.Add(ctx, 1, attrs())
}

func recordTime(ctx context.Context, m metric.Meter, secs map[string]float64, attrs attrFn) {
	h, err := m.Float64Histogram(MetricRunTime, metric.WithUnit("s"),
		metric.WithDescription("Seconds of a finished run by time class"))
	if err != nil {
		return
	}
	for _, class := range sortedKeys(secs) {
		if v := secs[class]; validSeconds(v) {
			h.Record(ctx, v, attrs(AttrRunTimeClass.String(closedSet(class, runEndTimeClasses, valueUnknown))))
		}
	}
}

func recordPhaseActive(ctx context.Context, m metric.Meter, secs map[string]float64, attrs attrFn) {
	h, err := m.Float64Histogram(MetricRunPhaseActive, metric.WithUnit("s"),
		metric.WithDescription("Agent-active seconds of a finished run by workflow phase"))
	if err != nil {
		return
	}
	for _, phase := range sortedKeys(secs) {
		if v := secs[phase]; validSeconds(v) && v > 0 {
			h.Record(ctx, v, attrs(AttrWorkflowPhase.String(closedSet(phase, runEndPhases, valueUnknown))))
		}
	}
}

func recordTokens(ctx context.Context, m metric.Meter, tokens map[string]map[string]int64, attrs attrFn) {
	c, err := m.Int64Counter(MetricRunTokens, metric.WithUnit("{token}"),
		metric.WithDescription("Tokens of a finished run by workflow phase and token type"))
	if err != nil {
		return
	}
	for _, phase := range sortedKeys(tokens) {
		phaseValue := closedSet(phase, runEndPhases, valueUnknown)
		byType := tokens[phase]
		for _, typ := range sortedKeys(byType) {
			if n := byType[typ]; n > 0 {
				c.Add(ctx, n, attrs(
					AttrWorkflowPhase.String(phaseValue),
					AttrTokenType.String(closedSet(typ, runEndTokenTypes, valueUnknown)),
				))
			}
		}
	}
}

func recordFindings(ctx context.Context, m metric.Meter, findings map[string]int64, attrs attrFn) {
	c, err := m.Int64Counter(MetricRunReviewFindings, metric.WithUnit("{finding}"),
		metric.WithDescription("Review findings of a finished run by severity"))
	if err != nil {
		return
	}
	for _, key := range sortedKeys(findings) {
		if n := findings[key]; n > 0 {
			sev := key[strings.LastIndexByte(key, ':')+1:]
			c.Add(ctx, n, attrs(AttrReviewSeverity.String(closedSet(sev, runEndSeverities, valueOther))))
		}
	}
}

// validSeconds reports whether v is a finite, non-negative duration.
func validSeconds(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 }

// sortedKeys returns m's keys in order, so points are recorded deterministically.
func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
