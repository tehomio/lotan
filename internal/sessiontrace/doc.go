// Package sessiontrace folds a run journal into the scheduler-owned envelope
// spans and aggregate metrics.
//
// # Identity scheme
//
// Span ids are telemetry.DeriveSpanID(trace id, identity), with identities
// run, stage:<name>, worker:<spawn>, wait:<kind>:<open seq>, step:<seq>,
// workflow:<mol> and focus, so the worker wrapper can compute its span id
// before export.
//
// # Always-closed rule
//
// A Final fold closes every open span at the session's ending record (or
// Options.Now). Stage, wait and worker spans closed that way carry
// lotan.span.incomplete=true and ERROR, except a parked session's wait. Step
// and workflow spans carry those markers only when the run is ERROR or the
// session ended in run.released.
//
// A session folded with Outcome lost ends at its last run.lost (Options.Now
// when none follows the opener); its open stage, wait, worker, step and
// workflow spans close there incomplete and ERROR. An ending the journal
// already holds (parked, reaped or released) wins over a lost outcome.
//
// # Incremental emission
//
// Stage and wait spans are emitted incrementally past a watermark. Workflow,
// step, worker and run spans are emitted only by the Final fold. A Final lost
// fold does not re-emit a stage or wait span that an earlier fold emitted
// closed by a record past the run.lost at or below the watermark; the session
// still ends at the run.lost.
//
// # Bounds
//
// The journal is agent-written, so derived values are bounded. The derived
// lotan.workflow, lotan.workflow.step and gen_ai.agent.name (on the subagent
// metric) values pass telemetry.SafeToken or are omitted, and a step or
// workflow span whose name part fails falls back to the bare name "step" or
// "workflow". Every worker.phase report is read; the tree creates at most
// treeMaxSteps step spans and treeMaxWorkflows workflow spans, so late
// end reports and a top-level workflow end are still applied. Once a step
// report could not create its step (step cap reached, or its workflow
// dropped by the workflow cap), later step reports are not applied and no
// current position is attributed; later wait points, and later exhaustion
// points whose `at` names no step, carry no position, and RunGaugeFor
// reports none. Other caps, each keeping
// the earliest items unless noted: envMaxWorkerSpans worker spans,
// envMaxWaitSpans wait spans (and so wait points), foldMaxExhaustionPoints
// exhaustion points, envMaxIncidentEvents run-span events (the latest kept,
// counts exact), foldMaxSubagentsPerUsage entries per worker.usage record
// and foldMaxSubagentKeys subagent series. Any cap that fires sets
// lotan.run.truncated=true on the run span. Worker-span usage strings have
// control, format, line-separator and paragraph-separator characters
// (Unicode Cc, Cf, Zl, Zp) removed.
package sessiontrace
