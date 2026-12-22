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

After a repository publishes a `.0` semver release tag, `lotan-server` SHALL
transition that repository to `patch-only` mode, raise a pending `release-train`
approval card for the human operator, and wake connected supervisors. During
`patch-only` mode, `lotan-server` SHALL allow merging patch-safe changes (`fix:`,
`hotfix:`, `chore:`, `docs:`, `ci:`, `refactor:`, `test:`, `build:`, `perf:`
without breaking `!` or capability labels) and MUST fail closed by holding
`feat:`, `feat!:`, breaking, capability-labeled, or unrecognized PRs until a
human (`RoleAdmin`) opens the `accepting-capabilities` window.

#### Scenario: Capability PR is held during `patch-only` window

- **WHEN** a repository is in `patch-only` mode after `v0.14.0` and a merge is requested for a PR titled `feat(hub): add widget` or an untyped title `update widget`
- **THEN** `lotan-server` refuses the merge with HTTP `409` citing `patch-only` mode

#### Scenario: Patch-safe PR merges during `patch-only` window

- **WHEN** a repository is in `patch-only` mode and a merge is requested for a green PR titled `fix(hub): handle nil lease` with matching head SHA
- **THEN** `lotan-server` merges the PR using `--match-head-commit` and records an `ok` audit entry

#### Scenario: Human opens capability window

- **WHEN** an operator with `RoleAdmin` calls `POST /api/v1/repos/{repoId}/release-train/open` (or approves the `release-train` card in Hub UI)
- **THEN** the repository transitions to `accepting-capabilities` and pending capability PRs become eligible to merge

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

When forge access is configured, `POST /api/v1/repos/{repoId}/prs/{number}/closeout` SHALL enqueue an async, per-`(repo, PR)` deduped worker over a detached hookless mirror worktree. It SHALL verify `pr.HeadSHA`, archive an active PR OpenSpec change Go-natively, merge `origin/<default>` without rebasing, and fast-forward push to `pr.HeadRef` without merging the PR. Outcomes SHALL be audited, and refusals or conflicts SHALL emit a `SupervisorWake`.

#### Scenario: PR closeout archives active change, merges default branch, and pushes without merging the PR

- **WHEN** an authorized caller posts `POST /api/v1/repos/{repoId}/prs/{number}/closeout` for an open PR carrying a synced active OpenSpec change behind `origin/main`
- **THEN** `lotan-server` answers `202 Accepted`, archives the change Go-native with hooks disabled, merges `origin/main`, fast-forward pushes to the PR head branch, records an `ok` `pr.closeout.run` audit row, and leaves the PR open for explicit merge

#### Scenario: Merge conflict or archive refusal aborts cleanly and wakes supervisors

- **WHEN** the async PR closeout worker encounters an unsynced delta spec or a merge conflict against `origin/main`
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

The `lotan-supervisor` and `lotan-supervisor-alerts` skills SHALL delegate every `new-alert` and `alert-recurring-noise` wake (Grafana and GitHub CI/drift alerts) to an isolated read-only diagnostic subagent (`capable` tier) to gather live evidence before filing or updating a bead, and SHALL record or update a durable escalation (`lotan supervisor escalation`) for every `needs-human` alert bead, held-plan operator action, or `alert-recurring-noise` wake.

#### Scenario: Alert triage gathers live evidence read-only and escalates `needs-human` and recurring noise

- **WHEN** a thin supervisor handles a `new-alert` for a held Terraform drift plan or an `alert-recurring-noise` wake
- **THEN** it delegates read-only diagnosis before mutating beads, never runs local `bd`/`gh`/live mutations, and creates or updates a durable escalation record via `lotan supervisor escalation`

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

### Requirement: Four deterministic defect circuit breakers and durable migration v5 store

`hubstore` migration v5 SHALL add dialect-neutral `hub_defects`, `hub_defect_events`, `hub_deploy_soaks`, and `hub_defect_retros` tables (SQLite and Postgres, cleaned in `DeleteRepo`). `DefectsFlow` SHALL enforce four hard breakers: repro-or-stop fail-closed gate (zero speculative patches), per-repo open-defect and daily auto-PR caps, deploy-soak alert collapse plus storm pause, and recurrence/oscillation or failed-rollback `needs-human` halts.

#### Scenario: Outage storm pauses auto-drain until operator clears or cooldown expires
- **WHEN** distinct defect fingerprints for a repository reach `storm_threshold` within `storm_window`
- **THEN** `DefectsFlow` records `storm_paused`, pauses new defect bead drains, and emits one `defect-storm-paused` escalation wake
- **AND** alerts correlated to an active `soaking` deploy collapse onto one deploy-regression defect record

#### Scenario: Recurring defect after fix deployment trips oscillation breaker
- **WHEN** a defect fingerprint recurs after its `fix_deploy_sha` deployed or reaches `max_fix_attempts`
- **THEN** `DefectsFlow` marks the defect `oscillating`, emits `defect-oscillation` (`needs-human`), and refuses further autonomous drains for that fingerprint

### Requirement: Mandatory originating-epic caused-by attribution on Dolt and defect beads

`doltbeads` and `POST/PATCH /api/v1/repos/{repoId}/beads` SHALL support non-blocking `caused-by` dependency edges (never marking issues blocked). Every pre-merge QA or runtime defect bead SHALL link via `caused-by` and `metadata.defect_origin` (`origin_epic`, `origin_bead`, `origin_commit`, `origin_confidence`) to its originating epic, falling back to `origin_commit` plus `legacy-unattributed` only when code predates any epic.

#### Scenario: Defect bead links caused-by to originating epic without blocking work
- **WHEN** a defect bead is created with `causedBy: ["lotan-epic1"]` and `metadata.defect_origin`
- **THEN** Dolt commits the `caused-by` edge atomically and `bd ready` / `BlockingEdges` still treat the bead as unblocked

#### Scenario: Pre-epic code falls back explicitly to legacy-unattributed
- **WHEN** provenance correlation traces a defect to a commit predating any epic
- **THEN** `metadata.defect_origin` records the exact `origin_commit` with `origin_confidence: "legacy-unattributed"` and label `legacy-unattributed`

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
