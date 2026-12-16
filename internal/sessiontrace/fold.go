package sessiontrace

import (
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/telemetry"
)

// Fold folds one run's journal into the scheduler-owned envelope Emission.
//
// It returns the zero Emission when the records open no session carrying a
// trace id. Otherwise the session is the records from the last opening record
// through its ending record, and the Emission carries:
//
//   - stage and wait spans, emitted incrementally: only those closed by a
//     record past opts.AfterSeq, plus (on a Final fold) those still open at the
//     session end, which close incomplete and ERROR (a parked session's wait
//     excepted);
//   - on a Final fold only: worker, step and workflow spans, the run span
//     (last, so a consumer sees the root after its children) and every
//     aggregate metric point;
//   - Watermark, the highest seq folded, to pass back as the next AfterSeq.
//
// Step and workflow spans still open at a Final fold carry
// lotan.span.incomplete and ERROR only when the run span is ERROR or the
// session ended in a release; on a clean reaped session they are plain OK.
// A session folded with Outcome lost ends at its last run.lost (Options.Now
// when none follows the opener); open stage, wait, worker, step and workflow
// spans close there incomplete and ERROR — except a stage or wait span an earlier
// incremental fold already emitted closed (by a record at or below
// Options.AfterSeq past that run.lost), which is not emitted again. An ending the journal already holds
// wins over a lost outcome.
// Span order is stages, waits, workers, steps, workflows, run.
func Fold(runID string, records []events.Event, opts Options) Emission {
	run := model.Replay(runID, records)
	sv, ok := newSessionView(runID, records, run.BeadID, opts)
	if !ok {
		return Emission{}
	}
	t := treeBuild(treeReportsOf(sv.Records, sv.Times))
	if opts.Final {
		t.close(sv.End)
	}
	out := Emission{
		TraceID: sv.Session.TraceID, Root: telemetry.IdentityRun,
		Watermark: foldWatermark(sv, opts.AfterSeq),
	}
	incremental, waits, waitsTrunc := foldIncremental(sv, opts.AfterSeq, foldExported(runID, records, run.BeadID, sv, opts))
	out.Spans = incremental
	if !opts.Final {
		return out
	}

	workers, workersTrunc := envWorkerSpans(sv)
	for _, w := range workers {
		out.Spans = append(out.Spans, w.Span)
	}
	code, _ := envRunStatus(sv)
	usage, usageTrunc := foldUsage(sv)
	fc := foldContext{
		sv: sv, t: t, workers: workers, usage: usage, calls: foldSubagentIndex(usage),
		incompleteOK: code == codes.Error || sv.Released,
	}
	steps := fc.stepSpans()
	out.Spans = append(out.Spans, steps...)
	flows := fc.workflowSpans()
	out.Spans = append(out.Spans, flows...)

	var top telemetry.WorkflowOutcome
	if t.Top.Present {
		top = t.Top.Outcome
	}
	result := envRunResult(sv, top, t.Top.Present && t.Top.Supersedes)
	metrics, metricsTrunc := foldMetrics(foldOutputs{
		sv: sv, usage: fc.usage, t: t, waits: waits, result: result, stepSpans: steps, workflowSpans: flows,
	})
	sv.Truncated = anyTrue(t.Truncated, usageTrunc, metricsTrunc, waitsTrunc, workersTrunc)
	out.Spans = append(out.Spans, envRunSpan(sv, run, result))
	out.Metrics = metrics
	return out
}

// anyTrue reports whether any of flags is true.
func anyTrue(flags ...bool) bool {
	for _, f := range flags {
		if f {
			return true
		}
	}
	return false
}

// foldWatermark is the highest seq among afterSeq and the session's records.
func foldWatermark(sv sessionView, afterSeq int64) int64 {
	watermark := afterSeq
	for _, r := range sv.Records {
		watermark = max(watermark, r.Seq)
	}
	return watermark
}

// foldIncremental returns the stage and wait spans to emit now (those closed
// past afterSeq, plus those still open at the session end, except any in
// exported, see foldExported) and every wait of the session, emitted or not,
// for the Final fold's metrics; the bool reports that the wait cap dropped a
// wait.
func foldIncremental(sv sessionView, afterSeq int64, exported map[string]bool) ([]Span, []envWait, bool) {
	var out []Span
	for _, s := range envStageSpans(sv) {
		if foldEmitNow(s, afterSeq) && !exported[s.Span.Identity] {
			out = append(out, s.Span)
		}
	}
	waits, truncated := envWaitSpans(sv)
	for _, w := range waits {
		if foldEmitNow(w.envSpan, afterSeq) && !exported[w.Span.Identity] {
			out = append(out, w.Span)
		}
	}
	return out, waits, truncated
}

// foldExported is the identities of the stage and wait spans an earlier
// incremental fold already emitted closed, when a Final lost fold cut the
// session at its last run.lost below opts.AfterSeq: those an uncut, non-Final
// view of the same records closes by a record at or below opts.AfterSeq. It is
// nil otherwise. The cut would turn each of them into an open span ending at
// the run.lost, a conflicting second version of a span id already exported OK.
func foldExported(runID string, records []events.Event, beadID string, sv sessionView, opts Options) map[string]bool {
	if !opts.Final || !sv.Lost || sv.Ending < 0 || opts.AfterSeq <= sv.EndSeq {
		return nil
	}
	prior, ok := newSessionView(runID, records, beadID, Options{Now: opts.Now, AfterSeq: opts.AfterSeq})
	if !ok {
		return nil
	}
	out := map[string]bool{}
	for _, s := range envStageSpans(prior) {
		if s.CloseSeq <= opts.AfterSeq {
			out[s.Span.Identity] = true
		}
	}
	waits, _ := envWaitSpans(prior)
	for _, w := range waits {
		if w.CloseSeq <= opts.AfterSeq {
			out[w.Span.Identity] = true
		}
	}
	return out
}

// foldEmitNow reports whether an incremental span is due: closed by a record
// past afterSeq, or still open at the session end.
func foldEmitNow(s envSpan, afterSeq int64) bool {
	return s.CloseSeq > afterSeq || s.OpenAtEnd
}

// foldContext is the Final-fold state the step and workflow spans share.
type foldContext struct {
	sv           sessionView
	t            *tree
	workers      []envWorker
	usage        []telemetry.WorkerUsage
	calls        map[foldCallKey]int64 // subagent counts per step (foldSubagentIndex)
	incompleteOK bool                  // the run span is ERROR or the session was released
}

// workerAt is the identity of the latest-started worker open around seq, else
// the run.
func (fc foldContext) workerAt(seq int64) string {
	best, id := int64(-1), telemetry.IdentityRun
	for _, w := range fc.workers {
		if w.StartSeq < seq && w.CloseSeq > seq && w.StartSeq > best {
			best, id = w.StartSeq, w.Span.Identity
		}
	}
	return id
}

// markOpen sets sp's status: incomplete and ERROR when it was open at the end
// and incomplete markers apply, plain OK otherwise.
func (fc foldContext) markOpen(sp *Span, openAtEnd bool) {
	if openAtEnd && fc.incompleteOK {
		sp.Attrs = append(sp.Attrs, telemetry.AttrSpanIncomplete.Bool(true))
		sp.Status, sp.StatusDescription = codes.Error, statusIncomplete
		return
	}
	sp.Status = codes.Ok
}

// stepSpans returns one span per tree step, parallel to t.Steps.
func (fc foldContext) stepSpans() []Span {
	steps := make([]Span, 0, len(fc.t.Steps))
	for _, s := range fc.t.Steps {
		steps = append(steps, fc.stepSpan(s))
	}
	return steps
}

func (fc foldContext) stepSpan(s treeStep) Span {
	parent := fc.workerAt(s.Seq)
	if s.Mol != "" {
		parent = telemetry.IdentityWorkflow(s.Mol)
	}
	attrs := envNewAttrs(fc.sv, 8)
	pos, label := foldPosition(s.Workflow, s.Step)
	attrs = append(attrs, pos...)
	attrs = append(attrs, telemetry.AttrStepRound.Int(s.Round))
	attrs = foldAppendNonEmpty(attrs, telemetry.AttrStepBead, s.Bead)
	attrs = foldAppendNonEmpty(attrs, telemetry.AttrStepArm, s.Arm)
	attrs = foldAppendNonEmpty(attrs, telemetry.AttrWorkflowMolecule, s.Mol)
	attrs = append(attrs, telemetry.AttrStepSubagentCalls.Int64(fc.calls[foldCallKey{s.Workflow, s.Step, int64(s.Round), s.Arm}]))
	name := "step"
	if label != "" {
		name = "step " + label
	}
	sp := Span{
		Name: name, Identity: telemetry.IdentityStep(s.Seq),
		ParentIdentity: parent, Start: s.Start, End: s.End, Attrs: attrs,
	}
	fc.markOpen(&sp, s.OpenAtEnd)
	return sp
}

// workflowSpans returns one span per tree workflow, parallel to t.Workflows.
func (fc foldContext) workflowSpans() []Span {
	flows := make([]Span, 0, len(fc.t.Workflows))
	for _, w := range fc.t.Workflows {
		flows = append(flows, fc.workflowSpan(w))
	}
	return flows
}

// workflowParent is the identity of w's parent span.
func (fc foldContext) workflowParent(w treeWorkflow) string {
	switch w.Parent.Kind {
	case treeParentStep:
		return telemetry.IdentityStep(fc.t.Steps[w.Parent.Step].Seq)
	case treeParentWorkflow:
		return telemetry.IdentityWorkflow(w.Parent.Mol)
	default:
		return fc.workerAt(fc.t.Reports[w.FirstReport].Seq)
	}
}

func (fc foldContext) workflowSpan(w treeWorkflow) Span {
	attrs := envNewAttrs(fc.sv, 7)
	name := "workflow"
	if kv, ok := telemetry.TokenAttr(telemetry.AttrWorkflow, w.Workflow); ok {
		attrs = append(attrs, kv)
		name = "workflow " + w.Workflow
	}
	attrs = append(attrs, telemetry.AttrWorkflowMolecule.String(w.Mol))
	attrs = foldAppendNonEmpty(attrs, telemetry.AttrWorkflowParentStep, w.ParentStep)
	attrs = append(attrs,
		telemetry.AttrWorkflowSteps.Int(w.Steps),
		foldOrigin(),
		telemetry.AttrWorkflowOutcome.String(string(w.Outcome)))
	sp := Span{
		Name: name, Identity: telemetry.IdentityWorkflow(w.Mol),
		ParentIdentity: fc.workflowParent(w), Start: w.Start, End: w.End, Attrs: attrs,
	}
	fc.markOpen(&sp, w.OpenAtEnd)
	return sp
}

// foldAppendNonEmpty appends key=val to attrs when val is non-empty.
func foldAppendNonEmpty(attrs []attribute.KeyValue, key attribute.Key, val string) []attribute.KeyValue {
	if val == "" {
		return attrs
	}
	return append(attrs, key.String(val))
}

// foldOrigin is the lotan.workflow.origin attribute every scheduler-synthesized
// workflow carries.
func foldOrigin() attribute.KeyValue {
	return telemetry.AttrWorkflowOrigin.String("scheduler")
}

// foldMaxSubagentsPerUsage caps the subagents[] entries read from one
// worker.usage record.
const foldMaxSubagentsPerUsage = 256

// foldUsage parses every worker.usage record of the session, in order, keeping
// at most foldMaxSubagentsPerUsage subagent entries of each; the bool is true
// when any record had more.
func foldUsage(sv sessionView) ([]telemetry.WorkerUsage, bool) {
	var out []telemetry.WorkerUsage
	truncated := false
	for _, r := range sv.Records {
		if r.Event != telemetry.WorkerUsageEvent {
			continue
		}
		if u, ok := telemetry.ParseWorkerUsage(r.Data); ok {
			if len(u.Subagents) > foldMaxSubagentsPerUsage {
				u.Subagents = u.Subagents[:foldMaxSubagentsPerUsage]
				truncated = true
			}
			out = append(out, u)
		}
	}
	return out, truncated
}

// foldCallKey names the step a subagent count belongs to: same workflow, step,
// round and arm.
type foldCallKey struct {
	workflow, step string
	round          int64
	arm            string
}

// foldSubagentIndex sums the subagent counts per foldCallKey, so a step span
// reads its total in constant time. Entries without a round or a count never
// name a step and are skipped.
func foldSubagentIndex(usage []telemetry.WorkerUsage) map[foldCallKey]int64 {
	out := map[foldCallKey]int64{}
	for _, u := range usage {
		for _, sa := range u.Subagents {
			if sa.Round == nil || sa.Count == nil {
				continue
			}
			out[foldCallKey{sa.Workflow, sa.Step, *sa.Round, sa.Arm}] += *sa.Count
		}
	}
	return out
}

// foldPosition returns the lotan.workflow and lotan.workflow.step attributes of
// a derived position, each only when telemetry.TokenAttr accepts it (R11
// bounded derivation), and the label "<wf>.<st>" when both do, else "".
func foldPosition(workflow, step string) (attrs []attribute.KeyValue, label string) {
	wf, wfOK := telemetry.TokenAttr(telemetry.AttrWorkflow, workflow)
	st, stOK := telemetry.TokenAttr(telemetry.AttrWorkflowStep, step)
	if wfOK {
		attrs = append(attrs, wf)
	}
	if stOK {
		attrs = append(attrs, st)
	}
	if wfOK && stOK {
		label = workflow + "." + step
	}
	return attrs, label
}
