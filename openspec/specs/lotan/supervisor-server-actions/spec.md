# lotan/supervisor-server-actions Specification

## Purpose

Define the server-hosted deterministic supervisor action plane in `lotan-server`,
its authentication and audit boundaries, release-train capability gating,
host-targeted worker dispatch, Vault per-lease token brokering, and the thin
laptop supervisor CLI/runtime contract.

## Requirements

### Requirement: Dedicated `RoleSupervisor` authentication and durable action audit

`lotan-server` SHALL support a `supervisor` token role (`RoleSupervisor`),
distinct from `admin` and `worker`. Every mutating supervisor or server action
SHALL record an immutable audit entry in `hub_action_audit` containing timestamp,
actor role/name/token ID, repository, action, target, outcome (`ok`, `denied`,
`failed`), and reason.

#### Scenario: Supervisor token accesses allowed action but is denied admin-only routes

- **WHEN** a caller presents a `RoleSupervisor` token scoped to `org/repo`
- **THEN** `SupervisorConnect` and repo-scoped supervisor action endpoints for `org/repo` succeed
- **AND** requests to `/api/v1/tokens*`, another repository, or `POST /api/v1/repos/{repoId}/release-train/open` fail with HTTP `403` and emit a `denied` audit row

#### Scenario: Worker token cannot invoke supervisor actions

- **WHEN** a caller presents a `RoleWorker` token to any `/api/v1/supervisors/*`, `/api/v1/approvals*`, `/api/v1/audit`, or `/api/v1/repos/*/beads` endpoint
- **THEN** `lotan-server` refuses the request with HTTP `403`

### Requirement: Server-enforced approvals, holds, and untrusted-repo isolation

`lotan-server` SHALL persist pending and resolved approvals in `hub_approvals`
and enforce approval requirements, `deploy_hold`, and `release_hold` server-side.
`lotan-server` MUST NOT execute scripts, git hooks, or deploy commands originating
from a repository checkout or PR branch; OpenSpec archiving and blast-radius
evaluation SHALL execute Go-native, and deploy adapters SHALL load exclusively
from trusted server configuration.

#### Scenario: Unapproved or held deploy is refused server-side

- **WHEN** `POST /api/v1/repos/{repoId}/deploy` is called while `deploy_hold` is active or without an `approved` record in `hub_approvals` for an approval-required adapter
- **THEN** `lotan-server` refuses execution with HTTP `409`, runs no adapter command, and records a `denied` audit entry

#### Scenario: Server archive ignores repository git hooks and branch scripts

- **WHEN** `lotan-server` archives an OpenSpec change during closeout
- **THEN** it executes Go-native archive logic with `core.hooksPath=/dev/null` and never executes `.lotan/scripts/openspec_archive.py` from the branch

### Requirement: Release-train capability gate and PR classification

New repos SHALL default to `patch-only`, preserving existing `accepting-capabilities` rows on upgrade. On a newer `.0` tag, `ReleaseTrainWatcher` SHALL silently return a repo to `patch-only` (recording `last_major_tag`, audit, and SSE) without approval cards or wakes. Patch/Minor Release Please PRs SHALL auto-merge unless `release_hold` is set; Major (`X.0.0`) PRs SHALL require human merge. A capability PR named in an approved release plan with release control enabled SHALL be mergeable in `patch-only`, and approving that plan SHALL NOT open `accepting-capabilities`. Admin `override` merges SHALL require green CI, `MERGEABLE` (not `DIRTY`/`BLOCKED`; `BEHIND` allowed), matching `headSha`, and no `release_hold`. A hold set by a failed soak SHALL admit only the fix and release PRs of the run that caused it.

#### Scenario: Capability PR is held during `patch-only` window

- **WHEN** a repository is in `patch-only` mode after `v0.14.0` and a merge is requested for a PR titled `feat(hub): add widget` or an untyped title `update widget`
- **THEN** `lotan-server` refuses the merge with HTTP `409` citing `patch-only` mode

#### Scenario: Patch-safe PR merges during `patch-only` window

- **WHEN** a repository is in `patch-only` mode and a merge is requested for a green PR titled `fix(hub): handle nil lease` with matching head SHA
- **THEN** `lotan-server` merges the PR using `--match-head-commit` and records an `ok` audit entry

#### Scenario: Human opens capability window

- **WHEN** an operator with `RoleAdmin` calls `POST /api/v1/repos/{repoId}/release-train/open` (or resolves any legacy `release-train` card)
- **THEN** the repository transitions to `accepting-capabilities` and pending capability PRs become eligible to merge

#### Scenario: New repository defaults to `patch-only` and `.0` release returns silently without approval cards

- **WHEN** a repository has no `hub_release_train` row
- **THEN** `lotan-server` treats it as `patch-only`
- **AND** when a repository in `accepting-capabilities` publishes a newer `.0` tag (such as `v0.15.0`), `ReleaseTrainWatcher` returns it to `patch-only`, records `last_major_tag` and a `release_train.auto_close` audit row, publishes SSE `release-train`, and creates zero `hub_approvals` cards and zero wakes

#### Scenario: Patch and Minor Release Please PRs auto-merge while Major requires explicit human merge

- **WHEN** a repository is in `patch-only` mode without `release_hold` and receives automated merges for Release Please PRs `0.14.1` (patch), `0.14.0` (minor), and `1.0.0` (major)
- **THEN** `0.14.1` and `0.14.0` are permitted to merge while `1.0.0` is refused with HTTP `409` citing `major_release_requires_human`
- **AND** even after entering `accepting-capabilities`, an automated merge of `1.0.0` is still refused with HTTP `409`

#### Scenario: Human direct merge override lands one held PR while keeping `patch-only`

- **WHEN** an admin (`RoleAdmin`) posts `POST /api/v1/repos/{repoId}/prs/{number}/merge` with `override: true` and matching `headSha` for a held `feat:` PR or Major Release Please PR
- **THEN** `lotan-server` refuses with HTTP `409` while CI is pending/failing, the PR is a draft, the branch is conflicting (`CONFLICTING`/`DIRTY`) or `BLOCKED`, or `release_hold` is active
- **AND** when CI is `SUCCESS`, the branch is `MERGEABLE` (`CLEAN` or `BEHIND`), and `release_hold` is false, it merges the PR, records `override: true` in audit, and leaves the repository in `patch-only`
- **AND** a `RoleSupervisor` sending `override: true` is refused with HTTP `403` and a `denied` audit row

#### Scenario: A planned capability PR merges while the train stays closed

- **WHEN** an approved plan names a green `feat:` PR in a `patch-only` repository with release control enabled
- **THEN** the hub merges it without `override`, the repository stays in `patch-only` and another `feat:` PR is still refused

### Requirement: Host-targeted dispatch and atomic create-target-drain

`hubdispatch` SHALL support explicit `host:<hostname>` bead labels alongside
`worker-tag:<tag>`, matching connected workers case-insensitively by registered
hostname. `POST /api/v1/repos/{repoId}/beads` SHALL atomically create the bead
in Dolt SQL with requested targeting labels and dependencies, optionally admit
it to `hub_drains`, and wake the dispatcher.

#### Scenario: Bead targeted to a specific host routes only to that host

- **WHEN** a bead is created via `POST /api/v1/repos/{repoId}/beads` with `target_host: "worker-a"` and `drain: true`
- **THEN** the bead is committed in Dolt with label `host:worker-a`, added to `hub_drains`, and dispatched exclusively to a worker registered with host `worker-a`

### Requirement: Remote `ResetBranch` relay with server-side reset counters

`HubService.Connect` SHALL support an additive `ResetBranch` request/reply pair.
`lotan-server` SHALL enforce per-branch reset caps persisted in
`hub_reset_counters` and escalate to the supervisor when the cap is exhausted.

#### Scenario: Branch reset succeeds once and escalates on cap exhaustion

- **WHEN** `unblock` or `POST /api/v1/clients/{clientId}/reset-branch` resets a wedged branch within its cap
- **THEN** the worker resets the branch and returns `reset: true` with the new `head_sha`, and `hub_reset_counters` increments
- **AND** a subsequent reset attempt exceeding the cap is refused without relaying to the worker

### Requirement: Vault self-renewal and per-lease worker token brokering

`lotan-server` SHALL renew its own Vault token on a background schedule and
SHALL mint a short-lived, non-renewable, policy-scoped Vault token for each
dispatched lease whose repository/workflow configures a worker Vault policy.
`lotan-server` SHALL persist only the Vault token accessor in `hub_vault_leases`,
deliver the token over the authenticated `Connect` stream in `DispatchLease`,
and revoke the accessor on `LeaseReport`, `AbortLease`, refusal, or expiry.

#### Scenario: Worker receives ephemeral lease Vault token and server revokes on completion

- **WHEN** `hubdispatch` leases a bead for a policy-configured repo to a worker
- **THEN** `DispatchLease.vault_token` carries the minted token, `hub_vault_leases` stores only its accessor, and the worker injects it into the run environment without writing it to the run journal
- **AND** when the worker sends `LeaseReport` (or the lease expires/aborts), `lotan-server` revokes the accessor in Vault and marks `revoked_at`

### Requirement: Thin laptop supervisor cutover and server-backed CLI

When configured against `lotan-server`, `lotan supervisor run` SHALL operate as
a thin LLM brain and UI/attach shell without running local deterministic flow
loops (other than optional per-worker `host_hygiene`) and without requiring local
git checkouts, `bd`, `gh`, `vault`, or SSH. All supervisor operational actions
SHALL be exposed as server-backed `lotan supervisor` CLI subcommands.

#### Scenario: Thin supervisor operates without local tools or checkouts

- **WHEN** `lotan supervisor run` starts on a host with no local git repo, `bd`, `gh`, or `~/.vault-token`
- **THEN** it connects to `lotan-server` via `SupervisorConnect`, receives `SupervisorWake` exceptions from server-hosted flows, and executes actions via server-backed `lotan supervisor ...` CLI subcommands

### Requirement: Pure-Go GitHub REST client and explicit forge activation in `lotan-server`

`lotan-server` SHALL serve pull-request and release-train API calls via a pure-Go GitHub REST client keyed by `owner/repo` without executing `gh` or cloning bare git mirrors. Forge credentials SHALL activate only via explicit `[forge]` config or `--forge-*` flags (GitHub App, `token_file`, or `token_env`). Invalid or conflicting config SHALL exit `2`; absent config SHALL answer `503`.

#### Scenario: GitHub App mode mints and caches a repo-scoped installation token without cloning mirrors

- **WHEN** `lotan-server serve` is configured with `[forge]` GitHub App credentials and a `repositories` allowlist and receives `GET /api/v1/repos/{repoId}/prs`
- **THEN** it reads `private_key_file` via symlink-friendly open, mints an installation token scoped to the normalized bare repository names, caches it until five minutes before expiry, and answers `200` without invoking `gh` or creating a bare mirror in `--workspace-dir`

#### Scenario: Absent forge configuration keeps PR and closeout routes disabled

- **WHEN** `lotan-server serve` starts without `[forge]` or `--forge-*` flags (even with `--supervisor-config` enabling `[vault]` or `[deploy]`)
- **THEN** `GET /api/v1/repos/{repoId}/prs`, `POST /api/v1/repos/{repoId}/prs/{number}/merge`, and `POST /api/v1/repos/{repoId}/prs/{number}/closeout` respond `503 unavailable`

#### Scenario: Conflicting or malformed forge configuration fails closed at startup

- **WHEN** `lotan-server serve` is given both `[forge]` in `--supervisor-config` and `--forge-token-file` (or mixes `app_id` with `token_file`)
- **THEN** `lotan-server` refuses to start and exits with code `2`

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

### Requirement: Mirror HTTPS remote normalization and shell-free ephemeral git auth

`hubcloseout.Mirrors` SHALL normalize SSH and empty `git_remote_url` values to `https://<host>/<owner>/<repo>.git` using the repository's `owner/repo` and forge host. When forge auth is active, git commands SHALL receive origin-scoped Basic auth solely via `GIT_CONFIG_*` environment variables, with no shell, no `.git/config` credential writes, and all secrets scrubbed from errors and logs.

#### Scenario: SSH remote normalizes to HTTPS and authenticates without a shell or config write

- **WHEN** a repository registered with an SSH `git_remote_url` is fetched or pushed through `Mirrors` with an active forge token source
- **THEN** git targets the normalized HTTPS URL with `http.<origin>.extraHeader` passed only via `GIT_CONFIG_*` environment variables, `.git/config` contains no token, and any failing git error redacts the token and base64 credential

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

### Requirement: Server-enforced epic acceptance merge gate on pull-request merge and closeout

`lotan-server` (`POST /api/v1/repos/{repoId}/prs/{number}/merge`, `hubcloseout.CheckMerge`, and server-hosted `CloseoutFlow`) SHALL refuse to merge any `epic/<id>` integration pull request whose epic carries `openspec_change` and resolves `[acceptance] mode == "required"` unless the epic bead's `metadata.acceptance_json` records a `passed` verdict or `RoleAdmin` waiver matching the exact `headSha` of the pull request. Refusals SHALL occur before any forge merge call, answer HTTP `409 Conflict` with error code `"acceptance-blocked"` and a stable reason (`acceptance_missing`, `acceptance_running`, `acceptance_remediating`, `acceptance_stale`, or `acceptance_escalated`), and record a `denied` row in `hub_action_audit`.

#### Scenario: Epic PR merge without `head_sha` acceptance pass or waiver is refused `409`

- **WHEN** an authorized caller posts `POST /api/v1/repos/{repoId}/prs/{number}/merge` for an `epic/<id>` PR whose epic has `openspec_change` and no `acceptance_json` pass or waiver for `headSha`
- **THEN** `lotan-server` refuses the merge with HTTP `409` (`error: "acceptance-blocked"`), executes zero forge merge calls, and writes a `denied` `pr.merge` entry to `hub_action_audit`

### Requirement: `RoleAdmin`-only audited epic acceptance waiver endpoint

`lotan-server` SHALL expose `POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive` accepting `{"headSha": "<40-hex>", "reason": "<non-empty>"}` (disallowing unknown fields). The route SHALL be restricted exclusively to `RoleAdmin` tokens; `RoleSupervisor` and `RoleWorker` tokens SHALL be refused with HTTP `403` and a `denied` audit row. On success, `lotan-server` SHALL merge the `head_sha`-pinned waiver into the epic bead's `metadata.acceptance_json` in Dolt without clobbering sibling keys, append an `ok` `epic.acceptance.waive` row in `hub_action_audit`, and return HTTP `200` with the updated acceptance state.

#### Scenario: `RoleSupervisor` is denied waiver while `RoleAdmin` waives exact `head_sha`

- **WHEN** a `RoleSupervisor` token posts `POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive`
- **THEN** `lotan-server` refuses with HTTP `403` and records a `denied` audit entry
- **AND** when a `RoleAdmin` token posts a valid `headSha` and `reason`, `lotan-server` persists the waiver in `metadata.acceptance_json`, records an `ok` `epic.acceptance.waive` audit row, and a subsequent `POST /api/v1/repos/{repoId}/prs/{number}/merge` at that exact `headSha` passes the acceptance gate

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

### Requirement: Renovate merge approvals and server-side execution

`sensitivePath` (shared by `RenovateFlow` and `DeployFlow` via `guardrailHit`) SHALL match dedicated `secret` or `secrets` path segments or secret-material basenames (containing `secret`, `.sops.`, or ending in `.sops`, `.pem`, or `.key`), and MUST NOT treat arbitrary component directory names containing `"secret"` (such as `vault-secrets-operator/values.yaml`) as secrets paths. `RenovateFlow` SHALL file `renovate-fix` beads with `gate:ready-pr` and explicit instructions not to merge; `POST /api/v1/repos/{repoId}/beads` SHALL automatically add `gate:ready-pr` when `renovate-fix` is present without a `gate:*` label and refuse `gate:merged-pr` on `renovate-fix` beads; workers, `CloseoutFlow`, and non-override `POST /api/v1/repos/{repoId}/prs/{number}/merge` calls naming a `renovate-fix` bead MUST NOT merge the Renovate PR. Under `auto_merge_majors = true`, a major Renovate update MAY auto-merge only when the repository does not deploy on merge (neither `continuous-gitops`, `staged-monorepo`, deploy-enabled/adapter-configured via global or per-repo config, nor a `release_control.rollout_repo` target), every changed file is a recognised library-dependency manifest/lockfile (or toolchain version / `.github/workflows/*` file), and no stateful/live component token matches; any other major update (including unavailable or unreadable changed files) SHALL require a human `renovate-merge` approval card, and non-admin direct merges of those PRs SHALL be refused with `409 major-approval-required`. When `RenovateFlow` blocks a PR on `renovate-guardrail` or a green PR on `renovate-major-approval` and `RenovateApprovals` is wired, it SHALL ensure a deterministic `renovate-merge` approval card in `hub_approvals` pinned to repository, PR number, `head_sha`, `merge_method`, and gate, and SHALL withdraw pending `renovate-merge` cards when a PR closes, merges, or moves to a new head SHA without reopening decided cards for the same SHA. Renovate merges (both `RenovateFlow` auto-merges and approved `renovate-merge` card executions) SHALL be held while `release_hold`, `deploy_hold`, an active deploy soak, or any non-terminal post-merge release run (`rolling_out`, `soaking`, `updating_fleet`, `rolling_back`, `needs_human`, `fixing`, `retrying`) affecting the repository (including upstream runs targeting the repository as their rollout repository) is active, failing closed when that state is unreadable. When a human (`RoleAdmin`) approves a `renovate-merge` card via `POST /api/v1/approvals/{approvalId}/decide`, `lotan-server` SHALL validate all merge preconditions (forge availability, payload/card match, open PR, matching `head_sha`, merge readiness, `release_hold`, `deploy_hold`, active deploy soaks, and non-terminal post-merge release runs) before resolving the card so any refusal leaves the card `pending` and retryable, then resolve the card and execute `PullRequests.MergePR` pinned to the approved `head_sha` and `merge_method`, auditing both `approval.decide` and `pr.merge` in `hub_action_audit`; rejecting a `renovate-merge` card SHALL skip merge execution.

#### Scenario: Component path containing `secret` substring is not blocked by secrets guardrail

- **WHEN** `RenovateFlow` evaluates a green minor Renovate PR touching `infra/instances/infra/vault-secrets-operator/values.yaml`
- **THEN** it does not trigger `renovate-guardrail` and merges the PR normally
- **AND** a PR touching `deploy/secrets/prod.env` or `infra/app/values.sops.yaml` still triggers `renovate-guardrail`

#### Scenario: Operator approval merges a gated Renovate PR server-side and retries after transient readiness refusal

- **WHEN** `RenovateFlow` opens a pending `renovate-merge` card for a gated Renovate PR and an operator approves it while checks are still pending
- **THEN** `POST /api/v1/approvals/{approvalId}/decide` refuses with HTTP `409`, audits the refusal, and leaves the card `pending`
- **AND** once the PR is green and mergeable at the same `head_sha`, approving the same card resolves it to `approved`, merges the PR server-side pinned to `head_sha` and `merge_method`, and records `ok` audit rows for `approval.decide` and `pr.merge`

### Requirement: Server-side continuous branch sync for held pull requests

When forge access is active (unless `[release_train] sync_held_prs = false`), `lotan-server` SHALL watch non-draft held/human-gated PRs for merge conflicts (`CONFLICTING`/`DIRTY`), excluding Renovate/Dependabot and Release Please PRs, without calling `PUT /pulls/{n}/update-branch` on `BEHIND` PRs. Conflicts SHALL persist in `hub_pr_sync_state` per `(headSha, baseSha)`, emit one `branch-sync-conflict` wake, and clear once `MERGEABLE` (`CLEAN` or `BEHIND`). `POST /api/v1/repos/{repoId}/prs/{number}/update-branch` SHALL trigger sync on demand.

#### Scenario: Background sync leaves behind held capability PRs untouched and skips bot and Release Please PRs

- **WHEN** a repo in `patch-only` has `BEHIND` non-conflicting non-draft PRs for a `feat:` change, a `renovate[bot]` update, and a `release-please--branches--main` PR
- **THEN** `BranchSyncer` makes zero `PUT .../update-branch` calls for any of them and clears any stale persisted conflict on the now-`MERGEABLE` `feat:` PR

#### Scenario: Conflicting held PR enters persisted per-pair backoff and wakes once

- **WHEN** a held `feat:` PR is reported `CONFLICTING` or `DIRTY` against base at `(headSha, baseSha)`
- **THEN** `BranchSyncer` persists `status = "conflict"` in `hub_pr_sync_state`, emits one `branch-sync-conflict` `SupervisorWake`, surfaces conflict status in `GET /prs` and `GET /release-train`, makes zero `PUT .../update-branch` calls, and skips further conflict wakes until either `headSha` or `baseSha` changes

#### Scenario: Manual update-branch endpoint triggers on-demand sync or reports conflict

- **WHEN** an authorized admin or repo-scoped supervisor posts `POST /api/v1/repos/{repoId}/prs/{number}/update-branch`
- **THEN** `lotan-server` calls `PUT .../update-branch` with the PR's current `headSha` and responds `202 Accepted` on success (or `409 merge-conflict` / `409 head-moved`), recording a `pr.update_branch` audit row

### Requirement: Configurable pending dependency-update pull request view

`--supervisor-config` SHALL accept an optional `[dependencies]` table (`authors` defaulting to `["renovate[bot]", "dependabot[bot]"]`, optional `labels`). `GET /release-train` and `GET /prs` SHALL tag matching open PRs with `isDependency: true` and `depBumpKind` (`major`/`minor`/`patch`/`digest`/`unknown`), separating `dependencyPrs` from `heldPrs` and supporting `?kind=held|dependencies`.

#### Scenario: Default and custom dependency matchers classify bump kinds and separate held PRs

- **WHEN** a repository has an open `feat:` PR, an open `renovate[bot]` major bump PR, and an open `dependabot[bot]` patch bump PR
- **THEN** `GET /api/v1/repos/{repoId}/release-train` lists only the `feat:` PR in `heldPrs` and lists both bot PRs in `dependencyPrs` with `depBumpKind: "major"` and `"patch"`
- **AND** invalid `[dependencies]` entries fail `lotan-server` startup with exit code `2`

### Requirement: Scoped `RoleSupervisor` discovery and read-only bead inspection

`lotan-server` SHALL admit repo-scoped `RoleSupervisor` tokens on `GET /api/v1/repos` and `GET /api/v1/clients`, filtering results strictly to allowed repositories. `lotan-server` SHALL expose repo-scoped `GET /api/v1/repos/{repoId}/beads` (filtered listing excluding ephemeral wisps) and `GET /api/v1/repos/{repoId}/beads/{beadId}` (full record, dependencies, metadata, and ordered Dolt `comments` with secret redaction).

#### Scenario: Repo-scoped supervisor discovers only its allowed repository and clients

- **WHEN** a `RoleSupervisor` token scoped to `org/repo-a` calls `GET /api/v1/repos` and `GET /api/v1/clients`
- **THEN** `lotan-server` returns HTTP `200` listing only `org/repo-a` and its connected clients, omitting `org/repo-b`

#### Scenario: Bead detail returns ordered comments and scrubs secret-shaped tokens

- **WHEN** an authorized supervisor calls `GET /api/v1/repos/{repoId}/beads/{beadId}` for a bead whose comments contain a secret-shaped token
- **THEN** `lotan-server` returns the bead record, dependencies, metadata, and comments in `(created_at, id)` order with the secret-shaped value redacted

### Requirement: The supervisor's own token answers every read its skills name

Every hub read verb that the shipped `lotan-supervisor*` skills name SHALL work with the supervisor's own `RoleSupervisor` token, without the admin token. For a repo-scoped token, `lotan-server` SHALL answer `GET /api/v1/leases`, `GET /api/v1/approvals` and `GET /api/v1/audit` without `hub_repo_id` for every repository the token covers, filtering the rows on the server (audit rows without a repository stay visible to all-repo tokens only); a named `hub_repo_id` outside the scope SHALL still be refused with HTTP `403`. `GET /api/v1/supervisors` SHALL admit a supervisor token and list only the supervisors whose credential scope the token covers, so same-host supervisor discovery never asks a route its token cannot use; a discovery caller whose token the hub refuses the list (HTTP `403`) SHALL NOT ask again with that token in the same process. Inside the supervisor runtime, a read (`GET`) the hub refuses with HTTP `403` SHALL be recorded as one open escalation of kind `hub-read-denied` per route and repository (the route as target, with item ids collapsed and a named `hub_repo_id` kept, and the repository it names), which a repeat merges into, and the command SHALL name that escalation on stderr.

#### Scenario: A repo-scoped supervisor token reads every covered repository and nothing else

- **WHEN** a `RoleSupervisor` token scoped to `org/app` runs `lotan supervisor repos`, `fleet`, `drains`, `leases`, `audit`, `bead list`, `bead show`, `release-train status`, `run pane`, `run logs`, `status`, `lotan release owner`, `lotan devops status` and `lotan devops report` inside the supervisor runtime, with leases and audit rows in `org/app` and `org/other`
- **THEN** no read is refused, `leases` and `audit` without `--hub-repo` list `org/app` rows only, and `org/other`'s lease and audit rows and the global audit rows stay invisible

#### Scenario: A denied read is a finding, not a silent retry

- **WHEN** that supervisor runs `lotan supervisor bead list --hub-repo org/other` twice inside the supervisor runtime
- **THEN** both fail with HTTP `403`, the first records one `hub-read-denied` escalation for the route and the repository `org/other`, the second merges into it, and `lotan supervisor escalation list` shows exactly one such record

### Requirement: Bounded worker pane-tail and run-events telemetry relay

`lotan-server` SHALL expose repo-scoped `GET /api/v1/clients/{clientId}/runs/{runId}/pane-tail` and `GET /api/v1/clients/{clientId}/runs/{runId}/events`, relayed over `HubService.Connect` (`PaneTail` / `RunEvents`) with size caps (`32 KiB` pane / `64 KiB` events) and terminal/secret scrubbing. Older workers returning `ERROR_CODE_UNSUPPORTED` SHALL map to HTTP `501`.

#### Scenario: Worker telemetry relay returns scrubbed pane tail and degrades cleanly on older workers

- **WHEN** an authorized supervisor calls `GET /api/v1/clients/{clientId}/runs/{runId}/pane-tail` against a worker supporting `PaneTail`
- **THEN** `lotan-server` relays `Request_PaneTail` and returns HTTP `200` with terminal-scrubbed, secret-redacted text bounded to 32 KiB
- **AND** against an older worker lacking the handler, `lotan-server` responds HTTP `501`

### Requirement: Rolling 24h supervisor budgets and audited remediation verbs

`lotan-server` SHALL persist rolling 24h supervisor action records in `hub_supervisor_budgets` (SQLite and Postgres) and enforce configurable caps (`fix_bead` `3`, `clear_exhausted` `1` shared with `UnblockFlow`, `kill_pane` `1`, `lease_abort` `1`). Exceeding a cap SHALL return `409 budget-exceeded`; only `RoleAdmin` may pass `override: true` (`RoleSupervisor` receives `403`). Every mutation SHALL record a secret-scrubbed `hub_action_audit` row.

#### Scenario: Rolling 24h budget cap is shared across LLM and `UnblockFlow` and only `RoleAdmin` can override

- **WHEN** `UnblockFlow` or a supervisor spends the 1-per-24h `clear-exhausted` cap for a run and the supervisor retries `POST /api/v1/clients/{clientId}/clear-exhausted`
- **THEN** `lotan-server` refuses with HTTP `409 budget-exceeded`
- **AND** a `RoleSupervisor` sending `override: true` fails with HTTP `403`, while a `RoleAdmin` sending `override: true` succeeds

### Requirement: Open fix-bead deduplication and server-side drain guardrails

`POST /api/v1/repos/{repoId}/beads` SHALL accept `dedupKey` and `fixesBead`, refusing duplicate unfinished fix beads with HTTP `409 duplicate-fix-bead` carrying `existingBeadId`, and SHALL permit `drain: true` on `bug` fix beads unless carrying `needs-human`, `needs-spec`, or `never_unattended` guardrails (`409 guardrail-blocked`). `POST /api/v1/repos/{repoId}/drains` SHALL likewise refuse guarded beads with HTTP `409 guardrail-blocked` and audit every outcome. A guardrail label SHALL NOT be removed by a plain bead write: `PATCH /api/v1/repos/{repoId}/beads/{beadId}` (the only supervisor route that removes labels) SHALL refuse a caller other than `RoleAdmin` whose `removeLabels` names `needs-human`, `needs-spec` or a server or repository `never_unattended` token, in every form the label guardrail matches (`needs-human:<x>`, `<dimension>:<token>`), or the `deploy` label that gates the unblock route, in every form the deploy-bead matcher recognises (any case, `deploy:<x>`, `<dimension>:deploy`), with HTTP `409 guardrail-label`, applying none of the request's edits and recording a `denied` `bead.update` audit row. A parked bead is unparked through the governed `POST /api/v1/repos/{repoId}/beads/{beadId}/unblock` with a person's approval: a card the deploy flow settled under a blanket deploy grant (decided by `hubsupervisor` with the blanket approval note) SHALL NOT admit an unblock, whether named by `approvalId` or found by the bead, and is answered HTTP `409 approval-required`. Any other guardrail label is a person's to remove. A bead labelled `security-secret-leak` SHALL be gated the same way for a caller other than `RoleAdmin`: its unblock needs a card a person approved for that bead (`409 approval-required` otherwise, never a card settled under a blanket deploy grant), and `removeLabels` naming `security-secret-leak` answers HTTP `409 guardrail-label`. Adding a guardrail label and removing any other label stay allowed.

#### Scenario: Duplicate open fix bead returns `409` with existing bead ID

- **WHEN** a supervisor calls `POST /api/v1/repos/{repoId}/beads` with `dedupKey: "fix-for:tevel-1:rffmpeg-argv"` while an open bead with label `dedup:fix-for:tevel-1:rffmpeg-argv` already exists
- **THEN** `lotan-server` creates no new bead, records a `denied` audit row, and returns HTTP `409` with `error: "duplicate-fix-bead"` and `existingBeadId` naming the open bead

#### Scenario: Guarded bead cannot be admitted to a drain or auto-drained

- **WHEN** a supervisor calls `POST /api/v1/repos/{repoId}/drains` for a bead labelled `needs-human` (or calls `POST /api/v1/repos/{repoId}/beads` with `drain: true` and a `never_unattended` label)
- **THEN** `lotan-server` refuses with HTTP `409 guardrail-blocked` and records a `denied` audit row

#### Scenario: A supervisor cannot strip a guardrail label with a bead update

- **WHEN** a supervisor calls `PATCH /api/v1/repos/{repoId}/beads/{beadId}` with `removeLabels` naming `needs-human`, `needs-spec:<x>` or a label carrying a server or repository `never_unattended` token
- **THEN** `lotan-server` answers HTTP `409 guardrail-label`, leaves every label on the bead, and records a `denied` `bead.update` audit row
- **AND** the same supervisor may add `needs-human:<x>` and remove a label that is no guardrail, and an admin may remove `needs-human`

#### Scenario: A supervisor cannot drop the deploy gate or reuse a blanket-settled card to unblock

- **WHEN** a supervisor calls `PATCH /api/v1/repos/{repoId}/beads/{beadId}` with `removeLabels` naming `deploy`, `Deploy`, `deploy:<x>` or `<dimension>:deploy` on a parked deploy bead
- **THEN** `lotan-server` answers HTTP `409 guardrail-label`, leaves every label on the bead, and records a `denied` `bead.update` audit row, so the bead's unblock stays gated
- **AND** when the bead's only approved card was settled under a blanket deploy grant, `POST /api/v1/repos/{repoId}/beads/{beadId}/unblock` (with or without that card's `approvalId`) answers HTTP `409 approval-required` and the bead keeps `needs-human`

### Requirement: Immediate worker question push and two-phase `triaging` lifecycle

When a worker `RepoState` adds a new unanswered `lotan ask` question, `lotan-server` SHALL asynchronously push a `SupervisorWake` (`flow: "question"`, `kind: "worker-question"`, `severity: "actionable"`) over `SupervisorConnect`. Judgeable server wakes SHALL seed a `"triaging"` escalation (hidden from `open_escalations`) with a delivery-anchored `240s` fail-open SLA, `10m` queue backstop, and 1x `+180s` extension. Question triage SHALL run even when `PromptLauncher == nil`.

#### Scenario: Judgeable wake stays hidden in `triaging` during LLM verification and fails open on timeout

- **WHEN** a thin supervisor receives a `non-transient-exhaustion` wake while its LLM driver is healthy
- **THEN** it seeds a `"triaging"` escalation (keeping `open_escalations` unchanged and incrementing `triaging_escalations`), stamps the delivery-anchored 240s deadline on prompt delivery, allows at most one `+180s` extension, and automatically promotes the record to `"needs_decision"` if the deadline expires unresolved

#### Scenario: Headless supervisor triages a Hub-pushed `lotan ask` question without a local multiplexer

- **WHEN** a worker posts a new `lotan ask` question and the connected thin supervisor runs with `PromptLauncher == nil`
- **THEN** `lotan-server` immediately pushes a `worker-question` wake over `SupervisorConnect`, the supervisor triages it within the delivery-anchored SLA, and on explicit escalation or timeout records a `"needs_decision"` escalation that auto-resolves once the question is answered

### Requirement: Server-side Release Please PR lifecycle manager

`lotan-server` SHALL run a background Release Please lifecycle manager for repositories configured with `mode = "release-please"` in trusted `--supervisor-config`, backed by the relational `hub_release_prs` table (migration v6, SQLite and Postgres). It SHALL match only open PRs targeting the repository's default branch whose head ref starts with `release-please--` or that carry the `autorelease: pending` label, ignoring legacy `release-bump/*` PRs. It SHALL NOT call `UpdateBranch` on `BEHIND` PRs; it SHALL detect `CONFLICTING`/`DIRTY` PRs (marking them `failed` and emitting one `release-pr-conflict` wake per `(head, base)` pair), perform at most one close/reopen CI nudge per `head_sha` when `CIState == CiUnknown` after the grace window (persisted before calling the forge so restarts never duplicate nudges; workflow runs that GitHub only holds for approval as `action_required` SHALL count as `CiUnknown`, never as passing), enforce one-at-a-time merge serialization per repository while verifying the post-merge release workflow, and auto-merge green `MERGEABLE` (`CLEAN` or `BEHIND`) `release-patch` and `release-minor` PRs when effective `release_pr_merge = "auto"` and `release_hold` is false or was set by the failed soak of the release run that owns the PR (requiring green CI by default, with explicit opt-in `allow_no_checks = true`). It SHALL expose `GET /api/v1/release-prs` (filterable by `repo` and `state`) and publish `ChangeReleasePRs` (`release-prs`) SSE events, rendered in both the per-repo and fleet-wide Hub UI surfaces.

#### Scenario: Behind and no-CI Release Please PR skips branch sync, is nudged once across restarts, and auto-merges

- **WHEN** a repository with `mode = "release-please"`, `release_pr_merge = "auto"`, and `allow_no_checks = false` has an open `release-please--branches--main` patch PR that is `MERGEABLE` and `BEHIND` with `CIState == CiUnknown`, alongside a legacy `release-bump/pkg/0.1.0` PR
- **THEN** `lotan-server` ignores `release-bump/pkg/0.1.0`, makes zero `UpdateBranch` calls for the Release Please PR, and after the grace window persists `nudge_sha` and performs exactly one close/reopen nudge without duplicating it across a server restart
- **AND** once CI turns green while still `MERGEABLE` and `BEHIND`, `lotan-server` merges the PR directly, transitions `hub_release_prs` through `verifying_release` to `released` when the configured release workflow succeeds, and publishes `release-prs` SSE updates

#### Scenario: Multi-component monorepo serializes Release Please merges one at a time

- **WHEN** a repository with `allow_no_checks = true` has two ready `release-please--branches--main--components--*` patch PRs open simultaneously
- **THEN** `lotan-server` merges only the first PR and holds the second until the first PR's post-merge release workflow concludes `success` and reaches `released`
- **AND** `GET /api/v1/release-prs?repo=<id>` reports the lifecycle state, component, version, bump kind, and release workflow URL for each tracked PR

#### Scenario: A retry's release PR passes only its own run's hold

- **WHEN** a failed soak set `release_hold` for a release run and that run's retry reaches its green release PR
- **THEN** the hub merges it, while release PRs of other plans stay held
- **AND** once an admin sets the hold through `POST /api/v1/repos/{repoId}/release-train/holds`, the retry's PR is held too

### Requirement: Release Please merge approval cards and fail-closed server execution

Whenever effective `release_pr_merge = "human"` OR a Release Please PR is classified as `release-major`, `lotan-server` SHALL NOT auto-merge it, unless an approved release plan with release control enabled covers a PR that is not `release-major`, and SHALL instead create a deterministic `hub_approvals` card with `kind = "release-pr-merge"` pinned to `repo`, `pr_number`, `head_sha`, and `merge_method`, withdrawing pending cards when the PR closes, merges, or moves to a new `head_sha` without reopening decided cards for the same SHA. When a human (`RoleAdmin`) approves a `release-pr-merge` card via `POST /api/v1/approvals/{approvalId}/decide`, `lotan-server` SHALL validate all merge preconditions (forge availability, payload/card match, no other Release Please PR `merging` or `verifying_release` in the same repo, open PR, matching `head_sha`, merge readiness honoring `allow_no_checks`, and `release_hold == false` or a hold set by the failed soak of the run that owns the PR) before resolving the card so any refusal returns HTTP `409` and leaves the card `pending` and retryable, then resolve the card and execute `PullRequests.MergePR` server-side, auditing both `approval.decide` and `pr.merge` in `hub_action_audit`.

#### Scenario: Major or human-gated Release Please PR requires approval card and fails closed on stale SHA or release hold

- **WHEN** a repository has an open `release-major` (`1.0.0`) Release Please PR (even with `release_pr_merge = "auto"`)
- **THEN** `lotan-server` creates a pending `release-pr-merge` approval card in `hub_approvals` instead of auto-merging
- **AND** if an admin approves the card while `release_hold` is active or after `head_sha` moved, `POST /api/v1/approvals/{approvalId}/decide` refuses with HTTP `409`, audits the refusal, and leaves the card `pending`
- **AND** once preconditions pass, approving the card resolves it to `approved`, merges the PR server-side, transitions `hub_release_prs` to `verifying_release`, publishes `approvals` and `release-prs` SSE events, and audits `approval.decide` and `pr.merge`

#### Scenario: An approved plan replaces the card for a minor release

- **WHEN** a release run with an approved plan reaches its minor Release Please PR under `release_pr_merge = "human"`
- **THEN** the hub merges it at the green, qualified head without a `release-pr-merge` card and audits the plan as the authority

### Requirement: Pending release-pr-merge approval views report queued state

When `GET /api/v1/approvals` returns a `pending` approval card with `kind = "release-pr-merge"` and another tracked Release Please PR of the same repository (excluding the card's own `pr_number` from `details`) is in state `merging` or `verifying_release`, `lotan-server` SHALL include `queued: true` and `queuedReason` formatted as `queued behind release PR #<N> (<state>)` on that approval view. When no other release PR of the repository is in flight, when the card is not `pending` or not `release-pr-merge` (including decided views returned by `POST /api/v1/approvals/{approvalId}/decide`), or when the in-flight lookup fails, `lotan-server` SHALL omit `queued` and `queuedReason` (failing open for display while merge approval enforcement remains fail-closed).

#### Scenario: Pending release-pr-merge cards surface queued state behind an in-flight release PR of the same repo

- **WHEN** repository A has release PR `#11` in `verifying_release` (or `merging`), pending `release-pr-merge` cards for `#10` and `#11` in repository A, a pending `deploy` card in repository A, and a pending `release-pr-merge` card for `#20` in repository B
- **THEN** `GET /api/v1/approvals` reports `queued: true` and `queuedReason: "queued behind release PR #11 (verifying_release)"` on repository A's `#10` card
- **AND** omits `queued` and `queuedReason` on `#11` itself, on repository A's `deploy` card, on repository B's `#20` card, on decided `release-pr-merge` cards (and decide responses), and on `#10` once `#11` reaches `released`

### Requirement: Trusted per-repo release policy and multi-component epic closeout

`lotan-server` SHALL load per-repository release policy exclusively from trusted `--supervisor-config` under `[repos."<id>".release]` (`mode`, `workflow_name`, `release_pr_merge`, `allow_no_checks`, `merge_method`, `timeout_minutes`, and `[repos."<id>".release.components]` allow/deny and per-component `release_pr_merge` overrides), failing startup with exit code `2` on unknown keys, invalid values, or `mode = "release-please"` without a configured server forge, and MUST NOT read repository `.agents/lotan.toml` files. `hubcloseout.Runner` SHALL resolve this trusted per-repo policy, and `closeout.Gate` SHALL match monorepo `--components--<component>` Release Please PRs against the epic merge commit's changed paths rather than binding blindly to the first open Release Please PR.

#### Scenario: Invalid or forge-less release policy fails closed at startup and epic closeout matches monorepo component

- **WHEN** `lotan-server serve` starts with `[repos."owner/repo".release] mode = "release-please"` and no `[forge]` or `--forge-*` configuration
- **THEN** `lotan-server` refuses to start and exits with code `2`
- **AND** during epic closeout in a multi-component monorepo where an epic modifies only `rust/crates/zaphon/**` (mapped to `asherah/zaphon` in `release-please-config.json`), `closeout.Gate` matches the `release-please--branches--main--components--asherah/zaphon` PR and ignores unrelated open component PRs

### Requirement: Deterministic release-plan risk scoring and migration collision gate

`lotan-server` SHALL compute a deterministic risk profile for candidate pull requests and epics, classifying each release plan as `patch`, `batchable`, or `solo` in `hub_release_plans` (migration v9). It SHALL parse `internal/hubstore/migrations.go` via Go AST to detect duplicate migration versions (a gap is not a collision: a version may stay reserved for a change that lands later, and a candidate may fill it after higher versions are live; only a version already on main or claimed by two candidates collides) and SHALL refuse colliding or incompatible capability merges with HTTP `409` while a `solo` plan or active RC is in flight, honoring `RoleAdmin` overrides.

#### Scenario: Migration version collision and solo train block incompatible capability merges

- **WHEN** a candidate capability PR adds a `hubstore` migration version that duplicates another open PR or while an active `solo` release plan is in flight
- **THEN** `POST /api/v1/repos/{repoId}/release-plans` classifies the migration PR as `solo` and records `migration-version-collision`
- **AND** `POST /api/v1/repos/{repoId}/prs/{number}/merge` refuses an incompatible capability PR with HTTP `409` (`release-plan-blocked` or `migration-version-collision`) and audits `AuditDenied`

### Requirement: Pre-release RC qualification gate before stable Release Please merge

When `[release_pipeline]` is enabled, `lotan-server` SHALL block `#519` `ReleasePRManager` and server PR merges from merging a stable Release Please PR unless `hub_release_qualifications` holds a `passed` or `RoleAdmin`-waived `ReleaseReadiness` attestation pinned to the exact lowercase full-length `head_sha` (40 or 64 hex characters; abbreviated SHAs SHALL be rejected with HTTP `400`). Moving `head_sha` SHALL supersede prior non-waived attestations and re-engage the gate while leaving waived rows untouched (pinned to their exact `head_sha`, never superseded or overwritten by non-admin callers). RC runs SHALL enforce `<=20m` Layer 1, `<=15m` Layer 2, and `<=2` fix-retest cycles before escalating `needs_human`. For a repository with release control enabled, the release run's limit of 3 attempts SHALL replace the fix-retest cycle limit.

#### Scenario: Stable Release PR stays held until head_sha attestation passes and re-locks on SHA move

- **WHEN** a repository with `[release_pipeline] enabled = true` has a green Release Please PR at `SHA1` with no `ReleaseReadiness` attestation
- **THEN** `ReleasePRManager` holds the PR without merging and reports `rc-qualification-required`
- **AND** after `POST /api/v1/repos/{repoId}/release-qualifications` records a passing attestation for `SHA1` (or `RoleAdmin` posts `/waive` with a reason), the gate opens for `SHA1`, while a new commit moving the PR to `SHA2` marks non-waived `SHA1` rows `superseded` and blocks merge again (existing admin waivers remain pinned to `SHA1` without being superseded and do not satisfy `SHA2`)

#### Scenario: Release control counts qualification failures as attempts

- **WHEN** a repository with release control enabled fails qualification twice for the same plan
- **THEN** the plan starts a third attempt after the fix merges, and escalates `needs_human` only if that attempt fails too

### Requirement: Risk-tiered release approval cards and human-only promotion or waiver

`lotan-server` SHALL auto-admit `patch` plans on RC pass, require `RoleAdmin` approval of `release-plan-approve` for `batchable` minor plans, and require both `release-plan-approve` and `release-promote` for `solo` or major plans. The `/release-plans/{planId}/promote` and `/release-qualifications/{qualId}/waive` routes SHALL be `humanOnlyRoute` endpoints refusing `RoleSupervisor` with HTTP `403` and recording `hub_action_audit` rows.

#### Scenario: Supervisor token is refused on promote and waive while admin approval unblocks solo promotion

- **WHEN** a `RoleSupervisor` token calls `POST /api/v1/repos/{repoId}/release-plans/{planId}/promote` or `POST /api/v1/repos/{repoId}/release-qualifications/{qualId}/waive`
- **THEN** `lotan-server` responds HTTP `403` and records an `AuditDenied` entry in `hub_action_audit`
- **AND** when a `RoleAdmin` approves the `release-promote` card with a passing `head_sha` attestation, the plan transitions to `promoting` and emits a `release-pipeline` SSE event

### Requirement: Ringed post-release promotion and automatic train freeze on soak failure

`lotan-server` SHALL track rollout rings (`ring0_rc`, `ring0_staging`, `ring1_prod_soak`, `ring2_fleet`) in `hub_release_promotions`. When Ring 1 soak reports `failed` via `/release-promotions/{promoId}/soak-result`, `lotan-server` SHALL trigger rollback, engage `release_hold = true` and `mode = "patch-only"`, freeze queued `hub_release_plans`, file and drain a repro-first `bug` bead linked `caused-by` the originating epic, and emit `release-soak-freeze`. For a repository with release control enabled, only the hub's own soak measurement SHALL record `healthy` or `failed` (a soak fails through its release run), and the failed plan SHALL move to `retrying` instead of `frozen` while it has attempts left.

#### Scenario: Ring 1 production soak failure rolls back, freezes trains, and drains a caused-by fix bead

- **WHEN** a released build in `ring1_prod_soak` reports `status = "failed"` while another release plan is queued
- **THEN** `lotan-server` invokes the trusted rollback adapter, engages `release_hold = true` and `mode = "patch-only"`, transitions queued plans to `frozen`, creates a `defect:repro-required` bug bead linked `caused-by` the originating epic, and publishes `release-pipeline` and `release-train` SSE events

#### Scenario: A supervisor cannot pass a soak

- **WHEN** a `RoleSupervisor` token posts `healthy` to `/release-promotions/{promoId}/soak-result` for a repository with release control enabled
- **THEN** the hub answers `403`, records the denial and keeps soaking

#### Scenario: A failed soak is reported on the release run

- **WHEN** a token posts `failed` to `/release-promotions/{promoId}/soak-result` for a repository with release control enabled
- **THEN** the hub answers `403 release-control-soak`, sets no hold and freezes no plan, and the run's soak is failed through `POST .../release-runs/{runId}/soak` instead

### Requirement: One transition table for release plans and promotions

Every state change of a release plan (`hub_release_plans.state`) and of a release promotion (`hub_release_promotions.status`) SHALL go through one transition table (`internal/releaseplan`): from state, event, to state, the actors that may cause it (`supervisor`, `admin`, `hub`), and whether the release owner gates it. Every route under `/api/v1/repos/{repoId}/release-plans`, `/release-qualifications` and `/release-promotions`, both release approval kinds, and every step of `ReleasePipelineManager` SHALL consult it. A route SHALL refuse a transition the table does not admit with HTTP `409` (`invalid-plan-state`, `release-promotion-conflict`, `head-mismatch`, `approval-required` or `release-promotion-not-current`) and change nothing; `ReleasePipelineManager` SHALL skip it and record the reason as a `release_pipeline.transition_skipped` audit row. The table SHALL hold these rules: only a person moves a plan past an approval it requires, and recording evidence never creates, replaces or skips plan or promote approval; a promote approval is valid for exactly the `head_sha` on its card, a `promoting` or `soaking` plan that requires promote approval never changes its `head_sha`, a new head needs a new qualification and a new approval, every merge gate (the hub merge route and `ReleasePipelineManager` alike) compares with the head on the approved card and governs a head by the `promoting` or `soaking` plan of the pull request's component (or of no component) whose card approved it, so a newer plan still qualifying or awaiting its own promote card never displaces it and another component's card never satisfies it, while a `frozen` or `cancelled` plan governing that head (the plan its qualification names, or the component's active plan) holds it whatever card approved it, and a qualification recorded for another head never supersedes the qualification of the head a `promoting` or `soaking` plan is pinned to; `frozen`, `cancelled` and `released` plans have no transition out (only an explicit human action touches them, and a freeze keeps them frozen); only the current Ring 1 promotion becomes `healthy` or triggers a rollback, where the current Ring 1 promotion is one that no other Ring 1 promotion of the same repository and component started strictly later than, ignoring a promotion whose linked plan has not reached promotion (`draft`, `awaiting_plan_approval`, `active`, `qualifying` or `awaiting_promotion_approval`, or `frozen` while that promotion is still `pending`), whatever plan (or no plan) the promotion belongs to; while an admin owns the release only the owner moves it forward, while stopping and recording facts stay possible; an admin waiver holds for its exact `head_sha` until an admin changes it, and a later non-admin row for the same `head_sha` is recorded without shadowing it. A rollback is due only for a failed soak of the current Ring 1 promotion while it is `deploying` or `soaking`; whether it is current SHALL be decided before the failed soak freezes the repository's queued plans, and that freeze SHALL move each plan through the table. `rolled_back` SHALL record a rollback that ran and restored the runtime; `rollback_failed` SHALL record a due rollback that did not restore the runtime, whether it ran and failed or could not run at all (no linked soak id, an unreadable or foreign soak record, no rollback runner, a soak-failure handler error before a rollback result is known), and SHALL wake a person. When no rollback is due (a late or repeated report on a healthy, superseded or finished promotion) the promotion SHALL become or stay `frozen`, or keep its earlier failure state, and SHALL NEVER become `rollback_failed`, also when the handler errors or answers a status the table does not admit for that case. No answer of these routes SHALL carry raw database error text.

#### Scenario: A qualification record never moves a promoting plan past its approved head

- **WHEN** a solo plan was promoted after its `release-promote` card for `SHA1` was approved and a caller posts a passing qualification for `SHA2` to `POST /api/v1/repos/{repoId}/release-qualifications`
- **THEN** the qualification row is recorded (`201 Created`) but the plan stays `promoting` at `rcHeadSha = SHA1` with its `SHA1` card
- **AND** a merge of the Release Please PR at `SHA2` is refused with `409 release-promote-approval-required`, while `SHA1` still merges
- **AND** the same holds when the `SHA2` qualification belongs to a newer plan awaiting its own `release-promote` card: `SHA1` merges and `SHA2` is refused with `409 release-promote-approval-required`

#### Scenario: Qualification records move only qualifiable plans

- **WHEN** a qualification naming a plan is recorded while that plan is `draft`, `awaiting_plan_approval`, `promoting`, `soaking`, `released`, `frozen` or `cancelled`
- **THEN** the qualification row is recorded and the plan's state, `rcHeadSha` and approval ids stay unchanged; only `active`, `qualifying`, `awaiting_promotion_approval` and `needs_human` plans follow RC evidence
- **AND** `POST /api/v1/repos/{repoId}/release-promotions/{promoId}/soak-result` with `result = "healthy"` releases only a `promoting` or `soaking` plan (a retry on an already `released` plan answers `200` without a plan write) and refuses any other plan state with `409 invalid-plan-state`

#### Scenario: qualId is validated like planId and storage errors are never echoed

- **WHEN** a caller posts a qualification whose `qualId` is blank after trimming, over 128 bytes, a dot path segment, or contains a control character, NUL or path separator
- **THEN** the hub answers `400 bad-request` and records nothing
- **AND** a `qualId` that collides with a stored row answers `409 qualification-conflict` on every store backend, and any storage failure of these routes answers `500` with the message `internal error` without database error text

#### Scenario: Promote approval is valid only for the head on its card

- **WHEN** an admin approves a `release-promote` card whose `head_sha` is not the plan's current `rcHeadSha`, also when the qualification of the card's head was superseded since
- **THEN** the hub answers `409 head-mismatch`, the card stays pending and the plan does not move

#### Scenario: A superseded Ring 1 promotion of another plan is not current

- **WHEN** a `healthy` soak result is reported for a soaking Ring 1 promotion (of a plan or of none) while a newer Ring 1 promotion of the same repository and component and of another plan is rolling out
- **THEN** the route answers `409 release-promotion-not-current` and `ReleasePipelineManager` skips the step: the promotion and its plan do not move and no Ring 2 promotion opens for the older tag

#### Scenario: An admin waiver holds until an admin changes it

- **WHEN** an admin waived the qualification of `SHA1` and a supervisor later posts another qualification row for `SHA1` (a new `qualId`, a higher `cycle`, `status = "failed"`)
- **THEN** the row is recorded (`201 Created`) but the waiver stays the effective qualification of `SHA1`: the plan does not move and the merge gate verdict for `SHA1` is unchanged
- **AND** only an admin's change of the waived row ends the waiver

#### Scenario: rollback_failed is recorded only when a due rollback did not restore the runtime

- **WHEN** a failed soak is reported for a Ring 1 promotion that is `healthy`, superseded by a newer Ring 1 promotion, or already finished, and the soak-failure handler errors
- **THEN** the promotion becomes or stays `frozen` (or keeps its earlier failure state), no rollback command runs, and the promotion is not recorded `rollback_failed`
- **AND** for the current Ring 1 promotion while `deploying` or `soaking`, a handler error or a missing linked soak id records `rollback_failed` and wakes a person

#### Scenario: A failed soak rolls back the live promotion although it freezes a newer unpromoted plan

- **WHEN** a failed soak is reported for the soaking current Ring 1 promotion while another plan of the repository, not yet promoted, has a newer `pending` Ring 1 promotion
- **THEN** the other plan is frozen, and the failed promotion's rollback runs: it becomes `rolled_back` or `rollback_failed`, never `frozen`

#### Scenario: Promote card storage failures are never echoed

- **WHEN** a storage failure occurs while a person rejects a `release-promote` card or lists approvals
- **THEN** the hub answers `500` with the message `internal error` without database error text

#### Scenario: Every state, event and actor is checked against the table

- **WHEN** every plan state and promotion state is driven with every event by a supervisor, the release owner, another admin and the hub, owned and not owned
- **THEN** each stored plan and promotion row, the merge gate verdict, and the number of deploy and rollback commands match the transition table, and a state or event without a table entry fails the check

### Requirement: Every audited action names its actor

Every `hub_action_audit` row SHALL carry a non-empty `actorName`. Actions made with the admin token file SHALL be recorded as `admin-token-file`, actions made with the admin-token dashboard session as `dashboard`, actions made by a person signed in through OpenID Connect as `oidc:<username>`, actions on a server without authentication as `insecure-no-auth`, and rows appended with no caller principal as `unauthenticated` (with an empty role). Hub-initiated work SHALL be recorded under a reserved hub actor name (`lotan-server`, `hubsupervisor`, `hubcloseout`, or `lotan-server:reconcile`), never empty and never `unauthenticated`. `unauthenticated` is itself a reserved name. Token creation and auth-config loading SHALL refuse all reserved names and any name starting with `oidc:`, and SHALL refuse any name containing a control, format, or other invisible character (for example a zero-width space, a bidirectional override, a variation selector, or U+2800 Braille Pattern Blank). Reserved-name matching SHALL apply Unicode NFKC normalisation, remove those invisible characters and all whitespace, and fold case, so look-alikes of a reserved name (such as full-width letters) are refused too. A valid `X-Lotan-Actor` header SHALL be recorded as `detail.declaredActor` and SHALL NOT affect authorization.

#### Scenario: The supervisor and a person are told apart

- **WHEN** a supervisor with the token `sup-arinn-desktop` creates a bead and a person with the admin token `aaron` merges a pull request
- **THEN** the two audit rows carry those names with roles `supervisor` and `admin`

#### Scenario: A supervisor on the admin token file is still visible

- **WHEN** the supervisor runtime acts with the admin token file
- **THEN** the row has `actorName` `admin-token-file` and `detail.declaredActor` `supervisor/<id>`

#### Scenario: Hub-initiated audit rows use a reserved actor name

- **WHEN** the hub initiates a background action such as a post-deploy rollout hold or appends an audit row with no caller principal
- **THEN** the recorded `hub_action_audit` row carries a reserved hub actor name (such as `lotan-server` with role `system`), never an empty string and never `unauthenticated`
- **AND** a row appended with no caller principal and no hub actor carries `actorName` `unauthenticated`

#### Scenario: Reserved and look-alike token names are refused

- **WHEN** `POST /api/v1/tokens` or an auth config names a token `unauthenticated`, `Dashboard`, `dashboard` followed by a zero-width space, `lotan-server` followed by a variation selector, or the full-width `ｄａｓｈｂｏａｒｄ`
- **THEN** the hub refuses the name, and no token is stored

### Requirement: One recorded release owner per repository

`lotan-server` SHALL keep at most one release owner record per repository, with the supervisor as owner when none exists. Only `RoleAdmin` SHALL take or return ownership. Every change SHALL be audited and SHALL wake the connected supervisor.

#### Scenario: Taking over and returning

- **WHEN** `aaron` takes over the release and later returns it
- **THEN** `GET /api/v1/repos/{repoId}/release-owner` shows `aaron` and then the supervisor, and the supervisor receives a `release-owner-changed` wake each time

#### Scenario: A supervisor token cannot change the owner

- **WHEN** a `RoleSupervisor` token calls `PUT` or `DELETE` on the owner route
- **THEN** the hub answers `403` and audits the refusal as `denied`

### Requirement: Release actions respect the recorded owner

Principle: while an admin owns the release, only the owner moves it forward; stopping it and recording facts stay possible. While an admin owns the release, the hub SHALL refuse a `RoleSupervisor` token's forward-moving release actions with `409 release-owned-by-other`: merge, closeout and update-branch of listed and Release Please pull requests, fix beads for listed epics, deploys and manual rollbacks of that repository, `POST /api/v1/repos/{repoId}/release-plans`, and `POST /api/v1/repos/{repoId}/release-promotions/{promoId}/soak-result` with `result = "healthy"`. Hub flows and `ReleasePipelineManager` SHALL NOT merge those pull requests or execute automatic admit, staging deploy, promote, or Ring 2 fleet promotion steps while owned, and SHALL record the waiting reason (`waitingReason`) in the plan status. Manual freeze (`POST /api/v1/repos/{repoId}/release-plans/{planId}/freeze`), recording qualification evidence (`POST /api/v1/repos/{repoId}/release-qualifications`, with automatic advance suppressed), recording a failed soak result (`result = "failed"`), hub-initiated rollback and auto-freeze after a failed soak, and all read routes SHALL NOT be refused for a supervisor. For a repository without release control, the hub's own rollback of a failed soak SHALL NOT be gated by the owner (for a repository with release control, its release run's rollback instead waits while an admin owns the release, as "A person's hold, freeze or ownership stops every release action" requires), and SHALL run ONLY when the promotion is the current Ring 1 promotion, its status is `soaking` or `deploying`, and its own linked deploy soak (`soakId`, with no fallback to another soak) is still running; an empty `soakId` SHALL NOT trigger an automatic rollback and SHALL escalate to a human. For any other promotion (such as an already-healthy, frozen, or superseded release), a `failed` soak report SHALL NOT change what is deployed: it SHALL record and audit the failure, set `release_hold`, freeze queued plans, and wake a person, leaving any rollback to `POST /rollback` with its owner check; repeated `failed` reports SHALL remain idempotent. An admin who is not the owner SHALL be warned in the reply (`warnings: ["release-owned-by:<owner>"]`) and the audit row (`ownerConflict: true`), not refused.

#### Scenario: The supervisor is refused while a person owns the release

- **WHEN** `aaron` owns the release with epic `lotan-lgw5` and the supervisor files a fix bead for that epic
- **THEN** the hub answers `409 release-owned-by-other` naming `aaron`, creates no bead and audits the refusal as `denied`

#### Scenario: A manual rollback is a release action

- **WHEN** `aaron` owns the release and the supervisor calls `POST /api/v1/repos/{repoId}/rollback`
- **THEN** the hub answers `409 release-owned-by-other`, runs no rollback command, sets no holds and audits the refusal as `denied`, while a failed soak is still rolled back by the hub

#### Scenario: A second admin is warned, not refused

- **WHEN** another admin merges a listed pull request while `aaron` owns the release
- **THEN** the merge proceeds under the normal gates, the reply carries `release-owned-by:aaron` and the audit row has `ownerConflict` true

#### Scenario: Plan create is gated while an admin owns the release

- **WHEN** `aaron` owns the release and a `RoleSupervisor` token or a non-owner admin calls `POST /api/v1/repos/{repoId}/release-plans`
- **THEN** the supervisor token is refused with `409 release-owned-by-other` and an `AuditDenied` row, while the non-owner admin succeeds with `warnings` containing `release-owned-by:aaron` and an audit row with `ownerConflict: true`

#### Scenario: Manager writes a draft plan without auto-admitting while owned

- **WHEN** `aaron` owns the release and `ReleasePipelineManager` processes a patch candidate that would otherwise auto-admit
- **THEN** the plan stays in `draft` without auto-admitting or activating and sets `waitingReason` naming `aaron`

#### Scenario: Manual freeze is allowed for a supervisor while undoing a freeze is gated

- **WHEN** `aaron` owns the release and a `RoleSupervisor` token or a non-owner admin calls `POST /api/v1/repos/{repoId}/release-plans/{planId}/freeze`
- **THEN** the supervisor is not refused: the plan transitions to `frozen`, the audit row records `ownerName: "aaron"`, and the hub emits a `release-plan-frozen` wake on flow `release-owner`; a non-owner admin is warned with `release-owned-by:aaron` and `ownerConflict: true`
- **AND** undoing a freeze moves the release forward and is therefore gated by release ownership: only an admin undoes a plan's freeze, through `POST /api/v1/repos/{repoId}/release-plans/{planId}/unfreeze`, and an admin who is not the owner is warned with `release-owned-by:aaron`

#### Scenario: Auto-freeze and rollback after a failed soak are ungated

- **WHEN** `aaron` owns the release and Ring 1 soak reports `result = "failed"` via `POST /api/v1/repos/{repoId}/release-promotions/{promoId}/soak-result` or `ReleasePipelineManager.HandleSoakFailure`
- **THEN** the hub does not refuse the call, runs rollback, engages `release_hold` and `patch-only`, and auto-freezes queued plans

#### Scenario: Qualifications are recorded ungated while auto-advance is suppressed until owner promotes or returns

- **WHEN** `aaron` owns the release and a caller posts a passing attestation to `POST /api/v1/repos/{repoId}/release-qualifications`
- **THEN** the qualification row is recorded (`201 Created`) without refusal, but automatic advance of the plan to `promoting` is suppressed while owned
- **AND** the owner may still advance the plan by an explicit promote, and after ownership returns to the supervisor, `ReleasePipelineManager` resumes on its next pass using the recorded evidence that is still valid for the same `head_sha`

#### Scenario: Promote, waive, healthy soak-result, and release approval cards obey the release owner

- **WHEN** `aaron` owns the release and callers invoke `/release-plans/{planId}/promote`, `/release-qualifications/{qualId}/waive`, `/release-promotions/{promoId}/soak-result` (`result = "healthy"`), or `POST /api/v1/approvals/{approvalId}/decide` (`decision = "approved"` on `release-plan-approve` or `release-promote`)
- **THEN** `/promote` and `/waive` remain `humanOnlyRoute` (`403` for supervisor) and warn a non-owner admin with `release-owned-by:aaron` and `ownerConflict: true`
- **AND** healthy `soak-result` refuses a `RoleSupervisor` token with `409 release-owned-by-other` and warns a non-owner admin
- **AND** approving `release-plan-approve` or `release-promote` warns a non-owner admin and refreshes owner activity when the owner approves

#### Scenario: Automatic manager merge, deploy, and promote steps are skipped while owned

- **WHEN** `aaron` owns the release and `ReleasePipelineManager` runs a reconciliation pass or `HandleSoakHealthy`
- **THEN** every automatic staging deploy, auto-advance to `promoting`, and Ring 2 fleet promotion step is skipped while owned, `waitingReason` is recorded in the plan status, and `waitingReason` is cleared when ownership returns

#### Scenario: Reads are never gated by release ownership

- **WHEN** `aaron` owns the release and a `RoleSupervisor` token or non-owner admin calls `GET` on `/release-owner`, `/release-plans`, `/release-plans/{planId}`, `/release-qualifications`, or `/release-promotions`
- **THEN** the hub answers `200 OK` without refusal or owner-conflict warning

### Requirement: Persisted release runs that survive restarts

With `[repos."<id>".release_control] enabled = true`, `lotan-server` SHALL run each approved release plan as a persisted run of ordered steps for the `versioned-artifact`, `staged-monorepo` and `continuous-gitops` types. It SHALL save each step's intent before acting and SHALL look up the outside result of an unfinished step before repeating it. While an admin owns the release, it SHALL start no new step.

#### Scenario: The server is replaced by its own rollout

- **WHEN** the hub restarts after it merged the rollout pull request and before it recorded the merge
- **THEN** the new server finds the merged pull request, records it and continues with verification, without opening or merging a second one

#### Scenario: A person takes over during a run

- **WHEN** an admin takes over the release while a step is in flight
- **THEN** that step finishes and is recorded without merging, reverting or dispatching anything more, and no further step starts until the release is returned

### Requirement: A person's hold, freeze or ownership stops every release action

Directly before each merge, revert, operator dispatch and fleet target a release run makes, `lotan-server` SHALL read again the release owner, any `release_hold` a person set on the released or the target repository, and the plan. While an admin owns the release, such a hold stands, the plan is frozen or cancelled, or another open plan that is not frozen has an unresolved migration collision (never for a rollback), the run SHALL act on nothing and wait, and a waiting rollback SHALL escalate.

#### Scenario: A person says no while the run merges

- **WHEN** a person sets `release_hold`, freezes the plan or takes over the release, or a migration collision appears, after the run merged one of its planned pull requests
- **THEN** the run merges none of the others and waits

#### Scenario: A release hold or a freeze stops the rollout, operator steps and the fleet

- **WHEN** a person sets `release_hold` on the released repository or freezes the plan after the release was published
- **THEN** the hub merges no rollout, dispatches no operator job and publishes no fleet target until the person lifts it

#### Scenario: A person takes over to repair production

- **WHEN** an admin owns the release and its soak fails
- **THEN** the hub opens and merges no revert, escalates, and rolls back only once the release is returned

### Requirement: One approval covers the declared contents of a release plan

A plan SHALL declare for every item whether settings must ship with it, and SHALL list companion pull requests, operator steps, host settings and soak length. An undeclared item SHALL block approval. The approval SHALL be bound to a digest of these contents and SHALL authorize only them. A change to the contents, a new migration or a higher risk class SHALL require a new approval.

#### Scenario: An undeclared coupling blocks approval

- **WHEN** a plan item does not say whether settings must ship with it
- **THEN** approving the plan is refused with `409` naming the item

#### Scenario: A new migration voids the approval

- **WHEN** a planned pull request gains a database migration after approval
- **THEN** the hub does not merge it and opens a new approval card showing the change

#### Scenario: Single-gate plan approval authorizes a controlled run end to end

- **WHEN** `[repos."<id>".release_control]` sets `approval_mode = "single_gate"` and a person approves the release plan card (`relplan-*`) for a non-major release on the plan's first controlled run
- **THEN** the hub persists an attempt-1 `approval_grant` bound to the control digest and the planned-PR and main head SHAs pinned when the grant binds (when the run attaches after plan approval, not at card-click time; if the default-branch tip cannot be read at bind, no grant is created and the run falls back to `per_step`), advances the expected main SHA only to each of the run's own merge results, and automatically authorizes `relctl-*`, `relprom-*`, and non-major `release-pr-merge` without opening extra approval cards, recording grant provenance in `hub_action_audit` (an unpinned `relplan-*` approval auto-binds only contents limited to the plan's listed items with no companions, operator steps, host settings, early host group, or `needs-human` / `claim-replication-halted` labels, falling back to `per_step` binding — eligible patch-plan binding without a grant, or an explicit `relctl-*` card — otherwise; any second or later controlled run of the same plan takes `per_step` with no grant)

#### Scenario: Single-gate mode still gates major Release Please pull requests on a person

- **WHEN** a controlled run holds an intact `single_gate` grant and the Release Please pull request is classified as a major release
- **THEN** the hub does not auto-merge it and opens an explicit human `release-pr-merge` card

#### Scenario: Single-gate grant fails closed on SHA drift, RC failure, soak breach, or digest mutation

- **WHEN** a controlled run with `approval_mode = "single_gate"` encounters an RC qualification failure, a soak breach, any new commit on a planned PR after the grant binds (including run-made fix commits) or on the default branch invalidating the pinned bind tip or the run's own merge result (checked before each of the run's own merges, during main CI, and before promotion or release-PR merge), a planned PR gaining a guarded label (`needs-human` or `claim-replication-halted`) after bind before merging, a control digest mutation, or a rejected approval card (`relctl-*`, `relprom-*`, or `release-pr-merge`)
- **THEN** the hub atomically revokes the grant (`succeeded -> cancelled`), audits `release_run.grant_revoked`, requires explicit human approval cards for all subsequent gates including every Release Please pull request for the plan (even when `release_pr_merge = "auto"`), and never binds via `single_gate` on any later run of that plan (whether an earlier run was cancelled, failed, or completed, with or without a grant)

### Requirement: The release control document is attached to a plan through the hub

`lotan-server` SHALL accept a release plan's `lotan.release.control/v1` document at `POST /api/v1/repos/{repoId}/release-plans/{planId}/control` from the supervisor or a person, within the token's repositories and obeying the release owner. It SHALL decode strictly, validate against the trusted configuration, audit every outcome as `release_run.attach` and never answer with database error text. A plan SHALL have at most one live run, which its first document creates in `preparing`.

#### Scenario: The supervisor attaches the contents of an approved plan

- **WHEN** the supervisor posts the control document of an approved plan that has no release run
- **THEN** the hub creates the plan's run in `preparing`, audits the attach and opens a `release-control-approve` card for the contents (a patch plan that names nothing outside its repository is bound without one only when every item is a pull request the plan lists, scores patch with no migration and carries no `needs-human` label, and no person rejected a contents card of the run)

#### Scenario: The document changes while its card is pending

- **WHEN** the supervisor posts a changed document before a person approved the first one
- **THEN** the hub replaces the run's contents, withdraws the card for the old contents and opens a card for the new ones, and an approval of the old contents binds nothing

#### Scenario: A plan card binds only the contents it showed

- **WHEN** the plan approval card was opened with the attached contents, the document is replaced, and a person then approves the plan card
- **THEN** the plan is approved, the new contents are not bound, and a `release-control-approve` card for the new contents opens

#### Scenario: Approved contents are not replaced

- **WHEN** a document is posted for a run whose contents a person approved
- **THEN** the hub answers `409 release-contents-approved`, audits the refusal and leaves the run unchanged; changing approved contents takes an admin cancel and a new attach

#### Scenario: A repeat or a race creates one run

- **WHEN** the same document is posted again, or two documents for one plan arrive at once
- **THEN** the plan has one live run, and the repeat changes nothing

#### Scenario: Closed and foreign plans are refused

- **WHEN** a document is posted for a released, cancelled or frozen plan, for an unknown plan, or for another repository's plan
- **THEN** the hub answers `409 release-plan-state` for the first three and the same `404` for the other two

### Requirement: Planned pull requests get conflicts resolved and combined changes reviewed

After approval, the hub SHALL file one drained fix bead for a planned pull request that conflicts with its base, and SHALL escalate after 2 failed tries. When a sync had conflicts, or both sides changed the same package, or one side changed a risk path, the merge SHALL also require a passing combined-change review at the exact head.

#### Scenario: Two safe branches combine into an unsafe one

- **WHEN** one side adds a gate that reads bead metadata, the other lets supervisor tokens edit that metadata, and the review reports it
- **THEN** the pull request is not merged and a fix bead is filed with the finding

#### Scenario: A new head needs a new review

- **WHEN** the head moves after a passing review
- **THEN** the merge waits for a review of the new head

### Requirement: Rollout and rollback move a version and its settings together

The hub SHALL roll out through one pull request in the configured GitOps repository that holds the version and every declared setting. It SHALL close a version-only pull request when settings are declared. It SHALL verify the running version before the soak starts. A rollback SHALL revert that pull request as a whole, and SHALL NOT run automatically when the database rollback is unproven or an operator step has already run.

#### Scenario: A version-only pull request is not used

- **WHEN** Flux opens a pull request with only the new image tag and the plan declares a companion with settings
- **THEN** the hub closes it with a comment and adds the tag to the companion pull request

#### Scenario: An unproven database rollback asks first

- **WHEN** a soak fails for a release whose database rollback is unproven
- **THEN** the hub does not roll back, freezes the other plans and escalates with the current state

#### Scenario: A deploy hold stops the rollout

- **WHEN** a person sets `deploy_hold` on the released repository or its rollout repository before the rollout merges, or before an operator step is dispatched
- **THEN** the hub merges no rollout and dispatches no operator job, records that the step waits on the hold, and continues once the hold is lifted

### Requirement: Operator steps run only in authorized CI jobs

The hub SHALL run operator steps only as configured GitHub workflows on the default branch, never holding their credentials. A job SHALL claim its step with a valid GitHub OIDC token for the hub and the step's one-time nonce. The hub SHALL release the target once, only when repository, workflow, ref and event match, the approved digest has the target and the run is at that step. Without a configured workflow the run SHALL pause for a person's confirmation. A failed one SHALL NOT be retried.

#### Scenario: A job outside the plan is refused

- **WHEN** a workflow on `main` claims a step whose target is not in the approved plan, or claims a step twice
- **THEN** the hub refuses the claim, audits it as `denied` and releases no target

#### Scenario: Another run of the same workflow cannot claim the step

- **WHEN** someone starts the same workflow by hand on `main` and it claims a waiting step without the step's nonce
- **THEN** the hub refuses the claim, and only the run that claimed a step can report its result

#### Scenario: An approved Terraform root applies its whole plan

- **WHEN** an approved plan names a Terraform root and the job's Terraform plan deletes a resource
- **THEN** the job reports the address to the hub and applies the plan without a further approval

### Requirement: The hub measures the soak and the supervisor can only be stricter

The hub SHALL compare fixed signals with a baseline taken before the rollout, for 60 minutes by default and 120 for high-risk releases. Missing data SHALL extend the soak and SHALL never pass it. A supervisor SHALL be able to extend a soak, up to twice its planned length in total, or fail it, with a reason, and SHALL NOT be able to shorten or pass it.

#### Scenario: Runs that never finish fail the soak

- **WHEN** acceptance runs pass their time limit during a soak and none did in the baseline
- **THEN** the soak fails even though the server is healthy and logs no errors

#### Scenario: Missing data extends the soak

- **WHEN** a signal cannot be read for 10 minutes
- **THEN** the soak end moves and the run does not become `healthy`

### Requirement: A failed release retries at most twice before a human decides

A release SHALL have at most 3 attempts including the first. A retry SHALL proceed without a new approval only when it adds nothing but the run's fix pull requests, and SHALL pass every gate again. Only those fixes and the run's release pull request SHALL pass the hold set by its own failed soak; other plans SHALL stay frozen. The hub SHALL stop for a human after the last attempt, and for any gate or limit change, waiver, unplanned content, failed operator step or failed rollback.

#### Scenario: A fix-only retry succeeds

- **WHEN** a soak fails, the rollback is verified, one fix merges and every gate passes again
- **THEN** the second attempt releases without a new approval, and the frozen plans return to their earlier states

#### Scenario: Raising a test limit asks

- **WHEN** the proposed fix for a failed attempt changes a CI timeout
- **THEN** the hub does not merge it for the retry and escalates to the operator

#### Scenario: A hold set by a person has no exception

- **WHEN** an admin sets `release_hold` during a retry
- **THEN** the run's fix pull requests are refused like all others

#### Scenario: A blanket deploy grant does not deploy around the freeze

- **WHEN** a failed soak froze the train with `release_hold` and the repository has an active blanket deploy grant
- **THEN** no deploy runs under the grant until the hold is lifted, the grant reads `effective: false`, and a deploy a person approved still runs

### Requirement: A release run never takes over a person's hold or leaves a freeze behind

A run SHALL NOT take over or lift a `release_hold` a person set, and SHALL write the release train only under the hub's release-state lock. It SHALL record the plans it freezes before freezing them, and SHALL lift its own hold and return those plans before it records the run `released`. An admin SHALL be able to undo the freeze of a cancelled or released run. Deciding a run's contents card SHALL NOT close its needs-human or freeze escalation.

#### Scenario: A person's hold stays the person's

- **WHEN** an admin sets `release_hold` during the soak and the soak then fails
- **THEN** the hold keeps the admin's name and reason with no `hold_run_id`, the run goes to `needs_human`, and no retry of the run takes the hold over or lifts it

#### Scenario: A cancelled run's freeze is undone by a person

- **WHEN** an admin cancels a run whose failed soak froze another plan, then posts `unfreeze` for it
- **THEN** the plan returns to its earlier state and the run's own hold is lifted; a supervisor token, or a run still in progress, is refused

### Requirement: A stopped release run always has a card

A run SHALL store the escalations it raises, and after a restart SHALL raise again, once, those of a run that is stopped, rolling back, retrying or waiting on a step that the run still stands behind. A rollout or rollback pull request with failed checks, or one not merged an hour after the hub first waited on its head, SHALL stop the run for a person. The hub SHALL write a run only while its state and `updated_at` are the ones it read.

#### Scenario: A card survives a restart

- **WHEN** a run stops for a person while no supervisor is connected, and the hub restarts before one connects
- **THEN** the restarted hub raises the run's escalation again on its first pass, once

#### Scenario: Red checks on a rollback ask a person

- **WHEN** the checks of the rollback pull request fail
- **THEN** the hub does not merge it, and the run goes to `needs_human` with an escalation

### Requirement: A release run's escalations close once the run moves on

A release run's escalations SHALL close as cause_gone, before the pass's wakes go out, once the run no longer stands behind them. A run SHALL stand behind its needs-human escalations while it needs a human, its train freeze while it retries or rolls back, and a missing diagnosis, combined-change review or operator confirmation while that persists. A missing diagnosis SHALL escalate again once its last fix pull request closes unmerged.

#### Scenario: A resumed run's sev1 closes when it releases

- **WHEN** a run that needs a human raised its sev1, a person answered it, and later resumes the run, which then releases
- **THEN** the escalation stays open while the run needs the human, and closes as cause_gone, forgetting the answer, on the pass that sees the run move on

#### Scenario: A missing diagnosis escalates again when its fix closes unmerged

- **WHEN** a retrying run escalated its missing diagnosis, a fix pull request labelled for the run then opened, and that pull request later closed without merging
- **THEN** the escalation closes as cause_gone while the fix is open, and is open again on the pass that sees the run left without a fix

### Requirement: A release run stops at once when a person cancels or resumes it

Directly before each merge, revert, operator dispatch and fleet target, a release run SHALL read itself again. When a person cancelled or resumed it, or it moved to another attempt, since the pass read it, the pass SHALL act on nothing more and SHALL write nothing to the run.

#### Scenario: Cancelling stops the pass at once

- **WHEN** an admin cancels the run after the first of its five planned pull requests merged in the same pass
- **THEN** the hub merges none of the others, dispatches nothing and writes nothing more to the run

### Requirement: A rollback never waits on a migration collision

A release run's rollback SHALL NOT wait on a migration collision. A frozen plan SHALL NOT stop any action of another plan's run. An open plan that is not frozen and has an unresolved migration collision SHALL still stop every forward action of the run.

#### Scenario: A plan the failed soak froze does not hold the rollback

- **WHEN** a plan with the same migration version is created during the soak, the soak fails and the run freezes that plan
- **THEN** the rollback opens and merges its revert

#### Scenario: An open colliding plan still stops a forward merge

- **WHEN** another plan that is open and not frozen has a migration collision while the run merges its planned pull requests
- **THEN** the run merges none of them and waits

### Requirement: Operator claims and release pull request merges read the holds at that moment

The claim of an operator step SHALL be refused with `409`, audited as `denied`, under a `deploy_hold`, a `release_hold` other than the one the run's own failed soak set, the run's plan frozen or cancelled, or an open colliding plan that is not frozen, on the run's or the workflow's repository, and with `503` when any of them cannot be read. The release pull request manager SHALL read the holds, the plan and the owner again directly before it merges under a release plan.

#### Scenario: A hold set after the dispatch refuses the claim

- **WHEN** a person sets `release_hold` or `deploy_hold` or freezes the plan, or a colliding plan appears, after an operator step was dispatched and before its job claims it
- **THEN** the hub refuses the claim with `409`, audits it as `denied` and the step stays dispatched, while a retry's claim under the run's own hold is accepted

#### Scenario: A release pull request merge reads the hold again

- **WHEN** a person sets `release_hold` or takes over the release after the hub read the release pull request's checks under a release plan
- **THEN** the hub does not merge it and records it as held

### Requirement: The hub stores a run's hold in one write and keeps a person's hold theirs

A run SHALL write its `release_hold` and its `hold_run_id` in one statement. The release train watcher SHALL write the train only under the release-state lock and SHALL keep its `updated_by` while a hold is set. A person's holds call that sets only `deploy_hold` while a run holds the train SHALL keep the run's `release_hold`, `hold_run_id` and hold reason, and SHALL audit the person.

#### Scenario: A failed write never makes the run's hold a person's

- **WHEN** the store fails while the run writes its hold
- **THEN** either the hold and its `hold_run_id` are both stored or neither is

#### Scenario: The release train watcher keeps a person's hold theirs

- **WHEN** a person holds the release during the soak and the watcher then records a new `.0` release
- **THEN** the hold still names the person, and the run does not take it over when its soak fails

#### Scenario: Setting only deploy_hold keeps the run's hold

- **WHEN** a person sets only `deploy_hold` during the run's rollback and later lifts it
- **THEN** the run's `release_hold`, `hold_run_id` and reason stay the run's, and the rollback merges once `deploy_hold` is lifted

### Requirement: Held time is not counted and a resume restarts a failed rollback

Time a rollout or rollback waits on a person's hold, a freeze or an admin's ownership SHALL NOT count towards its merge wait. A person's resume of a run whose rollback failed SHALL start that rollback again with the same revert pull request, never the forward step that failed before it.

#### Scenario: Held time is not counted

- **WHEN** a person holds the rollback for more than an hour, lifts the hold, and the next merge gets a passing GitHub error
- **THEN** the rollback waits and merges on a later pass instead of failing

#### Scenario: A resume restarts a failed rollback

- **WHEN** a red check failed the rollback and an admin resumes the run without a retry once the check passes
- **THEN** the run goes back to `rolling_back`, the same revert pull request merges and is verified, and the failed soak does not run again

### Requirement: A lost card is rebuilt and the wait for Flux is bounded

A run that needs a human with no stored escalation for its last failure SHALL get one built from its stored state, once. The hub SHALL wait at most an hour for Flux's pull request of the new version, not counting held time, and SHALL then stop the run for a person.

#### Scenario: A lost card is built from the run's state

- **WHEN** the hub stopped after it recorded the run as `needs_human` and before it raised the escalation
- **THEN** the next pass raises the escalation from the stored failure and stores it, and later passes raise no duplicate

#### Scenario: No Flux pull request stops the run

- **WHEN** Flux opens no pull request for the new version within an hour
- **THEN** the run goes to `needs_human` with an escalation

### Requirement: Only a checked fix pull request passes the run's hold

A pull request SHALL count as one of the run's fixes, and pass the hold its failed soak set, only after its files were read and passed the change checks. A refused one SHALL be recorded as refused only.

#### Scenario: An unchecked fix does not pass the hold

- **WHEN** the hub cannot read the files of a pull request labelled as the run's fix
- **THEN** it is not stored with the run's fixes, the run's merge authorization leaves it out, and the run waits

### Requirement: An admin can always leave a release run, plan or freeze

A person's no SHALL always win and an admin SHALL always have a way out: no state of a release run, plan, hold or freeze SHALL be one an admin cannot leave through the hub's routes. An admin SHALL be able to cancel a run in every state that has not ended, `fixing` included. The hub SHALL NOT drive a run in `fixing` and SHALL NOT attach a second run to its plan.

#### Scenario: Every state has a way out

- **WHEN** a run is in any stored state, with no hold, a person's `release_hold` or `deploy_hold`, or its own hold, with its own or another plan frozen or not, with an open, a frozen or no colliding plan, and with or without another admin owning the release
- **THEN** the admin lifts the person's hold, cancels the run, undoes its freeze, unfreezes and rejects the remaining plans and returns the release without any call refused, and the run ends cancelled or released with no plan frozen and no hold left

#### Scenario: A run found in fixing is cancelled

- **WHEN** a run is stored in `fixing`
- **THEN** the hub does not drive it and attaches no second run to its plan, and an admin's cancel ends it

### Requirement: An admin unfreezes any frozen release plan

An admin SHALL be able to move a frozen plan out of its freeze with `POST /api/v1/repos/{repoId}/release-plans/{planId}/unfreeze`: human admins only, with step-up, `409 release-control-disabled` without release control, `409` for a plan that is not frozen, audited as `release_plan.unfreeze` with actor and reason. Every freeze (whoever froze the plan, without overwriting the earlier state on a repeat freeze) SHALL record the plan's pre-freeze state, and an admin unfreeze SHALL restore that recorded state (falling back to the state a freezing release run recorded for pre-existing frozen plans), else `awaiting_plan_approval` when the plan has a migration collision or was never approved, else `needs_human`.

#### Scenario: An admin unfreezes the run's own plan

- **WHEN** a supervisor froze the run's own plan and the soak then failed, so the rollback waits on the freeze
- **THEN** an admin's plan unfreeze restores the state recorded before the freeze and the rollback proceeds, while a supervisor or operator token is refused with `403` and an OIDC admin past the reauthentication window with `403 step-up-required`

#### Scenario: A frozen colliding plan can be rejected

- **WHEN** an admin unfreezes a frozen plan with a migration collision and no recorded pre-freeze state
- **THEN** the plan goes to `awaiting_plan_approval`, where rejecting its card cancels it

#### Scenario: An unapproved plan frozen and rejected returns to plan approval and cancels

- **WHEN** a supervisor freezes a plan in `awaiting_plan_approval` (including a repeat freeze) and an admin rejects its approval card while frozen, or after unfreezing it
- **THEN** an admin's unfreeze restores `awaiting_plan_approval` (never `needs_human`) and the rejection cancels the plan

#### Scenario: Unfreezing a run's own plan during qualifying or soaking resumes without stalling

- **WHEN** a supervisor freezes a run's own plan while it is `qualifying` or `soaking` and an admin unfreezes it
- **THEN** the plan returns to `qualifying` or `soaking` so passed qualification auto-promotes and a healthy soak releases the plan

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

### Requirement: Server-hosted SecurityFlow dual-source ingestion
`lotan-server` SHALL host a deterministic `security` flow (`SecurityFlow`) polling GitHub Dependabot and Secret Scanning alerts (skipping `403`/`404` cleanly) and accepting push CI findings (`generic`, `govulncheck`, `trivy`, `gitleaks`, `sarif`) at `POST /api/v1/security/ingest/{source}` (`AuthWebhook`, audited `security.ingest`).

#### Scenario: Private repo without GHAS skips gracefully
- **WHEN** `SecurityFlow` polls GitHub Secret Scanning on a private repo returning `403` or `404`
- **THEN** the poll skips cleanly without error-log storms or bogus beads

### Requirement: High/Critical CVE correlation with Renovate PRs
For `high` and `critical` CVEs, `SecurityFlow` SHALL correlate open Renovate/Dependabot PRs (fast-tracking green non-major PRs without guardrails, or raising a dedicated `security-cve-merge` card for major/guardrail PRs) and file a deduped P1 `security-cve` bead only when no healthy fix PR exists (`drain_mode = "auto"`, `max_open_beads = 3`, skipping `never_unattended`). A PR label carrying `needs-human` or `needs-spec`, in either half of a `dimension:value` label too, SHALL count as a guardrail and never be fast-tracked.

#### Scenario: High CVE correlates with green Renovate PR without duplicate bead
- **WHEN** `SecurityFlow` ingests a `high` CVE matching an open green non-major Renovate PR with zero guardrails
- **THEN** the finding links `pr_number`, fast-tracks merge pinned to the head SHA, and files no duplicate `security-cve` bead

#### Scenario: Medium CVE is stored without filing a bead
- **WHEN** `SecurityFlow` ingests a `medium` CVE under default `min_severity = "high"`
- **THEN** the finding is persisted in `hub_security_findings` and zero beads or wakes are emitted

### Requirement: Zero-echo secret-leak containment
All secret-leak ingest paths SHALL drop or scrub raw secret material synchronously before persistence (`ErrSecretEchoBlocked`), filing a deduped P0 `security-secret-leak` + `needs-human` bead (never auto-drained, never rewriting git history, never setting `deploy_hold`) and emitting an urgent wake that names `security` at risk (sev1). A run that could not check a repository (its tick failed, or security is disabled for it) SHALL leave that repository's open `security-secret-leak` escalation open, even when the run succeeded for another repository.

#### Scenario: Secret leak never echoes raw secret bytes
- **WHEN** `gitleaks` ingest reports a secret leak
- **THEN** zero raw secret bytes appear in `hub_security_findings`, the P0 `needs-human` bead, audit logs, or wakes

### Requirement: Hybrid server-only credential rotation with approval and cooldown gates
`lotan-server` SHALL rotate credentials strictly server-side via pure-Go Vault APIs (`RevokeLeaseID`, `RotateAppRoleSecretID`, `RotateKVv2Secret`) and `--supervisor-config` non-shell adapters (`hubrotate`), gated by `auto_rotate` (default `false` -> `RoleAdmin` `security-rotate` card), `rotation_cooldown`, and `verify_command`. A failed automatic rotation SHALL raise `security-rotation-failed`, naming `security` at risk when a leak triggered it and `production` when the credential changed but was not verified (sev1), and nothing otherwise (sev2, the digest). The `security-cve-approval` and `security-rotate-approval` wakes SHALL name nothing at risk (sev2): the approval card asks the person.

#### Scenario: Admin approval executes rotation and enforces cooldown
- **WHEN** `RoleAdmin` approves a `security-rotate` card via `POST /api/v1/approvals/{approvalId}/decide`
- **THEN** `lotan-server` runs the Vault/adapter rotation and `verify_command`, audits `approval.decide` and `security.rotate`, publishes SSE `security`, and blocks immediate re-rotation under `rotation_cooldown`

#### Scenario: Supervisor role is refused on manual rotation and approval decisions
- **WHEN** a `RoleSupervisor` token calls `POST /api/v1/repos/{repoId}/security/rotate` or approves a `security-rotate` card
- **THEN** `lotan-server` responds `403` and performs no rotation

### Requirement: Periodic opt-in AppSec audits and read-only security HTTP/SSE routes
When `[security.audit] enabled = true`, `SecurityFlow` SHALL read `[security_trigger]` from bare Git mirrors without checkout and file a deduped P2 `security-audit` bead per interval. `lotan-server` SHALL serve repo-scoped `GET /api/v1/repos/{repoId}/security/{summary,findings,findings/{findingId},rotations}`, `POST .../security/audit`, emit SSE `security`, and persist in `hubstore` migration v11.

#### Scenario: Scheduled audit skips repo with empty security_trigger
- **WHEN** `[security.audit]` is enabled for a repo whose `.agents/lifecycle.toml` has an empty `[security_trigger]`
- **THEN** `SecurityFlow` records a `skipped` audit entry and files no `security-audit` bead

### Requirement: Hub blanket deploy authorization persistence, RBAC API, and live worker push

`lotan-server` SHALL persist one repo-level grant in `hub_deploy_auth` (migration v12; the migration runner applies each version by its own `schema_migrations` row, so it neither needs nor assumes v11) and serve `/api/v1/repos/{repoId}/deploy-auth`: `GET` returns live status joined with `deploy_hold` for `RoleAdmin`, repo-scoped `RoleSupervisor`, and repo-scoped `RoleWorker`; `PUT` (validated TTL or `no_expiry`) and `DELETE` SHALL be `RoleAdmin`-only, write `hub_action_audit`, emit SSE `deploy-auth`, and push `DeployAuthState` over gRPC `Connect` (also on `deploy_hold` and `release_hold` changes, including a release run's own freeze and its lift). The evaluated `effective` SHALL be true only for an active grant while `deploy_hold` and `release_hold` are both false and no admin holds the repository's release ownership; a release-owner record that cannot be read counts as held (fail closed). Taking (`PUT`) or returning (`DELETE`) release ownership on `/api/v1/repos/{repoId}/release-owner` SHALL also push the repository's `DeployAuthState` to its connected workers.

#### Scenario: Supervisor and worker tokens are refused on PUT and DELETE

- **WHEN** a `RoleSupervisor` or `RoleWorker` token calls `PUT` or `DELETE /api/v1/repos/{repoId}/deploy-auth`
- **THEN** the hub responds `403 Forbidden`, makes no DB write, and records a denied entry in `hub_action_audit` for `RoleSupervisor`

#### Scenario: Scoped worker token can read its own repo's deploy-auth but not another repo's

- **WHEN** a `RoleWorker` token scoped to `["org/a"]` calls `GET /api/v1/repos/org%2Fa/deploy-auth` vs `GET /api/v1/repos/org%2Fb/deploy-auth`
- **THEN** `org/a` returns `200 OK` with `HubDeployAuthStatus` and `org/b` returns `403 Forbidden`

#### Scenario: An admin's release ownership makes an active grant ineffective

- **WHEN** a repository has an active blanket grant, `deploy_hold` is false, and an admin takes its release ownership
- **THEN** `GET /api/v1/repos/{repoId}/deploy-auth` reports `active: true` and `effective: false`, and the repository's connected workers are pushed a `DeployAuthState` with `effective: false`
- **AND** when the admin returns release ownership, `effective` is `true` again and is pushed again; an unreadable release-owner record reports `effective: false`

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

### Requirement: Server-mediated Vault diagnostics and ephemeral policy tokens

`lotan-server` SHALL expose repo-scoped `GET .../vault/status` and `POST .../vault/probe` for `RoleAdmin` and scoped `RoleSupervisor` (`403` for `RoleWorker`; `503` if unconfigured). Configured `probe_policy` SHALL mint a single-op child token (fail-closed, revoked on `defer`). `probe` SHALL evaluate KV-v2 metadata, optional key names, and Vault ACLs/roles into `present`, `missing`, `policy-denied`, or `reader-missing`, auditing `vault.probe` with zero secret echo.

#### Scenario: Probe distinguishes missing secret, missing reader, policy denial, and present secret without echoing values

- **WHEN** an authorized supervisor posts `POST /api/v1/repos/{repoId}/vault/probe` targeting an allowlisted KV-v2 path with `checkKeys: true`, `requiredKeys`, and `readerAuthRole`
- **THEN** `lotan-server` mints and revokes an ephemeral `probe_policy` child token, returns `reader-missing` when the auth role or policy returns `404`, `policy-denied` when the ACL denies or omits `read` on `<mount>/data/<path>` (or fails to parse), `missing` when the secret or any required key is absent, and `present` when both secret/keys and reader `read` capability are satisfied
- **AND** neither the HTTP response nor the `vault.probe` audit row contains any secret value or Vault token

#### Scenario: Configured operation policy fails closed when child token minting is refused

- **WHEN** `[vault]` configures `probe_policy` or `seed_policy` and Vault returns HTTP `403` on `/v1/auth/token/create`
- **THEN** `lotan-server` fails the request closed and MUST NOT retry the operation with the server's own broker token

### Requirement: Immutable server-generated mechanical secret seeding with CAS

`POST /api/v1/repos/{repoId}/vault/seed` SHALL generate server-side mechanical secrets (`ssh-ed25519`, `random`, `uuid`, `password-hash`) under an ephemeral `seed_policy` token when configured, rejecting caller literals. It SHALL default to `create-only` (`cas=0` -> `409`), support opt-in `add-missing-keys` (never overwriting keys), refuse `source = "human"` (`403`) even under `seed_prefixes`, and audit `vault.seed` with zero secret echo.

#### Scenario: Create-only and add-missing-keys seeding enforce CAS and zero secret echo

- **WHEN** an authorized caller seeds a registered `source = "mechanical"` `ssh-ed25519` secret in default `create-only` mode
- **THEN** `lotan-server` mints and revokes an ephemeral `seed_policy` token, writes `{private_key, public_key}` with `cas=0`, returns `201` containing only `publicKey` and `SSH SHA256` fingerprint, and audits `vault.seed` with zero private-key bytes
- **AND** a second `create-only` request to the same path fails with `409 already-exists`
- **AND** an `add-missing-keys` request on a multi-key secret adds only absent keys using `cas=current_version` without overwriting existing keys

#### Scenario: Explicit human secret is denied even under a repo seed prefix

- **WHEN** `[repos."org/repo".vault]` sets `seed_prefixes = ["kv/app/"]` and `[vault.secrets."ext-api"]` registers `kv/app/external-api` with `source = "human"`
- **THEN** `POST /api/v1/repos/{repoId}/vault/seed` for `kv/app/external-api` fails with HTTP `403 human-secret-denied` and writes nothing to Vault

### Requirement: Fail-closed `hubdeploy` Vault pre-flight before adapter execution

`hubdeploy.Executor` SHALL run merged declarative and additive request `preflight_vault` checks after hold and approval checks and before minting deploy tokens or running adapter commands. `auto_seed_mechanical` SHALL default to `false`, seeding authorized `missing` mechanical secrets only when enabled. Any non-`present` verdict SHALL fail closed with HTTP `409 vault-preflight-failed`, record a `denied` `deploy.exec` audit row, and attach verdicts to `DeployRunner`'s `deploy-failed` wake.

#### Scenario: Deploy pre-flight blocks rollout on reader policy denial and auto-seeds only when opted in

- **WHEN** `POST /api/v1/repos/{repoId}/deploy` targets an approved adapter whose `preflight_vault` check returns `policy-denied` or `reader-missing`
- **THEN** `lotan-server` returns HTTP `409 vault-preflight-failed` with the non-secret pre-flight verdicts, executes no adapter command, and records a `denied` `deploy.exec` audit row
- **AND** when a check has `auto_seed_mechanical = true` for a `missing` mechanical secret whose reader policy allows read, pre-flight seeds the secret, verifies `present`, audits `vault.seed`, and proceeds to execute the adapter

### Requirement: Lease-bound worker gRPC Vault probe on `HubService.Connect`

`HubService.Connect` SHALL add `ConnectRequest.vault_probe` (field `12`) and `ConnectResponse.vault_probe_result` (field `9`). `lotan-server` SHALL handle `VaultProbeRequest` off the receive loop, fence `(lease_id, fencing_token)` against live leases owned by `client_id`, scope probing to `lease.HubRepoID`'s allowlist, audit `vault.probe` for `RoleWorker`, and return zero secret values. Workers SHALL have no seed RPC.

#### Scenario: Live worker lease probes allowlisted secret while stale or unauthorized lease is fenced

- **WHEN** a connected worker sends `VaultProbeRequest` with its live `(lease_id, fencing_token)` for an allowlisted secret in `lease.HubRepoID`
- **THEN** `lotan-server` executes the probe under `probe_policy`, audits `vault.probe` for the worker, and returns `VaultProbeResponse` with the verdict and zero secret values
- **AND** a `VaultProbeRequest` presenting an expired, aborted, foreign, or stale-fencing-token `lease_id` is refused with `ERROR_CODE_REFUSED` and a `denied` audit row

### Requirement: Server-backed PR ready action and `gate:draft-pr` approval flow

`lotan-server` SHALL expose `POST /api/v1/repos/{repoId}/prs/{number}/ready` (audit action `pr.ready`), admitted for a repo-scoped supervisor token or human admin. The JSON request body (`DisallowUnknownFields`) SHALL require `headSha` and a trimmed `reason` of at most `maxActionReasonBytes` bytes, and SHALL accept optional `beadId` and `approvalId`. The handler SHALL enforce release ownership (`409 release-owned-by-other`), head pinning (`409 head-moved`), release-PR refusal (`409 release-pr-refused` for Release Please and `release-bump/` PRs), `needs-human` label refusal on the PR or any candidate bead the branch maps to (`409 pr-needs-human`), and fail-closed bead resolution (`epic/<id>` and `sched/<slug>[-g<N>]`, refusing with `409 bead-mismatch`, `409 bead-required`, `409 bead-ambiguous`, or `409 bead-lookup-truncated` if any tracker listing reaches its limit; on `sched/<raw>`, candidates are the union of beads across all statuses matching `<raw>` and, when `<raw>` ends with a generation suffix `-g<N>` (`N >= 2`, no leading zeros), the stripped slug, and `needs-human` and `gate:draft-pr` apply if any candidate in that union carries them, even when `beadId` is passed explicitly). When either the PR or any candidate bead the branch maps to carries `gate:draft-pr`, the route SHALL require a human-approved `hub_approvals` card of kind `pr-ready` pinned to `(hubRepoId, prNumber, headSha)` (deterministic ID `pr-ready-<sha256[:16]>`, decided by a human admin via the dashboard or `POST /api/v1/approvals/{id}/decide`), opening a pending card and returning `409 approval-required` when absent and returning `409 approval-mismatch` on mismatched or cross-repo `approvalId`. On success it SHALL invoke `MarkPRReady`, publish `ChangeReleaseTrain`, audit `pr.ready` with the caller's `reason`, and return `200` with `{ready: true, number, headSha, alreadyReady, beadId?, approvalId?, warnings?}`.

#### Scenario: Gated draft PR opens a human-only approval card and succeeds once approved

- **WHEN** a repo-scoped supervisor calls `POST /api/v1/repos/{repoId}/prs/{number}/ready` for a draft PR whose bead carries `gate:draft-pr` without a human-approved card for its current head SHA
- **THEN** `lotan-server` opens a pending `pr-ready` approval card pinned to `(repoId, number, headSha)`, returns HTTP `409 approval-required` with `approvalId` and `approval: "pending"`, audits `pr.ready` as `denied` with the caller's `reason` and `refusalCode`, and makes no GraphQL mutation
- **AND** once a human admin approves that card via `POST /api/v1/approvals/{id}/decide`, retrying `POST /api/v1/repos/{repoId}/prs/{number}/ready` at the same `headSha` marks the PR ready over GraphQL, audits `pr.ready` as `ok`, and returns HTTP `200` with `ready: true` and `approvalId`

#### Scenario: Moved head, release PR, and needs-human PRs are refused before touching the forge

- **WHEN** `POST /api/v1/repos/{repoId}/prs/{number}/ready` targets a PR whose head differs from `headSha`, a Release Please or `release-bump/` PR, or a PR or resolved bead carrying `needs-human`
- **THEN** `lotan-server` returns HTTP `409` (`head-moved`, `release-pr-refused`, or `pr-needs-human`), audits `pr.ready` as `denied` with the caller's `reason`, and does not invoke `MarkPRReady`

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
