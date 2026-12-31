# lotan/supervisor-server-actions/defects-and-ops Specification

## Purpose
Server-hosted deterministic supervisor flows (`unblock`, `deploy`, `defects`, `devops`), async PR closeout, alert webhooks, runtime defect ingestion, soak/rollback, caused-by retros, and severity-tiered escalations.

## Requirements
### Requirement: Server-side async PR closeout worker over detached mirror worktrees

When forge access is configured, `POST /api/v1/repos/{repoId}/prs/{number}/closeout` SHALL enqueue a per-`(repo, PR)` deduped worker over a hookless mirror worktree, including held PRs in `patch-only`. It SHALL verify `pr.HeadSHA`, archive active PR OpenSpec changes Go-natively, merge `origin/<default>` (no rebase) ONLY when GitHub reports `CONFLICTING`/`DIRTY` and `!isAncestor`, and fast-forward push `pr.HeadRef` if commits were created without merging the PR. Outcomes SHALL be audited, with wakes on conflict or refusal.

#### Scenario: PR closeout archives active change, merges default branch, and pushes without merging the PR

- **WHEN** an authorized caller posts `POST /api/v1/repos/{repoId}/prs/{number}/closeout` for an open PR carrying a synced active OpenSpec change behind `origin/main`
- **THEN** `lotan-server` answers `202 Accepted`, archives the change Go-natively with hooks disabled, skips merging `origin/main` when non-conflicting (merging `origin/main` only when GitHub reports `CONFLICTING` or `DIRTY`), fast-forward pushes any new commits to the PR head branch, records an `ok` `pr.closeout.run` audit row, and leaves the PR open for explicit merge

#### Scenario: PR closeout prepares a held capability PR in `patch-only` mode without merging

- **WHEN** a repository is in `patch-only` mode and an authorized caller posts `POST /api/v1/repos/{repoId}/prs/{number}/closeout` for an open non-conflicting `feat:` PR carrying a synced active OpenSpec change behind `origin/main`
- **THEN** `lotan-server` answers `202 Accepted`, archives the change Go-natively with hooks disabled, skips merging `origin/main`, fast-forward pushes the archive commit to the PR head branch, records an `ok` `pr.closeout.run` audit row, and leaves the PR open and held

#### Scenario: Merge conflict or archive refusal aborts cleanly and wakes supervisors

- **WHEN** the async PR closeout worker encounters an unsynced delta spec or a `CONFLICTING`/`DIRTY` PR whose merge against `origin/main` conflicts
- **THEN** it aborts without pushing, records a `failed` `pr.closeout.run` audit row, and emits a `SupervisorWake` delivered live or replayed when a supervisor reconnects

### Requirement: Opt-in server-hosted deterministic supervisor flows and durable flow state

`lotan-server` SHALL host `alerts`, `unblock`, `closeout`, `renovate`, and `deploy` alongside `vault` when explicitly enabled via `[flows.<name>] enabled = true` in `--supervisor-config` (default `false`; `vault` retains default `true` with `[vault]`). Startup SHALL exit `2` if an enabled flow lacks required backends. Alert and Renovate flow state SHALL persist in `hubstore` (`hub_flow_state`, migration v3) across restarts on SQLite and Postgres.

#### Scenario: Enabled flow lacking required server forge fails closed at startup

- **WHEN** `lotan-server serve` starts with `[flows.closeout] enabled = true` or `[flows.renovate] enabled = true` and no `[forge]` or `--forge-*` configuration
- **THEN** `lotan-server` refuses to start and exits with code `2`

#### Scenario: Alert and renovate flow state survives server restart

- **WHEN** `lotan-server` processes an alert poll or Renovate PR check and then restarts against the same `hubstore`
- **THEN** cursors, processed IDs, alert episodes, and Renovate PR state reload from `hub_flow_state` without duplicating wakes or fix beads

### Requirement: Authenticated alert push webhook and recurring-noise re-wake

`lotan-server` SHALL expose `POST /api/v1/alerts/webhook/{source}` accepting Grafana and Alertmanager JSON payloads into `AlertsFlow`, authenticated by a constant-time per-source Bearer token (scoped strictly to that route) OR a `RoleAdmin`/`RoleSupervisor` token, audited as `alert.webhook`. Open alert beads reaching `noise_rewake_occurrences` (default `5`) firings and `noise_rewake_cooldown` (default `6h`) since last wake SHALL emit `alert-recurring-noise`, resetting on resolution.

#### Scenario: Per-source webhook token authenticates only its own webhook route

- **WHEN** a caller sends `POST /api/v1/alerts/webhook/grafana` with the `grafana` webhook secret
- **THEN** `lotan-server` ingests the Grafana `alerts[]` payload, emits a `new-alert` `SupervisorWake`, records an `ok` `alert.webhook` audit row, and returns `200`
- **AND** presenting that same secret to `POST /api/v1/alerts/webhook/other` or `GET /api/v1/repos` fails with HTTP `401`

#### Scenario: Recurring firings on an open alert bead trigger `alert-recurring-noise` after cooldown

- **WHEN** an alert with an open bead receives `>= noise_rewake_occurrences` firing deliveries and `>= noise_rewake_cooldown` has elapsed since the last wake
- **THEN** `AlertsFlow` emits an `alert-recurring-noise` wake naming the open bead and resets the counter
- **AND** a subsequent `resolved` delivery comments resolution and clears the episode state

### Requirement: Symlink-friendly file and environment secret sourcing for alert feeds and webhooks

`--supervisor-config` SHALL support mutually exclusive `*_file` and `*_env` secret sourcing for HTTP alert Bearer credentials (`credential_file`/`credential_env`), OIDC client credentials (`client_id_*`, `client_secret_*`), and webhook secrets (`secret_file`/`secret_env`). File secrets SHALL be read through symlinks on use so mounted rotations apply live without leaking secret values in errors.

#### Scenario: Rotated symlinked secret file takes effect without restart

- **WHEN** a Kubernetes-style symlinked `secret_file` or OIDC `client_secret_file` is atomically swapped to a new secret value
- **THEN** the next webhook authentication or OIDC token mint reads the rotated secret live without restarting `lotan-server`

### Requirement: Safe coexistence of server-hosted flows over shared hub backends

When server-hosted flows and `release_train.watch` run concurrently in `lotan-server`, mirror worktrees SHALL serialize per repository, `CloseoutFlow` and `RenovateFlow` SHALL enforce the release-train merge gate, `UnblockFlow` and `RenovateFlow` SHALL admit hub-repo drains to `hub_drains` and wake `hubdispatch`, and `DeployFlow` SHALL run Go-native blast-radius checks and trigger `DeployRunner` without disturbing ad-hoc deploy cards.

#### Scenario: Concurrent server flows enforce release-train gate and preserve ad-hoc approvals

- **WHEN** all six flows and `hubcloseout.Runner` run concurrently while a repo is in `patch-only` mode with an ad-hoc pending deploy card
- **THEN** capability PR merges from `CloseoutFlow` and `RenovateFlow` are held, `DeployFlow` preserves the ad-hoc card and executes its own approved card via `DeployRunner`, and mirror worktrees never contend

### Requirement: Read-only diagnostic subagent alert triage and durable escalation recording

The `lotan-supervisor` and `lotan-supervisor-alerts` skills SHALL delegate every `new-alert` and `alert-recurring-noise` wake (Grafana and GitHub CI/drift alerts) to an isolated read-only diagnostic subagent (`capable` tier) to gather live evidence before filing or updating a bead, and SHALL record or update a durable escalation (`lotan supervisor escalation`) for every `needs-human` alert bead, held-plan operator action, or `alert-recurring-noise` wake. When `[supervisor.runtime.digest]` batching is enabled, non-urgent `alert-recurring-noise` wakes SHALL instead be batched into `digest_queue` and recorded durably via the flushed `daily-ops-digest` escalation rather than opening an individual `needs_decision` escalation immediately.

#### Scenario: Alert triage gathers live evidence read-only and escalates `needs-human` and recurring noise

- **WHEN** a thin supervisor handles a `new-alert` for a held Terraform drift plan or an `alert-recurring-noise` wake
- **THEN** it delegates read-only diagnosis before mutating beads, never runs local `bd`/`gh`/live mutations, and creates or updates a durable escalation record via `lotan supervisor escalation`

#### Scenario: Non-urgent recurring noise is recorded durably via the daily ops digest when digest batching is enabled

- **WHEN** `[supervisor.runtime.digest]` batching is enabled and a non-urgent `sev2`/`sev3` `alert-recurring-noise` wake arrives
- **THEN** the supervisor runner batches the wake into `digest_queue` without opening an individual `needs_decision` escalation or waking the LLM immediately
- **AND** when the digest flushes, it records a durable `daily-ops-digest` escalation summarizing the batched recurring-noise item

### Requirement: Canonical runtime defect ingestion with secret/PII redaction and taint framing

`lotan-server` SHALL expose `POST /api/v1/defects/ingest/{source}` guarded by a route-scoped per-source Bearer token or `RoleAdmin`/`RoleSupervisor` and audited as `defect.ingest`. Mappers for Grafana/Alertmanager (unified with `AlertsFlow`), Sentry/GlitchTip, OTel/Loki/k8s, and inbound `git revert` SHALL emit `lotan.defect.event/v1`, applying secret/PII redaction and `<untrusted-flow-data>` framing before storage or LLM wake.

#### Scenario: Per-source webhook secret ingests redacted defect and is isolated to its route
- **WHEN** a caller posts a Sentry payload containing an email and Bearer token to `POST /api/v1/defects/ingest/sentry-prod` with that source's Bearer token
- **THEN** `lotan-server` scrubs secrets and PII before persisting to `hub_defects` and `hub_defect_events`, audits `defect.ingest` as `ok`, and returns `200`
- **AND** presenting that token to another source or `GET /api/v1/repos` fails with HTTP `401`

#### Scenario: Grafana webhook bridges cleanly with AlertsFlow without duplicate defect beads
- **WHEN** Grafana fires an alert to `POST /api/v1/alerts/webhook/grafana` targeting a repo with `[flows.defects]` enabled
- **THEN** `lotan-server` forwards the normalized defect event into `DefectsFlow` sharing fingerprint deduplication without creating duplicate beads

### Requirement: Post-deploy smoke verification, soak window, and autonomous roll-forward runtime rollback

Trusted `[deploy.adapters.<name>]` entries SHALL support `verify_command`, `rollback_command`, `soak_window`, and `soak_error_threshold`, never loaded from repos. On failed smoke verification or `deploy_sha`-correlated soak breach, `lotan-server` SHALL run `rollback_command` and re-verify, set `deploy_hold` and `release_hold`, and drain a forward-fix defect bead. Lotan SHALL roll forward on `main` and MUST NEVER revert commits on `main`.

#### Scenario: Failed post-deploy smoke or soak triggers runtime rollback, holds, and forward-fix bead
- **WHEN** a server-executed deploy succeeds at `deploy_sha` but `verify_command` fails or soak-correlated defects reach `soak_error_threshold`
- **THEN** `lotan-server` executes `rollback_command` targeting `previous_sha`, re-runs `verify_command`, sets `deploy_hold` and `release_hold`, and drains a forward-fix defect bead
- **AND** no commit on `main` is ever reverted

#### Scenario: Failed rollback trips circuit breaker and escalates to human
- **WHEN** `rollback_command` exits non-zero or post-rollback `verify_command` fails
- **THEN** `lotan-server` marks the soak `rollback_failed`, preserves `deploy_hold` and `release_hold`, emits a `defect-rollback-failed` `WakeEscalate`, and halts autonomous actions for that repo

### Requirement: Four deterministic defect circuit breakers and durable migration v7 store

`hubstore` migration v7 SHALL add dialect-neutral `hub_defects`, `hub_defect_events`, `hub_deploy_soaks`, and `hub_defect_retros` tables (SQLite and Postgres, cleaned in `DeleteRepo`). `DefectsFlow` SHALL enforce four hard breakers: repro-or-stop fail-closed gate (zero speculative patches), per-repo open-defect and daily auto-PR caps, deploy-soak alert collapse plus storm pause, and recurrence/oscillation or failed-rollback `needs-human` halts.

#### Scenario: Outage storm pauses auto-drain until operator clears or cooldown expires
- **WHEN** distinct defect fingerprints for a repository reach `storm_threshold` within `storm_window`
- **THEN** `DefectsFlow` records `storm_paused`, pauses new defect bead drains, and emits one `defect-storm-paused` escalation wake
- **AND** alerts correlated to an active `soaking` deploy collapse onto one deploy-regression defect record

#### Scenario: Recurring defect after fix deployment trips oscillation breaker
- **WHEN** a defect fingerprint recurs after its `fix_deploy_sha` deployed or reaches `max_fix_attempts`
- **THEN** `DefectsFlow` marks the defect `oscillating`, emits `defect-oscillation` (`needs-human`), and refuses further autonomous drains for that fingerprint

### Requirement: Mandatory originating-epic caused-by attribution on Dolt and defect beads

`doltbeads` and `POST/PATCH /api/v1/repos/{repoId}/beads` SHALL support non-blocking `caused-by` dependency edges (never marking issues blocked). Every pre-merge QA or runtime defect bead SHALL link via `caused-by` and `metadata.defect_origin` (`origin_epic`, `origin_bead`, `origin_commit`, `origin_confidence`) to its originating epic, falling back to `origin_commit` plus `legacy-unattributed` when code predates any epic or when a deployless runtime defect has no running soak, release, or stack provenance. When a runtime defect event names no `deploy_sha` and matches no active soak, `DefectsFlow` SHALL correlate an originating epic from the repository's currently running deploy (active soaking/verifying soak or latest healthy soak), `release_version` tags, or stack-frame file history; when none of those yields a commit, it SHALL anchor `origin_commit` to the repository's default-branch `HEAD` with `legacy-unattributed` (never attributing `caused-by` or `correlated` from `HEAD`) until the escape retro confirms the epic; if the origin lookup errors, `DefectsFlow` SHALL still file the bead and leave attribution unset (never `legacy-unattributed` or defaulted to `correlated`) for a later pass.

#### Scenario: Defect bead links caused-by to originating epic without blocking work
- **WHEN** a defect bead is created with `causedBy: ["lotan-epic1"]` and `metadata.defect_origin`
- **THEN** Dolt commits the `caused-by` edge atomically and `bd ready` / `BlockingEdges` still treat the bead as unblocked

#### Scenario: Pre-epic code falls back explicitly to legacy-unattributed
- **WHEN** provenance correlation traces a defect to a commit predating any epic
- **THEN** `metadata.defect_origin` records the exact `origin_commit` with `origin_confidence: "legacy-unattributed"` and label `legacy-unattributed`

#### Scenario: Deployless runtime defect correlates against running deploy, release, or stack, falling back to default-branch HEAD as legacy-unattributed
- **WHEN** a runtime defect event arrives with no `deploy_sha` and matches no active soak
- **THEN** `DefectsFlow` correlates against the repository's currently running deploy (active or latest healthy soak), `release_version` tag, or stack-frame file history, linking `caused-by` + `metadata.defect_origin` when an epic matches or `legacy-unattributed` on the resolved commit when pre-epic
- **AND** when none of those yields a commit, `DefectsFlow` falls back to the repository's default-branch `HEAD` commit solely as `origin_commit` with `legacy-unattributed` (never `caused-by` or `correlated` from `HEAD`) until the escape retro confirms the epic
- **AND** if the origin lookup returns an error, `DefectsFlow` still files the bead without `legacy-unattributed` and with empty `origin_confidence` so a later pass can attribute it

### Requirement: Caused-by escape retro, sibling-defect sweep, and two-tier guardrail updater

After each confirmed escaped-defect fix deploys, `DefectsFlow` SHALL trigger a bounded read-only retro (`lotan.defect.retro/v1`) over the originating epic's spec, diff, tests, and sibling files, filing deduplicated `caused-by` sibling defect beads within caps. Tier-1 regression tests and static guards SHALL ship in the fix PR; Tier-2 factory guardrails (P0/P1 or >=2 escapes) SHALL open a separate human-gated Draft/Ready PR, never auto-merged.

#### Scenario: Confirmed escape retro files capped sibling beads and human-gated Tier-2 proposal
- **WHEN** a P1 escaped-defect fix finishes soak and its read-only retro identifies a latent sibling defect and a missing factory guard
- **THEN** `lotan-server` persists `lotan.defect.retro/v1`, files one deduplicated sibling defect bead linked `caused-by` to the same `origin_epic` within caps, and opens a Tier-2 guardrail bead labelled `gate:ready-pr` and `guardrail:tier2` that is never auto-merged

### Requirement: Authenticated defect, soak, retro, storm-resume, and runtime rollback HTTP APIs

`lotan-server` SHALL expose read-only `GET /api/v1/repos/{repoId}/defects`, `/defects/{defectId}`, and `/soaks` plus `POST /api/v1/repos/{repoId}/defects/{defectId}/retro` and `/rollback` to `RoleAdmin` and repo-scoped `RoleSupervisor` (refusing `RoleWorker` 403), and `RoleAdmin`-only `POST /api/v1/repos/{repoId}/defects/resume`. Mutations SHALL append `hub_action_audit` rows and publish `ChangeDefects` SSE events.

#### Scenario: Storm resume is human-admin only while supervisor reads defects and triggers trusted rollback
- **WHEN** a repo-scoped `RoleSupervisor` requests `GET /api/v1/repos/{repoId}/defects` and `POST /api/v1/repos/{repoId}/defects/resume`
- **THEN** the `GET` succeeds with `200` and `POST /defects/resume` fails with HTTP `403` and a `denied` audit row
- **AND** a `RoleAdmin` calling `POST /defects/resume` clears `storm_paused`, audits `ok`, and publishes a `defects` SSE event

### Requirement: Server-hosted `unblock` flow emits `epic-wedged` wakes for Hub-managed and standalone epic drains

`ServerUnblockSource` SHALL measure `hub_drains` per `hub_repo_id` via `drainstatus.Measure` and emit `WedgedEpics` on `ClientID = "hub:" + hub_repo_id` for wedged epics (delivering one deduplicated `epic-wedged` `SupervisorWake` per repo). `liveClient` SHALL also extract `WedgedEpics` from `DrainView.wedged` for standalone (`!dispatched`) Hub clients even with zero `outside` blockers, while ignoring worker (`dispatched`) local drains.

#### Scenario: Wedged Hub-managed epic drain wakes connected supervisors once per repo

- **WHEN** `lotan-server` hosts `[flows.unblock]` for a repository with a Hub-managed epic drain `E` whose only remaining children are blocked / `needs-human` (with zero outside blockers) and multiple workers are attached
- **THEN** `ServerUnblockSource.Clients` emits `WedgedEpics` for `E` under `ClientID = "hub:<hub_repo_id>"` alone, and `lotan-server` delivers one `SupervisorWake` with `flow: "unblock"`, `kind: "epic-wedged"`, `target: "E"`, and `dedup_key: "unblock|epic-wedged|hub:<hub_repo_id>|E"`

#### Scenario: Connected standalone client with wedged drain wakes via `DrainView`

- **WHEN** a standalone (`!dispatched`) Hub client pushes a `BoardView` whose unfinished drain `E` carries `wedged: true` and no outside blockers
- **THEN** `ServerUnblockSource.liveClient` populates `WedgedEpics` for `E` under that client's `ClientID`

### Requirement: Server-hosted `deploy` flow withholds `post-merge` deploy beads until `CloseoutPostMerge`

`ServerDeploySource` (`internal/hubsupervisor/deploy_adapter.go`) SHALL compute `selection.PostMergeSet` for every Hub-managed epic drain in `hub_drains` whose closeout is not in stage `CloseoutPostMerge` and SHALL report `Unblocked: false` for those unfinished deploy beads, preventing `DeployFlow` from publishing pending deploy approval cards or running `DeployRunner` before `epic/<id>` merges and enters `CloseoutPostMerge`.

#### Scenario: Hub `DeployFlow` withholds a `post-merge` deploy child until `CloseoutPostMerge`

- **WHEN** a Hub-managed epic drain `E` has not reached `CloseoutPostMerge` and contains an open `deploy` + `post-merge` child with no explicit `blocks` dependencies
- **THEN** `ServerDeploySource.Deploys` reports `Unblocked: false` and `DeployFlow` creates no pending deploy card and runs no deploy adapter until `E`'s closeout reaches `CloseoutPostMerge`

### Requirement: Server-hosted deterministic DevOps flow and migration v10 time-series store

`lotan-server` SHALL host the deterministic `devops` flow when `[flows.devops] enabled = true` (default `false`), backed by `hubstore` migration v10 (`hub_devops_runs`, `hub_devops_jobs`, `hub_devops_tests`, `hub_devops_regressions` on SQLite and Postgres with 90-day TTL and `DeleteRepo` cleanup) and `hub_flow_state`. It SHALL separate queue wait from run time, run E-Divisive + Welch's t-test CPD, SLO, and flake scoring, and gate wakes by bead caps, cooldowns, and guardrails.

#### Scenario: Confirmed CI latency regression emits an attributed wake while healthy ticks emit none

- **WHEN** `DevOpsFlow` polls GitHub Actions runs via pure-Go `hubforge` (using ETags and rate-limit guards) and detects a statistically significant commit-attributed execution-time regression (separate from queue spikes)
- **THEN** it persists the regression in `hub_devops_regressions` with `last_good_sha` and `first_bad_sha`, emits a bounded `ci-latency-regression` `SupervisorWake`, suppresses repeat wakes during cooldown, and survives server restarts
- **AND** when subsequent ticks observe healthy runs within SLO, zero `SupervisorWake`s are emitted

#### Scenario: Open velocity-bead cap and `never_unattended` guardrails bound self-healing

- **WHEN** a repository already holds `max_open_beads_per_repo` open `devops-velocity` beads or a detected regression matches a `never_unattended` token
- **THEN** `DevOpsFlow` suppresses excess auto-drain wakes past the cap and stamps `needs_human: true` on guardrailed wakes

### Requirement: Scoped DevOps telemetry ingestion and read-only query API

`lotan-server` SHALL expose `POST /api/v1/repos/{repoId}/devops/ingest` (4 MiB cap, `lotan.devops.report/v1`), authenticated by a constant-time per-repo scoped Bearer token (`secret_file` XOR `secret_env`) OR `RoleAdmin`/repo-scoped `RoleSupervisor` (`RoleWorker` returns `403`), audited as `devops.ingest`. It SHALL expose read-only `GET /api/v1/repos/{repoId}/devops/{summary,series,regressions}` (`501` when unwired; `200` with `hasData: false` when empty) and SSE `devops` events.

#### Scenario: Per-repo ingest token is strictly isolated and live-reloads through symlinks

- **WHEN** a caller sends `POST /api/v1/repos/{repoId}/devops/ingest` with that repo's symlinked `secret_file` token (including after atomic symlink rotation)
- **THEN** `lotan-server` persists the report, runs incremental SLO/flake evaluation, records an `ok` `devops.ingest` audit row, publishes a `devops` SSE event, and returns `200`
- **AND** presenting that same token to another repository's ingest route or to `GET /api/v1/repos/{repoId}/devops/summary` fails with HTTP `401`

### Requirement: Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence

With an active blanket grant and `deploy_hold` false, `DeployFlow.settle` SHALL approve pending cards (waiving `require_approval` and `dangerous` `blast_radius`, while preserving explicit rejections; never for a bead labelled `needs-spec` or `needs-human`, including the `needs-spec:<x>` and `needs-human:<x>` forms, and never for a bead carrying a `never_unattended` token, which stays pending for a person) and attest `decided_by: "blanket"` with grant provenance. Under an active grant, settlement checks bead labels only: the file-path guardrails (secrets, Terraform and `never_unattended` path tokens) do not apply, and the grant waives them. `DeployFlow` SHALL re-check the live grant and the label guardrail before it dispatches a card it settled under a grant on an earlier tick. While either check fails, it SHALL hold that card, spending no exec key, and dispatch it only once the grant is live and the labels clear, or after an ask approves it. `DeployRunner` and `handleDeploy` SHALL re-check the DB live before `hubdeploy.Executor.Execute` and SHALL treat a card the flow settled under a grant as blanket rather than a person's approval, so it runs only while the grant is live and the bead clears the label guardrail and is otherwise refused `approval-required`. `hubdeploy.Executor.Execute` SHALL unconditionally enforce `ErrDeployHold` first and audit `decidedBy: "blanket"` + `grantId`. A blanket grant authorizes deploys only: it SHALL NOT stand in for a person on a deploy bead labelled `needs-spec`, `needs-human` (including the `:<x>` forms) or a server or repository `never_unattended` token, SHALL NOT satisfy, decide or bypass a release pipeline (`release-plan-approve`, `release-promote`) or `release-pr-merge` card, and SHALL NOT run a hosted deploy while an admin holds the repository's release ownership (a supervisor's `POST /deploy` stays subject to release ownership whatever the grant; a store without a release-owner reader counts as held). A deploy naming no bead SHALL NOT run under a grant on any path (`handleDeploy`, `DeployRunner`, `hubdeploy.Executor`); it is decided as with no grant.

On `POST /api/v1/repos/{repoId}/deploy`, in `DeployRunner` and in `DeployFlow.settle` (one shared check, so no path deploys under a grant what another refuses) the grant SHALL bind to the deploy bead: on the route the bead the request names, in the hosted flow the card's bead at the card's commit. It SHALL apply only when that bead is open (`open` or `in_progress`), carries the `deploy` label, has no open blocking dependency, and the request names a commit, and SHALL NOT apply while another bead's non-withdrawn deploy card for the same adapter (or one recording none) and the same commit was rejected, or is for a bead that fails the label guardrail or cannot be read. A card a person approved does not hold the commit back (a person already chose that deploy); an ad-hoc card naming no bead counts only when rejected; a card recording no commit never matches. When the grant does not apply the deploy is decided as with no grant, and the audit's `blanketRefused` and the `409 approval-required` name the reason; a tracker or bead read failure refuses the grant, and an approval store that cannot be listed answers `500` without running the adapter. `DeployFlow.settle` SHALL NOT settle a card under the grant while this check fails (under `require_approval` the card stays pending for a person) and SHALL re-run it before it dispatches a card settled on an earlier tick; `DeployRunner` SHALL refuse a card settled under the grant while it fails (`approval-required`, audited `denied`, `deploy-failed`). Both `handleDeploy` and `DeployRunner` SHALL skip the grant's tracker reads when a person approved the deploy, and SHALL read `deploy_hold` and the grant last, after every tracker, approval-store and release-owner read and right before `hubdeploy.Executor.Execute`, so a hold or a revocation set while the tracker is slow is never missed; a hold seen on an earlier read of the same deploy SHALL keep it refused `deploy_hold` even when lifted before the last read, since the commit check skipped under that hold never ran; a grant that became active after its check was skipped does not apply.

A card the flow settled under a grant SHALL NOT be a dead end for a person: when it governs a deploy (cited by `approvalId` or found as the newest card), the newest non-withdrawn deploy card of the same target, adapter and commit created after it governs instead; while the settled card still governs and the deploy is refused `approval-required`, the route SHALL open one fresh pending card and name it in the `409`, so a retry citing the settled card names that same fresh card and, once a person approves it, the deploy runs. `DeployRunner` SHALL likewise defer a card the flow settled under a grant to such a newer card: while one exists, the runner SHALL NOT run the settled card, whatever the grant, and refuses it `approval-required` naming that card, so a person's rejection is never overridden and a pending or person-approved newer card is decided and run through the route, never deploying the same commit twice.

#### Scenario: `deploy_hold` overrides active blanket grant in `DeployFlow`, `DeployRunner`, and `handleDeploy`

- **WHEN** a repo has an active blanket grant AND `hub_release_train.deploy_hold = true`
- **THEN** `DeployFlow` does not auto-approve or emit `deploy-exec`, `POST /api/v1/repos/{repoId}/deploy` returns `409 deploy-hold`, and `DeployRunner.run` refuses with `ErrDeployHold` and audits `denied`

#### Scenario: Revocation between card settlement and execution fails closed

- **WHEN** `DeployFlow` settles a card under blanket auth, the operator immediately revokes the grant, and `DeployRunner.run` executes
- **THEN** `DeployRunner.run` observes no active blanket grant live, refuses with `ErrApprovalRequired`, audits `denied`, and raises `deploy-failed`

#### Scenario: A blanket grant never waives `never_unattended` or a release approval card

- **WHEN** a repo has an active blanket grant and a deploy targets a bead labelled with a `never_unattended` token, or cites a `release-pr-merge`, `release-plan-approve` or `release-promote` card
- **THEN** `DeployFlow` leaves the never_unattended bead's card pending, `POST /api/v1/repos/{repoId}/deploy` answers `409` (`approval-required` for the bead, `approval-mismatch` for the release card) without running the adapter, and the release card stays pending

#### Scenario: The route's grant binds to an open, unblocked deploy bead

- **WHEN** a repository has an active blanket grant, `deploy_hold` is false, and a supervisor's `POST /api/v1/repos/{repoId}/deploy` names a bead that is closed, lacks the `deploy` label, or has an open blocker
- **THEN** the route answers `409 approval-required` without running the adapter, and the `deploy.exec` audit's `blanketRefused` names the failed rule

#### Scenario: Another bead's guarded or rejected card holds the commit back

- **WHEN** under an active grant a deploy bead labelled `needs-human` has a deploy card for adapter A at commit C, or a person rejected another bead's deploy card for A at C, and a supervisor POSTs a deploy of A at C naming a different, clean deploy bead
- **THEN** the route answers `409 approval-required` without running the adapter and `blanketRefused` names that card
- **AND** the same clean bead at a commit no other card names runs under the grant, and a card a person approved at C does not hold C back

#### Scenario: The hosted deploy flow never settles or runs a commit another bead's rejected card holds back

- **WHEN** under an active grant a person rejected bead D's deploy card at commit C, and the server-hosted deploy flow handles a clean, drained deploy bead X whose card is at C
- **THEN** `DeployFlow.settle` leaves X's card pending for a person, and a card of X already settled under the grant is refused by `DeployRunner.run` (`deploy.exec` `denied` naming D's card) without running the adapter
- **AND** `DeployRunner.run` refuses the grant likewise when X is closed or another bead's pending card at C is for a guarded bead, but not for a card a person approved or one recording another adapter

#### Scenario: Hold and grant are read after the tracker reads

- **WHEN** a deploy runs under a grant and `deploy_hold` is set, or the grant is revoked, while the route or `DeployRunner` reads the bead from the tracker
- **THEN** the route answers `409` (`deploy-hold` or `approval-required`) and `DeployRunner.run` refuses (`ErrDeployHold` or `ErrApprovalRequired`) without running the adapter
- **AND** a deploy a person approved does no tracker read for the grant

#### Scenario: DeployRunner defers a settled card to a newer person's card

- **WHEN** a deploy card was settled under a blanket grant, a newer deploy card of the same bead, adapter and commit was opened and a person rejected, approved or has not yet decided it, and the grant is live when `DeployRunner.run` executes the settled card
- **THEN** `DeployRunner.run` does not run the adapter, audits `deploy.exec` `denied` naming the newer card, and raises `deploy-failed`

#### Scenario: A settled card whose grant ended opens one fresh card for a person

- **WHEN** a deploy card was settled under a blanket grant, the grant is revoked, and the supervisor POSTs the deploy, then retries citing the settled card's `approvalId`
- **THEN** the first POST answers `409 approval-required` naming a new pending card, the retry names that same card and opens no other
- **AND** after a person approves the new card, the next POST, citing the settled card or none, runs the adapter

### Requirement: Severity-tiered supervisor escalations with self-closing causes and answer memory

`lotan-server` SHALL count as "needs you" (`SupervisorInfo.needs_you_escalations`,
`SupervisorEscalation.needs_you`) only an open supervisor escalation that is
`needs_decision` and not answered, and is either a `sev1` alert (or has the
empty severity of an older runner) OR an owner-only decision
(`supervisorflows.IsOwnerDecisionKind`: worker questions, parked runs needing a
human, held blockers, or `owner-decision` action) whatever its severity — shown
once with the question's own text and removed when answered, while severity
stays for alerts — and only once the hub checked that its cause still holds or
`hubserver.EscalationCheckGrace` (15 s) passed since it appeared or worsened, so
the check never hides a needs-you escalation; when the grace or a late check
changes that state with no runtime push, the hub SHALL still publish
`ChangeSupervisors` and the stamped runtime state. Every other open escalation
that is not triaging, plus the recently closed ones, SHALL count only in the
neutral `digest_escalations`. A new or worsened needs-you candidate SHALL be
checked at once (`StaleReconciler.CheckOne`), and every escalation SHALL be
re-checked on the stale reconciler's one-minute tick, which stamps `checked_at`. An escalation
SHALL close by itself, with a reason, when its cause is gone: its bead closed,
its pull request merged or closed, its `workflow:<name>` cause's latest
default-branch run of that same workflow (no two workflows sharing the name)
passed and started after the escalation's `created_at`, or a hub flow run or
alert webhook batch reported its cause cleared (`StaleReconciler.PruneCleared`);
one whose repository and pull request a pending hub approval card already covers
SHALL be resolved as a duplicate. When the hub is not sure, it SHALL show the
card: a sev1 (or an escalation with the empty severity of an older runner)
SHALL NOT be closed because its alert only went quiet past the quiet window
(`supervisorflows.QuietCleared`), and neither a sev1 nor an owner-only decision
SHALL be closed because a pending approval card mentions its pull request, nor
parked for any open bead (one naming its pull request or closeout epic, or a
child of that epic); a quiet clear that leaves a sev1 open SHALL keep the
operator's answer to it. Level pruning SHALL keep
an escalation while the flow still emits its dedup key or any key merged into
it (`SupervisorEscalation.merged_keys`), and while it holds a key merged from
another flow, whose run alone can tell that condition is gone. A hub flow
run or alert webhook batch SHALL prune (level and cleared) before it routes
its wakes, so a wake about the subject of a card the run closes opens a new
card rather than merging into the closing one. One alert SHALL
be one card: a recorded escalation with the same `alert:` cause in the same
repository updates the open one ahead of a card about the same subject, never
changes another card's cause, and, like any merge into an open card, never
lowers its severity nor drops what it put at risk. A closeout Release Please PR's CI wait SHALL count from
the first sight of its current head, so a merge to the base that moves the
head is no stuck release. A parked escalation
whose state gets worse (`supervisorflows.Worse`) SHALL reopen `needs_decision`
with `what_changed`, as an answered one does. A legacy record loaded without a
severity carries no facts; one that is `needs_decision` and not a Renovate one
SHALL stay sev1 until a write classifies it again. `POST /api/v1/supervisors/{supervisorId}/escalations/{escalationId}/answer`
SHALL relay the operator's answer (`SupervisorEscalationAnswer`) under the same
authentication, scope and id validation as resolve and park, and the hub SHALL
run the chores flow over its bead trackers with its reset counters. A server
deploy that ran and failed, or failed its post-deploy check, SHALL raise
`deploy-failed` with `at_risk` production (sev1); one refused before it ran
SHALL name only the release (sev2). The server's Vault token needing a person
to sign in again (`reauth-required`) and a rollback that left no verified
runtime (`rollback-failed`) SHALL carry `at_risk` production and an impact
(sev1); a closeout `release-failed` for a failed release run, failed Release
Please PR CI, or CI hung past the 30-minute ceiling (`max(30m, wait)`) and a
`release-soak-freeze` SHALL carry `at_risk` release and `blocking` (sev1),
whereas a closeout `release-failed` for Release Please PR CI still in progress
or unknown past the wait window (within that ceiling) SHALL carry only `at_risk`
release without `blocking` (sev2, `triaging` on the hub path; only closeout's
in-progress Release Please CI wait triages, while other `release-failed` wakes
open untriaged). An alert wake naming a storage or backup
fault (a failing disk or its SMART errors or self-test, a degraded pool, scrub
errors, a stale or failed backup or backup verification, named families
`ProxmoxSmart*`, `Truenas`/`TrueNAS` pool/scrub/critical alerts, `PbsBackupStale`,
and `PbsVerifyFailed`, or `at_risk` `redundancy`/`data` tokens), judged on its
name, title, body and `at_risk` tokens and never its source or channel name,
SHALL carry `at_risk` redundancy and data (sev1) whatever severity word it
carries, a missing or unknown one included, so its actionable `new-alert` wake
opens a card; only alert wakes are promoted by storage/backup fault rules, and
that sev1 verdict and `at_risk` `redundancy`/`data` persist across
reclassification and updates. Parking a sev1 escalation SHALL require either a
future expiry within 72 hours (reopening as `needs_decision` with `what_changed`
`"park expired"` once elapsed) or an explicit operator acknowledgement (which
also permits parking without an expiry or beyond 72 hours); without either,
parking SHALL be refused (`ERROR_CODE_REFUSED` / HTTP `409`) leaving the
escalation untouched. `SupervisorEscalationPark` SHALL carry optional
`expires_at` and hub-derived `operator_ack` (set only by the hub from the
authenticated human principal's name when the HTTP park request sets
`acknowledge: true`; unknown fields such as a client-sent `operatorAck` and
malformed or non-future `expiresAt` values SHALL be rejected with `400`). With the defects flow hosted, a webhook alert
that is a sev1 SHALL still wake the supervisor with a sev1 alert wake, and its
resolve SHALL close that card.

#### Scenario: The 20 escalations of 2026-12-24 leave one sev1 waiting

- **WHEN** the hub replays the 2026-12-24 escalations: ten Renovate pull requests with pending `renovate-merge` cards, a failing disk alert, resolved and stopped alerts, a terraform drift whose next run passed, an open fix pull request, two non-urgent decisions and two answered reboot chores
- **THEN** the Renovate flow raises no escalation for a PR whose card is pending, and duplicates the supervisor records are resolved as `approval <id> pending`
- **AND** the resolved and stopped alerts and the passed drift close within one flow or reconcile tick and appear in `recently_closed` with a reason
- **AND** `needs_you_escalations` is exactly 1, the failing disk, with impact and recommendation, and the rest is digest

#### Scenario: An answered subject stays quiet until it gets worse

- **WHEN** the operator answers an escalation through the answer route and the same state is raised again
- **THEN** it stays answered and out of the needs-you count, and an overdue chore bead resurfaces exactly once
- **AND** when the state gets worse (a higher condition rank, or the same alert key firing at a higher alert severity) the escalation reopens `needs_decision` with `what_changed`, and counts as needs-you once the hub's check confirms it or the check grace passes, which the live `supervisors` event publishes

#### Scenario: Nothing serious goes silent

- **WHEN** a parked card's pool loses a second disk, a failing-disk or stale-backup alert arrives labelled `warning` or with no severity word, the alert behind a sev1 goes quiet for the quiet window, a pending approval card or an open fix bead names a sev1's pull request, a `workflow:<name>` sev1 has only a success from before it was created, the hub's Vault token needs a person, a release fails or its soak freezes the train, a release failure merges into an open release approval card, or an open child of a sev1's epic waits for a person
- **THEN** each of them is, or stays, an open sev1 `needs_decision` escalation that counts as needs-you
- **AND** the sev1 closes only when its alert resolves, its bead or pull request closes, or a later run of the same workflow passes

#### Scenario: In-progress Release Please CI waits at sev2 until failure or the 30-minute hang ceiling

- **WHEN** a closeout Release Please PR's CI is still running or unknown past `release_please_wait_minutes` but within `max(30m, wait)`
- **THEN** closeout emits a non-blocking `release-failed` wake carrying `at_risk` release without `blocking` (sev2), which seeds `triaging` on the hub path and does not count as needs-you
- **AND** if CI later fails or stays unfinished past `max(30m, wait)`, closeout emits a blocking `release-failed` wake with `at_risk` release and `blocking` (sev1) that upgrades the same PR subject to an open sev1 `needs_decision` escalation

#### Scenario: Answer route validates like resolve and park

- **WHEN** a caller posts to `.../escalations/{escalationId}/answer` with a blank or oversized text, or a malformed id
- **THEN** the hub answers `400` or `413` without relaying, a scoped token that does not cover the supervisor gets `403`, and a valid answer is relayed and answered `204`

#### Scenario: Parking a sev1 requires a future expiry or operator acknowledgement

- **WHEN** a caller attempts to park an open sev1 escalation without a future expiry (at most 72 hours when unacknowledged) or an operator acknowledgement, including through the Hub park route (`SupervisorEscalationPark`)
- **THEN** the park is refused (`ERROR_CODE_REFUSED` / HTTP `409`) and the escalation stays open as `needs_decision`
- **AND** parking a sev1 with a future expiry within 72 hours succeeds and reopens as `needs_decision` with `what_changed` `"park expired"` once the expiry passes, while parking with an explicit operator acknowledgement (or `acknowledge: true` on the Hub park route, which derives `operator_ack` from the authenticated human principal) succeeds without an expiry or beyond 72 hours until unparked

### Requirement: Durable incident ledger (migration v15) and subscriber-based DefectsFlow integration

`lotan-server` SHALL persist proactive patrol checks, reactive webhook/poll incidents, incident timelines, remediation action attempts, and outbound notification records in dialect-neutral SQLite and Postgres tables (`hub_incidents`, `hub_incident_events`, `hub_incident_checks`, `hub_incident_actions`, `hub_notification_log`) keyed by `UNIQUE (hub_repo_id, fingerprint)`. `AlertsFlow` SHALL remain the canonical owner of `IngestAlertWebhook` and patrol check results even when `flows.defects` is enabled; `DefectsFlow` SHALL receive normalized alert and incident updates through an `IncidentSubscriber` hook rather than bypassing `AlertsFlow`. Incident state, pending approval cards, and held quiet-hours notifications SHALL survive `lotan-server` restarts without creating duplicate incidents, duplicate approval cards, or blind re-execution of expired in-flight actions.

#### Scenario: Migration v15 persists incidents, events, checks, actions, and notifications on SQLite and Postgres

- **WHEN** `lotan-server` runs migration `v15` against SQLite or Postgres and processes a failing check followed by recovery and repository deletion
- **THEN** `hub_incidents`, `hub_incident_events`, `hub_incident_checks`, `hub_incident_actions`, and `hub_notification_log` record the full lifecycle, enforce `UNIQUE (hub_repo_id, fingerprint)`, prune expired rows via `PruneIncidents` while retaining latest check streaks, and delete cleanly on `DeleteRepo`

#### Scenario: Webhook alerts flow through AlertsFlow incident ledger and notify DefectsFlow without hijacking

- **WHEN** both `flows.alerts` and `flows.defects` are enabled for a repository and a firing alert arrives at `POST /api/v1/alerts/webhook/{source}`
- **THEN** `AlertsFlow` records the canonical `hub_incidents` row and notifies `DefectsFlow` via `IncidentSubscriber` for regression correlation without bypassing `AlertsFlow` or filing duplicate beads

#### Scenario: Incident state, pending approvals, and held notifications survive server restart idempotently

- **WHEN** `lotan-server` restarts while an incident is `awaiting_approval`, a `hub_incident_actions` row is past its deadline, and a notification is `held_quiet`
- **THEN** the reopened server preserves the single incident and pending approval card without duplication, reconciles the expired action to `aborted` without blind retry, and flushes the held notification once `hold_until` passes

### Requirement: Push-based beadless WatchJob dispatch over HubService.Connect

`HubService.Register` and `HubService.Connect` SHALL accept additive `WatchRunnerCapabilities`, `WatchRunnerCapacity`, `WatchJob`, `WatchJobAck`, `WatchJobResult`, and `AbortWatchJob` messages so `lotan-server` dispatches beadless probe, log-query, metric-query, silence-check, and Tier 1 remediation jobs to connected runners without opening new internal network egress or Kubernetes RBAC on `lotan-server`. A client registering with `mode = "watcher-runner"` SHALL authenticate with a `RoleWorker` token, SHALL be repo-scoped fail-closed, SHALL never be enrolled in `hubdispatch.Dispatcher` for bead leases, and SHALL execute tag- and plugin-matched `WatchJob`s. A `mode = "worker"` client advertising `watch_capabilities` SHALL handle both bead leases and `WatchJob`s concurrently.

#### Scenario: Dedicated watcher-runner registers with RoleWorker token and executes WatchJobs without receiving bead leases

- **WHEN** a `lotan watcher runner` client authenticates with a repo-scoped `RoleWorker` token, registers `mode = "watcher-runner"` with plugins and tags, and a drained bead exists in the same repository
- **THEN** `lotan-server` dispatches matching `WatchJob` frames over `HubService.Connect`, records scrubbed `WatchJobResult` outcomes, and never dispatches a `DispatchLease` bead to that runner

#### Scenario: Repo-scoped watcher-runner token is refused for foreign repositories and denied Hub HTTP admin APIs

- **WHEN** a `watcher-runner` holding a token scoped to repository A attempts to register for repository B or invoke `POST /api/v1/approvals/{approvalId}/decide`
- **THEN** `lotan-server` rejects the registration and returns HTTP `403` on the approval route with a `denied` audit entry

#### Scenario: Watch-capable LAN worker runs both bead leases and tag-matched WatchJobs concurrently

- **WHEN** a `mode = "worker"` client advertises both build capabilities and `watch_capabilities`
- **THEN** `lotan-server` routes build bead leases through `hubdispatch.Dispatcher` and tag-matched `WatchJob`s through `WatchDispatcher` over the same authenticated `Connect` stream without blocking heartbeats

### Requirement: Three-tier incident autonomy with approval-gated Tier 1 remediation by default

`flows.alerts` SHALL enforce a three-tier autonomy ladder: Tier 0 (observe and diagnose via pluggable probe, log-query, and metric-query providers), Tier 1 (bounded idempotent runtime remediations declared strictly in trusted operator config with `PreCheck`, `Execute`, `PostVerify`, exponential backoff cooldown, rolling attempt-window cap, and circuit breaker), and Tier 2 (deduplicated bead filing and operator escalation). Tier 1 playbooks SHALL default to `require_approval = true`, creating a `hub_approvals` decision card (`kind = "incident-remediate"`) and pushing an `approval_pending` notification rather than executing immediately; `RoleAdmin` approval (with OIDC step-up when browser-authenticated) SHALL dispatch the Tier 1 `WatchJob`, while `RoleSupervisor` and `RoleWorker` SHALL be refused HTTP `403`. Only an explicit `require_approval = false` in trusted server config SHALL permit unattended Tier 1 execution. Rejected approvals, failed `PreCheck`/`PostVerify`, or open circuit breakers SHALL escalate to Tier 2. Every Tier 1 parameter SHALL be validated against a typed `ParamSchema` allowlist rejecting shell metacharacters on both hub and runner.

#### Scenario: Eligible Tier 1 playbook opens an incident-remediate approval card by default and dispatches only after RoleAdmin approval

- **WHEN** a failing check linked to a Tier 1 playbook (with default `require_approval = true`) opens an incident
- **THEN** `lotan-server` sets the incident to `awaiting_approval`, creates one `hub_approvals` card with `kind = "incident-remediate"`, sends an `approval_pending` notification, refuses `RoleSupervisor` and `RoleWorker` approval attempts with HTTP `403`, and dispatches `WatchJob(kind="remediate")` only after `RoleAdmin` approves
- **AND** when `PreCheck`, `Execute`, and `PostVerify` succeed on the runner, `lotan-server` marks the incident `resolved` and records `hub_incident_actions` and `hub_action_audit` rows

#### Scenario: Explicitly opted-in Tier 1 playbook with require_approval=false executes PreCheck, Execute, and PostVerify unattended

- **WHEN** a Tier 1 playbook explicitly sets `require_approval = false` in trusted `--supervisor-config` and is neither silenced, in cooldown, nor circuit-open
- **THEN** `lotan-server` dispatches `WatchJob(kind="remediate")` directly, runs `PreCheck`, `Execute`, and `PostVerify`, and resolves the incident on success

#### Scenario: Failed Tier 1 remediation or tripped circuit breaker escalates to a deduplicated Tier 2 bead and operator notification

- **WHEN** a Tier 1 remediation fails `PostVerify` or exceeds `max_attempts_per_window`
- **THEN** `lotan-server` opens the circuit breaker for `circuit_breaker_duration`, blocks further Tier 1 dispatches, escalates to Tier 2 by filing or updating a single deduplicated bead with forensic evidence, and sends an `incident_escalated` notification

#### Scenario: Rejected Tier 1 approval card escalates to Tier 2 without executing the playbook

- **WHEN** an operator or admin rejects a pending `incident-remediate` approval card
- **THEN** `lotan-server` dispatches zero remediation `WatchJob`s, records `status = "rejected"` in `hub_incident_actions`, and escalates the incident to Tier 2

#### Scenario: Unlisted or malformed Tier 1 parameters are rejected fail-closed on both hub and runner

- **WHEN** a remediation request contains an unlisted parameter key, regex mismatch, or shell metacharacter
- **THEN** validation fails closed before approval card creation on the hub and before plugin execution on the runner, recording a failed/denied audit event

### Requirement: Pluggable maintenance silence suppression and quiet-hours notification holding

Before opening patrol incidents, dispatching Tier 1 remediations, or sending alerts, `flows.alerts` SHALL consult the configured `SilencePlugin` (such as an Alertmanager silences provider matching operator maintenance tags). Active maintenance silences SHALL record checks as `suppressed` and emit zero remediations or alerts. During configured quiet hours, `flows.alerts` SHALL continue Tier 0 observation/diagnosis and Tier 1 evaluation while holding non-`sev1` outbound notifications in `hub_notification_log` with `status = "held_quiet"` until the quiet window ends; `sev1` notifications SHALL bypass quiet hours and page immediately.

#### Scenario: Active maintenance silence suppresses patrol incidents, Tier 1 remediations, and outbound alerts

- **WHEN** a configured `SilencePlugin` reports an active maintenance silence matching a failing check's labels or tag prefix
- **THEN** `lotan-server` records `hub_incident_checks.status = "suppressed"` with `suppressed_by`, opens no new incident or approval card, dispatches no remediation, and sends no outbound notification

#### Scenario: Quiet hours run Tier 0 and Tier 1 evaluation while holding non-sev1 notifications until morning and paging sev1 immediately

- **WHEN** a `sev3` incident and a `sev1` incident occur during configured quiet hours
- **THEN** Tier 0 checks and Tier 1 evaluation execute for both, the `sev1` notification is delivered immediately, the `sev3` notification is stored with `status = "held_quiet"` and `hold_until` equal to quiet-window end, and the held notification flushes once quiet hours conclude

### Requirement: Reusable server-side NotifierPlugin plane with SSRF protection

`lotan-server` SHALL provide a pluggable outbound `NotifierPlugin` plane (compiled-in `discord`, `slack`, `webhook`, plus generic `external-http`) backed by `hub_notification_log` for deduplication, retry tracking, and quiet-hours holding. `NotifierHub` SHALL deliver incident lifecycle notifications (`incident_opened`, `incident_escalated`, `incident_resolved`), pending approval notifications (`approval_pending`), and thin-supervisor `needs_decision` escalations (`escalation_needs_decision`, deduplicated per `dedup_key` and priority-ordered). Server-side notifier HTTP clients SHALL enforce a dial-time SSRF guard refusing private RFC1918, loopback, link-local, CGNAT, and multicast addresses fail-closed.

#### Scenario: Outbound notifiers deliver incident escalations, needs-decision escalations, and pending approval cards over public HTTPS

- **WHEN** an incident escalates, a `hub_approvals` card is created, or a new `needs_decision` escalation is recorded
- **THEN** `NotifierHub` delivers exactly one deduplicated notification per configured matching notifier within `repeat_interval` and records `status = "sent"` in `hub_notification_log`

#### Scenario: Server-side notifier refuses private, loopback, and link-local destinations fail-closed

- **WHEN** a server-side `NotifierPlugin` targets an endpoint resolving to loopback, RFC1918, link-local, or CGNAT address space
- **THEN** the dial guard refuses the connection fail-closed, records `status = "failed"` in `hub_notification_log`, and performs zero network I/O to the private host

### Requirement: Blast-radius correlation, automatic recent-change correlation, postmortem toil loop, and watcher self-monitoring

`flows.alerts` SHALL support four SRE intelligence controls: (1) declarative `[watcher.topology]` service dependency correlation linking downstream child incidents to an active root incident via `parent_incident_id` (including retroactive adoption within `storm_window`) and suppressing duplicate child approval cards, beads, and outbound alerts while the root remains open; (2) automatic Tier 0 recent-change correlation combining hub-native deploy/PR history and pluggable `ChangeProvider` `WatchJob`s (`change_query`) over `change_lookback` into `evidence_json.recent_changes`; (3) `[watcher.postmortem]` learning triggers that file or update one deduplicated preventative engineering bead (`postmortem_bead_id`) and emit `postmortem_due` when a root incident resolves with severity in `on_severities` or reaches `recurrence_threshold` within `recurrence_window`; and (4) `[watcher.self_monitor]` hub-side meta-monitoring opening a `source_kind = "self"` `sev1` incident when required watcher runners are offline past `runner_offline_after` (or `sev2` when an enabled check is stale past `check_stale_multiplier * interval`) and auto-resolving on recovery.

#### Scenario: Root service outage suppresses downstream child storm under parent_incident_id

- **WHEN** a root service configured in `[watcher.topology]` opens an incident and two dependent child services fail within `storm_window`
- **THEN** the child incidents record `parent_incident_id` pointing to the root incident and emit zero duplicate approval cards, Tier 2 beads, or outbound notifications while the root remains open

#### Scenario: New root incident automatically attaches correlated recent changes from hub and ChangeProvider

- **WHEN** a new root incident opens and a recent deploy, merged PR, or `ChangeProvider` rotation/reconcile occurred within `change_lookback`
- **THEN** `lotan-server` persists those scrubbed change entries in `evidence_json.recent_changes`, logs a `change_correlated` event, and includes them in notifications and approval cards

#### Scenario: Resolved sev1 or recurring incident triggers one deduplicated postmortem toil-reduction bead

- **WHEN** a root `sev1` incident resolves (or a recurring incident hits `recurrence_threshold` within `recurrence_window`)
- **THEN** `lotan-server` records `postmortem_requested`, files or updates a single deduplicated preventative engineering bead in `postmortem_bead_id`, and emits a `postmortem_due` notification

#### Scenario: Offline watcher runners open a hub-side sev1 self-incident and auto-resolve on reconnect

- **WHEN** all runners matching an enabled check's `runner_tags` remain disconnected beyond `runner_offline_after`
- **THEN** `lotan-server` opens a `source_kind = "self"` `sev1` incident that bypasses quiet hours to page via `NotifierHub`, and automatically resolves it once a matching runner reconnects

### Requirement: Authenticated incident, check, and watcher-runner HTTP/SSE APIs

`lotan-server` SHALL expose repo-scoped HTTP APIs and SSE `ChangeIncidents` updates for inspecting and managing incidents, patrol checks, and connected watcher runners: `GET /api/v1/repos/{repoId}/incidents`, `GET /api/v1/repos/{repoId}/incidents/{incidentId}`, `GET /api/v1/repos/{repoId}/watcher/checks`, `GET /api/v1/watcher/runners`, `POST /api/v1/repos/{repoId}/incidents/{incidentId}/resolve`, `POST /api/v1/repos/{repoId}/incidents/{incidentId}/suppress`, `POST /api/v1/repos/{repoId}/watcher/run-check`, and `POST /api/v1/repos/{repoId}/incidents/{incidentId}/remediate`. Read routes SHALL admit `viewer`, `operator`, `admin`, and repo-scoped `RoleSupervisor`; resolve, suppress, and on-demand check triggers SHALL admit `operator`, `admin`, and repo-scoped `RoleSupervisor` with audit rows; manual remediation triggers SHALL be strictly `RoleAdmin`-only (with OIDC step-up) and audited.

#### Scenario: Viewers and repo-scoped supervisors read incidents, checks, and runners while operators resolve/suppress/trigger and only admins invoke manual remediation

- **WHEN** requests hit the incident and watcher routes across `viewer`, `operator`, `admin`, `RoleSupervisor`, and `RoleWorker` credentials
- **THEN** `RoleWorker` is refused HTTP `403` on all routes, `viewer` reads only and receives HTTP `403` on mutations, `operator` and scoped `RoleSupervisor` may resolve/suppress/trigger checks and receive HTTP `403` on manual `remediate`, and `RoleAdmin` succeeds across all routes with `hub_action_audit` entries written
