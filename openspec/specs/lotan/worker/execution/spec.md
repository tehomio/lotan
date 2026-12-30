# lotan/worker/execution Specification

## Purpose
Research and Build worker pane launch, model/effort/provider/tier selection, fallback, human-gated and off-workflow parking, multi-harness execution, epic branching/closeout, skill fingerprinting/soft-refresh, Phase 13 sync, and worker-pane deploy enforcement.

## Requirements
### Requirement: Research pane launch

A research run SHALL be launched with `[worker] research_command`, expanded with the same placeholders as `[worker] command`. `{grants}` SHALL be the research grant sentence and `{repo}` the primary checkout. Its environment SHALL be the ordinary worker environment, so `$LOTAN_RUN` is the goal bead and `$LOTAN_SCHEDULER_REPO` the primary checkout. Its `run.claimed` SHALL carry `workflow: research` and a title prefixed `research: `.

#### Scenario: Launch

- **WHEN** a research request is dispatched
- **THEN** the pane's argv is `research_command` expanded with the research grant sentence, and the claim carries `workflow: research`

### Requirement: Research pane relaunch and questions

A revive of a research run SHALL re-launch it with `research_command`. A usage-throttle handoff SHALL hand a research run's goal bead back like any run's, and no later tick SHALL resume it, because selection vetoes `needs-spec`; resuming it is a console action. The pane's requester questions SHALL be ordinary `lotan ask` questions on its run.

#### Scenario: Throttle handoff

- **WHEN** a usage-throttle handoff retires a research run
- **THEN** its goal bead is handed back to `open` and no later tick spawns it again

#### Scenario: Revive

- **WHEN** a research run is revived
- **THEN** its new pane runs `research_command`, not `command`

### Requirement: Research command unset

With `research_command` unset, the fleet SHALL report one tick error naming the key, claim nothing and leave the request pending.

#### Scenario: Unset command

- **WHEN** a request is pending and `research_command` is empty
- **THEN** the tick reports one error, claims nothing, and the request stays pending

### Requirement: Research run completion

A research run SHALL end when its agent has exited and the tracker shows its goal bead in any status other than `in_progress`. The fleet SHALL then record `run.bead_closed{reported_by_pane: false, reason: "research ended — bd shows the goal bead handed back"}` and reap the run in that tick, with reaped reason `research ended; the pane handed its goal bead back`. `reap.require_pr_merged` SHALL NOT hold a research run.

#### Scenario: Handed back

- **WHEN** the pane exits after releasing the goal bead to `open`
- **THEN** the run is marked done with the research reason and reaped in that tick

### Requirement: Research runs that die or are still running

A research run whose agent exited with the goal bead still `in_progress` SHALL follow the dead-worker rules unchanged. A research run whose agent has not exited SHALL be left alone whatever the bead's status.

#### Scenario: Died

- **WHEN** the pane exits with the goal bead still `in_progress`
- **THEN** the dead-worker rules apply exactly as for a build run

#### Scenario: Still running

- **WHEN** the goal bead reads `open` but the agent has not exited
- **THEN** the run is left alone

### Requirement: Build runs are unchanged

A run whose `run.claimed` carries no `workflow`, or `workflow: build`, SHALL be a Build run, launched, completed and reaped by the Build rules of this spec; its launch argv expands the `{model}` placeholder of `[worker] command` to the model of the persona `[worker] orchestrator_persona` names.

#### Scenario: Legacy claim

- **WHEN** a journal's `run.claimed` has no `workflow` key
- **THEN** the run is a build run

#### Scenario: Command without the placeholder

- **WHEN** `[worker] command` contains neither `{model}` nor `{effort}`
- **THEN** a build run's argv is `[worker] command` expanded with no pane model and no effort

### Requirement: Human-gated park classification and wording

When the scheduler parks a run it SHALL classify the park as human-gated if and only if the run is exhausted, is blocked with no named blocker (an agent block or the dead-worker strand), or is blocked by a named bead the fleet's effective selection will not dispatch: one carrying `needs-spec`; one carrying a label that selection excludes (with a focus set, only `no-auto`, unless the drain allows that bead by name); or, with a focus set, one lying outside every live drain. Blocker labels SHALL be read from bd on the tick the run parks; a run whose blocker cannot be read SHALL NOT be flagged that tick and SHALL be retried. The classification SHALL be made once per park episode and journaled in `run.parked` `human_gate`. A human-gated park's parking comment and tick-report line SHALL name the action a person must take — for `needs-spec`, request Research through the web console or `lotan-research` — and SHALL NOT say the run unblocks by itself. A blocker the fleet can drain itself SHALL NOT make a park human-gated, and such a park SHALL read as it does today.

#### Scenario: Parked on a needs-spec amendment

- **WHEN** a run parks blocked by a bead labelled `needs-spec`
- **THEN** its parking comment names that bead and "request Research (web console or lotan-research)", does not say it unblocks by itself, and `run.parked` carries `human_gate`

#### Scenario: Parked on a drainable blocker

- **WHEN** a run parks blocked by an open bead the fleet would dispatch
- **THEN** the park is not human-gated, `run.parked` has no `human_gate`, and the comment says it unblocks once the blocker closes

#### Scenario: Blocker outside a focused drain

- **WHEN** a focus is set and a run parks blocked by a bead that is not a descendant of any live drain's epic
- **THEN** the park is human-gated

#### Scenario: Blocker cannot be read

- **WHEN** bd fails to show a named blocker on the park tick
- **THEN** the run is not flagged, nothing is commented or journaled, and the park is retried next tick

### Requirement: One comment on a human-gated blocker

For each named blocker that makes a park human-gated, the scheduler SHALL post one bd comment on the blocker bead per park episode, naming each parked run waiting on it (run and bead) that it has not already named in that run's park episode, and the action needed, and SHALL NOT add a label to the blocker. The comment SHALL be posted before `run.blocker_commented` is journaled for each named run; a refused comment SHALL journal nothing and be retried next tick, and a crash between the comment and its journal record MAY repeat the comment once.

#### Scenario: Two runs on one amendment

- **WHEN** two runs park in one tick blocked by the same `needs-spec` bead
- **THEN** that bead gets exactly one comment naming both runs, two `run.blocker_commented` records are journaled, and later ticks post nothing more

#### Scenario: Comment refused

- **WHEN** bd refuses the blocker comment
- **THEN** nothing is journaled and the comment is attempted again on the next tick

### Requirement: Home-pane alert for a human-gated park

When `[compact].enabled` is true and the fleet that owns a parked run has a live registered home pane (the fleet registry's `home_pane_id` for that domain, confirmed live this rotation), the scheduler SHALL tell the supervising agent in that pane, and only that pane, about every human-gated park whose episode has not yet been alerted. Before typing it SHALL apply the same settle test the `[compact]` reset uses: a pane seen repainting defers the alert to a later tick with nothing typed or journaled; an unreadable pane proceeds. It SHALL type exactly one line per delivery, batching every pending run. That line SHALL carry only scheduler-authored fixed wording, run ids and bead ids matching `^[A-Za-z0-9._:-]+$` (any other id replaced by fixed text), and a fixed phrase per kind of human gate, pointing to `lotan status`; it SHALL NOT carry a bd label, a park reason, a remedy command or any other tracker-derived free text. It SHALL then journal one `run.human_alerted` per run with that episode's `parked_at`, so a restart or re-exec never repeats it. It SHALL NOT type the alert on a tick where the home-pane reset was attempted. A headless fleet, a fleet whose registered pane is gone, and any fleet with `[compact]` disabled SHALL NOT read or write a pane for this purpose; the tick report and the WARN line are their only channel. No configuration key is added.

#### Scenario: Quiet attached pane

- **WHEN** `[compact].enabled` is true, fleet A's registered home pane is live and still, and a tick reports two human-gated parks for fleet A not yet alerted
- **THEN** one line naming both runs, their beads and their fixed gate-kind phrases is typed into fleet A's home pane and two `run.human_alerted` events are journaled

#### Scenario: Tracker text never reaches the pane

- **WHEN** a human-gated park's blocker carries a label such as `on-hold:$(do something)` or a reason with backticks
- **THEN** the typed line contains neither, only fixed wording, the run id, checked bead ids and the gate-kind phrase, while the bd comment and the report still show the label

#### Scenario: Busy pane defers

- **WHEN** the home pane repaints between the two settle samples
- **THEN** nothing is typed or journaled and the alert is retried on the next tick

#### Scenario: Headless or disabled

- **WHEN** the fleet is headless or `[compact].enabled` is false
- **THEN** no pane is read or written and the park surfaces only in the tick report and a WARN line

#### Scenario: Two fleets

- **WHEN** fleets A and B are attached with different home panes and only fleet B has a human-gated park
- **THEN** the alert is typed into fleet B's pane only

### Requirement: Build pane model comes from the orchestrator persona
When `[worker] command` uses `{model}` or `{effort}`, the scheduler SHALL resolve `[worker] orchestrator_persona`'s binding from `<RenderedRoot>/.pi/settings.json` when using `pi` and that file exists, or directly from the layered `tiers.Ladder` for non-Pi harnesses (`claude`, `codex`, `generic`) or consumer fallback, enforcing `OrchestratorFloor` and refusing spawns missing a required binding.

#### Scenario: Labelled bead
- **WHEN** the scheduler starts a pane for a ready bead labelled `persona:junior-engineer` and the active binding gives `build-orchestrator` a model
- **THEN** `{model}` expands to `build-orchestrator`'s model and `run.spawned` records persona `build-orchestrator` with persona source `orchestrator`

#### Scenario: Unlabelled bead
- **WHEN** the candidate bead has no `persona:` label or two of them
- **THEN** the pane starts on the orchestrator persona's model exactly as for a labelled bead

#### Scenario: Orchestrator persona not in the active binding
- **WHEN** `[worker] command` uses `{model}` and the active binding has no entry for the persona `orchestrator_persona` names
- **THEN** the spawn is refused with a configuration error naming `[worker] orchestrator_persona`, that persona and the settings path, no pane is started and the claim is released

#### Scenario: Non-Pi harness resolves orchestrator model from layered tiers without `.pi/settings.json`
- **WHEN** `[worker] harness = "claude"` runs in a repo without `.pi/settings.json` and the layered `tiers.Ladder` binds `build-orchestrator`
- **THEN** `{model}` and `{effort}` expand from `tiers.Ladder`, `OrchestratorFloor` is enforced, and the pane spawns cleanly

### Requirement: Build pane effort comes from the same persona's binding

When `[worker] command` uses the `{effort}` placeholder, the scheduler SHALL expand it at Build pane start to the `thinking` value of the orchestrator persona's entry in the active harness binding for the pane persona's route, the same persona the `{model}` rule selects, read in the same binding read, and SHALL journal that value as `effort` on `run.spawned`.

#### Scenario: Labelled bead with a pinned effort

- **WHEN** `[worker] command` contains `--thinking {effort}`, the bead is labelled `persona:senior-engineer` and the binding gives `build-orchestrator` `thinking: medium`
- **THEN** the pane's argv carries `--thinking medium` and `run.spawned` records `effort: medium` beside persona `build-orchestrator`

#### Scenario: Fallback persona effort

- **WHEN** a bead has no `persona:` label and `[worker] command` contains `{effort}`
- **THEN** `{effort}` expands to the orchestrator persona's `thinking`, and no fallback persona is consulted

### Requirement: Effort is optional and follows revive

A `[worker] command` without `{effort}` SHALL behave as without the placeholder: no `effort` key is journalled. A revive SHALL re-resolve the pane persona, model and effort from `[worker] orchestrator_persona` and the active binding at revive time, exactly as a spawn does, and SHALL NOT read the bead's labels to do so.

#### Scenario: Command without the placeholder

- **WHEN** `[worker] command` does not contain `{effort}`
- **THEN** the pane's argv carries no effort and no `effort` key is journalled

#### Scenario: Revive after the binding changes

- **WHEN** a pane is revived after the orchestrator persona's binding `thinking` changed from `medium` to `high` and the command contains `{effort}`
- **THEN** the revived pane starts with `high`, whatever the bead's `persona:` label says

#### Scenario: Revive after the label changes

- **WHEN** a pane is revived after its bead's `persona:` label changed from `junior-engineer` to `mid-engineer` and the command contains `{effort}`
- **THEN** the revived pane starts on the orchestrator persona's `thinking`, unchanged by the label

### Requirement: A persona without an effort refuses an effort-using spawn

When `[worker] command` uses `{effort}` and the orchestrator persona has no `thinking` for the pane persona's route in the active binding, the spawn SHALL be refused with a configuration error naming `[worker] orchestrator_persona` and that persona, and the claim SHALL be released as for any refused spawn. The scheduler SHALL NOT fall back to another persona and SHALL NOT substitute a default effort.

#### Scenario: Orchestrator persona has a model but no effort

- **WHEN** the binding gives `build-orchestrator` a model but no `thinking` and `[worker] command` contains `{effort}`
- **THEN** the spawn is refused with a configuration error naming `build-orchestrator`, no pane is started and the bead's claim is released

#### Scenario: Labelled persona has a model but no effort

- **WHEN** the bead is labelled `persona:mid-engineer`, the binding gives `mid-engineer` a model but no `thinking`, the orchestrator persona has both, and `[worker] command` contains `{effort}`
- **THEN** the spawn is not refused and the pane starts on the orchestrator persona's effort

### Requirement: Persona spawn wall-clock budget

Every pane SHALL receive LOTAN_SPAWN_BUDGET_SECONDS, resolved from [spawn_budget] personas, else the [spawn_budget.tiers] entry of the persona's resolved tier, else frontier_seconds for a frontier persona, else default_seconds. When a run journals nothing for its budget the scheduler SHALL close its pane and re-dispatch it once, journaling run.respawned, and after a second silence of one budget SHALL journal run.exhausted so the run parks needs-human.

#### Scenario: Budget keys on the orchestrator persona
- **WHEN** `[spawn_budget] personas` sets `build-orchestrator` and the Build pane's bead is labelled `persona:senior-engineer`
- **THEN** the pane's LOTAN_SPAWN_BUDGET_SECONDS is `build-orchestrator`'s value

#### Scenario: Silent spawn is re-dispatched then parked
- **WHEN** a run is quiet for its budget twice in a row
- **THEN** it is re-dispatched once and then parked needs-human within two budgets, never left open-ended

#### Scenario: Silent run at the merge step
- **WHEN** a run goes quiet for its budget while its current step is merge or deploy
- **THEN** it is parked needs-human and no second pane is started

#### Scenario: Tier budget applies below a persona entry
- **WHEN** a persona of tier `capable` has no [spawn_budget.personas] entry and [spawn_budget.tiers] sets `capable = 4000`
- **THEN** its pane receives LOTAN_SPAWN_BUDGET_SECONDS=4000, and a [spawn_budget.personas] entry for that persona would win over it

### Requirement: Orchestrator floor refuses a Build pane spawn

At every Build pane spawn and revive that resolves a pane persona, the scheduler SHALL apply the orchestrator floor for the chosen provider through `adapters.OrchestratorFloor` over the active harness binding, and SHALL treat a non-nil result as a configuration refusal of the spawn naming the error; the claim SHALL be released as for any refused spawn and no other persona or model SHALL be substituted. The scheduler SHALL NOT re-implement the comparison.

#### Scenario: Orchestrator bound like the mechanical personas

- **WHEN** the active binding gives the orchestrator persona the same model as `workflow-mechanic` for the chosen provider
- **THEN** the spawn is refused with a configuration error naming both personas and the shared model, and no pane is started

### Requirement: Off-workflow Build run is parked when its pull request is first seen

The scheduler SHALL park a Build run (one isBuildWorkflow accepts) whose folded state shows a pull request, open or already merged, while the journals, taken over the whole run, hold neither a Build position report (a `worker.phase` in the run's journal whose phase begins `build.` or `build-direct.`) nor a declared molecule (a `molecule.poured` record in the scheduler run's journal whose `poured_by` names the run).

#### Scenario: A run that declared its molecule but reported no position
- **WHEN** a Build run shows a pull request, has reported no Build position, and a `molecule.poured` names it as `poured_by`
- **THEN** the off-workflow rule does not park it

#### Scenario: A pull request first seen already merged
- **WHEN** the first pull request state seen for the run is merged
- **THEN** in that tick the scheduler journals the off-workflow block and parks the run needs-human, and journals no `run.summary` and no `run.reaped` for it while the block stands
- **AND** the merge is not undone and the bead is left as the pane left it

### Requirement: Off-workflow park acts in the tick that first sees the pull request

The off-workflow park SHALL act in the tick that first sees the pull request, after refreshing pull requests: it journals `run.blocked` from the scheduler with a reason carrying the token `off-workflow` and `off_workflow` true, closes the run's pane and parks the run needs-human through the existing park path (`run.parked`, the needs-human label and alert).

#### Scenario: A Build run opens a pull request without the workflow
- **WHEN** a Build run's pull request is first seen and the run has reported no Build position and declared no molecule
- **THEN** in that tick the scheduler journals the off-workflow block, closes the pane, journals `run.parked` with a reason containing `off-workflow` and adds the needs-human label
- **AND** the pull request, branch and worktree are untouched

### Requirement: Off-workflow park keeps the pull request, the branch and the worktree

The off-workflow park SHALL keep the pull request, the branch and the worktree, SHALL NOT describe the park as a dead-worker strand, and the rule SHALL add no configuration key.

#### Scenario: The pull request survives the park

- **WHEN** the off-workflow rule parks a Build run
- **THEN** its pull request is left in the state it was seen in, its branch and worktree are untouched, and neither the park reason nor the park comment calls the run a dead-worker strand

### Requirement: Off-workflow detection reads the whole run

The two workflow signs SHALL have one definition (package adherence, `IsBuildPosition` and `DeclaresMolecule`) shared by the off-workflow park and the orchestration-adherence score, and SHALL be read over the whole run: a sign shown before a respawn, revive or handoff still counts, because a respawned or revived run keeps one journal. A run parked by the rule SHALL NOT be parked by it again after a person unblocks it.

#### Scenario: Sign shown before a respawn
- **WHEN** a Build run reported `build.claim`, was respawned, and its new pane opens a pull request without reporting a position
- **THEN** the off-workflow rule does not park it

#### Scenario: Unblocked after an off-workflow park
- **WHEN** a person unblocks a run the rule parked and it is revived with its pull request still open and still no sign
- **THEN** the rule does not park it a second time

### Requirement: Off-workflow parked run is not accepted as done

While a Build run is blocked by the off-workflow rule, the scheduler SHALL NOT journal `run.summary` or `run.reaped` for it and SHALL NOT archive it, whether or not its bead is closed or its pull request merged. After a human clears the block, the next reap SHALL journal the run's `run.summary` once and then reap it as any other run.

#### Scenario: The pane closed its bead before the scheduler saw the pull request

- **WHEN** an off-workflow-parked run's bead is closed and its pull request merged
- **THEN** the tick records `run.bead_closed`, journals no `run.summary` and no `run.reaped`, and the run stays on the board parked needs-human

#### Scenario: A human clears the block

- **WHEN** `run.unblocked` is journalled for that run and its bead is closed
- **THEN** the next reap journals `run.summary` and then `run.reaped`

### Requirement: Build pane provider is chosen by headroom
In subscription billing mode, at every Build pane and scheduler-dispatched Research pane spawn, revive and resume, the scheduler SHALL choose the pane's provider among all N configured providers in `[usage] auth_keys` that are discovered, not halted, routable, and below their cap in live panes (counted from the provider each Build or Research run folded), taking the one with the lowest used percentage on its binding window (falling back to lowest used percentage ignoring cap if all eligible providers are at cap). Ties SHALL be broken by `[usage] auth_keys` order, and when no throttle order selects a provider the scheduler SHALL fall back to the first routable provider in `[usage] auth_keys`.

When `ThrottleOrders.AgyFallback` is active:
- Scheduler-dispatched Research panes SHALL be pinned to `anthropic` and SHALL NOT be assigned to `google-ai-ultra`.
- Build panes assigned to `google-ai-ultra` SHALL retain logical accounting provider `"google-ai-ultra"`, resolve `{model}`, `{effort}`, and the orchestrator floor from the `anthropic` persona binding (launching Claude as the orchestrator), set `agy_fallback: true` on `run.spawned`/`run.revived`, and compute `cross_family` as `true` iff `anthropic` is discovered and not halted.

In API billing mode, the provider SHALL be chosen as `API-mode Build pane provider` states.

#### Scenario: Lower usage wins
- **WHEN** a Build pane spawns, anthropic is at 60 % and openai-codex at 30 %, and both are below their caps
- **THEN** the pane starts on openai-codex with the persona's openai-codex route

#### Scenario: Tie goes to anthropic
- **WHEN** `[usage] auth_keys = ["anthropic", "openai-codex"]` and both providers are at 50 % and below their caps
- **THEN** the pane starts on anthropic because anthropic is first in `auth_keys`

#### Scenario: Tie between two providers breaks by auth_keys order
- **WHEN** `[usage] auth_keys = ["google-ai-ultra", "anthropic", "openai-codex"]` and `google-ai-ultra` and `anthropic` report identical used percentages below cap
- **THEN** the scheduler selects `google-ai-ultra`

#### Scenario: A full share is skipped
- **WHEN** openai-codex has the lower usage but already runs as many panes as its cap
- **THEN** the pane starts on the next eligible provider below cap

#### Scenario: Revive re-chooses
- **WHEN** a run that spawned on openai-codex is revived while openai-codex is halted
- **THEN** the revived pane starts on an eligible un-halted provider

#### Scenario: Research pane resolves model and effort from research_persona
- **WHEN** a scheduler-dispatched Research pane spawns with `[worker] research_command` containing `{model}` and `{effort}` and headroom selects `google-ai-ultra`
- **THEN** `{model}` and `{effort}` expand from `[worker] research_persona` (`architect` by default) bound to `google-ai-ultra`, without applying Build's `orchestratorFloor` check

#### Scenario: Build pane assigned to google-ai-ultra during fallback launches Claude orchestrator
- **WHEN** `ThrottleOrders.AgyFallback` is true and headroom selects `google-ai-ultra` for a Build pane
- **THEN** `{model}` and `{effort}` expand from `build-orchestrator`'s `anthropic` binding, `run.spawned` records `provider: "google-ai-ultra"` and `agy_fallback: true`, and live pane counting attributes the pane to `google-ai-ultra`

#### Scenario: Research pane is pinned to anthropic during fallback
- **WHEN** `ThrottleOrders.AgyFallback` is true and `google-ai-ultra` has lower used percentage than `anthropic`
- **THEN** a scheduler-dispatched Research pane is assigned to `anthropic` rather than `google-ai-ultra`

### Requirement: Build pane model and effort follow the chosen provider

A Build pane's `{model}` and `{effort}` SHALL be the persona's route and effort for the chosen provider: the `subagents.agentOverridesByProvider.<provider>.<persona>` entry of the active harness binding merged over `subagents.agentOverrides.<persona>`. A provider SHALL be eligible for a Build pane only when that resolved model belongs to it.

#### Scenario: No codex table yet

- **WHEN** the active binding has no `openai-codex` provider table
- **THEN** every Build pane starts on anthropic with today's model

### Requirement: Same-family fallback is applied per pane worktree
At every Build pane and scheduler-dispatched Research pane spawn, revive and resume, the scheduler SHALL compute `cross_family` as `true` if and only if subscription throttle orders are active and at least one other discovered provider in `[usage] auth_keys` (different from the pane's provider) is not halted. Worktree `.pi/settings.same-family.json` file swapping is retired in favor of dynamic runtime reviewer routing in the Lotan Pi extension.

#### Scenario: Other family halted
- **WHEN** a Build pane spawns on anthropic and every other configured provider is halted
- **THEN** `run.spawned` carries `cross_family` false

#### Scenario: Cross-family returns on restart
- **WHEN** that run is revived after another configured provider recovers
- **THEN** `run.revived` carries `cross_family` true

#### Scenario: Research pane while the other family is halted
- **WHEN** the scheduler dispatches a Research pane while every other configured provider is halted
- **THEN** `run.spawned` carries `cross_family` false and the Research pane's chosen `provider`

#### Scenario: Three-provider fleet keeps cross_family true when one other provider is halted
- **WHEN** a pane spawns on `anthropic`, `openai-codex` is halted, and `google-ai-ultra` is discovered and not halted
- **THEN** `cross_family` is `true`

#### Scenario: Cross-family is false when all other providers are halted
- **WHEN** a pane spawns on `google-ai-ultra` and every other configured provider is halted or undiscovered
- **THEN** `cross_family` is `false`

### Requirement: API-mode Build pane provider
In API billing mode (`[usage] mode = "api"`), at every Build pane and scheduler-dispatched Research pane spawn, revive and resume whose command carries `{model}`, the scheduler SHALL start the pane on the first entry of the resolved `[usage] auth_keys` that can route the pane persona (else `auth_keys[0]`). The choice SHALL consult no usage level, cap, halt or live-pane count, and SHALL NOT read the board. Build's orchestrator floor applies to Build panes only.

#### Scenario: The first auth key routes the persona
- **WHEN** `[usage] mode` is `api`, `auth_keys` is `["openai-codex", "anthropic"]`, the active binding gives the orchestrator persona an openai-codex route and thinking level, and a Build pane spawns
- **THEN** the pane starts on openai-codex with that route

#### Scenario: The first auth key cannot route the persona
- **WHEN** `[usage] mode` is `api`, `auth_keys` is `["openai-codex", "anthropic"]` and the active binding has no openai-codex table
- **THEN** the pane falls back to the next routable `auth_keys` entry (`anthropic`)

#### Scenario: No usage state is consulted
- **WHEN** `[usage] mode` is `api`, `auth_keys` starts with openai-codex, the persona routes on it, and openai-codex already runs every live Build pane
- **THEN** the next Build pane still starts on openai-codex

#### Scenario: Research panes are unchanged
- **WHEN** `[usage] mode` is `api` and `[worker] research_command` carries no `{model}` placeholder
- **THEN** the Research pane spawns without expanding `{model}`

#### Scenario: API-mode pane uses first routable auth_keys entry
- **WHEN** `[usage] mode = "api"`, `[usage] auth_keys = ["google-ai-ultra", "anthropic"]`, and `[worker] research_command` carries `{model}`
- **THEN** Build and Research panes select `google-ai-ultra` when it can route the pane persona

#### Scenario: Subscription mode is unchanged
- **WHEN** `[usage] mode` is omitted and a Build pane spawns
- **THEN** its provider is chosen by headroom across configured providers in `auth_keys`

### Requirement: A silent run at merge or deploy is parked without a re-dispatch

A run whose current step is merge or deploy SHALL be parked without a re-dispatch.

#### Scenario: Silent run at the merge step
- **WHEN** a run goes quiet for its budget while its current step is merge or deploy
- **THEN** it is parked needs-human and no second pane is started

### Requirement: Frontier membership by resolved tier

A persona SHALL be frontier exactly when its resolved tier in the tier ladder equals the top tier; no other rule decides frontier membership, and the persona's bound model in the active harness settings is never consulted for it. When the tier ladder cannot be read at spawn, or the persona resolves to no tier in it, the persona SHALL NOT be frontier: the spawn proceeds, its spawn budget is the persona's own `[spawn_budget.personas]` value, else `default_seconds`, and a note naming the run and the persona is journaled on the scheduler's run.

#### Scenario: Same model, different tier

- **WHEN** two personas are bound to the same model but only one is assigned the top tier
- **THEN** only that one is frontier

#### Scenario: Unreadable ladder at spawn

- **WHEN** a tier ladder layer file is malformed when a Build pane is spawned for a persona
- **THEN** the pane spawns, the persona is not frontier, its budget follows the non-frontier rule, and one note is journaled

#### Scenario: No tier ladder

- **WHEN** the tier ladder defines no tier, as in a checkout with no adapter manifest
- **THEN** no persona is frontier

### Requirement: Frontier membership when the ladder cannot be read

A Research pane SHALL keep `frontier_seconds`. When the ladder cannot be read at spawn time the persona SHALL count as not frontier, the spawn SHALL proceed, and a note naming the cause SHALL be journaled.

#### Scenario: Unreadable ladder at spawn

- **WHEN** the tier ladder cannot be read when a pane is spawned
- **THEN** the persona counts as not frontier, the spawn proceeds, and a note naming the cause is journaled

### Requirement: Spawned pane journals its tier

The scheduler SHALL write the spawned persona's resolved tier name on run.spawned under the key `tier`, beside `provider`, and SHALL omit the key whenever the persona resolves to no tier: the pane has no persona, the ladder does not carry the persona, or the ladder could not be read.

#### Scenario: Tiered persona

- **WHEN** a Build pane is spawned for a persona assigned tier `balanced`
- **THEN** its run.spawned record carries `tier` = `balanced`

#### Scenario: Persona with no tier

- **WHEN** a pane is spawned for a persona that resolves to no tier because the ladder does not carry it, or a Research pane is spawned
- **THEN** its run.spawned record has no `tier` key

### Requirement: Multi-harness worker execution
The scheduler SHALL support pluggable `HarnessAdapter` implementations for `pi`, `claude`, `codex`, `agy`, and `generic` across `[worker] harnesses`, dynamically selecting each pane's compatible harness and `[worker.profiles.<name>]` command by provider headroom. On `"agy"` panes, Build, Research, and Acceptance SHALL resolve `(model, effort)` from 4-layer `agy-tiers.toml`, enforce `OrchestratorFloorForAgy`, and pass `--add-dir <RenderedRoot>` for consumer repos.

#### Scenario: Claude Code worker command passes validation and receives Bedrock env
- **WHEN** `[worker] harness = "claude"` with `command = ["claude", "--model", "{model}", "-p", "{grants}"]` and a Bedrock provider binding in `~/.lotan/overlay/tiers.toml`
- **THEN** the scheduler validates the command, injects `CLAUDE_CODE_USE_BEDROCK=1` and `AWS_REGION`, and spawns the worker

#### Scenario: Multi-harness fleet dynamically launches `agy` for `agy-gemini` and `pi` for `anthropic`
- **WHEN** `[worker] harnesses = ["agy", "pi"]` and `[usage] auth_keys = ["agy-gemini", "anthropic"]`
- **THEN** panes routed to `agy-gemini` launch `lotan worker --harness agy` using `[worker.profiles.agy]`, 4-layer `agy-tiers.toml` (`OrchestratorFloorForAgy`), `--process-per-session`, and `LOTAN_AGY_FAMILY=gemini`
- **AND** panes routed to `anthropic` (e.g., when `agy-gemini` is halted or has less headroom) launch `lotan worker --harness pi` using `[worker.profiles.pi]`

### Requirement: Epic-drain children branch from and target `epic/<id>`

When the scheduler spawns a child bead admitted by an epic drain (`!focus.Bead`), it SHALL ensure the integration branch `epic/<id>` exists on the base ref's remote (creating it from `[worktree] base_ref` when absent), create the child's worktree off `<remote>/epic/<id>`, record `base_ref` and `target_branch` on `run.worktree_ready`, and pass `--target-branch epic/<id>` to `lotan worker` so the wrapper exports `LOTAN_PR_BASE_BRANCH=epic/<id>` into the agent environment (including across revives). Single-bead drains (`focus.Bead`) and unfocused runs SHALL continue branching from `[worktree] base_ref` and targeting its branch (e.g. `main`).

#### Scenario: First child of a drained epic bootstraps `epic/<id>`
- **WHEN** the scheduler spawns child bead `lotan-abc.1` under epic drain `lotan-abc` and `origin/epic/lotan-abc` does not yet exist
- **THEN** the scheduler pushes `[worktree] base_ref` to `origin` as `refs/heads/epic/lotan-abc`, creates the worktree off `origin/epic/lotan-abc`, records `base_ref: "origin/epic/lotan-abc"` and `target_branch: "epic/lotan-abc"` on `run.worktree_ready`, and spawns the worker with `--target-branch epic/lotan-abc` exporting `LOTAN_PR_BASE_BRANCH=epic/lotan-abc`

#### Scenario: Single-bead drain targets `main`
- **WHEN** the scheduler spawns a bead admitted by a single-bead drain (`focus.Bead == true`)
- **THEN** the scheduler creates the worktree off `[worktree] base_ref` (`origin/main`) without creating an `epic/<id>` branch, and targets `main`

#### Scenario: Checkout refresh rebases epic children onto `origin/epic/<id>`
- **WHEN** checkout refresh runs for an active worktree whose `run.worktree_ready` recorded `base_ref: "origin/epic/lotan-abc"`
- **THEN** refresh compares and rebases that worktree against `origin/epic/lotan-abc` and SHALL NOT rebase it onto `origin/main`

### Requirement: Epic close holds until its integration branch merges to `main`

When all child beads under a drained epic `<id>` are closed and `<remote>/epic/<id>` exists with commits ahead of `[worktree] base_ref`, the scheduler SHALL NOT close the epic until `epic/<id>` is merged into the default branch. It SHALL idempotently ensure a pull request from `epic/<id>` into the default branch exists (titled `feat(<slug>): <epic-title>`) and hold the epic open until that PR is merged or `<remote>/epic/<id>` is deleted.

#### Scenario: Finished epic with unmerged integration branch opens PR and holds
- **WHEN** all children of drained epic `lotan-abc` are closed, `origin/epic/lotan-abc` is ahead of `origin/main`, and no PR exists for `epic/lotan-abc`
- **THEN** the scheduler creates a PR from `epic/lotan-abc` to `main` titled `feat(abc): <title>` and holds `lotan-abc` open rather than calling `bd close`

#### Scenario: Merged integration PR releases the epic to close
- **WHEN** the integration PR for `epic/lotan-abc` is merged into `main`
- **THEN** the next tick closes `lotan-abc` cleanly

### Requirement: Dispatched Research auto-drains published epics on completion

When a dispatched Research run ends with folded `worker.phase` `research.end` carrying `outcome=published`, non-empty `epic=<id>`, and `drain=yes`, the host scheduler SHALL enroll that epic under host `focus.lock` (`set_by: "research"`, `note: "research:<change>"` or `"research"`) using safe idempotent rules before reaping and spawning. Warning skips or errors SHALL report best-effort tick errors without blocking completion or reaping, and `[worker.sandbox]` SHALL stay unchanged.

#### Scenario: Handed back without publish auto-drain
- **WHEN** a Research pane exits after handing back the goal bead with `research.end` carrying `outcome=abandoned`, `drain=no`, no `epic`, or no `research.end` report
- **THEN** the run is marked done and reaped in that tick, and no `focus.set` event is journaled

#### Scenario: Published Research run enrolls its epic on the host scheduler
- **WHEN** a scheduler-dispatched Research pane reports `worker.phase` `research.end` with detail `bead=G outcome=published epic=E change=my-change drain=yes`, hands back goal bead G, and exits, and E has unfinished non-epic child beads
- **THEN** the tick marks the run done, journals `focus.set{epic:E, mode:add, set_by:"research", note:"research:my-change"}` under host `focus.lock`, reports a `research-drain-added` action, reaps the Research pane, and makes E available to spawn in that tick

#### Scenario: Enrollment failure warns without blocking completion or reaping
- **WHEN** a published Research run signals `outcome=published epic=E change=my-change drain=yes` and enrolling E fails (for example, tracker error or E is closed)
- **THEN** the tick records an error naming `lotan drain add E`, still records `run.bead_closed`, and still reaps the Research pane in that tick

#### Scenario: Already-drained epic with ceiling is preserved on dispatched amendment
- **WHEN** epic E is already an active drain with ceiling P1 and a dispatched Research amendment run completes with `outcome=published epic=E change=my-change drain=yes`
- **THEN** the scheduler journals no `focus.set` event, preserves E's P1 ceiling and allowances, reports a `research-drain-skipped` action, and reaps the Research pane

### Requirement: Auto-fingerprinting of all supervisor plugin skills and overlays
`prompts.Resolve` / `prompts.ResolveAt` SHALL compute `Prompts.SupervisorSkill` over all regular `.lotan/skills/lotan-supervisor*.md` files, immediate `.lotan/skills/lotan-supervisor*/references/*.md` leaves (from the resolved core root), matching user overlay files (plus contributing `overlay.toml`, never reading `.agents/overlay/`), and enabled custom plugin skill files in `cfg.Supervisor.Plugins`, staying independent of `Prompts.Supervisor`.

#### Scenario: Editing any built-in plugin skill or its reference moves `SupervisorSkill` without moving `Supervisor`
- **WHEN** `.lotan/skills/lotan-supervisor-closeout.md`, `.lotan/skills/lotan-supervisor-renovate.md`, or a `.md` file under `.lotan/skills/lotan-supervisor-alerts/references/` changes while `.lotan/skills/lotan-scheduler.md` is unchanged
- **THEN** `Prompts.SupervisorSkill` changes and `Prompts.Supervisor` is unchanged

#### Scenario: Enabled custom plugin skill files are auto-fingerprinted; disabled ones are ignored
- **WHEN** `[supervisor.plugins.custom]` has `enabled = true` and `skill = "/path/to/custom.md"` and `/path/to/custom.md` is edited
- **THEN** `Prompts.SupervisorSkill` changes; when `enabled = false`, editing `/path/to/custom.md` leaves `Prompts.SupervisorSkill` unchanged

### Requirement: Generalized soft-refresh pane brief wording
`supervisor.Notice(digest)` SHALL emit a single fixed-text soft-refresh notice carrying only the 12-char lowercase hex digest prefix and directing supervisors to re-read `.lotan/skills/lotan-supervisor.md` and re-run `lotan supervisor plugins --json` without resetting context.

#### Scenario: Soft-refresh notice directs supervisors to `lotan supervisor plugins --json`
- **WHEN** `supervisor.Notice(digest)` formats a soft-refresh notice for a valid hex digest
- **THEN** the returned single-line notice carries the 12-char lowercase hex prefix, references `.lotan/skills/lotan-supervisor.md` and `lotan supervisor plugins --json`, and includes no untrusted text

### Requirement: Independent supervisor-skill fingerprinting
`prompts.Resolve` / `prompts.ResolveAt` SHALL compute `Prompts.SupervisorSkill` over `.lotan/skills/lotan-supervisor.md`, `.lotan/skills/lotan-supervisor-alerts.md`, immediate regular `.md` files under `.lotan/skills/lotan-supervisor-alerts/references/` (from the resolved core root, including `~/.lotan/user-assets/`), and matching files across the applicable user overlay layers (never reading `.agents/overlay/`). `SupervisorSkill` SHALL stay independent of `Prompts.Supervisor` so edits never trigger `[compact]` resets.

#### Scenario: Editing `lotan-supervisor.md` never triggers `[compact]` reset
- **WHEN** `.lotan/skills/lotan-supervisor.md` changes while `.lotan/skills/lotan-scheduler.md` is unchanged
- **THEN** `Prompts.SupervisorSkill` changes and `Prompts.Supervisor` is unchanged

### Requirement: Baseline-first conductor tracking of supervisor skill updates
The conductor SHALL persist the per-repo baseline in `<stateDir>/supervisor-skill-fingerprint` (adopting the first sighting without notifying and surviving reload re-execs). When `SupervisorSkillChangedFrom(baseline)` is true, it SHALL discover live same-host supervisors from `~/.lotan/supervisor/registry.json` and, when `[server] enabled = true`, Hub `GET /api/v1/supervisors`.

#### Scenario: First sighting records baseline without sending a pane brief
- **WHEN** a conductor runs its first tick with no `<stateDir>/supervisor-skill-fingerprint` file while a live same-host supervisor is registered
- **THEN** `<stateDir>/supervisor-skill-fingerprint` is written with the current digest and zero `WriteChars` calls occur

### Requirement: Deduped non-destructive soft-refresh pane brief
On a supervisor skill change, the conductor SHALL send at most one non-fatal `WriteChars` soft-refresh notice per `(supervisor_id, digest)` across all host conductors (flock-deduped in `~/.lotan/supervisor/skill-briefs.json`), carrying only fixed text and the 12-char digest prefix and never resetting the pane. `herdrcore.CLI.WriteChars` SHALL allow terminals carrying `lotan.supervisor` (or `lotan.fleet`) while still refusing terminals lacking both labels.

#### Scenario: Editing a supervisor skill notifies once across multiple conductors on the same host
- **WHEN** two conductors on the same host both observe `lotan-supervisor.md` change from baseline `D1` to `D2` while one live same-host supervisor `sup-1` is registered with `lotan.supervisor=sup-1`
- **THEN** `sup-1`'s terminal receives exactly one `WriteChars` soft-refresh notice naming `D2`'s 12-char prefix (never a reset), and a conductor reload re-exec at `D2` sends no repeat notice

#### Scenario: `herdr-core` continues refusing foreign unlabelled terminals
- **WHEN** `herdrcore.CLI.WriteChars` targets an `hc` terminal lacking both `lotan.fleet` and `lotan.supervisor`
- **THEN** it refuses to type into that terminal with an error

### Requirement: User-scoped `SupervisorSkill` fingerprinting outside repository scope
When `prompts.Resolve(cfg)` is called with an empty `cfg.RepoRoot` (outside any repository), `CoreRoot(cfg)` SHALL resolve to `~/.lotan/user-assets`, overlay discovery SHALL scan `~/.lotan/overlay/skills/` without reading the current working directory, and custom plugin skill paths SHALL include only absolute or `~`-expanded regular files (ignoring relative paths).

#### Scenario: Out-of-repo skill edit moves `SupervisorSkill` fingerprint without reading CWD
- **WHEN** `prompts.Resolve` runs with `RepoRoot == ""` while the process working directory contains an unrelated `.lotan/skills/lotan-supervisor.md`
- **THEN** the fingerprint hashes only `~/.lotan/user-assets/.lotan/skills/lotan-supervisor*.md`, `~/.lotan/overlay/skills/`, and `~`-expanded enabled custom plugin skills, ignores the working directory, and changes when any of those user-scope files is modified

### Requirement: Phase 13 updates worker worktrees via targeted skill sync commits

Phase 13 SHALL NOT rebase worker branches. Instead, when watched paths under `[refresh] paths` (plus `.agents/overlay` and `.agents/lifecycle.toml` when `.lotan` is included) change on `<baseRef>`, Phase 13 SHALL create an append-only sync commit on the worker branch (carrying trailer `Lotan-Sync: targeted-refresh`) updating only those changed watched paths, using an isolated temporary git index so unrelated staged, modified, or untracked files are never swept into the commit. Any watched path modified by non-sync commits on the worker branch since `merge-base(HEAD, <baseRef>)` or dirty in the working tree SHALL be skipped. Pushed branches and dirty worktrees SHALL be eligible for sync commits; detached HEAD, in-progress git operations, and `lotan refresh-hold` SHALL still skip. After a sync commit succeeds, the scheduler SHALL send a pane message listing the updated files and any skipped paths.

#### Scenario: Pushed dirty worker worktree receives targeted sync without sweeping unrelated files
- **WHEN** a worker branch has already been pushed to `origin`, has staged and unstaged edits in `internal/foo.go`, and `origin/main` updates `.lotan/skills/a.md` and deletes `.lotan/skills/old.md`
- **THEN** Phase 13 appends a sync commit touching only `.lotan/skills/a.md` and `.lotan/skills/old.md`, leaves `internal/foo.go` staged/unstaged state untouched, and sends a pane message listing the updated paths

#### Scenario: Worker-modified or dirty watched paths are skipped while other watched paths sync
- **WHEN** `origin/main` updates `.lotan/skills/a.md` and `.lotan/skills/b.md`, and the worker committed an edit to `.lotan/skills/b.md` (or left it dirty in the working tree)
- **THEN** Phase 13 syncs `.lotan/skills/a.md`, skips `.lotan/skills/b.md` without overwriting it, and sends a pane message naming `.lotan/skills/a.md` as updated and `.lotan/skills/b.md` as skipped

#### Scenario: Sequential syncs update the same watched file again
- **WHEN** Phase 13 synced `.lotan/skills/a.md` to version V1 in an earlier sync commit (`Lotan-Sync: targeted-refresh`), and `origin/main` later updates `.lotan/skills/a.md` to V2 without any worker edit
- **THEN** Phase 13 syncs `.lotan/skills/a.md` to V2 rather than skipping it as branch-modified

#### Scenario: `lotan refresh-hold` freezes targeted sync commits
- **WHEN** a run is held via `lotan refresh-hold`
- **THEN** Phase 13 skips the run with `refresh hold` and creates no sync commit until the hold is cleared

### Requirement: Phase 13 keeps local `main` up to date and spawns a bounded `main-sync` pane only on conflicts or blocking dirty files

For the primary checkout (`[refresh] include_repo_root = true`), Phase 13 SHALL ignore untracked runtime noise under `.beads/` and `.pi/`. When another branch is checked out on the primary checkout, Phase 13 SHALL fast-forward `refs/heads/<baseBranch>` ref-only without touching the working tree (when fast-forwardable and not checked out in another linked worktree). When `<baseBranch>` is checked out, Phase 13 SHALL attempt `git merge --ff-only <baseRef>`, then clean 3-way `git merge --no-edit <baseRef>` (aborting via `git merge --abort` on conflict). Only when actual merge conflicts or blocking tracked dirty files prevent deterministic sync SHALL the scheduler spawn at most one short-lived LLM `main-sync` pane (`closeOnExit: false`): auto-closing the pane on success, keeping the pane open on failure or timeout (`[refresh] main_sync_timeout_seconds`, default 10m), backing off per `(HEAD, origin/main)` SHA pair on failure/timeout, and alerting via tick output and `_scheduler` journal.

#### Scenario: Untracked `.beads/` and `.pi/` files do not block primary fast-forward
- **WHEN** the primary checkout is on `main` behind `origin/main` and contains untracked files under `.beads/` and `.pi/`
- **THEN** Phase 13 fast-forwards `main` deterministically without spawning a `main-sync` pane

#### Scenario: Non-main branch checked out on primary fast-forwards `refs/heads/main` ref-only
- **WHEN** the primary checkout has `feature/wip` checked out with dirty files and local `main` is an ancestor of `origin/main`
- **THEN** Phase 13 updates `refs/heads/main` to `origin/main` ref-only without modifying `HEAD`, `feature/wip`, or the working tree

#### Scenario: `main-sync` pane auto-closes on success and stays open with backoff on failure or timeout
- **WHEN** deterministic merge on `main` hits a conflict at `(H, B)`
- **THEN** the scheduler aborts the conflict, spawns one `main-sync` pane (`closeOnExit: false`), and journals `main_sync.started`
- **AND** if a subsequent tick observes `B` is an ancestor of `HEAD` with no merge in progress, the scheduler closes the pane and journals `main_sync.completed`
- **AND** if the pane times out past `main_sync_timeout_seconds` or exits without completing the merge, the pane stays open, `main_sync.failed` is journaled, tick errors alert the operator, and no new `main-sync` pane is spawned while `(HEAD, origin/main)` remains `(H, B)`

### Requirement: Build `merged-pr` and epic closeout squash-merge directly when mergeable and use merge-only sync when required

Build `merged-pr` (`.beads/formulas/lotan-build*.formula.toml`) and epic closeout (`internal/supervisorflows/closeout.go`) SHALL NOT require rebasing onto `origin/main` or force-pushing (`--force-with-lease`). When GitHub reports the PR `MERGEABLE` and not `DIRTY` (including `CLEAN` and `BEHIND`), they SHALL squash-merge directly without syncing. Only when GitHub reports `CONFLICTING` or `DIRTY` SHALL they sync via `git merge` (never `git rebase`) and push normally.

#### Scenario: Mergeable PR behind `main` without up-to-date branch protection squash-merges directly

- **WHEN** a PR has green CI and GitHub reports `mergeable == "MERGEABLE"` with `mergeStateStatus == "CLEAN"` or `mergeStateStatus == "BEHIND"` even though `main` has newer commits
- **THEN** Build `merged-pr` and epic closeout squash-merge directly without syncing or force-pushing

#### Scenario: Conflicting PR syncs with `merge` and escalates merge conflicts

- **WHEN** GitHub reports `CONFLICTING` or `DIRTY` on an epic closeout PR (never on `BEHIND` alone)
- **THEN** epic closeout runs `git merge --no-edit <base>` (aborting via `git merge --abort` and emitting `merge-conflict` on conflict) and pushes with a normal fast-forward push on clean merge

### Requirement: Hosts follow the hub-approved version safely

A host that follows the hub SHALL finish running work before it updates, SHALL download and verify the named release itself and SHALL restart its supervisor after its workers. It SHALL accept an older version only as a rollback to one of its own snapshots. It SHALL write only host settings on its built-in list, with mode `0600`, after an upgrade and before a downgrade that would refuse them.

#### Scenario: Settings follow the binary in both directions

- **WHEN** the hub approves a version with a setting the old version refuses, and later rolls it back
- **THEN** the host writes the setting only after the new binary runs, and removes it before the old one is restored

#### Scenario: An unknown setting or version is refused

- **WHEN** the hub names a setting that is not on the list, or an older version that is not a rollback snapshot
- **THEN** the host changes nothing and reports the refusal

### Requirement: Asset updates wait for the repository's workers

The hub SHALL merge a repository's asset pull request only when it changes asset paths alone, its checks are green and every live worker of that repository runs the matching version. Beads of a repository with a declared minimum version SHALL go only to workers at that version once the releasing run's rollout is verified live on the hub, SHALL lift as soon as the run rolls back or ends, SHALL never restrict a release run's own fix, conflict or combined-change review beads, and SHALL be refused at attach when above the plan's own version.

#### Scenario: An old worker holds back its repository's assets

- **WHEN** the asset pull request of `tehomio/zaphon` is green and its live worker still runs the old version
- **THEN** the hub does not merge it until that worker reports the new version

#### Scenario: A plan requiring its own client version does not deadlock its release

- **WHEN** a release plan sets `minClientVersion` equal to its own target version and encounters a planned-PR conflict before rollout and a failed soak after rollout
- **THEN** older workers still take beads before rollout verification, conflict/review/fix beads are never held back, the minimum applies once the rollout is verified live, lifts immediately on rollback, and the run finishes without deadlocking; a `minClientVersion` above the plan's target version is refused at attach

### Requirement: Consumer worker panes run on the user-level asset roots

A consumer pane SHALL get `LOTAN_ASSETS_ROOT`, `LOTAN_RENDERED_ROOT`, `LOTAN_TRACKER_DIR` and `LOTAN_OPENSPEC_ROOT`, and `BEADS_DIR` only for a tracker under `~/.lotan`. Every pane, consumer or source, SHALL get `LOTAN_TRACKER_IDENTITY`: the tracker shape, host and port the launcher resolved from the user layers (only those three values, empty when the identity is invalid), set after `[worker.env]` and the inherited environment so neither can supply it. No pane SHALL get `LOTAN_STEALTH`. Harness flags SHALL be passed only for rendered directories that exist. A sandbox SHALL re-expose the existing user roots read-only, while every `config.toml` (including the repository user layer's own), tokens and other repositories' layers stay masked. A source pane keeps the checkout roots.

#### Scenario: A consumer pane finds its build workflow from a worktree

- **WHEN** a Build pane spawns in a linked worktree of an onboarded consumer repository
- **THEN** its environment carries `LOTAN_ASSETS_ROOT` and `LOTAN_RENDERED_ROOT`, its Pi argv carries `--skill <rendered>/.agents/skills/lotan-build`, and the workflow path that skill names exists

#### Scenario: Committed wrappers are not duplicated

- **WHEN** the worktree still commits `.agents/skills/lotan-build/SKILL.md`
- **THEN** the Pi argv carries a `--skill` for every other rendered skill but none for `lotan-build`

#### Scenario: Claude and Codex panes get the rendered adapters

- **WHEN** a consumer pane runs the `claude` or `codex` harness and the rendered root holds `.claude/` or `.codex/`
- **THEN** the argv carries `--add-dir <rendered>/.claude`, or the environment carries `CODEX_HOME=<rendered>/.codex`

#### Scenario: Missing rendered directories add no flag

- **WHEN** a consumer repository was never onboarded and a Pi pane spawns
- **THEN** its argv carries no `--skill`, and the sandbox adds no bind for the missing roots

#### Scenario: The sandbox exposes the user roots read-only

- **WHEN** a consumer pane runs under `bwrap` and writes to `$LOTAN_ASSETS_ROOT/.lotan/skills/x.md`
- **THEN** the write fails, reading `$LOTAN_RENDERED_ROOT`, `~/.lotan/overlay/repos/<key>/lifecycle.toml` and `~/.lotan/overlay/repos/<key>/deploy/` succeeds, and neither `~/.lotan/server.token`, `~/.lotan/overlay/repos/<key>/config.toml` nor another repository's `~/.lotan/overlay/repos/<other>/` is readable

#### Scenario: A sandboxed pane gets the tracker identity, not the config file

- **WHEN** `~/.lotan/overlay/config.toml` sets a server tracker and a `[worker.env]` secret, and a pane spawns under a sandbox
- **THEN** its `LOTAN_TRACKER_IDENTITY` carries that shape, host and port and nothing else, no `config.toml` is bound or readable in the pane, and its tracker commit resolves the host's identity

### Requirement: Prompt fingerprints watch the resolved core, including Research

The built-in `[prompts]` defaults SHALL name only existing core files, including the Research skill and formula. `prompts.Resolve` SHALL read `.lotan/` patterns under the core root (the source checkout, else `~/.lotan/user-assets`) and `.beads/formulas/` patterns under the formulas directory (the checkout, else `~/.beads/formulas`). It SHALL follow absolute core references, so updating the user core moves the fingerprints.

#### Scenario: The defaults name existing files

- **WHEN** no layer sets `[prompts]`
- **THEN** `supervisor` is `.lotan/skills/lotan-scheduler.md` and `.lotan/skills/lotan-drain.md`, and `worker` is `.lotan/workflows/lotan-build.md`, `.lotan/skills/lotan-research.md`, and the `lotan-build`, `lotan-build-direct` and `lotan-research` formulas

#### Scenario: Updating the installed research skill moves the worker fingerprint

- **WHEN** `~/.lotan/user-assets/.lotan/skills/lotan-research.md` changes in a consumer repository
- **THEN** the next spawn's `prompt_fingerprint` differs from the previous one

### Requirement: Worker-pane lotan-deploy enforces live blanket deploy authorization and deploy_hold

At `lotan-deploy` step 2 (`approve`), workers SHALL query `lotan drain deploy-auth --json` live: stop immediately when `deploy_hold` is true; when `effective` is true, post the rollout plan, record a `supervisor_deploy_approval` attestation (`decided_by: "blanket"` + grant fields), waive step-2 `lotan ask` (including a `dangerous` `blast_radius`, but never for a bead carrying a `never_unattended` token or labelled `needs-human` or `needs-spec` (including the `:<x>` forms), and never for a deploy naming no bead, which asks), and continue to step 3; otherwise fail closed to `lotan ask`. Neither a blanket grant nor an attestation overrides the default-branch rule.

#### Scenario: Mid-window revocation forces human ask on running worker pane

- **WHEN** a worker pane enters `lotan-deploy` step 2 (even with an earlier blanket bead attestation) after the operator revokes the repo's blanket grant
- **THEN** `lotan drain deploy-auth --json` returns `effective: false` and the worker calls `lotan ask` instead of executing unattended

#### Scenario: Deploy hold blocks worker execution and step-3 attended actions still ask

- **WHEN** `deploy_hold` is `true` on an otherwise authorized repo, OR step 3 hits a genuinely attended manual VM/OIDC/hardware command
- **THEN** `deploy_hold` stops the deploy immediately without executing, and genuinely attended step-3 commands still pause via `lotan ask`

#### Scenario: Hub worker sandbox exposes live deploy-auth mirror read-only without server tokens

- **WHEN** `[worker.sandbox]` (`bwrap` or `sandbox-exec`) wraps a hub-worker pane
- **THEN** `<StateDir>/hub-state` is mounted read-only inside the sandbox, `server.token` and `admin_token_file` remain masked, and host `hubclient` atomic updates to `<StateDir>/hub-state/deploy-auth.json` are immediately visible inside the sandbox while writes fail with `EROFS`/`EPERM`

### Requirement: Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
Under `[worker] harness = "agy"`, `lotan worker` SHALL drive `agy acp --process-per-session` over stdio JSON-RPC 2.0 (`internal/agyacp`), wire `lotan subagent mcp`, cancel unexpected permissions, stream to stdout and `worker-stream.jsonl`, and write `0600` `worker-acp.json` and `worker-heartbeat.json`. Steering SHALL use `steer-*.json` (no `WriteChars`), stalls and Hub `PaneDigest` SHALL read `worker-heartbeat.json` (no `DumpScreen`), and `main-sync` SHALL use `lotan worker --oneshot`.

#### Scenario: Scheduler briefs and handoffs steer an Agy ACP worker without `WriteChars`
- **WHEN** an active Build or Research run executes under `[worker] harness = "agy"` and the scheduler sends a reload brief, sync notice, review-loop feedback, or forced-handoff request
- **THEN** the scheduler writes an atomic `0600` `<StateRunDir>/steer-*.json` file without calling `Mux.WriteChars`, `lotan worker` claims and delivers it via `acpClient.Steer`, and the event is recorded in `<StateRunDir>/worker-stream.jsonl`

#### Scenario: Stall confirmation and Hub `PaneDigest` use structured heartbeat instead of `DumpScreen`
- **WHEN** an active Agy ACP worker streams tool calls or encounters a rate limit
- **THEN** `lotan worker` updates `<StateRunDir>/worker-heartbeat.json`, scheduler stall checks and Hub `PaneDigest` read `worker-heartbeat.json` without invoking `Mux.DumpScreen`, and an advancing `event_seq` clears stall suspicion even on `headless` multiplexers

#### Scenario: `main-sync` runs via `lotan worker --oneshot` under `[worker] harness = "agy"`
- **WHEN** Phase 13 spawns a `main-sync` pane for a repository configured with `[worker] harness = "agy"`
- **THEN** the pane launches `lotan worker --oneshot -- agy acp --process-per-session ...` and streams its merge session without requiring a bead run directory

### Requirement: Worker-health watchdog replaces crashed or unresponsive workers within a per-episode budget
Tick phase 8.6 (`checkWorkerHealth`, `internal/watchdog`) SHALL monitor live runs across all harnesses for crashed wrappers (PID probes `ESRCH` past `dead_worker_grace_seconds` with no reported exit) and unresponsive ACP workers (current-spawn heartbeat stale past `stall.grace_seconds` while not rate-limited). Eligible runs SHALL journal `run.respawned` (`by = "watchdog"`) and close the pane up to 2 times per episode; others SHALL journal `run.exhausted` (`reason = "worker-watchdog"`).

#### Scenario: Watchdog replaces a silently crashed wrapper of any harness
- **WHEN** an active run (including a `pi` worker) recorded `worker.started` with a wrapper PID that later probes `ESRCH` without journaling `worker.finished` or `worker.failed` and has been quiet for at least `guardrails.dead_worker_grace_seconds`
- **THEN** tick phase 8.6 journals `run.respawned` with `by = "watchdog"` and `state = "crashed"` and closes the worker pane so the next tick revives the run with a fresh `SpawnToken`

#### Scenario: Watchdog replaces an unresponsive ACP worker while sparing rate-limited and active workers
- **WHEN** an active ACP worker's `worker-heartbeat.json` for the current `SpawnToken` has `rate_limited = false` and has not advanced for at least `stall.grace_seconds` with no newer journal or off-screen pane activity
- **THEN** tick phase 8.6 journals `run.respawned` with `by = "watchdog"` and `state = "unresponsive"` and closes the pane
- **AND** a worker with a fresh heartbeat, `rate_limited = true`, a heartbeat stamped with another spawn token, a recent journal event, or recent off-screen pane activity is left running

#### Scenario: Watchdog parks runs after exhausting replacements, at merge/deploy steps, or when pane close stalls
- **WHEN** a crashed or unresponsive run has already reached `DefaultMaxReplacements` (2) watchdog replacements in the current episode, or is at a merge or deploy step, or its watchdog-ended pane remains open past `workerReplacementGrace` (5 minutes)
- **THEN** tick phase 8.6 journals `run.exhausted` with `reason = "worker-watchdog"` without replacing the pane so park routes the run to a human

#### Scenario: Watchdog respects disabled thresholds and concurrent reported exits
- **WHEN** `stall.enabled` is false and `guardrails.dead_worker_grace_seconds` is 0, or the worker journals `worker.failed` or `worker.finished` before the watchdog acts
- **THEN** tick phase 8.6 performs no replacement and leaves reported exits to phase 9

### Requirement: Bounded ACP worker retry policy with fail-closed error classification
`worker.ClassifyError` SHALL classify failures as `transient` (`rate_limit`, `overloaded`, `timeout`, `connection`, `startup_eof`) or fail-closed `fatal` (`canceled`, `sandbox_refusal`, `invalid_argv`, `auth`, `config`, `unknown`, mid-run ACP stream close). `Retry` and `RunACPWithRetry` SHALL retry transient errors with capped exponential backoff and equal jitter (default 4 attempts), fail fast on fatal errors with a single-line redacted `*RetryError`, and abort immediately on cancel or signals.

#### Scenario: Transient ACP startup and turn failures retry with capped exponential backoff and recover
- **WHEN** `Retry` or `RunACPWithRetry` encounters transient failures (`rate_limit`, `overloaded`, `timeout`, `connection`, or `startup_eof` before session progress) and a subsequent attempt within `MaxAttempts` succeeds
- **THEN** each retry waits a capped exponential backoff delay with equal jitter in `[d/2, d]` and returns exit code `0` and `nil` error on recovery

#### Scenario: Fatal errors and mid-run stream closes fail fast with a single-line redacted diagnostic
- **WHEN** `ClassifyError`, `Retry`, or `RunACPWithRetry` encounters a fatal error (`auth`, `config`, `invalid_argv`, `sandbox_refusal`, `canceled`, an unrecognized error, or a mid-run ACP event stream close after `event_seq > 0`)
- **THEN** execution fails immediately on attempt 1 without backoff sleep and returns a `*RetryError` whose `Error()` is a single-line, secret-redacted diagnostic naming the class, category, and attempt count

#### Scenario: Exhausting transient attempts or receiving cancellation/termination signal stops cleanly
- **WHEN** transient failures persist through `MaxAttempts`, or `ctx` is canceled, or a termination signal arrives on `opts.Signals` during backoff
- **THEN** exhaustion returns a `*RetryError` reporting `transient/<category>` and `MaxAttempts/MaxAttempts`, context cancellation aborts without further attempts, and a termination signal returns `-int(sig)` immediately
