# lotan/observability/tracing Specification

## Purpose
Session, run, stage, worker, wait, step, workflow, and focus trace spans, formula position reporting, trace context propagation, tick traces, and manual workflow traces.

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
