package sessiontrace

import (
	"encoding/json"

	"go.opentelemetry.io/otel/attribute"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
)

// foldPoint builds a metric point whose attributes are own plus a copy of the
// session's aggregate-common attributes.
func foldPoint(sv sessionView, name string, value float64, own ...attribute.KeyValue) Metric {
	attrs := make([]attribute.KeyValue, 0, len(own)+len(sv.MetricCommon)+1)
	attrs = append(attrs, own...)
	attrs = append(attrs, sv.MetricCommon...)
	if kv, ok := sessionDrainEpic(sv.Records); ok {
		attrs = append(attrs, kv)
	}
	return Metric{Name: name, Value: value, Attrs: attrs}
}

// foldHasIncomplete reports whether sp carries lotan.span.incomplete.
func foldHasIncomplete(sp Span) bool {
	for _, kv := range sp.Attrs {
		if kv.Key == telemetry.AttrSpanIncomplete {
			return true
		}
	}
	return false
}

// foldOutputs groups the Final-fold outputs foldMetrics derives points from.
// stepSpans and workflowSpans are parallel to t.Steps and t.Workflows; usage
// is the session's parsed worker.usage records (foldUsage), in order.
type foldOutputs struct {
	sv            sessionView
	usage         []telemetry.WorkerUsage
	t             *tree
	waits         []envWait
	result        telemetry.RunResult
	stepSpans     []Span
	workflowSpans []Span
}

// foldMetrics derives the aggregate metric points of a Final fold. No point
// carries a bead id, run id, trace id or span id. The bool is true when the
// subagent series cap or the exhaustion cap dropped something.
func foldMetrics(f foldOutputs) ([]Metric, bool) {
	var out []Metric
	out = append(out, foldStepDurationPoints(f)...)
	out = append(out, foldRoundPoints(f.sv, f.t)...)
	out = append(out, foldWorkflowDurationPoints(f)...)
	subagents, truncated := foldSubagentPoints(f.sv, f.usage)
	out = append(out, subagents...)
	out = append(out, foldWaitPoints(f.sv, f.t, f.waits)...)
	exhaustions, exhTrunc := foldExhaustionPoints(f.sv, f.t)
	out = append(out, exhaustions...)
	stalls, stallTrunc := foldStallPoints(f.sv, f.t)
	out = append(out, stalls...)
	out = append(out, foldWallClockPoints(f.sv)...)
	out = append(out, foldPoint(f.sv, telemetry.MetricRunDuration, seconds(f.sv.Start, f.sv.End),
		telemetry.AttrRunResult.String(string(f.result))))
	return out, truncated || exhTrunc || stallTrunc
}

// foldStepDurationPoints is one step-duration point per step span.
func foldStepDurationPoints(f foldOutputs) []Metric {
	var out []Metric
	for i, sp := range f.stepSpans {
		s := f.t.Steps[i]
		outcome := "ok"
		if foldHasIncomplete(sp) {
			outcome = "incomplete"
		}
		own, _ := foldPosition(s.Workflow, s.Step)
		own = append(own, telemetry.AttrOutcome.String(outcome), foldOrigin())
		out = append(out, foldPoint(f.sv, telemetry.MetricRunStepDuration, seconds(sp.Start, sp.End), own...))
	}
	return out
}

// foldRoundPoints is one point per (phase, arm), in first-seen order, valued
// at the highest round that step reached.
func foldRoundPoints(sv sessionView, t *tree) []Metric {
	type phaseArm struct{ phase, arm string }
	var order []phaseArm
	maxRound := map[phaseArm]int{}
	firstStep := map[phaseArm]treeStep{}
	for _, s := range t.Steps {
		k := phaseArm{s.Workflow + "." + s.Step, s.Arm}
		if _, seen := maxRound[k]; !seen {
			order = append(order, k)
			firstStep[k] = s
		}
		maxRound[k] = max(maxRound[k], s.Round)
	}
	out := make([]Metric, 0, len(order))
	for _, k := range order {
		s := firstStep[k]
		own, _ := foldPosition(s.Workflow, s.Step)
		own = append(own, foldOrigin())
		out = append(out, foldPoint(sv, telemetry.MetricRunStepRounds, float64(maxRound[k]), own...))
	}
	return out
}

// foldWorkflowDurationPoints is one workflow-duration point per workflow span.
func foldWorkflowDurationPoints(f foldOutputs) []Metric {
	out := make([]Metric, 0, len(f.workflowSpans))
	for i, sp := range f.workflowSpans {
		w := f.t.Workflows[i]
		var own []attribute.KeyValue
		if kv, ok := telemetry.TokenAttr(telemetry.AttrWorkflow, w.Workflow); ok {
			own = append(own, kv)
		}
		own = append(own, telemetry.AttrOutcome.String(string(w.Outcome)), foldOrigin())
		out = append(out, foldPoint(f.sv, telemetry.MetricWorkflowDuration, seconds(sp.Start, sp.End), own...))
	}
	return out
}

// foldSubKey keys the subagent sums: workflow, step and persona.
type foldSubKey struct{ workflow, step, persona string }

// foldMaxSubagentKeys caps the distinct (workflow, step, persona) series per
// session.
const foldMaxSubagentKeys = 256

// foldSubagentPoints sums the counted subagents of real (non-end) steps per
// workflow, step and persona, in first-seen order. A key first seen once
// foldMaxSubagentKeys exist is dropped and the bool reports it.
func foldSubagentPoints(sv sessionView, usage []telemetry.WorkerUsage) ([]Metric, bool) {
	truncated := false
	var order []foldSubKey
	sum := map[foldSubKey]int64{}
	for _, u := range usage {
		for _, sa := range u.Subagents {
			k, ok := foldSubagentKey(sa)
			if !ok {
				continue
			}
			if _, seen := sum[k]; !seen {
				if len(order) >= foldMaxSubagentKeys {
					truncated = true
					continue
				}
				order = append(order, k)
			}
			sum[k] += *sa.Count
		}
	}
	out := make([]Metric, 0, len(order))
	for _, k := range order {
		own, _ := foldPosition(k.workflow, k.step)
		if k.persona != "" {
			own = append(own, telemetry.AttrGenAIAgentName.String(k.persona))
		}
		out = append(out, foldPoint(sv, telemetry.MetricRunStepSubagents, float64(sum[k]), own...))
	}
	return out, truncated
}

// foldSubagentKey keys a subagent count; ok is false when it has no count or
// names no real step.
func foldSubagentKey(sa telemetry.SubagentUsage) (foldSubKey, bool) {
	if sa.Count == nil {
		return foldSubKey{}, false
	}
	if _, step, ok := treeSplitPhase(sa.Workflow + "." + sa.Step); !ok || step == treeEndStep {
		return foldSubKey{}, false
	}
	persona, ok := telemetry.SafeToken(sa.Persona)
	if !ok {
		persona = ""
	}
	return foldSubKey{sa.Workflow, sa.Step, persona}, true
}

// foldStepAttrs is the workflow and step attributes of t.Steps[cur], or nil
// when cur is negative.
func foldStepAttrs(t *tree, cur int) []attribute.KeyValue {
	if cur < 0 {
		return nil
	}
	attrs, _ := foldPosition(t.Steps[cur].Workflow, t.Steps[cur].Step)
	return attrs
}

// foldWaitPoints is one wait-duration point per wait, attributed to the step
// current when it opened.
func foldWaitPoints(sv sessionView, t *tree, waits []envWait) []Metric {
	out := make([]Metric, 0, len(waits))
	for _, w := range waits {
		own := []attribute.KeyValue{telemetry.AttrWaitKind.String(w.Kind)}
		own = append(own, foldStepAttrs(t, t.currentBefore(w.OpenSeq))...)
		out = append(out, foldPoint(sv, telemetry.MetricRunWaitDuration,
			seconds(w.Span.Start, w.Span.End), own...))
	}
	return out
}

// foldMaxExhaustionPoints caps the exhaustion points of one session.
const foldMaxExhaustionPoints = 256

// foldExhaustionPoints is one point per run.exhausted, attributed to the step
// its "at" names, else to the step current before it; at most
// foldMaxExhaustionPoints points, the first in record order; the bool reports
// a dropped one.
func foldExhaustionPoints(sv sessionView, t *tree) ([]Metric, bool) {
	var out []Metric
	truncated := false
	for _, r := range sv.Records {
		if r.Event != events.RunExhausted {
			continue
		}
		if len(out) == foldMaxExhaustionPoints {
			truncated = true
			break
		}
		var own []attribute.KeyValue
		if wf, st, ok := treeSplitPhase(dataString(r.Data, "at")); ok && st != treeEndStep {
			own, _ = foldPosition(wf, st)
		} else {
			own = foldStepAttrs(t, t.currentBefore(r.Seq))
		}
		out = append(out, foldPoint(sv, telemetry.MetricRunExhaustions, 1, own...))
	}
	return out, truncated
}

// foldMaxStallPoints caps the stall points of one session.
const foldMaxStallPoints = foldMaxExhaustionPoints

// foldStallPoints is one point per run.stalled, attributed to the step current
// before it; at most foldMaxStallPoints points, the first in record order; the
// bool reports a dropped one.
func foldStallPoints(sv sessionView, t *tree) ([]Metric, bool) {
	var out []Metric
	truncated := false
	for _, r := range sv.Records {
		if r.Event != events.RunStalled {
			continue
		}
		if len(out) == foldMaxStallPoints {
			truncated = true
			break
		}
		out = append(out, foldPoint(sv, telemetry.MetricRunStalls, 1, foldStepAttrs(t, t.currentBefore(r.Seq))...))
	}
	return out, truncated
}

// foldWallClockPoints is one wall-clock observation (seconds) per run.summary
// record, attributed to its lane when that passes the token grammar.
func foldWallClockPoints(sv sessionView) []Metric {
	var out []Metric
	for _, r := range sv.Records {
		if r.Event != events.RunSummary {
			continue
		}
		secs, ok := dataSeconds(r.Data, "wall_clock_seconds")
		if !ok {
			continue
		}
		var own []attribute.KeyValue
		if kv, ok := telemetry.TokenAttr(telemetry.AttrBuildLane, dataString(r.Data, "lane")); ok {
			own = append(own, kv)
		}
		out = append(out, foldPoint(sv, telemetry.MetricRunWallClock, secs, own...))
	}
	return out
}

// dataSeconds reads a non-negative number (integer or fractional) from data.
func dataSeconds(data map[string]any, key string) (float64, bool) {
	var v float64
	switch n := data[key].(type) {
	case json.Number:
		f, err := n.Float64()
		if err != nil {
			return 0, false
		}
		v = f
	case float64:
		v = n
	default:
		i, ok := events.IntValue(n)
		if !ok {
			return 0, false
		}
		v = float64(i)
	}
	return v, v >= 0
}
