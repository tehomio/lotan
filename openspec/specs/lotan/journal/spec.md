# lotan/journal Specification

## Purpose
The per-run journal lotan writes and reads back, and its event vocabulary: the event names and the fields each carries, as lotan itself and operators consume them.

## Requirements

### Requirement: Research request events

The scheduler journal (`_scheduler`) SHALL carry `research.requested{bead, title, domain, requested_by}`, written by the console with actor `human`; `research.dispatched{bead, run, domain}`, written by the scheduler after the run's spawn; and `research.withdrawn{bead, domain, reason}`, written by the scheduler when a pending request fails the eligibility predicate at dispatch. Their names and data keys SHALL be exported constants in `internal/events`, and the three names SHALL be known events.

#### Scenario: Known events

- **WHEN** the known-event list is read
- **THEN** it contains `research.requested`, `research.dispatched` and `research.withdrawn`

### Requirement: Pending research requests fold

The fold SHALL keep the pending requests in journal order. `research.requested` with an empty bead, or a bead already pending, SHALL change nothing; otherwise it SHALL add the request with the record's timestamp. `research.dispatched` and `research.withdrawn` SHALL remove the request for their bead and SHALL change nothing for a bead not pending. Every fleet's board SHALL see the whole pending set, not narrowed by domain.

#### Scenario: Lifecycle

- **WHEN** a bead is requested and then dispatched
- **THEN** the pending set is empty and the run exists with `workflow: research`

#### Scenario: Duplicate request

- **WHEN** the same bead is requested twice before dispatch
- **THEN** the pending set holds it once

### Requirement: Additive run data keys
`run.claimed` MAY carry `workflow` (`build` or `research`, absent/empty folding to `build`), `terminal_gate` (resolved lifecycle gate folding into `RunState.TerminalGate`), and `external_ref` (external tracker reference folding into `RunState.ExternalRef`). `run.bead_closed` MAY carry informational `reason`. Legacy journals without these keys SHALL fold unchanged.

#### Scenario: Legacy claim
- **WHEN** a `run.claimed` has no `workflow`, `terminal_gate`, or `external_ref`
- **THEN** the folded run's workflow is `build` and `TerminalGate` and `ExternalRef` fold empty

#### Scenario: Claim records terminal_gate and external_ref
- **WHEN** `run.claimed` carries `terminal_gate: "ready-pr"` and `external_ref: "PROJ-123"`
- **THEN** the folded `RunState` carries `TerminalGate == "ready-pr"` and `ExternalRef == "PROJ-123"`

### Requirement: Human-gated park episode events

The `run.parked` record SHALL carry an optional `human_gate` key `{kind, action, blockers}` (`kind` one of `needs-spec`, `excluded-label`, `outside-focus`, `exhausted`, `unnamed-block`, `strand`) when the park needs a person; a record without it SHALL fold as not human-gated. The scheduler SHALL journal `run.human_alerted {run_id, parked_at, channel: "home_pane"}` once when it alerts the home pane for a park episode, and `run.blocker_commented {run_id, blocker_id, parked_at}` once per blocker it comments on. Both are scheduler-written, never worker events. The fold SHALL key both to the episode's `parked_at`, ignore a record whose `parked_at` is not the current episode's, and reset both on `run.unparked` or on a `run.parked` with a new `parked_at`.

#### Scenario: Restart does not repeat the alert

- **WHEN** a journal holds `run.parked` (with `human_gate`, at time T) followed by `run.human_alerted {parked_at: T}`
- **THEN** replaying it yields a run whose alert is not pending

#### Scenario: A new park episode alerts again

- **WHEN** `run.unparked` and a fresh `run.parked` at time T2 follow
- **THEN** the alert is pending again and no blocker counts as commented

#### Scenario: Old journals fold unchanged

- **WHEN** a `run.parked` record has no `human_gate` key
- **THEN** the run is not human-gated and no alert is pending

### Requirement: Spawn records the pane persona and model

`run.spawned` for a Build run whose `[worker] command` uses `{model}` or `{effort}` MAY carry `persona` (the orchestrator persona the pane started on), `model` (that persona's model), `persona_source` (`orchestrator` for spawns written by this version), and, only when the command uses `{effort}`, `effort` (the substituted effort). New spawns SHALL NOT write `persona_source` `label` or `fallback` nor `fallback_reason`; journals written before this change keep those values and every reader SHALL accept both generations. The keys are informational: a journal without them SHALL fold exactly as before, and none of them SHALL change how a run folds.

#### Scenario: Legacy spawn

- **WHEN** a `run.spawned` record has no `persona` key, or carries `persona_source: fallback` with `fallback_reason`
- **THEN** the run folds exactly as before this change

#### Scenario: Orchestrator spawn

- **WHEN** a Build pane starts on the orchestrator persona
- **THEN** its `run.spawned` carries `persona_source: orchestrator` and no `fallback_reason`

#### Scenario: Effort spawn folds unchanged

- **WHEN** a `run.spawned` record carries `effort`
- **THEN** the run folds exactly as the same record without `effort`

#### Scenario: Effort-only command journals the persona keys

- **WHEN** `[worker] command` uses `{effort}` but not `{model}` and a Build pane starts
- **THEN** its `run.spawned` carries `persona`, `model`, `persona_source` and `effort`

#### Scenario: Fallback spawn

- **WHEN** a Build pane starts for a bead that has no `persona:` label
- **THEN** its `run.spawned` carries `persona_source: orchestrator` and no `fallback_reason`, exactly as for a labelled bead

### Requirement: Orchestration adherence score is recorded on the run summary

The scheduler SHALL record, under the key `adherence` of a Build run's `run.summary`, the run's orchestration-adherence score, a pure function of the run's journal records and the scheduler run's `molecule.poured` records naming the run as `poured_by`, with exactly five components: `poured`, `personas_spawned`, `position_reports`, `review_gate_ran` and `final_verb`.

#### Scenario: A fleet-lane run closes
- **WHEN** a Build run that declared its molecule, spawned personas, reported positions including `build.review-gate` and reported completion has its bead closed
- **THEN** its `run.summary` carries `adherence` with `poured` true, `personas_spawned` the summed calls, `position_reports` the count, `review_gate_ran` true and `final_verb` `completed`

### Requirement: Orchestration adherence score components

`poured` SHALL be true when a declared molecule names the run or the run reported a `build-direct.` position, since the direct lane wisps without declaring. `personas_spawned` SHALL be the sum of `subagent_calls` over the run's `worker.usage` records. `position_reports` SHALL be the count of Build position reports.

#### Scenario: A direct-lane run

- **WHEN** a direct-lane Build run reported `build-direct.implement` and no `molecule.poured` record names it
- **THEN** its score has `poured` true and `position_reports` at least 1

### Requirement: Orchestration adherence score reads the review gate and the final verb

`review_gate_ran` SHALL be true when the run reported `build.review-gate` or `build-direct.hygiene`. `final_verb` SHALL be `completed`, `exhausted` or `blocked` for the last such report by the pane, else `none`. The score SHALL read the `run.spawned` keys only for attribution and SHALL write none of them; it adds no metric name and no dashboard panel.

#### Scenario: A run that ended exhausted after its review gate

- **WHEN** a Build run reported `build.review-gate` and the pane's last such report was `exhausted`
- **THEN** its score has `review_gate_ran` true and `final_verb` `exhausted`

### Requirement: Orchestration adherence is readable for a run with no summary

`run.summary` is written only when a Build run's bead closes, so a parked, live or lost run has none. `lotan adherence <run-id>` (with `--json`) SHALL compute and print the same orchestration-adherence score from the journals alone, for any Build run, without writing the journal; it accepts `run.spawned` records of both generations (`persona_source` `orchestrator`, or the older `label` and `fallback`).

#### Scenario: Reading a parked off-workflow run
- **WHEN** the requester runs `lotan adherence <run-id>` for a run the off-workflow rule parked
- **THEN** it prints the five components, with `poured` false and `position_reports` 0, and the journal is unchanged

### Requirement: Spawn records the pane provider and review family
`run.spawned` and `run.revived` for both Build runs and scheduler-dispatched Research runs SHALL carry `provider` (the auth store key of the provider the pane started on, for example `anthropic`, `google-ai-ultra`, or `openai-codex`) and `cross_family` (boolean). The fold SHALL record both on the run, the latest spawn or revive winning, and SHALL read a run whose records carry no `provider` as `anthropic`.

#### Scenario: Codex spawn
- **WHEN** a Build pane starts on openai-codex with cross-family reviewers
- **THEN** its `run.spawned` carries `provider: openai-codex` and `cross_family: true`

#### Scenario: Legacy run folds as anthropic
- **WHEN** a run's `run.spawned` has no `provider` key
- **THEN** the run folds with provider `anthropic`

#### Scenario: Revive overrides the spawn
- **WHEN** a run spawned with `cross_family: false` is revived with `cross_family: true`
- **THEN** the folded run's `cross_family` is true

#### Scenario: Research spawn journals chosen provider and cross_family
- **WHEN** a scheduler-dispatched Research pane spawns on `google-ai-ultra` while `anthropic` is healthy
- **THEN** `run.spawned` records `provider: "google-ai-ultra"` and `cross_family: true`

### Requirement: Throttle ledger records may name their provider

A throttle ledger record MAY carry `provider`; one without it SHALL be read as the first key in `usage.auth_keys`.

#### Scenario: Legacy ledger record

- **WHEN** a `throttle.level` record carries no `provider`
- **THEN** it is read as the level of the first key in `usage.auth_keys`

### Requirement: Tier on run.spawned

`run.spawned` SHALL carry `tier`, the spawned persona's resolved tier name, beside `provider`, and SHALL omit `tier` when the persona has no tier. The fold SHALL record `tier` on the run from `run.spawned` only; a `run.revived` record and a record without `tier` SHALL leave the run's tier as it was, except a `run.spawned` record: every `run.spawned` sets the run's tier, to empty when it carries none, so a re-spawn never inherits a released run's tier.

#### Scenario: A tiered persona's spawn carries its tier

- **WHEN** the scheduler spawns a pane whose persona resolves to tier `capable`
- **THEN** its `run.spawned` carries `tier: capable` beside `provider`, and the folded run's tier is `capable`

#### Scenario: A persona without a tier

- **WHEN** the spawned persona has no tier
- **THEN** its `run.spawned` carries no `tier` key and the folded run's tier is empty, as for a run journaled before the key existed

#### Scenario: A released run is re-spawned without a tier

- **WHEN** a run spawned with tier `frontier` is released and then spawned again without `tier`
- **THEN** the folded run's tier is empty

### Requirement: Drain entries are focus events

A drain entry SHALL be recorded as a `focus.set` event in add mode; a one-bead drain SHALL carry the data key `drain_kind = "bead"`, and a `focus.set` without `drain_kind`, or with an unknown value, SHALL fold as an epic drain exactly as before. Removing any entry SHALL be a `focus.cleared` naming its id. A journal written by any released binary of this change SHALL fold on any other.

#### Scenario: Old focus event
- **WHEN** a journal holds a `focus.set` written before this change
- **THEN** it folds as an epic drain with its ceiling and allowances unchanged

### Requirement: epic.closed records every epic the scheduler closes

Every epic the scheduler closes SHALL be journaled as one `epic.closed` event on the scheduler's own run, written by the scheduler actor, with data `epic` (the epic id), `reason` (the close reason) and, only when the close happened inside a drain, `focus_epic` (the drain's epic). `epic.closed` SHALL change no folded board state. The `focus.cleared` event SHALL keep its existing data keys.

#### Scenario: A close inside a drain

- **WHEN** drain E closes its finished sub-epic S
- **THEN** the journal gains `epic.closed{epic:S, reason:"nothing unfinished is left under it", focus_epic:E}`

#### Scenario: A close in the backlog

- **WHEN** the backlog pass closes a finished admitted epic X
- **THEN** the journal gains `epic.closed{epic:X, reason:"nothing unfinished is left under it"}` with no `focus_epic` key

#### Scenario: The fold ignores it

- **WHEN** a journal holding `epic.closed` records is folded
- **THEN** the board is the same as without them

### Requirement: Epic closeout state events fold on the scheduler journal

The `_scheduler` journal (actor `scheduler`) SHALL record `epic.closeout_updated` and `epic.closeout_cleared` (registered in `internal/events`, folded into `Board.EpicCloseouts`, unnarrowed across `ForDomain`). `epic.closeout_updated` SHALL record `epic`, `stage` (`pr-open`, `awaiting-release-pr`, `awaiting-release`, `release-failed`), and PR/release metadata, preserving `started_at` on same-stage updates and emitting only on changes. `epic.closeout_cleared` SHALL remove the entry.

#### Scenario: Closeout survives scheduler restart with preserved stage start time

- **WHEN** `_scheduler` records `epic.closeout_updated{epic: E, stage: "awaiting-release", release_run_id: "100"}` at T1 and `epic.closeout_updated{epic: E, stage: "awaiting-release", release_run_id: "101"}` at T2
- **THEN** replaying the journal yields `Board.EpicCloseouts["E"]` with `Stage: "awaiting-release"`, `StartedAt: T1`, `UpdatedAt: T2`, and `ReleaseRunID: "101"`

#### Scenario: Clear removes the closeout entry

- **WHEN** `epic.closeout_cleared{epic: E, reason: "closed"}` follows `epic.closeout_updated{epic: E, ...}`
- **THEN** `Board.EpicCloseouts` no longer contains `"E"`

#### Scenario: Legacy journals without closeout events fold unchanged

- **WHEN** a journal written before this change is replayed
- **THEN** `Board.EpicCloseouts` is empty and every other folded board field is unchanged

### Requirement: Epic closeout alert deduplication event

The scheduler journal (`_scheduler`, actor `scheduler`) SHALL carry `epic.closeout_alerted {epic, updated_at, channel}` written once after typing a home-pane alert for a `release-failed` or human-gated `awaiting-release-pr` closeout episode. The fold SHALL set `EpicCloseout.AlertedAt` only when `updated_at` equals the entry's current `UpdatedAt`, and a new failure or human-gate episode with a new `UpdatedAt` SHALL make the alert pending again.

#### Scenario: Restart does not repeat a closeout alert

- **WHEN** `_scheduler` holds `epic.closeout_updated{epic: E, stage: "release-failed"}` at T1 followed by `epic.closeout_alerted{epic: E, updated_at: T1, channel: "home_pane"}`
- **THEN** `Board.EpicCloseouts["E"].CloseoutAlertPending()` is false

#### Scenario: A fresh failure episode alerts again

- **WHEN** a subsequent `epic.closeout_updated{epic: E, stage: "release-failed", release_run_id: "202"}` lands at T2
- **THEN** `Board.EpicCloseouts["E"].CloseoutAlertPending()` becomes true

### Requirement: Worker sandbox event
`worker.sandbox` (`events.WorkerSandbox`, actor `worker`, data: `backend`, `network`, `active`, `spawn`) SHALL be registered in `events.KnownEvents`, `events.IsWorkerEvent`, `model.deliberateNoOps`, and `model.wrapperOnlyEvents`. Emitting `worker.sandbox` before agent start SHALL NOT clear `RunState.AwaitingFirstReport`.

#### Scenario: Sandbox wrapper event preserves AwaitingFirstReport
- **WHEN** a spawned run folds `worker.started` followed by `worker.sandbox` before any agent event
- **THEN** `RunState.AwaitingFirstReport` remains `true` and `TestDeclaredNoOpsReallyFoldNothing` passes

### Requirement: PR review feedback loop events
`run.pr_feedback_seen` and `run.pr_feedback_dispatched` (actor `scheduler`) SHALL be registered in `events.KnownEvents` and folded by `internal/model`. `run.pr_feedback_seen` SHALL advance `RunState.ReviewFeedbackCursor`, and `run.pr_feedback_dispatched` SHALL advance `ReviewFeedbackCursor` and increment `RunState.ReviewLoopRounds`.

#### Scenario: Review loop dispatch increments round counter across restart
- **WHEN** a run folds two `run.pr_feedback_dispatched` events
- **THEN** `RunState.ReviewLoopRounds` equals `2` and `ReviewFeedbackCursor` holds the latest cursor

### Requirement: API budget and backoff events
`budget.warn`, `budget.exceeded`, and `usage.api_backoff` (actor `scheduler`) SHALL be registered in `events.KnownEvents`. `budget.warn` SHALL fold onto `RunState.BudgetWarned = true` so warnings fire at most once per run across restarts; `budget.exceeded` and `usage.api_backoff` SHALL be registered in `model.deliberateNoOps`.

#### Scenario: Budget warning folds idempotently
- **WHEN** a run replays a journal containing `budget.warn`
- **THEN** `RunState.BudgetWarned` is `true` while `budget.exceeded` and `usage.api_backoff` alter no other folded run state

### Requirement: Fallback lifecycle events and spawn marker
The journal event vocabulary SHALL include `usage.agy_fallback_activated` (written on `_scheduler` with `source`, `reason`, `expires_at`, and `recycled_runs`) and `usage.agy_fallback_cleared` (written on `_scheduler` with `reason`). `run.spawned` and `run.revived` SHALL accept the additive boolean key `agy_fallback`, emitted when `true` and omitted when `false`, which folds onto `model.RunState.AgyFallback` (defaulting to `false` for older journals).

#### Scenario: Fallback Build spawn records agy_fallback true
- **WHEN** a Build pane spawns on `google-ai-ultra` while fallback is active
- **THEN** `run.spawned` records `"provider": "google-ai-ultra"` and `"agy_fallback": true`, and folding the journal sets `RunState.AgyFallback` to `true`

#### Scenario: Legacy or non-fallback spawn folds agy_fallback false
- **WHEN** a journal contains `run.spawned` without an `agy_fallback` key
- **THEN** folding the journal sets `RunState.AgyFallback` to `false`

### Requirement: Targeted worker sync journals `run.synced`

When Phase 13 creates a targeted skill-sync commit on a worker branch, the scheduler SHALL record `run.synced` on that run's journal with actor `scheduler` and data `{base, base_sha, head, updated}` (plus `skipped` when any watched paths were skipped). Historical `run.rebased` and `run.rebase_conflicted` events SHALL remain valid for replay.

#### Scenario: Worker targeted sync emits `run.synced`
- **WHEN** Phase 13 commits updated watched files `.lotan/skills/a.md` on run `r1` while skipping `.lotan/skills/b.md`
- **THEN** `r1`'s journal records `run.synced` carrying `base`, `base_sha`, `head`, `updated: [".lotan/skills/a.md"]`, and `skipped: [".lotan/skills/b.md"]`

### Requirement: Primary checkout LLM `main-sync` lifecycle journals on `_scheduler`

The scheduler SHALL record `main_sync.started` (`{pane_id, head_sha, base_sha, base_ref, reason}`), `main_sync.completed` (`{pane_id, head_sha, base_sha, new_head_sha}`), and `main_sync.failed` (`{pane_id, head_sha, base_sha, reason, outcome}`) on `_scheduler` with actor `scheduler`. Replaying `_scheduler` SHALL fold `Board.MainSync` (carried unnarrowed through `ForDomain`) tracking the active pane and the last failed/timed-out `(head_sha, base_sha)` backoff pair.

#### Scenario: Failed `main-sync` records backoff SHA pair across restarts
- **WHEN** `_scheduler` records `main_sync.started` followed by `main_sync.failed` with `head_sha: H`, `base_sha: B`, `outcome: "timeout"`
- **THEN** replaying the board folds `Board.MainSync.Active == false`, `BackedOffHead == H`, `BackedOffBase == B`, and `LastOutcome == "timeout"`

#### Scenario: Completed `main-sync` clears active state and backoff
- **WHEN** `_scheduler` records `main_sync.started` followed by `main_sync.completed`
- **THEN** replaying the board folds `Board.MainSync.Active == false`, empty `BackedOffHead` and `BackedOffBase`, and `LastOutcome == "completed"`

### Requirement: `epic.closeout_updated` supports the `post-merge` stage

`epic.closeout_updated` on the `_scheduler` journal SHALL accept `stage: "post-merge"` and fold it into `Board.EpicCloseouts[epic]` with `Stage == model.CloseoutPostMerge`, preserving `pr_number`, `pr_url`, `merge_sha`, `release_mode`, `release_tag`, and `started_at` across same-stage updates. `EpicCloseout.CloseoutAlertPending()` SHALL return `false` for `stage: "post-merge"`.

#### Scenario: Folding `epic.closeout_updated` with stage `post-merge` preserves integration facts without alerting

- **WHEN** `_scheduler` records `epic.closeout_updated{epic: E, stage: "post-merge", pr_number: 42, merge_sha: "abc123", release_tag: "v1.2.3"}`
- **THEN** `Board.EpicCloseouts[E]` folds with `Stage == model.CloseoutPostMerge`, `PRNumber == 42`, `MergeSHA == "abc123"`, `ReleaseTag == "v1.2.3"`, and `CloseoutAlertPending() == false`

### Requirement: Repo-level blanket deploy authorization events and fold

The `_scheduler` journal SHALL record human-authored `deploy_auth.granted` (`grant_id`, `granted_by`, `expires_at` or `no_expiry`, `note`) and `deploy_auth.revoked` (`grant_id`, `revoked_by`, `reason`) events. `model.Replay` SHALL fold them copy-on-write onto `RunState.DeployAuth` and `Board.DeployAuth` (unnarrowed by `ForDomain`): grants replace prior state, revokes clear only matching or empty `grant_id`, and older journals fold to `nil`.

#### Scenario: Grant replaces prior grant with new grant_id

- **WHEN** `deploy_auth.granted` (grant A) is followed by `deploy_auth.granted` (grant B) in `_scheduler`
- **THEN** `Board.DeployAuth` reflects grant B's `grant_id`, `granted_by`, `granted_at`, `expires_at`/`no_expiry`, and `note`, with `RevokedAt == ""`

#### Scenario: Revoke clears active grant and ignores stale grant_id

- **WHEN** grant A is superseded by grant B and `deploy_auth.revoked` naming grant A is replayed
- **THEN** grant B remains active; a subsequent `deploy_auth.revoked` with empty `grant_id` or `grant_id = B` marks grant B revoked

#### Scenario: Live expiry evaluation is clock-driven, not folded

- **WHEN** `Board.DeployAuth` has `NoExpiry == false` and `ExpiresAt == T`
- **THEN** `DeployAuth.ActiveAt(now)` returns `true` for `now < T` and `false` for `now >= T` without needing an expiry event in the journal
