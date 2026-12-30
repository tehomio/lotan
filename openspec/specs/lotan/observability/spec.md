# Lotan Observability Specification

## Purpose

Define the observability contract lotan exposes to consumers outside its own
code: the span and log contract every harness adapter implements, the metric
names and labels the fleet emits, and the workflow-position reporting
convention. Consumers such as the lotan dashboard read this contract; they do
not define it.

## Requirements

### Requirement: Observability public surfaces change only through this specification

A change that adds, removes, renames, or materially changes a span, log field,
metric name or label, or the workflow-position convention SHALL land as a delta
against this specification, and implementations SHALL NOT diverge from it.

#### Scenario: A metric rename is spec-gated

- **WHEN** a lotan Bead renames a metric that a dashboard reads
- **THEN** it is classified `needs-spec` and lands a delta against `lotan/observability`

#### Scenario: A fix that restores specified behaviour is not spec-gated

- **WHEN** a lotan Bead fixes an emitter so it again matches this specification
- **THEN** it is classified `no-spec` and changes no requirement here

### Requirement: Session trace per work session (R1)

A work session SHALL open at `run.claimed` or `run.revived`, and that event's `data.trace_id` SHALL be a random 32-hex trace id. Every span of a scheduler session SHALL carry `lotan.bead.id` and `lotan.run.id`; manual workflow traces (R12) carry `lotan.bead.id` when their top-level workflow reported one, and never `lotan.run.id`. An opening event without `data.trace_id` SHALL produce no envelope trace and no `TRACEPARENT`.

#### Scenario: A claim opens a new session trace

- **WHEN** the scheduler appends `run.claimed` for a bead
- **THEN** its `data.trace_id` is a random 32-hex trace id
- **AND** every span emitted for that session carries `lotan.bead.id` and `lotan.run.id`

#### Scenario: A journal without a trace id produces no trace

- **WHEN** a session's opening event carries no `data.trace_id` (a pre-change journal)
- **THEN** no envelope trace is emitted for that session
- **AND** its worker environment carries no `TRACEPARENT`

### Requirement: A parked worker's exit ends its session (R1)

A session SHALL end at `run.reaped`, at `run.released`, at its last `run.lost` when the run is revived (R1 A revive ends the lost session), or when it is parked: at a `worker.finished` that follows a `run.blocked` not yet cleared by `run.unblocked`, or a `run.exhausted` not yet cleared by `run.resumed`. A parked session SHALL be folded finally and exported at that `worker.finished`, with `lotan.session.outcome=parked`; its open `wait` span ends there without `lotan.span.incomplete` or ERROR. The run keeps its claim, and the `run.revived` that later resumes it opens a new session linked to the parked one (R1 Previous-session link).

#### Scenario: A blocked run is exported when its worker exits

- **WHEN** a worker reports `blocked --by <new bead>` and exits, and the blocker lands three days later and the run is revived
- **THEN** the first session's trace is exported when the worker exits, with `lotan.session.outcome=parked` and `lotan.run.result=blocked`
- **AND** the revive opens a second session whose `run` span links the first

### Requirement: Epic on every span (R1)

Every span SHALL carry `lotan.epic.id` (the nearest ancestor epic of the session's bead) and `lotan.epic.root` (its top-most ancestor epic) when the bead has an ancestor epic; when the bead is inside an active drain `lotan.epic.root` SHALL be that drain's epic. A scheduler session resolves both at `run.claimed` (and `run.adopted`) and journals them as `epic` and `epic_root`; a manual trace resolves them from the `bead` its top-level workflow reports. Both SHALL be absent when unknown.

#### Scenario: A capability child carries both epics

- **WHEN** a bead whose parent is a capability epic, itself a child of `tevel-m9zu6`, is claimed outside a focus
- **THEN** every span of the session carries `lotan.epic.id=<capability epic>` and `lotan.epic.root=tevel-m9zu6`

#### Scenario: A drain rolls up under the focused epic

- **WHEN** a bead three levels beneath one of two active drains is claimed
- **THEN** its spans carry `lotan.epic.root=<that drain>` and `lotan.epic.id=<its nearest ancestor epic>`

### Requirement: lotan version on every signal (R1)

Every span, log record and metric point SHALL carry `lotan.version`: the lotan binary's build version for Go-emitted telemetry, the worker's for agents in a scheduler pane (through `OTEL_RESOURCE_ATTRIBUTES` and the binding), and in a manual session the output of the installed lotan binary's `--version`, absent when no lotan binary answers.

#### Scenario: Agent spans name the scheduler build that ran them

- **WHEN** a worker launched by a lotan build stamped `1.4.0` makes a model call
- **THEN** its `chat` span and agent metric points carry `lotan.version=1.4.0`

### Requirement: Previous-session link (R1)

`data.prev_trace_id` and `data.prev_span_id` SHALL name the previous session's root span when one exists — found in the same journal, otherwise in the latest archived `summary.json` keys `otel_trace_id` and `otel_root_span_id` for that run id — and the new session's root span SHALL carry a span link to that previous root. When `run.revived` follows a lost session, the root span it names SHALL have been exported before the `run.revived` record was appended (R1 A revive ends the lost session).

#### Scenario: Release, archive and reclaim yields linked distinct traces

- **WHEN** a bead is released, its run is archived, and the bead is claimed again
- **THEN** the two `run.claimed` events carry different `data.trace_id` values
- **AND** the second session's `run` span links the first session's `run` span context

#### Scenario: A revive links within the same journal

- **WHEN** `run.revived` opens a new session in a journal that already holds a session with a `data.trace_id`
- **THEN** its `data.prev_trace_id` and `data.prev_span_id` name that earlier session's `run` span
- **AND** when that earlier session was lost, its `run` span was exported with `lotan.session.outcome=lost` before the `run.revived` was appended

### Requirement: Run envelope span (R2)

The scheduler SHALL synthesize from the journal a root span `run` (identity `run`) with `lotan.session.outcome` ∈ {`reaped`, `released`, `parked`, `lost`}, `lotan.session.release_reason` (a release kind, present only when the outcome is `released`), `lotan.run.result` (R2 Run result), `lotan.run.blocked_by` when the session was blocked, `lotan.run.exit_code`, `lotan.run.pr.number|state|ci` and `lotan.run.incidents.{lost,revives,stalls,blocks,exhaustions,briefs,phases,questions,pr_updates}`, and, when the session was claimed under a focus whose trace id is known, `lotan.focus.epic` and a span link to that focus span (R2 Focus span), plus one span event per incident whose name is the journal event and whose attributes come only from the journal data allowlist (R11). The span carries no `lotan.domain`.

#### Scenario: Incidents become counts and span events

- **WHEN** a session's journal holds two `run.stalled` events and one `run.blocked` event before it is reaped
- **THEN** the `run` span has `lotan.session.outcome=reaped`, `lotan.run.incidents.stalls=2` and `lotan.run.incidents.blocks=1`
- **AND** it carries one span event per incident named after the journal event

#### Scenario: A lost session carries no release reason

- **WHEN** a lost run is revived and its lost session is exported
- **THEN** the `run` span has `lotan.session.outcome=lost` and no `lotan.session.release_reason`

### Requirement: Run result (R2)

The `run` span's `lotan.run.result` SHALL be the first that applies of: `failed` (the session holds `worker.failed`, or `worker.finished` with a non-zero `exit_code`); `lost` (the session ended lost, R1 A revive ends the lost session); `released` (the session ended in `run.released`); `blocked` (parked on a block, or the top-level or mol-less end report carried `outcome=blocked`); `exhausted` (parked on an exhaustion, or `outcome=exhausted`); `superseded` (the top-level workflow's end report, or a mol-less end report made before any pour, carried `outcome=superseded`); `landed` (the session holds `worker.pr` and `run.bead_closed`); `closed_without_pr` (the bead closed with no `worker.pr`); otherwise `abandoned`. `lotan.run.blocked_by` SHALL list the bead ids of the session's last `run.blocked`, each only when it matches `^[a-z0-9][a-z0-9._-]{0,127}$`, at most 16.

#### Scenario: Work found already done is superseded, not landed

- **WHEN** the `intake` step of a poured build finds the goal already satisfied, closes the bead as superseded, reports `build.end` with `outcome=superseded` and `done`, and the run is reaped
- **THEN** the `run` span carries `lotan.run.result=superseded`, and its `workflow build` span carries `lotan.workflow.outcome=superseded` (the pre-pour case is the scenario under Early exits report the workflow end (R9))

#### Scenario: A newly filed blocker is named on the run

- **WHEN** a worker files bead `tevel-x1`, wires it as a blocker, reports `blocked --by tevel-x1` and `build.end` with `outcome=blocked`, and exits
- **THEN** the parked session's `run` span carries `lotan.run.result=blocked` and `lotan.run.blocked_by=[tevel-x1]`

#### Scenario: A lost session's result is lost unless its worker had failed

- **WHEN** a session whose worker is still running loses its pane and the run is revived
- **THEN** the lost session's `run` span carries `lotan.run.result=lost`
- **AND** had the session held `worker.failed` before the loss, it would carry `lotan.run.result=failed`

### Requirement: Run span error status (R2)

The `run` span's status SHALL be ERROR if and only if the session holds `worker.failed`, or `worker.finished` with a non-zero `exit_code`, or the session ended lost (R1 A revive ends the lost session). A session that holds `run.lost` but ends at `run.reaped`, `run.released` or parked is not an error for the loss.

#### Scenario: A killed worker marks the run as an error

- **WHEN** a session ends with a signalled `worker.finished` (non-zero `exit_code`) and `run.released`
- **THEN** the `run` span's status is ERROR

#### Scenario: A clean session is not an error

- **WHEN** a session's worker finishes with `exit_code` 0 and the run is reaped
- **THEN** the `run` span's status is not ERROR

#### Scenario: A revived loss is an error on the lost session

- **WHEN** a session loses its pane and its run is revived
- **THEN** the lost session's `run` span status is ERROR with description `run lost`
- **AND** a session that holds `run.lost` and is then reaped with its worker exited 0 is not ERROR

### Requirement: Stage envelope spans (R2)

The scheduler SHALL emit `stage {name}` spans (identity `stage:<name>`) named `claim_to_worktree`, `worktree_to_spawn`, `spawn_to_agent`, `agent_to_pr`, `pr_to_bead_closed` and `bead_closed_to_reap`, each bounded by the first occurrence of its milestones among `run.claimed`, `run.worktree_ready`, `run.spawned`, `worker.started`, `worker.pr`, `run.bead_closed` and `run.reaped` or `run.released`.

#### Scenario: Stage spans appear as milestones land

- **WHEN** a session has reached `worker.started` but not `worker.pr`
- **THEN** `stage claim_to_worktree`, `stage worktree_to_spawn` and `stage spawn_to_agent` are emitted, each spanning its first milestone pair
- **AND** a later tick does not emit any of those stage spans again

### Requirement: Worker envelope span (R2)

The scheduler SHALL emit a `worker` span (identity `worker:<spawn>`) for the top-level agent with `gen_ai.operation.name=invoke_agent`, `gen_ai.agent.name` (from `worker.usage` `persona`, default `worker`), `lotan.agent.depth=0`, `lotan.worker.pid`, `lotan.worker.spawn`, the exit code, the usage attributes from `worker.usage`, and `lotan.harness.name` and `lotan.harness.version` from its `harness_name` and `harness_version`.

#### Scenario: The worker span carries the agent's usage summary

- **WHEN** a session's journal holds `worker.started`, a `worker.usage` with `persona` and token counts, and `worker.finished`
- **THEN** the `worker` span carries `gen_ai.agent.name` equal to that `persona`, `lotan.agent.depth=0`, and the token counts as usage attributes

#### Scenario: The worker span id is derivable before export

- **WHEN** the worker wrapper derives the worker span id from the session trace id and identity `worker:<spawn>`
- **THEN** it equals the span id of the `worker` span the scheduler later emits for that spawn

### Requirement: Wait envelope spans (R2)

The scheduler SHALL emit `wait {kind}` spans (identity `wait:<kind>:<seq>`) with kinds `input`, `blocked`, `stalled` and `memory_wedged` from the pairs `input.requested`→`input.answered`, `run.blocked`→`run.unblocked`, `run.stalled`→`run.unstalled` and `run.memory_wedged`→`run.memory_recovered`, pairing first-open-first-closed within one journal.

#### Scenario: Each pair becomes a labelled wait span

- **WHEN** a session journal holds `input.requested` then `input.answered`, and `run.blocked` then `run.unblocked`
- **THEN** one `wait input` and one `wait blocked` span are emitted, each with its kind attribute, starting and ending at its pair's timestamps, parented to the `run` span

### Requirement: Step envelope spans (R2)

The scheduler SHALL emit `step {workflow}.{step}` (identity `step:<seq>`) for each `worker.phase` whose `phase` matches `^[a-z][a-z0-9-]*\.[a-z][a-z0-9-]*$`, with `lotan.workflow`, `lotan.workflow.step`, `lotan.step.round`, `lotan.step.bead`, `lotan.step.arm`, `lotan.workflow.molecule` and `lotan.step.subagent_calls`.

#### Scenario: Three entries of one step count three rounds

- **WHEN** a session journal holds three `worker.phase` events with `phase` `build.verify` and a `worker.usage` listing verifier counts per round
- **THEN** three `step build.verify` spans are emitted with `lotan.step.round` 1, 2 and 3
- **AND** each carries `lotan.step.subagent_calls` equal to that round's count

### Requirement: Position detail tokens (R2)

The fold SHALL read a `worker.phase` detail as whitespace-separated `key=value` tokens `step`, `mol`, `arm`, `parent` and `domain`, and SHALL treat a token that is missing, empty or fails the detail token grammar (R11) as absent.

#### Scenario: An empty parent token is absent

- **WHEN** a `worker.phase` detail is `step=tevel-mol-a1.verify mol=tevel-mol-a1 parent=`
- **THEN** its step span carries `lotan.step.bead` and `lotan.workflow.molecule`, and its workflow span carries no `lotan.workflow.parent_step`

### Requirement: Step spans are keyed by phase and arm (R2)

Each step span SHALL be keyed by (phase, arm), the arm taken from the detail (empty when absent), and `lotan.step.round` SHALL be the 1-based count of entries with that phase and arm in the session.

#### Scenario: Concurrent arms are not rounds of each other

- **WHEN** two package arms interleave, each entering `build.verify` once with a different `arm` in its detail
- **THEN** two `step build.verify` spans are emitted, each with `lotan.step.round=1`
- **AND** neither span ends at the other arm's `worker.phase`

#### Scenario: A phase outside the grammar is not a step

- **WHEN** a `worker.phase` carries a `phase` that does not match the position grammar
- **THEN** no step span is emitted for it

### Requirement: Step span end (R2)

A step span SHALL end at the earliest of: the next grammar-matching `worker.phase` carrying the same `mol` and arm (the same arm when `mol` is absent); the first later grammar-matching `worker.phase` carrying a `mol` that is neither its own molecule nor a descendant of it; or session end.

#### Scenario: A step ends when its molecule reports the next step

- **WHEN** a `build` molecule reports `build.implement` and then `build.verify` with the same `mol`
- **THEN** the `step build.implement` span ends at the `build.verify` report

#### Scenario: A nested workflow's last step ends when control returns to its parent

- **WHEN** a `build` step wisps `review-panel`, whose last step reports, and the `build` molecule then reports its next step
- **THEN** the open `review-panel` step span ends at that `build` report, not at session end

### Requirement: Workflow end report closes the workflow (R2)

A `worker.phase` whose step part is `end` SHALL be an end report: it SHALL open no step span and count no round; one without a `mol` token is a mol-less end report (R9 Early exits) and closes nothing. Its `outcome` token (`completed`, `superseded`, `blocked`, `exhausted` or `abandoned`; absent or unknown reads `completed`) SHALL become the ended workflow span's `lotan.workflow.outcome`; a workflow span ended without an end report carries `lotan.workflow.outcome=abandoned`. An end report carrying an `arm` token SHALL end the open step span of that `mol` and arm; one without SHALL end every open step span carrying its `mol` and that molecule's workflow span. After an end report the current step SHALL be the step that invoked the ended workflow when that step is still open.

#### Scenario: A nested workflow ends at its end report

- **WHEN** a `build` step wisps `review-panel`, and the panel's terminal step reports `review-panel.end`
- **THEN** the panel's last step span and its `workflow review-panel` span end at that report, no `step review-panel.end` span exists, and the panel span carries no `lotan.span.incomplete`
- **AND** chat and execute_tool spans after it are children of the invoking `build` step span, and they, the agent metrics and the live gauges carry that step's position, never step `end`

#### Scenario: A sibling invocation ends the previous one's last step

- **WHEN** a `build` step wisps `review-panel` twice and the second wisp reports its first step
- **THEN** the first wisp's open last step span ends at that report

### Requirement: Step and workflow span completion (R2)

A step or workflow span still open when a session ends SHALL end at the ending event's timestamp. It SHALL carry `lotan.span.incomplete=true` and ERROR only when the `run` span is ERROR or the session ended in `run.released`; otherwise it SHALL carry neither, and its `lotan.run.step.duration` outcome SHALL be `ok`.

#### Scenario: A clean session's last step is not an error

- **WHEN** a session whose worker exits 0 is reaped while its last reported step is still open
- **THEN** that step span and its workflow span end at `run.reaped`, are not ERROR and carry no `lotan.span.incomplete`
- **AND** the step's `lotan.run.step.duration` point has `outcome=ok`

### Requirement: Workflow envelope spans (R2)

The scheduler SHALL emit one `workflow {workflow}` span (identity `workflow:<mol>`) per distinct `mol` token among the session's grammar-matching `worker.phase` entries, with `lotan.workflow`, `lotan.workflow.molecule`, `lotan.workflow.parent_step` (when present) and `lotan.workflow.steps` (its step-span count). It SHALL carry `lotan.workflow.origin=scheduler`, start at the first report carrying that `mol`, and end at its end report when one arrived, else at the latest end among its step spans and descendant workflow spans.

#### Scenario: One build run is one workflow span

- **WHEN** every step of one `lotan-build` molecule, including the steps of its bonded package arms, reports with that molecule's root id as `mol`
- **THEN** exactly one `workflow build` span is emitted with `lotan.workflow.molecule` equal to that root id, and every `step build.*` span of the session is its child

#### Scenario: Two invocations of one workflow are two spans

- **WHEN** a `build` run wisps `review-panel` twice, each wisp reporting under its own root id
- **THEN** two `workflow review-panel` spans are emitted, one per root id

#### Scenario: Reports without a molecule produce no workflow span

- **WHEN** every `worker.phase` of a session lacks a `mol` token
- **THEN** no workflow span is emitted and the step spans are still emitted

### Requirement: Step span parenting (R2)

A step span carrying `mol` SHALL be a child of that molecule's workflow span; a step span without `mol` SHALL be a child of the `worker` span of the spawn during which it was reported, else of the `run` span.

#### Scenario: A step without a molecule stays under the worker

- **WHEN** a `worker.phase` matching the grammar carries no `mol` token
- **THEN** its step span is a child of the current `worker` span

### Requirement: Workflow span parenting (R2)

A workflow span SHALL be a child of: the latest step span whose `lotan.step.bead` equals its `parent` token and that started at or before the workflow's first report; else the workflow span whose `lotan.workflow.molecule` equals that token; else the `worker` span of the spawn during which it first reported; else the `run` span. A workflow's ancestors are the workflows reached by following this parenting upward.

#### Scenario: A nested workflow nests under the step that invoked it

- **WHEN** the `build` step `review-gate` reports, then a `review-panel` molecule reports with `parent=<that step's bead id>`
- **THEN** the `workflow review-panel` span is a child of that `step build.review-gate` span, and its `step review-panel.*` spans are children of it

#### Scenario: A bonded arm is part of its parent workflow's span

- **WHEN** a `mol-lotan-review-specialist-arm` bonded into a `review-panel` run reports with that run's root id as `mol` and its `arm` token
- **THEN** no additional workflow span is emitted for the arm, and its `step review-panel.*` spans are children of that run's `workflow review-panel` span

#### Scenario: A top-level workflow nests under the worker

- **WHEN** the session's first molecule reports with no `parent` token
- **THEN** its workflow span is a child of the current `worker` span

#### Scenario: A parent that never reported falls back to the worker

- **WHEN** a molecule reports a `parent` token naming no step span or molecule in the session
- **THEN** its workflow span is a child of the current `worker` span

### Requirement: Step and worker spans are emitted at session end (R2)

Workflow, step, worker and run spans SHALL be emitted by the final fold of a session, after `worker.usage` has landed; stage and wait spans MAY be emitted incrementally as their closing events land.

#### Scenario: Per-round subagent counts survive incremental folding

- **WHEN** a session is folded on several ticks before `worker.usage` lands and then folded finally
- **THEN** no workflow, step or worker span is exported before the final fold
- **AND** after it every step span carries its round's `lotan.step.subagent_calls`

### Requirement: Envelope spans are always closed (R2)

Envelope spans SHALL be scheduler-owned, synthesized from the journal, with span ids derived deterministically from the trace id and the span's identity. Spans still open at session end SHALL be closed at the ending event's timestamp — for a lost session, its last `run.lost`; stage, wait and worker spans so closed SHALL carry `lotan.span.incomplete=true` and ERROR status, and step and workflow spans follow Step and workflow span completion (R2).

#### Scenario: A killed pane leaves no open span

- **WHEN** a session journal ends in a signalled `worker.finished` and `run.released` before `worker.pr`
- **THEN** every emitted `run`, `stage`, `worker`, `workflow` and `step` span has an end time
- **AND** the stage whose closing milestone never came, the open step and its workflow span carry `lotan.span.incomplete=true` and ERROR

#### Scenario: A lost pane leaves no open span

- **WHEN** a session has reached `worker.started` and a `worker.phase` step, loses its pane twice (`run.lost` at two timestamps) and its run is revived
- **THEN** its open `stage`, `worker`, `step` and `workflow` spans end at the second `run.lost` timestamp with `lotan.span.incomplete=true` and ERROR

### Requirement: Focus span for an epic drain (R2)

The focus span SHALL follow the scheduler's own focus rules: a `focus.set` with an empty epic is ignored; a `focus.set` carrying `mode` = `add` opens a focus for its epic (and is ignored if one is already open for it) without closing any other; a `focus.set` without `mode` = `add` closes every open focus with `lotan.focus.outcome=replaced` and opens its own; a `focus.cleared` naming an epic closes that epic's focus only and is ignored when no focus is open for it; and a `focus.cleared` naming no epic closes every open focus. The scheduler SHALL record a random trace id and `mode` = `add` in `focus.set` data and a `kind` (`drained` or `cleared`) in `focus.cleared` data, and SHALL emit one root span `focus {epic}` (identity `focus`) per open focus carrying a trace id, running from its `focus.set` to the record that closes it (`lotan.focus.outcome` = that record's kind, or `replaced`). The span carries `lotan.focus.epic` and `lotan.focus.outcome` and no `lotan.domain`, because a focus is fleet-wide. Every span closed by one record SHALL be emitted exactly once, by the process that appends that record (the focus command, or the scheduler ending a drained focus), never by a watermark, a rotation or any later tick, so neither a later tick nor a restart can duplicate it. A run claimed in a drain SHALL record that drain's epic as `focus_epic` and its trace id as `focus_trace_id` in its `run.claimed` data.

#### Scenario: A drained epic is one focus span

- **WHEN** a focus is set on an epic, two runs are claimed under it, and the scheduler clears the focus because nothing unfinished is left
- **THEN** one `focus {epic}` span is emitted with `lotan.focus.outcome=drained`, and both `run` spans carry `lotan.focus.epic` and link to it

#### Scenario: Two drains, two spans

- **WHEN** A then B are set with `mode=add`, a run is claimed under each, and a `focus.cleared` naming no epic follows
- **THEN** two `focus {epic}` spans with distinct trace ids are emitted at that clear with `lotan.focus.outcome=cleared`, and each `run` span links to its own drain's focus span

#### Scenario: An add closes nothing

- **WHEN** B is set with `mode=add` while a focus on A is open
- **THEN** no focus span ends

#### Scenario: A legacy replace still closes

- **WHEN** a `focus.set` without `mode` arrives while a focus on A is open
- **THEN** A's focus span ends with `lotan.focus.outcome=replaced`

#### Scenario: A stale clear does not end a newer focus

- **WHEN** a focus moves from epic A to epic B through a `focus.set` without `mode`, and a late `focus.cleared` naming A arrives
- **THEN** the focus on B stays open, and no focus span ends at that clear

#### Scenario: A drain worked over many ticks emits one focus span

- **WHEN** the fleet works a drain across several ticks and conductor passes until the scheduler clears it as drained
- **THEN** exactly one `focus {epic}` span and one `lotan.focus.duration` point are exported for it, and no `focus` or `run` span carries `lotan.domain`

#### Scenario: Two domains under one focus emit one focus span

- **WHEN** the one fleet works a drain whose beads carry different `domain:*` data labels
- **THEN** exactly one `focus {epic}` span and one `lotan.focus.duration` point are exported for it, and each `run` span carries that drain's `lotan.drain.epic` and no `lotan.domain`

#### Scenario: A focus set by an older CLI produces no span

- **WHEN** a `focus.set` carries no trace id
- **THEN** no focus span is emitted for it, and runs claimed under it carry no focus link

### Requirement: Chat spans (R3)

The harness adapter SHALL emit a live span `chat {gen_ai.request.model}` per model call with `gen_ai.operation.name=chat`, `gen_ai.provider.name`, `gen_ai.request.model`, `gen_ai.response.model`, `gen_ai.usage.input_tokens` (non-cached), `gen_ai.usage.output_tokens`, `gen_ai.usage.cache_read.input_tokens`, `gen_ai.usage.cache_creation.input_tokens`, and `lotan.usage.reasoning_tokens` and `lotan.request.effort` when reported or exposed.

#### Scenario: A model call becomes a chat span with token usage

- **WHEN** an agent completes a model call that reports input, output, cache-read and cache-write tokens
- **THEN** a `chat {gen_ai.request.model}` span is exported carrying the four token attributes, with `gen_ai.usage.input_tokens` counting only non-cached prompt tokens

### Requirement: Tool execution spans are redacted (R3)

The harness adapter SHALL emit a live span `execute_tool {gen_ai.tool.name}` per tool execution with `gen_ai.operation.name=execute_tool`, `gen_ai.tool.name`, `gen_ai.tool.call.id`, `lotan.tool.outcome` ∈ {`ok`, `error`, `interrupted`, `incomplete`} (`interrupted` when the harness reports the call was aborted), or `incomplete` with `lotan.span.incomplete=true` for a call still in flight at shutdown, `lotan.tool.long_running=true` when it crossed the stuck threshold (R3 Stuck tool watchdog), and `lotan.tool.arguments_bytes`, and SHALL NOT record tool arguments, results or file contents.

#### Scenario: A secret-bearing tool call leaks nothing

- **WHEN** an agent runs a shell tool call whose command contains a secret
- **THEN** the exported `execute_tool` span carries only the tool name, call id, outcome, argument byte size and position attributes
- **AND** the secret appears in no exported span, log or metric

### Requirement: Invoke-agent spans (R3)

Each subagent process SHALL emit `invoke_agent {gen_ai.agent.name}` parented to the spawning `execute_tool` span, with `gen_ai.agent.name`, `gen_ai.request.model`, `gen_ai.response.model`, `gen_ai.provider.name`, `lotan.request.effort`, own `gen_ai.usage.*` (sum of its chat spans), `lotan.usage.total_input_tokens` and `lotan.usage.total_output_tokens` (including descendants), `lotan.agent.depth`, `lotan.agent.tool_calls` and `lotan.agent.subagent_calls`.

#### Scenario: Parallel subagents parent to their spawning tool span

- **WHEN** one `execute_tool` span spawns two subagent processes in parallel
- **THEN** both `invoke_agent` spans have that `execute_tool` span as parent and the worker's trace id

#### Scenario: The two-level roll-up equals the sum of the leaves

- **WHEN** a root agent has two children that each have one child
- **THEN** the root's `lotan.usage.total_input_tokens` and `lotan.usage.total_output_tokens` equal the sum of every agent's own tokens in that tree

### Requirement: Degraded in-process subagents (R3)

A foreground subagent that runs inside its parent's process and emits no spans of its own SHALL be represented by one `invoke_agent` span emitted by the parent from the usage the spawner reports, with `lotan.agent.degraded=true` and no `chat` or `execute_tool` children.

#### Scenario: An in-process child yields one degraded span

- **WHEN** a subagent runs in-process and no usage line arrives from a child process
- **THEN** the parent emits exactly one `invoke_agent` span for it with `lotan.agent.degraded=true` and no children

### Requirement: Harness spans and metrics carry workflow position (R3)

All harness spans SHALL carry `lotan.workflow`, `lotan.workflow.step`, `lotan.step.round` and (when non-empty) `lotan.step.arm`, and all agent metrics SHALL carry `lotan.workflow`, `lotan.workflow.step` and `lotan.step.round`. A subagent SHALL take its position from its binding; the top-level agent SHALL take the current step (R2, including end reports) of the position reports in `$LOTAN_JOURNAL` in a scheduler pane, or in `$LOTAN_TELEMETRY_POSITION_FILE` in a manual session (R12), at span start, counting rounds per (phase, arm). The attributes SHALL be absent when no current step exists.

#### Scenario: Position follows the journal tail

- **WHEN** the journal's latest matching `worker.phase` is the second `build.verify` entry and a chat span starts
- **THEN** the span carries `lotan.workflow=build`, `lotan.workflow.step=verify` and `lotan.step.round=2`

#### Scenario: A subagent keeps the position it was spawned in

- **WHEN** a subagent spawned during `build.verify` round 2 makes a model call after the journal has moved to another phase
- **THEN** its spans carry `lotan.workflow=build`, `lotan.workflow.step=verify` and `lotan.step.round=2`
- **AND** its metrics carry the same `lotan.workflow`, `lotan.workflow.step` and `lotan.step.round`

#### Scenario: No position outside a step

- **WHEN** the journal holds no grammar-matching `worker.phase`
- **THEN** harness spans and metrics carry no `lotan.workflow`, `lotan.workflow.step` or `lotan.step.round`

### Requirement: Harness identity (R3)

The harness adapter SHALL put `lotan.harness.name` (a constant of that adapter) and `lotan.harness.version` (read from the running harness, absent when unavailable) on every span it emits and on every agent metric point, and SHALL write them to the usage summary as `harness_name` and `harness_version`.

#### Scenario: Every agent signal names its harness

- **WHEN** an agent makes a model call and a tool call and then shuts down
- **THEN** its `chat` and `execute_tool` spans and every agent metric point carry `lotan.harness.name` and `lotan.harness.version`

### Requirement: Stuck tool watchdog (R3)

The harness adapter SHALL watch every in-flight tool call. When one has run longer than `LOTAN_TELEMETRY_TOOL_STUCK_SECONDS` (default 600), and again at every further multiple of it, the adapter SHALL emit a WARN log record `tool.long_running` carrying `gen_ai.tool.name`, `gen_ai.tool.call.id`, `lotan.tool.elapsed_seconds`, the position attributes, `lotan.bead.id`, `lotan.epic.id` and `lotan.epic.root` when known, and the trace context of that call's `execute_tool` span. It SHALL expose `lotan.agent.tool.in_flight_seconds` (gauge, s): the longest elapsed time among in-flight calls, by `gen_ai.agent.name` and `gen_ai.tool.name`, with no series when nothing is in flight.

#### Scenario: A hung tool call is visible before anyone stops it

- **WHEN** a shell tool call waits for 25 minutes and an operator then interrupts it
- **THEN** WARN `tool.long_running` records are emitted at 10 and 20 minutes with the run's bead, epics and the call's trace context
- **AND** `lotan.agent.tool.in_flight_seconds` reports the elapsed time until the interruption, and the `execute_tool` span ends with `lotan.tool.outcome=interrupted` and `lotan.tool.long_running=true`

### Requirement: Token semantics (R4)

The `input` token count SHALL be non-cached prompt tokens, normalized across providers, so that total prompt tokens = `input` + `cache_read` + `cache_write`. `gen_ai.client.token.usage` SHALL label each point with `gen_ai.token.type` ∈ {`input`, `output`, `cache_read`, `cache_write`, `reasoning`}.

#### Scenario: Providers that report cache differently normalize identically

- **WHEN** one provider reports cached tokens inside its input count and another reports them separately, for the same underlying usage
- **THEN** both produce identical `gen_ai.client.token.usage` points per `gen_ai.token.type`

### Requirement: Agent model metrics (R5)

Every agent process SHALL emit `gen_ai.client.token.usage` (histogram, `{token}`) by `gen_ai.token.type`, `gen_ai.agent.name`, `gen_ai.request.model`, `gen_ai.provider.name`, and `gen_ai.client.operation.duration` (s) by `gen_ai.agent.name`, `gen_ai.request.model`, `gen_ai.provider.name`; both also by `lotan.workflow`, `lotan.workflow.step`, `lotan.step.round`, `lotan.harness.name`, `lotan.harness.version`, `lotan.version` and (when known) `lotan.drain.epic`, `lotan.epic.id`, `lotan.epic.root` and `lotan.request.effort`. `lotan.request.effort` on these two metrics SHALL carry the same value as the chat span's `lotan.request.effort` (the message thinking level, else the context thinking level) and SHALL be omitted, never defaulted, when neither is known; no other metric SHALL carry `lotan.request.effort`. No agent metric SHALL carry `lotan.domain`.

#### Scenario: Token usage is broken down by model, persona and position

- **WHEN** a persona makes model calls during step `build.implement`
- **THEN** `gen_ai.client.token.usage` points carry the token type, agent name, request model, provider, `lotan.workflow=build` and `lotan.workflow.step=implement`

#### Scenario: Model metrics carry the request effort

- **WHEN** a persona running at thinking level `high` makes a model call
- **THEN** that call's `gen_ai.client.token.usage` and `gen_ai.client.operation.duration` points carry `lotan.request.effort=high`, and no `lotan.agent.*` point carries `lotan.request.effort`

#### Scenario: Unknown effort is omitted, not defaulted

- **WHEN** a model call's message and context expose no thinking level
- **THEN** its `gen_ai.client.token.usage` and `gen_ai.client.operation.duration` points carry no `lotan.request.effort` attribute

### Requirement: Agent tool and subagent metrics (R5)

Every agent process SHALL emit `lotan.agent.tool.calls` (counter) by `gen_ai.agent.name`, `gen_ai.tool.name`, `outcome`; `lotan.agent.tool.duration` (s) by `gen_ai.agent.name`, `gen_ai.tool.name`; `lotan.agent.subagent.calls` by `gen_ai.agent.name`, `lotan.agent.child`, `lotan.agent.depth`, `outcome`; and `lotan.agent.invocations` by `gen_ai.agent.name`, `lotan.agent.depth`, `outcome`; all also by `lotan.workflow`, `lotan.workflow.step`, `lotan.step.round`, `lotan.harness.name`, `lotan.harness.version`, `lotan.version` and (when known) `lotan.drain.epic`, `lotan.epic.id` and `lotan.epic.root`. `outcome` on `lotan.agent.tool.calls` includes `interrupted` and `incomplete`.

#### Scenario: All seven agent instruments are present

- **WHEN** a simulated agent session makes model calls, tool calls (one of them long-running) and one subagent call, then shuts down
- **THEN** the six agent instruments of R5 and `lotan.agent.tool.in_flight_seconds` are exported, each with exactly its specified attribute keys
- **AND** `lotan.agent.subagent.calls` is labelled with the parent persona, the child persona and the depth

### Requirement: Scheduler aggregate metrics (R5)

The scheduler SHALL emit `lotan.workflow.duration{workflow,outcome,origin}` per workflow span, `lotan.run.step.duration{workflow,step,outcome,origin}`, `lotan.run.step.rounds{workflow,step,origin}`, `lotan.run.step.subagents{workflow,step,persona}`, `lotan.run.wait.duration{kind,workflow,step}`, `lotan.run.exhaustions{workflow,step}` (step from `run.exhausted` `at` when it matches the position grammar and its step part is not `end`, else the current step), `lotan.run.duration{result}` and `lotan.focus.duration{outcome}` per closed focus span (`outcome` here is `lotan.focus.outcome`). Every point SHALL also carry `lotan.version`; every point except `lotan.focus.duration` SHALL also carry `drain_epic`, `epic` and `epic_root` when known, and no point SHALL carry `lotan.domain`. `outcome` on `lotan.workflow.duration` is the workflow outcome (R2 end report) for scheduler and manual runs alike, and `ok` or `incomplete` on the step metrics.

#### Scenario: Rounds and subagents aggregate per step

- **WHEN** a session that entered `build.verify` three times with verifier subagent counts per round ends
- **THEN** `lotan.run.step.rounds` records 3 for `build`/`verify`
- **AND** `lotan.run.step.subagents` records the sum of the per-round verifier counts

### Requirement: Host and subscription gauges (R5)

The conducting process SHALL emit the `lotan.host.memory.*` gauges once per rotation; the scheduler SHALL emit `lotan.scheduler.candidates` as one series for the repository's single fleet, with no fleet or drain attribute, `lotan.subscription.usage_ratio` from accepted usage snapshot observations and `lotan.subscription.account_state` per discovered member. Per-account series SHALL label `account` with the verified stable non-secret rotation member ID; the provider aggregate is `account=pool`. No candidates, subscription, host memory or focus metric SHALL carry `lotan.domain`.

#### Scenario: Memory samples become gauges, not a file

- **WHEN** a Go-driven tick samples host memory
- **THEN** the `lotan.host.memory.*` gauges are set once, with no `lotan.domain`
- **AND** no `metrics.jsonl` line is written

#### Scenario: Subscription usage follows the poll

- **WHEN** a validated matching snapshot holds a fresh Claude member `claude-main` with both windows
- **THEN** `lotan.subscription.usage_ratio` is set for windows `five_hour` and `seven_day`

#### Scenario: Subscription usage follows the polls

- **WHEN** Claude rotation members `claude-main` (five_hour 0.90, seven_day 0.50) and `claude-reserve` (five_hour 0.20, seven_day 0.30) are `fresh`
- **THEN** `lotan.subscription.usage_ratio` carries those four values under their `account` and `window`, each with `lotan.usage.state` `fresh`
- **AND** the `pool` series are five_hour 0.20 and seven_day 0.30 and carry no `lotan.usage.state`

#### Scenario: A carried account keeps its series

There is no `carried` state: a still-usable reading classified stale keeps its series as `stale` regardless of whether it aged or was retained after a failed poll.

- **WHEN** the accepted reading for `claude-reserve` is source-stale or beyond its effective freshness bound, with five_hour 0.20 whose `resets_at` has since passed and seven_day 0.30 whose `resets_at` has not
- **THEN** `lotan.subscription.usage_ratio` carries `claude-reserve` five_hour 0 and seven_day 0.30 with `lotan.usage.state` `stale`
- **AND** `lotan.subscription.account_state` carries `account` `claude-reserve` with `lotan.usage.state` `stale`

#### Scenario: An unreadable account has no series

There are no `held` or `excluded` states: an account with no reading is `absent`.

- **WHEN** the matching snapshot marks `claude-reserve` unavailable, with no usable reading
- **THEN** no `lotan.subscription.usage_ratio` series carries `account` `claude-reserve`
- **AND** `lotan.subscription.account_state` carries `account` `claude-reserve` with `lotan.usage.state` `absent`

#### Scenario: A held rise shows on the pool gauge

- **WHEN** `claude-main` is `fresh` at 100 % and `claude-reserve` is `stale` at 35 %
- **THEN** no `lotan.subscription.throttle_held` series is emitted, and the `pool` series carry the windows of `claude-reserve`, whose reading sets the level

#### Scenario: A 7-day-only account

- **WHEN** `claude-main` reports only a 7-day window at 0.60 and is `fresh`
- **THEN** `lotan.subscription.usage_ratio` carries `claude-main` seven_day 0.60 and no `claude-main` five_hour series

#### Scenario: One account

- **WHEN** only `claude-main` is discovered and its reading is fresh
- **THEN** the `claude-main` and `pool` series carry the same value for each window

#### Scenario: Metric label filtering does not change the throttle or pool gauges

- **WHEN** an accepted level-setting observation has a member ID that fails the bounded lowercase token rule or equals `pool`
- **THEN** neither subscription metric emits a per-account series for that ID, but the provider's aggregate `pool` still uses the same windows and values

#### Scenario: Host gauges describe the host, not a fleet

- **WHEN** the conducting process samples host memory for a rotation
- **THEN** it sets `lotan.host.memory.available_mb`, `lotan.host.memory.total_mb`, `lotan.host.memory.pressure.some_avg10` and `lotan.host.memory.pressure.full_avg10` once for that rotation, with no `lotan.domain`, because they describe the host, not a fleet
- **AND** `lotan.scheduler.candidates` is reported as one series for the fleet, with no `lotan.domain`, independently of the host sample

#### Scenario: Host gauges are shared by every fleet

- **WHEN** the conducting process samples host memory
- **THEN** it sets `lotan.host.memory.available_mb`, `lotan.host.memory.total_mb`, `lotan.host.memory.pressure.some_avg10` and `lotan.host.memory.pressure.full_avg10` once per sample, not once per fleet or drain, with neither `lotan.domain` nor `lotan.drain.epic`

#### Scenario: Usage series follow snapshot freshness

- **WHEN** the scheduler reads accepted usage snapshot observations
- **THEN** each `fresh` or `stale` member has one `lotan.subscription.usage_ratio` series per present window, carrying its `lotan.usage.state`, with freshness following the throttling contract, including the source status and re-aging at use
- **AND** a stale reading is a lower bound, with a present window whose reset passed reading 0
- **AND** a missing window emits no series

#### Scenario: A member's series end

- **WHEN** a member is `absent` or is no longer discovered
- **THEN** its `lotan.subscription.usage_ratio` series end

#### Scenario: Pool series follow the level-setting account

- **WHEN** a provider has a reading
- **THEN** the scheduler emits one `account=pool` series of `lotan.subscription.usage_ratio` per present window of that provider's level-setting account, without `lotan.usage.state`
- **AND** the provider's pool series end when none of its accounts has a usable reading

#### Scenario: Account state is a fixed gauge

- **WHEN** a member is discovered
- **THEN** `lotan.subscription.account_state` remains a gauge with unit `1` and value 1 by provider and account, with `lotan.usage.state` exactly `fresh`, `stale` or `absent`
- **AND** a snapshot `unavailable` with no usable reading maps to `absent`, not to a new attribute value

#### Scenario: The account label is the member ID

- **WHEN** a per-account series of either subscription metric carries an `account` label
- **THEN** the label is the verified stable non-secret rotation member ID, not the auth lookup key as such, the Pi selector, a credential, an email or a value derived from credentials
- **AND** the provider aggregate series carries the reserved label `account=pool` instead

#### Scenario: An omitted account series changes nothing else

- **WHEN** a member ID fails the existing bounded lowercase token rule or equals the reserved aggregate label `pool`
- **THEN** neither subscription metric emits a per-account series for that ID
- **AND** the omission does not change polling, throttling, Lotan display or aggregate selection

### Requirement: Live per-active-run gauges (R5)

For each active run the scheduler SHALL emit each tick `lotan.run.active{bead,drain_epic,epic,epic_root,state,workflow,step}=1`, `lotan.run.step.age_seconds{bead,drain_epic,workflow,step}`, `lotan.run.step.round{bead,drain_epic,workflow,step}` and `lotan.run.idle_seconds{bead,drain_epic}`, `drain_epic` absent when the run has no drain entry, and a run's series SHALL end when the run is no longer active. While any focus is active the conducting process SHALL emit `lotan.focus.active{focus_epic}=1` and `lotan.focus.age_seconds{focus_epic}`, one series per active focus, each series ending when its focus ends.

#### Scenario: Live series stop when the run ends

- **WHEN** a run is active on one tick and reaped before the next collection
- **THEN** the four live gauge series for that bead exist in the first collection and are absent from the second

#### Scenario: Two drains, two series

- **WHEN** drains A and B are active
- **THEN** `lotan.focus.active` and `lotan.focus.age_seconds` each carry one series for A and one for B, and clearing A ends A's series only

#### Scenario: Live gauges carry the drain epic

- **WHEN** a run admitted under drain `tevel-e1` is active
- **THEN** its four live gauge series carry `lotan.drain.epic=tevel-e1`

### Requirement: Live run state precedence (R5)

The `state` label of `lotan.run.active` SHALL be one of `working`, `waiting_input`, `blocked`, `stalled`, `exhausted`, `memory_wedged`, `throttled`, chosen by the precedence exhausted > blocked > waiting_input > memory_wedged > stalled > throttled > working.

#### Scenario: Blocked outranks waiting for input

- **WHEN** an active run is both blocked and has an unanswered `input.requested`
- **THEN** its `lotan.run.active` series carries `state=blocked`

### Requirement: Scheduler metric attribute keys (R5)

The brace shorthand in the scheduler metric requirements SHALL denote these exported attribute keys: `workflow` is `lotan.workflow`, `step` is `lotan.workflow.step`, `persona` is `gen_ai.agent.name`, `kind` is `lotan.wait.kind`, `bead` is `lotan.bead.id`, `drain_epic` is `lotan.drain.epic`, `state` is `lotan.run.state`, `window` is `lotan.usage.window`, `account` is `lotan.usage.account`, `origin` is `lotan.workflow.origin` (`scheduler` or `manual`), `epic` is `lotan.epic.id`, `epic_root` is `lotan.epic.root`, `focus_epic` is `lotan.focus.epic`, `result` is `lotan.run.result`, and `outcome` is exported as `outcome`, the same key the agent metrics use.

#### Scenario: Aggregate and agent metrics share one position vocabulary

- **WHEN** a step span closes and an agent records a tool call during that step
- **THEN** the `lotan.run.step.duration` point and the `lotan.agent.tool.calls` point both carry `lotan.workflow` and `lotan.workflow.step` with identical values

#### Scenario: Live gauges use namespaced keys

- **WHEN** an active run admitted under drain `tevel-e1` is collected
- **THEN** its `lotan.run.active` series carries `lotan.bead.id`, `lotan.drain.epic`, `lotan.run.state`, `lotan.workflow` and `lotan.workflow.step`, and no bare `bead` key and no `lotan.domain`

### Requirement: Metrics carry no session identifiers (R5)

No metric SHALL carry a run id, trace id or span id attribute, and no metric other than the live per-active-run gauges SHALL carry a bead id. Epic ids (`lotan.epic.id`, `lotan.epic.root`, `lotan.focus.epic`) are permitted on metrics, bounded by the number of open epics, and no metric resource SHALL carry `lotan.bead.id` or `lotan.run.id`. Correlation from metrics to traces SHALL be by exemplars only.

#### Scenario: Aggregate metrics have no bead attribute

- **WHEN** aggregate scheduler metrics and agent metrics are collected after a session
- **THEN** no data point carries `lotan.bead.id`, `lotan.run.id`, `trace_id` or `span_id`
- **AND** no metric resource carries `lotan.bead.id` or `lotan.run.id`

### Requirement: Worker usage summary event (R6)

The worker wrapper SHALL append one `worker.usage` event (actor `worker`) after the agent exits when `$LOTAN_USAGE_FILE` holds a JSON object of at most 64 KiB, with data equal to that object plus `spawn`. A fold that does not know `worker.usage` SHALL ignore it.

#### Scenario: A usage file becomes exactly one event

- **WHEN** the top-level agent writes a valid usage file and exits
- **THEN** the journal gains exactly one `worker.usage` event with the file's fields plus `spawn`

#### Scenario: A bad usage file is ignored safely

- **WHEN** the usage file exceeds 64 KiB or is not a JSON object
- **THEN** no `worker.usage` event is appended and the worker run does not fail

### Requirement: Worker usage summary fields (R6)

The `worker.usage` data SHALL carry `persona`, `provider`, `request_model`, `response_model`, `effort`, `input_tokens`, `output_tokens`, `cache_read_tokens`, `cache_write_tokens`, `reasoning_tokens`, `total_input_tokens`, `total_output_tokens`, `chat_calls`, `tool_calls`, `subagent_calls`, `subagents` (a list of `{workflow, step, round, arm, persona, count}`), `harness_name`, `harness_version` and `spawn`.

#### Scenario: Missing fields are tolerated

- **WHEN** a `worker.usage` event lacks some of the listed fields
- **THEN** the scheduler still stamps the present fields on the `worker` span and omits the absent ones

### Requirement: Journal appends mirrored as correlated logs (R7)

Every journal append made by a Go lotan process SHALL emit one log record with body = event name and attributes `lotan.journal.seq`, `lotan.journal.actor`, `lotan.journal.event`, `lotan.run.id`, `lotan.bead.id` and data attributes only from the journal data allowlist (R11), carrying the session's trace id and run span id when a session exists.

#### Scenario: Appends after a claim are correlated

- **WHEN** `run.claimed` with a `data.trace_id` is appended, followed by three more events
- **THEN** four log records are emitted, and the last three carry that trace id and the `run` span id

#### Scenario: Argument vectors are recorded by size only

- **WHEN** an appended event's data holds `argv`
- **THEN** the log record carries `lotan.journal.data.argv.bytes` and not the argument values

### Requirement: Scheduler errors and notify messages as logs (R7)

Tick report errors and notify messages SHALL be emitted as WARN or ERROR log records, correlated to the tick span when one exists. They SHALL carry no `lotan.domain`.

#### Scenario: A tick error becomes a correlated warning

- **WHEN** a tick's report carries an error
- **THEN** a WARN log record with no `lotan.domain` is emitted, correlated to that tick's span

### Requirement: Tick traces only when a tick acted (R8)

A tick SHALL produce a span `tick` only when it spawned, reaped, released, revived or returned an error, with `lotan.tick.spawned`, `lotan.tick.reaped`, `lotan.tick.released`, `lotan.tick.revived`, links to each touched session's `run` span, and ERROR on failure. A tick that revives a lost run links both the lost session's `run` span and the new session's. Idle ticks SHALL produce no trace.

#### Scenario: An idle tick exports nothing

- **WHEN** a tick spawns, reaps, releases and revives nothing and returns no error
- **THEN** no span is exported for it

#### Scenario: An acting tick links the sessions it touched

- **WHEN** a tick reaps one run
- **THEN** exactly one `tick` span is exported with `lotan.tick.reaped=1` and a link to that session's `run` span, and no link to unrelated runs

#### Scenario: A reviving tick links the lost and the new session

- **WHEN** a tick revives one lost run
- **THEN** its `tick` span carries `lotan.tick.revived=1` and links the lost session's `run` span and the new session's `run` span, and no other

### Requirement: Formula steps report workflow position (R9)

Every workflow formula step SHALL report `<workflow>.<step>` on entry, never failing the step, with the detail of the requirement Position report detail (R9): when `LOTAN_RUN` is set, via `lotan report --phase` if `lotan` is on PATH, else not at all; when it is unset and `LOTAN_TELEMETRY_POSITION_FILE` is set, by appending `<phase> <detail>` to that file; otherwise not at all. A step makes the report by running the bundled helper, `python3 .lotan/scripts/report_position.py <phase> "<detail>" || true`, which implements exactly these three cases and always exits 0. Re-entering a step SHALL count as a new round.

#### Scenario: Inside a scheduler pane the step reports its position

- **WHEN** a step of `lotan-build` with id `verify` starts with `LOTAN_RUN` set
- **THEN** it runs `lotan report --phase build.verify --detail "step=<step bead id> mol=<molecule root id> parent=<parent_step> domain=<domain> bead=<goal bead id>"` (via `lotan report --phase` when `lotan` is on PATH), and the journal gains a `worker.phase` with that phase

#### Scenario: In a manual session the step appends to the position file

- **WHEN** a step of `lotan-build` with id `verify` starts with `LOTAN_RUN` unset and `LOTAN_TELEMETRY_POSITION_FILE` set
- **THEN** the line `build.verify step=<step bead id> mol=<molecule root id> parent=<parent_step> domain=<domain> bead=<goal bead id>` is appended to that file and `lotan` is not invoked

#### Scenario: With neither variable set reporting is a silent no-op

- **WHEN** a formula step starts with `LOTAN_RUN` and `LOTAN_TELEMETRY_POSITION_FILE` unset, or the report fails
- **THEN** nothing is reported and the step continues normally

### Requirement: Position report detail (R9)

The `--detail` SHALL be `step=<step bead id> mol=<molecule root id> parent=<parent> domain=<domain> bead=<goal bead id>` for a standalone workflow and `step=<step bead id> mol=<molecule root id> arm=<arm> domain=<domain> bead=<goal bead id>` for a bonded arm, an end report adding `outcome=<outcome>`, where `bead` is the workflow's goal bead (empty when it has none) and `domain` is the value of the goal bead's `domain:<d>` label (empty when it has none), where `mol` is the root of the workflow molecule the step belongs to (for a bonded arm, the root of the workflow it was bonded into, never the arm's own root) and `parent` is the formula's `parent_step`, empty for a top-level workflow.

#### Scenario: A top-level workflow reports an empty parent

- **WHEN** a `lotan-build` molecule poured by the scheduler reports a step
- **THEN** its detail carries `mol=<that molecule's root id>` and `parent=` with an empty value

#### Scenario: A bonded arm reports its parent workflow's root

- **WHEN** a step of a `mol-lotan-review-specialist-arm` bonded into a review-panel run reports
- **THEN** its detail carries `mol=<the review-panel run's root id>` and its `arm` token, and no `parent` token

### Requirement: Terminal steps report the workflow end (R9)

The single terminal step of every workflow formula SHALL finish by reporting `<workflow>.end` with its own detail and `outcome=completed`, through the same branches as the entry report. `end` SHALL be reserved: no formula SHALL declare a step with id `end`.

#### Scenario: A workflow's terminal step reports a completed end

- **WHEN** the terminal step of a `build` molecule finishes
- **THEN** it reports `build.end` with its own detail and `outcome=completed`
- **AND** no step of any workflow formula has the id `end`

### Requirement: Early exits report the workflow end (R9)

Every instruction in a workflow formula to exit the workflow early SHALL be preceded by a `<workflow>.end` report with the matching outcome: `blocked` for a block (after its dependency is wired), `exhausted` for an exhaustion, and `superseded` when the goal is found already satisfied. The Build intake and the direct lane's admission step SHALL carry the superseded exit. Build's pre-pour triage, which has no molecule, SHALL make the same report mol-less (`domain`, `bead` and `outcome` tokens only). A mol-less end report closes and opens no span and only records the session's top-level outcome.

#### Scenario: Pre-pour triage finds the work already done

- **WHEN** triage, before any pour, finds the goal already satisfied, closes the bead as superseded, and reports `build.end` with `outcome=superseded` and no `mol`
- **THEN** the session's `run` span carries `lotan.run.result=superseded` and no workflow or step span exists

#### Scenario: A package step exits blocked

- **WHEN** a build step wires a newly filed blocker and exits with `blocked --by`
- **THEN** it first reports `build.end` with `outcome=blocked`, and the `workflow build` span ends there with `lotan.workflow.outcome=blocked`

#### Scenario: A review panel reports its end

- **WHEN** the `cleanup` step of a `lotan-review-panel` run finishes
- **THEN** it reports `review-panel.end` with that step's detail

### Requirement: Nested invocations name their parent step (R9)

Every standalone `lotan-` workflow formula SHALL declare a `parent_step` variable defaulting to empty. Every formula step that pours or wisps another `lotan-` workflow and continues after it returns, including through the Research lifecycle start helper, SHALL pass `parent_step=<its own step bead id>`; a pour that replaces the current workflow SHALL pass none.

#### Scenario: Build passes its step to the review panel it wisps

- **WHEN** the `build` step that runs the review gate wisps `lotan-review-panel`
- **THEN** the wisp is created with `parent_step` equal to that step's bead id, and every `review-panel` step reports `parent=<that id>`

#### Scenario: A replacing pour passes no parent

- **WHEN** a `build-direct` run abandons its lane and pours `lotan-build` in its place
- **THEN** that pour passes no `parent_step`

### Requirement: Workflow keys (R9)

The workflow key SHALL be the formula stem without the `lotan-` prefix, and arm formulas SHALL report under their parent workflow: `mol-lotan-build-package-arm` → `build`, `mol-lotan-research-review-round` → `research`, `mol-lotan-review-specialist-arm` → `review-panel`.

#### Scenario: An arm reports under its parent workflow

- **WHEN** a step of `mol-lotan-build-package-arm` reports its position
- **THEN** its phase is `build.<step>` and its detail carries ` arm=pkg-<pkg_id>`

### Requirement: Worker trace context propagation (R10)

Propagation SHALL use W3C trace context. The scheduler SHALL export `TRACEPARENT`, `OTEL_RESOURCE_ATTRIBUTES` (merged with any existing value) and `LOTAN_USAGE_FILE` to the worker.

#### Scenario: The worker environment carries the worker span context

- **WHEN** a worker starts for a run whose journal carries a session `data.trace_id`
- **THEN** its environment holds `TRACEPARENT=00-<trace id>-<worker span id>-01`, `OTEL_RESOURCE_ATTRIBUTES` with existing pairs kept, and `LOTAN_USAGE_FILE`

### Requirement: Top-level spans parent to the current step (R10)

In a scheduler pane the top-level agent SHALL parent each `chat` and `execute_tool` span, in the trace named by `TRACEPARENT`, to identity `step:<seq>` of the report that opened the current step (R2) among the `worker.phase` records after the latest `worker.started` in `$LOTAN_JOURNAL` at span start, when that step carries a `mol` token, and to `TRACEPARENT` otherwise.

#### Scenario: Tool calls nest under the current step

- **WHEN** the top-level agent runs a tool after the step `build.implement` reported with a `mol` token at journal seq 42
- **THEN** its `execute_tool` span's parent span id is the id derived from the session trace id and identity `step:42`

#### Scenario: Before any step the worker is the parent

- **WHEN** the top-level agent makes a model call before any `worker.phase` with a `mol` token in the current spawn
- **THEN** its `chat` span's parent is the span named by `TRACEPARENT`

### Requirement: Subagent trace context carrier (R10)

A spawner SHALL set the child's carrier from the current `execute_tool` span: `TRACEPARENT` in the child's environment where it controls that environment, otherwise the harness's per-spawn child-only binding channel with the same traceparent under key `traceparent` plus `depth`, `persona`, `usage_sink`, `workflow`, `step`, `round`, `arm`, `bead`, `run`, `epic`, `epic_root` and `lotan_version` (the spawner's current values, each absent when unknown). The parent's own `TRACEPARENT` SHALL never be overwritten.

#### Scenario: Spawning a child leaves the parent's context intact

- **WHEN** an agent spawns a subagent through the per-spawn binding channel
- **THEN** the child receives a traceparent naming the spawning `execute_tool` span
- **AND** the parent's own `TRACEPARENT` environment value is unchanged

### Requirement: Manual workflow traces (R12)

The adapter is enabled in a manual session whenever an OTLP endpoint is configured, either by the user telemetry configuration file (R13) or by the operator's interactive environment exporting an `OTEL_EXPORTER_OTLP_*` endpoint, and `OTEL_SDK_DISABLED` is not `true`, as for the scheduler. When the adapter is enabled in a top-level agent with neither `TRACEPARENT` nor `LOTAN_RUN` set, it SHALL create a per-session position file readable only by its user, export its path as `LOTAN_TELEMETRY_POSITION_FILE` in its own process environment, and delete it at shutdown. From the reports in that file it SHALL emit the workflow and step spans of R2 with `lotan.workflow.origin=manual`: a workflow whose parent resolves to no open step or workflow SHALL be the root of a new trace, and a nested workflow SHALL be a child of its invoking step.

#### Scenario: A manual build is the root of its own trace

- **WHEN** a manual session runs `lotan-build`, which wisps `lotan-review-panel`, and both report entries and their end
- **THEN** one new trace is exported whose root is `workflow build` with `lotan.workflow.origin=manual`
- **AND** the `workflow review-panel` span is a child of the invoking `build` step span and every step span is a child of its workflow span

#### Scenario: An unfinished manual workflow is incomplete, not an error

- **WHEN** a manual session shuts down while a workflow has reported no end
- **THEN** its open step and workflow spans end at shutdown with `lotan.span.incomplete=true` and are not ERROR

#### Scenario: A manual session emits from the user configuration file alone

- **WHEN** a manual session starts on a machine whose user telemetry configuration file holds an endpoint and no `OTEL_*` variable is exported
- **THEN** its agent metrics are recorded
- **AND** with `OTEL_SDK_DISABLED=true` exported in the same session nothing is recorded

### Requirement: Manual spans exist only inside a workflow (R12)

In a manual session the adapter SHALL emit `chat`, `execute_tool` and `invoke_agent` spans only while a current step exists, as descendants of it. Outside any workflow it SHALL emit none of those three span kinds, and it SHALL still record the agent metrics, without workflow or step position attributes.

#### Scenario: Ad-hoc work outside a workflow exports no span

- **WHEN** a manual session makes a model call and a tool call before any formula reports
- **THEN** no span is exported for them
- **AND** their agent metric points carry no `lotan.workflow` or `lotan.workflow.step`

### Requirement: Manual workflow metrics (R12)

The adapter SHALL record, with `lotan.workflow.origin=manual` and exactly the attribute keys the scheduler uses (R5): `lotan.run.step.duration` once per step span as it closes; and, when a workflow span closes, `lotan.workflow.duration` once for it and `lotan.run.step.rounds` once per distinct (phase, arm) of that workflow, equal to its round count. `outcome` SHALL be `incomplete` for a span that ended at shutdown and `ok` otherwise. For the same reports the adapter and the scheduler SHALL record the same points apart from origin.

#### Scenario: Three manual rounds record one rounds point of 3

- **WHEN** a manual `build` run enters `build.verify` three times and then reports `build.end`
- **THEN** three `step build.verify` spans carry `lotan.step.round` 1, 2 and 3
- **AND** exactly one `lotan.run.step.rounds` point of 3 is recorded for `build`/`verify` with `lotan.workflow.origin=manual`

#### Scenario: Scheduler and manual build durations share one metric

- **WHEN** one `build` run completes in a scheduler pane and one in a manual session
- **THEN** `lotan.workflow.duration` has a point for each, with `lotan.workflow=build` and `lotan.workflow.origin` `scheduler` and `manual` respectively

### Requirement: Telemetry redaction (R11)

Telemetry SHALL NOT record tool arguments, tool results or file contents, and SHALL NOT place credentials in span attributes, metric attributes or log records.

#### Scenario: Credentials never reach telemetry

- **WHEN** a journal event or tool call carries a credential-bearing value
- **THEN** no exported span, metric or log record contains that value

### Requirement: Journal data allowlist (R11)

Journal data SHALL be mirrored verbatim into log records and span events only through one allowlist: a key is exported verbatim as `lotan.journal.data.<key>` only when it is one of `trace_id`, `prev_trace_id`, `prev_span_id`, `spawn`, `pid`, `exit_code`, `signal`, `state`, `ci`, `number`, `is_draft`, `phase`, `bead`, `domain`, `pane`, `round`, `provider`, `cross_family`, `tier`, or `at` when it matches the position grammar, and its value is a bool, a number or a string of at most 128 bytes.

#### Scenario: Structured scalars are exported verbatim

- **WHEN** a `worker.finished` event carries `exit_code` and `spawn`
- **THEN** its log record carries `lotan.journal.data.exit_code` and `lotan.journal.data.spawn` with their values

#### Scenario: Provider and review family are exported verbatim

- **WHEN** a `run.spawned` event carries `provider: openai-codex` and `cross_family: false`
- **THEN** its log record, whose `lotan.journal.event` is `run.spawned`, carries `lotan.journal.data.provider` = `openai-codex` and `lotan.journal.data.cross_family` = false

#### Scenario: Tier is exported verbatim

- **WHEN** a `run.spawned` event carries `tier: frontier`
- **THEN** its log record and its span event carry `lotan.journal.data.tier` = `frontier` (Loki `lotan_journal_data_tier`)

#### Scenario: An event without a tier exports as before

- **WHEN** a `run.spawned` event carries no `tier`
- **THEN** its log record and span event carry no `lotan.journal.data.tier` attribute and are otherwise unchanged

### Requirement: Typed journal derivations are bounded (R11)

Attributes the fold derives from journal data SHALL be bounded: `worker.usage` numbers, and its model, provider, persona and effort strings only when at most 128 bytes; `lotan.step.bead`, `lotan.step.arm`, `lotan.workflow.molecule`, `lotan.workflow.parent_step`, `lotan.workflow.outcome` (and its closed set), `lotan.epic.id`, `lotan.epic.root` and each `lotan.run.blocked_by` entry only when the token matches `^[a-z0-9][a-z0-9._-]{0,127}$`; `lotan.session.release_reason` only as one of `dead_worker`, `throttle_handoff`, `spawn_failed`.

#### Scenario: Free text never becomes a derived attribute

- **WHEN** a release's reason text or a detail token carries a sentinel secret
- **THEN** no span attribute carries the sentinel
- **AND** `lotan.session.release_reason` is one of the three release kinds

### Requirement: Other journal data is exported only as a size (R11)

Every journal data key outside the allowlist, every nested value and every over-long string SHALL be exported only as `lotan.journal.data.<key>.bytes`.

#### Scenario: Free-form text leaves the host only as a size

- **WHEN** `input.requested`, `input.answered`, `run.briefed` and a note carry a sentinel secret in their free-form fields
- **THEN** the sentinel appears in no exported log record or span event
- **AND** each of those fields is present only as its `.bytes` attribute

### Requirement: Telemetry is never fatal (R11)

Export failures SHALL never fail a command or tick; with no OTLP endpoint configured, in the environment or in the user telemetry configuration file (R13), and no `LOTAN_TELEMETRY_DISABLED` marker in that file, every process SHALL be a no-op; exit latency with an unreachable endpoint SHALL be bounded at no more than 3 s for short-lived commands. Export SHALL be OTLP over HTTP (`http/protobuf`) or over gRPC (`grpc`), direct to the configured endpoint; an endpoint outage drops data once the batch queue fills. A refused or unreadable user telemetry configuration file, and any local-log failure, SHALL never change a command's exit status.

#### Scenario: No endpoint means no-op

- **WHEN** no `OTEL_EXPORTER_OTLP_*ENDPOINT` is set and no user telemetry configuration file exists
- **THEN** every lotan command and tick behaves exactly as before and exports nothing

#### Scenario: An unreachable endpoint bounds exit latency

- **WHEN** the endpoint accepts connections and never answers, over either protocol
- **THEN** a short-lived command exits with its unchanged exit code within 3 s

#### Scenario: A refused file does not change the exit status

- **WHEN** the user telemetry configuration file is refused and the command otherwise succeeds
- **THEN** the command exits 0 after writing the one refusal line

### Requirement: User telemetry configuration file location (R13)
When effective repo `[telemetry] enabled` is `false`, `lotan` SHALL skip all OTLP files and network export, and `lotan worker` SHALL export `OTEL_SDK_DISABLED=true` while stripping `TRACEPARENT` and `OTEL_EXPORTER_OTLP_*`. Otherwise, a valid `0600` `~/.lotan/repos/<key>/otlp.env` (`LOTAN_OTLP_CONFIG_FILE` in Lotan) SHALL override `$XDG_CONFIG_HOME/lotan/otlp.env` / `~/.config/lotan/otlp.env`.

#### Scenario: A pane process with an empty environment exports through the file
- **WHEN** `lotan report --phase` runs in a pane whose environment holds no `OTEL_*` variable and the user telemetry configuration file holds an endpoint and an `Authorization` header
- **THEN** its telemetry is exported to that endpoint carrying that header

#### Scenario: No file and no environment is silent
- **WHEN** neither the file nor any `OTEL_*` variable exists
- **THEN** the process writes nothing about telemetry configuration to stderr

#### Scenario: Disabled repository never leaks telemetry to personal global collector
- **WHEN** `~/.config/lotan/otlp.env` points to a reachable OTLP collector and a repository resolves `[telemetry] enabled = false`
- **THEN** `lotan` CLI/scheduler commands send zero HTTP/gRPC export requests to that collector and spawned worker environments contain `OTEL_SDK_DISABLED=true` and no `TRACEPARENT`

#### Scenario: Per-repo `otlp.env` overrides global collector
- **WHEN** `~/.lotan/repos/<key>/otlp.env` is a valid owner-owned `0600` file pointing to a corporate collector while `~/.config/lotan/otlp.env` points elsewhere
- **THEN** `lotan` and its Lotan worker sessions export to the per-repo collector only

### Requirement: User telemetry configuration file format (R13)

The file SHALL be UTF-8 lines. A blank line, or one whose first non-blank character is `#`, SHALL be ignored. Every other line SHALL be `KEY=VALUE` with KEY exactly one of `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_PROTOCOL`, `OTEL_EXPORTER_OTLP_HEADERS`, `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`, `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`, `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT`, `LOTAN_TELEMETRY_DISABLED`, `LOTAN_TELEMETRY_SIGNALS_OFF`, `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES`, `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD` or `LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES` and VALUE the raw remainder of the line, with no quoting, `export` prefix or escapes. Headers and both resource-attribute keys SHALL use the OpenTelemetry environment grammar `key=value(,key=value)*` with percent-encoded values. `LOTAN_TELEMETRY_DISABLED` SHALL accept only `true`; `LOTAN_TELEMETRY_SIGNALS_OFF` SHALL be a non-empty, duplicate-free, comma-separated subset of `traces,metrics,logs`; `LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES` SHALL be a decimal integer >= 0. The `LOTAN_TELEMETRY_*` keys SHALL be honoured from the file only, never from the environment. A file holding only `OTEL_EXPORTER_OTLP_ENDPOINT`, `OTEL_EXPORTER_OTLP_PROTOCOL` and `OTEL_EXPORTER_OTLP_HEADERS` SHALL be read exactly as before this change, and the Go processes and the harness adapter SHALL pass every case of `internal/telemetry/testdata/user-config-vectors.json`.

The shared legacy `unknown-otel-key` case SHALL remain a grammar-refusal case. In `internal/telemetry/testdata/otlp-config-vectors.json`, only its `file.content` key token SHALL change from `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT` to `OTEL_EXPORTER_OTLP_UNSUPPORTED_TEST_KEY`, which SHALL remain unsupported. Its name, order, count, environment, mode, value, newline, expected grammar refusal, empty effective settings and null URL/headers SHALL remain unchanged. Every other byte of that legacy fixture and all of `contract-vectors.json` SHALL remain unchanged. This sole exception supersedes blanket legacy-fixture immutability wording; it SHALL NOT withdraw per-signal endpoint support or permit consumer-specific expectations.

Positive cases in the planned shared `user-config-vectors.json` SHALL independently exercise each supported per-signal file-endpoint key with absent, empty and non-empty same-key environment values. The Go reader/resolver and renderer SHALL exercise those inputs, checking accepted file values and resolved endpoint values/sources. The harness adapter SHALL consume the same shared expectations without skips, private fixture copies or runtime-specific overrides.

#### Scenario: A supported per-signal file endpoint is accepted

- **WHEN** a valid private file supplies a traces, metrics or logs endpoint in a shared positive case
- **THEN** the reader accepts the file, preserves its endpoint value, and resolves source=file for absent or empty same-key environment, or source=env for a different non-empty environment value; the Go renderer round-trips the same input

#### Scenario: The named unknown-key case still refuses

- **WHEN** the shared `unknown-otel-key` case supplies `OTEL_EXPORTER_OTLP_UNSUPPORTED_TEST_KEY=http://h:4318` followed by its existing newline
- **THEN** both readers refuse with grammar, empty effective settings and null URL/headers, retaining the case's other fields unchanged

#### Scenario: A percent-encoded header is decoded

- **WHEN** the file's headers line is `OTEL_EXPORTER_OTLP_HEADERS=Authorization=Bearer%20abc`
- **THEN** the exporter sends the header `Authorization` with value `Bearer abc`

#### Scenario: A LOTAN_TELEMETRY_* variable in the environment is ignored

- **WHEN** the environment holds `LOTAN_TELEMETRY_DISABLED=true` and the file holds an endpoint and no marker
- **THEN** telemetry is exported to the file's endpoint

### Requirement: User telemetry configuration file refusal (R13)

A reader SHALL refuse the whole file when it is not a regular file, is a symbolic link, is owned by another user, grants any permission to group or other, exceeds 16 KiB, repeats a key, or holds a line that is not blank, a comment or an accepted `KEY=VALUE`. A reader SHALL also refuse the whole file when it carries `LOTAN_TELEMETRY_DISABLED` together with any `OTEL_EXPORTER_OTLP_*` key or `LOTAN_TELEMETRY_SIGNALS_OFF`, when a `LOTAN_TELEMETRY_*` value breaks its grammar, or when its resource attributes break the bounds (at most 16 keys across both attribute keys; key matching `^[A-Za-z][A-Za-z0-9._-]{0,127}$`; value of 1 to 128 bytes on one line with no control, format, line-separator or paragraph-separator code point). A refused file SHALL contribute no value and SHALL never enable the local log, and the process SHALL write one stderr line naming the file's path and the broken rule; every refusal names the key and never the value.

#### Scenario: A readable-by-others file is refused and named

- **WHEN** the file is mode 0640 and no `OTEL_*` variable is set
- **THEN** the process exports nothing and writes one stderr line naming the file's path and the permission rule, and no value from the file appears in any output

#### Scenario: A symbolic link is refused

- **WHEN** the file path is a symbolic link to a mode-0600 file
- **THEN** the file is refused naming the symbolic-link rule

#### Scenario: The marker with an endpoint is refused

- **WHEN** the file holds `LOTAN_TELEMETRY_DISABLED=true` and `OTEL_EXPORTER_OTLP_ENDPOINT`
- **THEN** the file is refused, nothing is written to the local log, and no value from the file appears in any output

### Requirement: User telemetry configuration file cleartext endpoint refusal (R13)

A reader SHALL also refuse the whole file when its own values hold a non-empty `OTEL_EXPORTER_OTLP_HEADERS` and a non-empty `OTEL_EXPORTER_OTLP_ENDPOINT` that is neither `https://` nor `http://` to exactly `localhost`, a canonical `127.x.x.x` address or `[::1]` with no userinfo, the scheme and host compared ASCII case-insensitively; this is judged on the file's own values, so an environment endpoint does not rescue the file.

#### Scenario: Headers with a cleartext endpoint are refused

- **WHEN** the file holds `OTEL_EXPORTER_OTLP_ENDPOINT=http://gw.example:4318` and an `Authorization` header, and the environment holds `OTEL_EXPORTER_OTLP_ENDPOINT=https://gw.example:4318`
- **THEN** the file is refused naming the cleartext-endpoint rule, telemetry is exported to the environment's endpoint without the file's header, and no value from the file appears in any output

#### Scenario: Headers with a loopback http endpoint are accepted

- **WHEN** the file holds `OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318` and an `Authorization` header and no `OTEL_*` variable is set
- **THEN** telemetry is exported to that endpoint carrying that header

### Requirement: User telemetry configuration precedence (R13)

The effective value of each `OTEL_EXPORTER_OTLP_*` key the file may carry, per-signal endpoints included, SHALL be the process environment's value when that is non-empty, otherwise the file's value. `OTEL_SDK_DISABLED` and the per-signal `OTEL_EXPORTER_OTLP_<SIGNAL>_HEADERS` and TLS variables SHALL be read from the environment only, and `OTEL_SDK_DISABLED=true` SHALL disable telemetry, local log included, whatever the file holds. An accepted file carrying `LOTAN_TELEMETRY_DISABLED` SHALL disable export whatever `OTEL_*` variables the environment holds. A signal listed in `LOTAN_TELEMETRY_SIGNALS_OFF` SHALL be off even when the environment names an endpoint for it.

#### Scenario: The environment overrides the file key by key

- **WHEN** the environment holds `OTEL_EXPORTER_OTLP_ENDPOINT` and the file holds a different endpoint and headers
- **THEN** telemetry is exported to the environment's endpoint carrying the file's headers

#### Scenario: Disabled wins over the file

- **WHEN** `OTEL_SDK_DISABLED=true` is set and a valid file exists
- **THEN** nothing is exported and nothing is written to the local log

#### Scenario: The marker beats the environment

- **WHEN** the file holds `LOTAN_TELEMETRY_DISABLED=true` and the environment holds `OTEL_EXPORTER_OTLP_ENDPOINT=https://gw.example`
- **THEN** nothing is exported

### Requirement: User telemetry configuration is read once and never propagated (R13)

Every lotan process SHALL read the file once at process start, before its first export, and the harness adapter SHALL read it once when it loads. Neither SHALL write any file value into its own environment or into a child's environment; the worker environment of R10 is unchanged.

#### Scenario: A worker's environment carries no file value

- **WHEN** the scheduler spawns a worker on a machine with a valid file and no `OTEL_EXPORTER_OTLP_*` variable in its environment
- **THEN** the worker environment holds no `OTEL_EXPORTER_OTLP_ENDPOINT` or `OTEL_EXPORTER_OTLP_HEADERS` variable

### Requirement: Harness adapter installation (R3)

The harness adapter SHALL be one prebuilt JavaScript file carrying its runtime dependencies, installed by `lotan init` into the harness's user-level extension directory, so that the harness loads it for every session whatever its working directory. Running it SHALL need no package installation on the machine and no file inside a repository checkout, and a repository SHALL NOT also carry the adapter as a project extension.

#### Scenario: A fresh worktree's session emits chat spans

- **WHEN** a scheduler pane starts a harness session in a newly created worktree with no installed packages, on a machine where `lotan init` installed the adapter and wrote the user telemetry configuration file
- **THEN** the session's model calls are exported as `chat` spans and its agent metrics are recorded

### Requirement: A revive ends the lost session (R1)

When the scheduler revives a lost run, the session whose pane was lost SHALL be folded finally and exported before the `run.revived` record is appended, ending at the timestamp of that session's last `run.lost`, with `lotan.session.outcome=lost` and no `lotan.session.release_reason`. The run keeps its claim, and the `run.revived` opens a new session whose `run` span links the exported lost session's `run` span (R1 Previous-session link).

#### Scenario: A lost pane's session is exported when the run is revived

- **WHEN** a run's pane disappears, the scheduler records `run.lost`, and the next tick respawns the run
- **THEN** the lost session's trace is exported in that tick with `lotan.session.outcome=lost`, no `lotan.session.release_reason`, the `run` span ending at the `run.lost` timestamp and carrying `lotan.run.incidents.revives=0`
- **AND** the `run.revived` appended afterwards carries `prev_trace_id` and `prev_span_id` naming that exported `run` span

### Requirement: A lost run that is not revived ends as before (R1)

A lost run that is not revived — skipped as blocked or exhausted, held while usage is halted, or reaped while lost — SHALL end its session as it otherwise would: at `run.reaped`, at `run.released` or when parked. A session already exported as parked SHALL NOT be exported again when its run is later revived.

#### Scenario: A lost run that is skipped is not ended

- **WHEN** a lost run is blocked and revive skips it
- **THEN** no session is exported for it on that tick, and its session ends later at `run.reaped`, `run.released` or when parked

#### Scenario: A parked session revived after losing its pane is exported once

- **WHEN** a blocked worker exits (parking the session), its pane is then removed, the run is unblocked and revived
- **THEN** exactly one `run` span is exported for the parked session's trace, with `lotan.session.outcome=parked`

### Requirement: Direct-lane run summary and step stall metric

When a Build run (lotan-build or lotan-build-direct) reaches a terminal state the scheduler SHALL journal exactly one run.summary event with run, formula, outcome, wall_clock_seconds, step_durations, stalls, lost and respawns, exported through journalotel. The session fold SHALL emit lotan.run.stalls, one point per run.stalled attributed to the current workflow step.

#### Scenario: One summary per Build run
- **WHEN** a Build run ends
- **THEN** one run.summary event is journaled and exported

### Requirement: Build run summary carries its lane

Every Build run that reaches a terminal state SHALL journal one run.summary record carrying its lane (direct, single, multi or unknown), its package count and its wall-clock seconds, and the scheduler SHALL export the wall-clock as the metric lotan.run.wall_clock labelled by lane.

#### Scenario: A single-package build ends
- **WHEN** a single-package Build run reaches a terminal state
- **THEN** exactly one run.summary record with lane single is journalled and one wall-clock observation with that lane is exported

### Requirement: Subscription gauges carry the provider (R5)

Every `lotan.subscription.usage_ratio` and `lotan.subscription.account_state` series SHALL carry `lotan.usage.provider` (Mimir label `lotan_usage_provider`), the configured scheduler provider key under which the verified account pools, as a bounded lowercase token. A series whose provider is not a bounded lowercase token SHALL not be emitted.

#### Scenario: Two pooled series

- **WHEN** `anthropic` is `fresh` at seven_day 0.30 and `openai-codex` is `fresh` at seven_day 0.60
- **THEN** `lotan.subscription.usage_ratio` carries two `pool` seven_day series, 0.30 with `lotan.usage.provider` `anthropic` and 0.60 with `lotan.usage.provider` `openai-codex`

#### Scenario: Account series carry their provider

- **WHEN** verified member `claude-reserve` has a reading under the `anthropic` routing key
- **THEN** its `lotan.subscription.usage_ratio` and `lotan.subscription.account_state` series carry `lotan.usage.provider` `anthropic`

#### Scenario: Equal member IDs in two providers remain independent

- **WHEN** a verified Claude member and a verified Codex member have the same metric-safe member ID
- **THEN** both retain their own account-state series with their respective providers, neither replacing the other
- **AND** each emits only its own present usable usage windows, if any

### Requirement: One pool series per provider (R5)

The `pool` series of `lotan.subscription.usage_ratio` SHALL be emitted once per discovered provider, each holding the windows of the account whose reading sets that provider's level and carrying that provider. With a single provider every series SHALL carry the same values as before, plus `lotan.usage.provider`.

#### Scenario: One provider

- **WHEN** only `anthropic` is discovered
- **THEN** the `pool` series equal today's values and carry `lotan.usage.provider` `anthropic`

### Requirement: Export protocol (R13)

The effective protocol SHALL be unset or `http/protobuf` (unchanged) or `grpc`; any other value SHALL be refused as before, and a file-sourced value SHALL never be echoed. Under `grpc` an endpoint SHALL be `scheme://host[:port]` with an empty or `/` path, `https` meaning TLS and `http` meaning plaintext, and headers SHALL travel as gRPC metadata. The same TLS variables SHALL apply to both protocols, and each process mode SHALL keep one timeout, retry and flush policy for both.

#### Scenario: gRPC export

- **WHEN** the effective protocol is `grpc` and the endpoint is `https://gw.example:4317`
- **THEN** every signal is exported over gRPC with TLS carrying the configured headers as gRPC metadata

### Requirement: Per-signal routing (R13)

A signal SHALL export when the general endpoint or its own endpoint resolves non-empty and it is not listed in `LOTAN_TELEMETRY_SIGNALS_OFF`. Under `http/protobuf` the general endpoint SHALL get `/v1/<signal>` appended and a per-signal endpoint SHALL be used verbatim. Headers SHALL go to every exporting signal.

#### Scenario: One signal is turned off

- **WHEN** the file holds an https endpoint and `LOTAN_TELEMETRY_SIGNALS_OFF=logs` and the environment holds `OTEL_EXPORTER_OTLP_LOGS_ENDPOINT`
- **THEN** traces and metrics are exported and logs are not

### Requirement: Cleartext endpoints are loopback only (R13)

The cleartext rule SHALL apply to the general endpoint and to each per-signal endpoint under both protocols: `https`, or `http` only to localhost, a canonical 127.x.x.x literal or [::1].

#### Scenario: A remote http endpoint is refused

- **WHEN** the effective traces endpoint is `http://gw.example:4318` and the file holds headers
- **THEN** the file is refused naming the cleartext-endpoint rule and no header is sent in plain text

### Requirement: Configured resource attributes (R13)

Configured resource attributes SHALL be OpenTelemetry resource attributes on traces, metrics and logs from every lotan process, whether exported or written to the local log. With neither `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES` nor `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD` present the resource SHALL be unchanged.

#### Scenario: No configured attributes

- **WHEN** the file carries neither attribute key
- **THEN** every signal's resource is exactly today's

### Requirement: Configured resource attribute precedence (R13)

Attributes in `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD` SHALL be added only where the process's own resource (its own attributes and its `OTEL_RESOURCE_ATTRIBUTES` handling) has no such key; attributes in `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES` SHALL then be set, replacing any earlier value. The merge SHALL run after every existing resource transformation, so all three signals carry the same configured set.

#### Scenario: A local attribute overrides, a committed one only adds

- **WHEN** the file holds `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES=service.namespace=lab` and `LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD=service.name=x,team=core`
- **THEN** every signal carries `service.namespace=lab`, `team=core` and the process's own `service.name`

### Requirement: Local telemetry log while disabled (R13)

While the accepted file carries `LOTAN_TELEMETRY_DISABLED` and the cap is not 0, a process SHALL build the providers of an exporting process with all three signals on, replace only the network exporters with local-log writers, open no socket and hold no header or credential; redaction, scrubbing and attribute bounds SHALL apply unchanged. Otherwise the local log SHALL be written by no process.

#### Scenario: Disabled telemetry is logged locally

- **WHEN** the file holds only `LOTAN_TELEMETRY_DISABLED=true` and a tick spawns a run
- **THEN** the tick span is appended to `traces.jsonl` and nothing is sent over the network

#### Scenario: No local log while enabled

- **WHEN** telemetry is enabled, unconfigured, refused, the cap is 0, or `OTEL_SDK_DISABLED=true`
- **THEN** no process writes the local log

### Requirement: Local telemetry log location (R13)

The cap SHALL be `LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES`, 104857600 when absent, set from `[telemetry] local_log_max_bytes`. The directory SHALL be `$XDG_STATE_HOME/lotan/telemetry` when `XDG_STATE_HOME` is absolute, else `~/.local/state/lotan/telemetry`, created mode 0700 with files mode 0600; a directory or file that is a symlink, not owned by the user or more permissive SHALL never be written to.

#### Scenario: Files are private

- **WHEN** a disabled process writes the local log in a fresh state directory
- **THEN** the directory has mode 0700 and each file mode 0600

### Requirement: Local telemetry log format (R13)

The active files SHALL be `traces.jsonl`, `metrics.jsonl` and `logs.jsonl`; each line SHALL be one OTLP export request in the OTLP JSON encoding, appended by a single O_APPEND write.

#### Scenario: One request per line

- **WHEN** a disabled process flushes a batch of spans
- **THEN** `traces.jsonl` gains one line that parses as an OTLP JSON trace export request

### Requirement: Local telemetry log rotation and cap (R13)

The segment limit SHALL be S = min(4194304, cap/8), at least 1. Before an append that would take an active file past S the writer SHALL rename it to `<signal>-<UTC yyyymmddThhmmssZ>-<8 lowercase hex>.jsonl` (a rename lost to another process is ignored), then delete rotated files oldest first until every `*.jsonl` in the directory plus the pending line is at most the cap. A line longer than S SHALL be dropped.

#### Scenario: The directory stays within the cap

- **WHEN** `LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES=1048576` and a process writes several MiB of telemetry
- **THEN** the oldest rotated files are deleted and the directory's `*.jsonl` files never total more than 1048576 bytes

### Requirement: Local telemetry log failures are contained (R13)

A writer SHALL never delete an active file and SHALL tolerate files that vanish. A local-log failure SHALL never fail, block or delay the process beyond its flush budget and SHALL be reported at most once per process on stderr, without content.

#### Scenario: An unwritable directory

- **WHEN** the state directory is owned by another user
- **THEN** nothing is written, the command's exit status is unchanged, and one stderr line without content is printed

### Requirement: Harness extension honours the disabled marker

The harness telemetry extension SHALL read the user telemetry configuration file as the R13 file format, refusal and precedence requirements of this capability define it and, when the accepted file carries LOTAN_TELEMETRY_DISABLED, SHALL stay registered, export nothing and open no network connection, whatever OTEL_* variables the environment holds. LOTAN_TELEMETRY_* keys SHALL be honoured from the file only.

#### Scenario: marker beats an environment endpoint

- **WHEN** the user file holds LOTAN_TELEMETRY_DISABLED=true and the environment sets OTEL_EXPORTER_OTLP_ENDPOINT
- **THEN** the extension loads, exports no signal and contacts no endpoint

#### Scenario: today's file unchanged

- **WHEN** the user file holds only today's three OTEL_EXPORTER_OTLP_* keys
- **THEN** the extension exports exactly as before this change

### Requirement: Harness extension selects exporters like the Go processes

The harness extension SHALL select exporters as the requirements `Export protocol (R13)`, `Per-signal routing (R13)` and `Cleartext endpoints are loopback only (R13)` define for the Go processes, and SHALL pass every case in user-config-vectors.json.

#### Scenario: one signal off

- **WHEN** LOTAN_TELEMETRY_SIGNALS_OFF=metrics
- **THEN** traces and logs export and metrics do not

### Requirement: Harness extension exports over gRPC from its bundle

The extension's gRPC export SHALL use @opentelemetry/exporter-trace-otlp-grpc, exporter-metrics-otlp-grpc and exporter-logs-otlp-grpc at 0.223.0, inlined in the single-file bundle, so it needs no package installation.

#### Scenario: grpc to a loopback collector

- **WHEN** the user file selects grpc and an http://127.0.0.1 endpoint
- **THEN** the extension exports over plaintext gRPC with the file's headers as metadata

### Requirement: Harness extension applies configured resource attributes

The harness extension SHALL apply LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES and LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD from the user file as the requirement `Configured resource attributes (R13)` defines, on traces, metrics and logs alike, whether exported or written to the local log.

#### Scenario: add never overrides

- **WHEN** LOTAN_TELEMETRY_RESOURCE_ATTRIBUTES_ADD names a key the extension's base resource already sets
- **THEN** the base value is kept

#### Scenario: neither key

- **WHEN** the file carries neither key
- **THEN** the resource is byte-identical to today's

### Requirement: Harness extension writes the local log while disabled

While the accepted user file carries LOTAN_TELEMETRY_DISABLED and the cap is not 0, the harness extension SHALL write every signal to the local log as the requirements `Local telemetry log while disabled (R13)` and `Local telemetry log rotation and cap (R13)` define (traces.jsonl, metrics.jsonl, logs.jsonl in the user state directory, OTLP JSON lines, size rotation, cap from LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES) with today's redaction, and SHALL never write it while telemetry is enabled.

#### Scenario: cap zero

- **WHEN** LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES=0 with the marker
- **THEN** the extension writes no file

#### Scenario: log failure

- **WHEN** the state directory is a symlink
- **THEN** nothing is written and one stderr line without content is printed

### Requirement: Drain epic attribute on runs

Every span of a scheduler session, every aggregate metric point folded from it, the live per-active-run gauges of the run, and the harness spans and agent metric points of its agents SHALL carry `lotan.drain.epic` equal to the id of the drain entry the run was admitted under: the drain epic, or the bead itself for a one-bead drain. The value SHALL come from the `drain_epic` field of the run.claimed or run.revived record that opened the session, SHALL pass the token grammar, and SHALL be absent when the run has no drain entry. It SHALL be emitted in every admission mode. `lotan.epic.root` is unchanged.

#### Scenario: A run admitted under an epic drain

- **WHEN** a session whose run.claimed carries `drain_epic=tevel-e1` is folded
- **THEN** its run, stage, worker, wait, workflow and step spans and its aggregate metric points carry `lotan.drain.epic=tevel-e1`, and its agents' spans carry the same value

#### Scenario: A one-bead drain

- **WHEN** bead `tevel-b7` is admitted as a one-bead drain
- **THEN** its run's spans and live gauges carry `lotan.drain.epic=tevel-b7`

#### Scenario: No drain entry

- **WHEN** a session's opening record carries no `drain_epic`
- **THEN** no span or metric point of that session carries `lotan.drain.epic`

### Requirement: No fleet domain attribute

Once the contract release of the epic-only drains change is installed, `lotan.domain` SHALL be emitted by no lotan process, worker environment or harness: no span, metric point or log record carries it, and a worker environment SHALL drop an inherited `lotan.domain` entry from `OTEL_RESOURCE_ATTRIBUTES`. Until then it keeps being emitted beside `lotan.drain.epic`.

#### Scenario: An inherited domain is stripped

- **WHEN** the scheduler spawns a worker whose inherited `OTEL_RESOURCE_ATTRIBUTES` holds `lotan.domain=agentic`
- **THEN** the worker environment's `OTEL_RESOURCE_ATTRIBUTES` holds no `lotan.domain` entry

### Requirement: Manual trace identity (R12)

Every span of a manual trace SHALL carry `lotan.bead.id` equal to its top-level workflow's `bead` token, and spans and agent metric points SHALL carry `lotan.epic.id` and `lotan.epic.root` resolved by the adapter from that bead's ancestors through the tracker CLI (bounded in depth and time, absent on any failure). A manual trace carries no `lotan.domain` and no `lotan.drain.epic`; a `domain=` token in a phase report is accepted and ignored.

#### Scenario: A manual build carries its bead and no domain

- **WHEN** a manual `lotan-build` run reports `domain=agentic bead=tevel-x1`
- **THEN** every span in that trace carries `lotan.bead.id=tevel-x1` and none carries `lotan.domain`

### Requirement: Universal HTTP proxy and custom CA adherence
Every outbound HTTP client in `lotan` (including subscription usage polling, OTLP HTTP/gRPC export, supervisor hub heartbeats, and notification webhooks) SHALL honor standard `HTTP_PROXY`, `HTTPS_PROXY`, and `NO_PROXY` environment variables and merge PEM certificates from `LOTAN_CA_BUNDLE`, `SSL_CERT_FILE`, and `REQUESTS_CA_BUNDLE` with the system trust store without ever enabling `InsecureSkipVerify`. Loopback hub gRPC connections SHALL bypass `HTTP_PROXY`.

#### Scenario: Usage poller and webhooks traverse corporate HTTPS proxy with custom CA
- **WHEN** `HTTPS_PROXY` and `LOTAN_CA_BUNDLE` point to an intercepting test proxy signed by a custom test CA
- **THEN** outbound HTTP requests connect through the proxy, verify TLS against the custom CA, and still refuse HTTP redirects that could leak credentials

### Requirement: Single-namespace metrics, attributes, and service identity
Telemetry SHALL emit `service.name="lotan"`, `service.namespace="lotan"`, the `lotan.version` resource attribute, and `lotan.*` custom metrics and attributes only. Standard OTel conventions (`gen_ai.*`, `service.*`, `outcome`) SHALL remain unchanged, and no `tevel.*` name SHALL be emitted.

#### Scenario: Custom metrics emit under `lotan.*` without altering `gen_ai.*`
- **WHEN** a process records metrics and spans
- **THEN** resource attributes carry `service.name = "lotan"`, `service.namespace = "lotan"`, and `lotan.version`, custom metrics emit under `lotan.*`, and `gen_ai.client.token.usage` keeps its OTel semantic name with `lotan.*` custom labels

### Requirement: XDG telemetry paths and `otlp.env` keys
User OTLP config SHALL resolve `$XDG_CONFIG_HOME/lotan/otlp.env` and local logs SHALL resolve `$XDG_STATE_HOME/lotan/telemetry`. File-only `otlp.env` keys SHALL use `LOTAN_TELEMETRY_*`, and the per-repo worker override SHALL use `LOTAN_OTLP_CONFIG_FILE`; `SHACHAR_TELEMETRY_*` keys SHALL NOT be read.

#### Scenario: `SHACHAR_TELEMETRY_*` keys in `otlp.env` are not honored
- **WHEN** `otlp.env` sets `SHACHAR_TELEMETRY_DISABLED=true` and no `LOTAN_TELEMETRY_DISABLED`
- **THEN** telemetry is not disabled by that key

### Requirement: Host disk gauges and reclaim counters (R5)

When telemetry is enabled, the scheduler SHALL export observable gauges `lotan.host.disk.{available_bytes,total_bytes,free_inodes,total_inodes,hold}` keyed by bounded `lotan.disk.mount` (`repo`|`state`|`cache`|`tmp`) without `lotan.domain`, paths, or session IDs, and SHALL increment `lotan.disk.reclaimed_bytes` and `lotan.disk.reclaim_runs` with closed-set `category`, `tier`, and `outcome` attributes (including `handoff_archive` in the closed `lotan.disk.category` set).

#### Scenario: Host disk gauges omit inode series on zero-inode mounts

- **WHEN** `Live.SetDisk` updates a mount whose `InodesMeasured` is false (`total_inodes == 0`)
- **THEN** `lotan.host.disk.available_bytes` and `lotan.host.disk.total_bytes` are emitted with `lotan.disk.mount` and `lotan.host.disk.free_inodes` and `lotan.host.disk.total_inodes` are omitted

#### Scenario: Reclaim counters record reclaimed bytes and pass outcome

- **WHEN** a soft-tier reclaim pass frees bytes from `artifacts`, `gocache`, and `handoff_archive` without errors
- **THEN** `lotan.disk.reclaimed_bytes` increments per category (`lotan.disk.category` in `worktree|artifacts|gocache|golangci_lint|uv|npm|cargo|archive|handoff_archive|bench|tmp|git_maint|hub_mirror`) with `lotan.disk.tier = "soft"`, and `lotan.disk.reclaim_runs` increments by 1 with `lotan.disk.tier = "soft"` and `lotan.disk.outcome = "ok"`

### Requirement: Server-side OTLP telemetry and bounded-cardinality DevOps velocity metrics

`lotan-server` SHALL install `internal/telemetry` with `service.name="lotan-server"`, `lotan.component="server"`, and `lotan.version`, silent when unconfigured and never-fatal on exporter errors. Both `lotan-server` and `lotan` SHALL export 18 bounded-cardinality, unit-normalized `lotan.devops.*` metrics covering CI latency/queue/runs/reruns/cache, test duration/flakes, SLO compliance/budget/targets, regressions, self-heal wakes/beads, and factory velocity.

#### Scenario: `lotan-server` exports bounded-cardinality DevOps metrics and stays alive if OTLP fails

- **WHEN** `lotan-server` runs with `OTEL_EXPORTER_OTLP_ENDPOINT` pointed at a collector and `DevOpsFlow` evaluates CI runs, tests, SLOs, and regressions
- **THEN** the collector receives `lotan.devops.*` points carrying `service.name="lotan-server"`, `lotan.component="server"`, `lotan.version`, closed-set labels capped at 32 workflows/suites per repo (`"other"` overflow), and zero `head_sha`, `run_id`, `pr_number`, `bead_id`, or `test_name` attributes
- **AND** when the collector is unreachable, `lotan-server` continues serving requests and running flows without error

### Requirement: Bounded-cardinality lotan.incident.* OpenTelemetry metrics

`lotan-server` SHALL emit six bounded-cardinality OpenTelemetry metrics for the Incident Response Watcher: `lotan.incident.checks` (counter), `lotan.incident.check.duration` (histogram, seconds), `lotan.incident.open` (gauge), `lotan.incident.remediations` (counter), `lotan.incident.notifications` (counter), and `lotan.incident.runners.connected` (gauge). Dynamic check and playbook labels SHALL be capped per repository at 32 distinct values (notifier labels at 16) with overflow bucketed to `"other"`, and high-cardinality identifiers (`incident_id`, `job_id`, `fingerprint`, `pod`, `bead_id`, commit SHAs) SHALL never appear as metric attributes.

#### Scenario: Check, open incident, remediation, notification, and runner metrics enforce per-repo cardinality caps and omit high-cardinality identifiers

- **WHEN** `lotan-server` records patrol checks, open incidents, Tier 1 remediations, outbound notifications, and runner connections across more than 32 distinct check names in one repository
- **THEN** all six `lotan.incident.*` instruments record accurate observations, check names beyond the per-repo cap aggregate under `"other"`, and no high-cardinality identifier attributes are emitted

### Requirement: Dynamic fleet operational metrics

When telemetry is enabled, `lotan` SHALL emit `lotan.fleet.operations`, `lotan.fleet.harness.{selections,failovers}`, `lotan.fleet.scale.{target,decisions}`, `lotan.fleet.worker.{retries,retry.backoff_seconds}`, and `lotan.fleet.acp.{events,duration}`. Every attribute SHALL normalize to a closed-set vocabulary (`other`/`unknown` fallback), no metric SHALL carry run, bead, or session identifiers, non-finite durations SHALL be dropped, and a `nil` meter SHALL be a no-op.

#### Scenario: Fleet metrics record bounded attributes and normalize unknown values

- **WHEN** `lotan` records fleet operations, harness selections, failovers, worker retries (including a `NaN` backoff), and ACP lifecycle events with both known and out-of-vocabulary harness, provider, and reason strings
- **THEN** all nine `lotan.fleet.*` instruments are exported with out-of-vocabulary harness, provider, and reason values normalized to `other`, non-finite durations dropped, and no run, bead, or session identifier attribute attached

#### Scenario: Fleet scale target and throttle decisions emit per provider without session identifiers

- **WHEN** `throttle.FleetController.Advance` evaluates a multi-provider fleet where `agy-claude` is halted and `agy-gemini` absorbs redistributed slots
- **THEN** `lotan.fleet.scale.target` records the per-provider slot target and throttle level and `lotan.fleet.scale.decisions` increments with `lotan.fleet.decision=halt` and `lotan.fleet.reason=quota_halted` for `agy-claude`

### Requirement: Structured fleet audit log records (lotan.fleet.audit/v1)

Fleet ops SHALL emit `lotan.fleet.audit/v1` OTel log records (body `audit.<action>`, `lotan.audit.*` attributes), coexisting with journal and tick-error logs, across `fleet` (spawn, reap, revive, release), `harness` (select, failover), `throttle` (scale.advance, transition, admit, handoff), `worker` (retry), and `acp` (lifecycle). Severity SHALL map `failed` to `ERROR`, `denied`/`retried` to `WARN`, and `ok`/`skipped` to `INFO`. `FileSink` is a library sink not wired by the scheduler.

#### Scenario: Audit outcomes map to OTel log severities and coexist with journal logs

- **WHEN** `audit.Record` emits `ok`, `denied`, and `failed` events alongside scheduler journal and tick-error logs
- **THEN** the OTel log records are exported with bodies `audit.<action>` and severities `INFO`, `WARN`, and `ERROR` respectively, carrying `lotan.audit.*` attributes without altering or suppressing journal or tick-error log records

#### Scenario: Fleet operations emit correlated audit records across scheduler, harness, throttle, and worker

- **WHEN** the scheduler spawns, revives, releases, and reaps runs, `harness.Select` routes or fails over harnesses, `throttle.FleetController` advances across a throttle transition, and `worker.RunACPWithRetry` retries a transient error and completes
- **THEN** corresponding `audit.fleet.*`, `audit.harness.*`, `audit.scale.advance`, `audit.worker.retry*`, and `audit.acp.*` OTel log records are emitted with redacted details and bounded attributes

### Requirement: Fleet audit record redaction and bounds

Before emission to any sink, `internal/audit` SHALL stamp `lotan.fleet.audit/v1`, replace control, format (`Cf`), and Unicode line/paragraph separator (`U+2028`, `U+2029`) runes with spaces, redact secrets via `redact.Secrets` and `redact.Value`, and bound token fields to 128 UTF-8 bytes, `detail` and string values to 512 UTF-8 bytes, and `fields` to 16 keys.

#### Scenario: Audit records redact secrets, strip control characters, and enforce length bounds

- **WHEN** an audit event carries embedded newlines, bearer tokens, API keys, URL credentials, or secret-named `fields` keys
- **THEN** the sanitized event stamps `schema=lotan.fleet.audit/v1`, strips all control and line-separator characters, redacts every secret value before export, and bounds token fields to 128 bytes, `detail` to 512 bytes, and `fields` to at most 16 keys
