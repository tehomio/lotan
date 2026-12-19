# Lotan Server-Backed Supervisor Actions Specification

## Purpose

Define the server-hosted deterministic supervisor action plane in `lotan-server`,
its authentication and audit boundaries, release-train capability gating,
host-targeted worker dispatch, Vault per-lease token brokering, and the thin
laptop supervisor CLI/runtime contract.

## ADDED Requirements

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
