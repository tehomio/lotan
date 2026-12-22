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
