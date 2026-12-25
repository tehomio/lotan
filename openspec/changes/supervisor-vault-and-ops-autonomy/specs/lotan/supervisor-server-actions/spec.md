## MODIFIED Requirements

### Requirement: Vault self-renewal and per-lease worker token brokering

`lotan-server` SHALL authenticate to Vault using configured `auth_method` (`"token"`, `"kubernetes"` re-reading the projected ServiceAccount JWT file on every login, or `"approle"` reading `role_id_file` and `secret_id_file`), caching the active non-token-file client token strictly in memory. `lotan-server` SHALL renew its own Vault token on a background schedule and, for `kubernetes` and `approle`, SHALL automatically re-login once on HTTP `403`, expiry, or max-TTL exhaustion, escalating `ErrReauth` only after `max_reauth_failures` (default `3`) consecutive login failures. `lotan-server` SHALL mint a short-lived, non-renewable, policy-scoped Vault token for each dispatched lease whose repository/workflow configures a worker Vault policy, SHALL persist only the Vault token accessor in `hub_vault_leases`, deliver the token over the authenticated `Connect` stream in `DispatchLease`, and revoke the accessor on `LeaseReport`, `AbortLease`, refusal, or expiry. Raw JWTs, AppRole secrets, and Vault tokens SHALL never be logged or persisted.

#### Scenario: Worker receives ephemeral lease Vault token and server revokes on completion

- **WHEN** `hubdispatch` leases a bead for a policy-configured repo to a worker
- **THEN** `DispatchLease.vault_token` carries the minted token, `hub_vault_leases` stores only its accessor, and the worker injects it into the run environment without writing it to the run journal
- **AND** when the worker sends `LeaseReport` (or the lease expires/aborts), `lotan-server` revokes the accessor in Vault and marks `revoked_at`

#### Scenario: Kubernetes Vault token hitting max-TTL re-logins silently with rotated SA JWT

- **WHEN** `lotan-server` uses `auth_method = "kubernetes"` and Vault returns HTTP `400` (`max ttl`) or HTTP `403` on renewal or lease minting
- **THEN** `lotan-server` re-reads `k8s_jwt_file`, logs in via `/v1/auth/<k8s_mount>/login`, retries the operation with the new in-memory token, emits zero `vault:reauth` wakes, and escalates `ErrReauth` only if login fails `max_reauth_failures` times in a row

### Requirement: Deterministic release-plan risk scoring and migration collision gate

`lotan-server` SHALL compute a deterministic risk profile for candidate pull requests and epics, classifying each release plan as `patch`, `batchable`, or `solo` in `hub_release_plans` (migration v9). It SHALL parse `internal/hubstore/migration*.go` via Go AST to detect duplicate migration versions (new legacy sequential versions `< 2000010100` at or below main's highest legacy version collide; timestamped `YYYYMMDDNN` versions never need to be contiguous; a version already on main or claimed by two candidates collides) and SHALL refuse colliding or incompatible capability merges with HTTP `409` while a `solo` plan or active RC is in flight, honoring `RoleAdmin` overrides.

#### Scenario: Migration version collision and solo train block incompatible capability merges

- **WHEN** a candidate capability PR adds a `hubstore` migration version that duplicates another open PR or while an active `solo` release plan is in flight
- **THEN** `POST /api/v1/repos/{repoId}/release-plans` classifies the migration PR as `solo` and records `migration-version-collision`
- **AND** `POST /api/v1/repos/{repoId}/prs/{number}/merge` refuses an incompatible capability PR with HTTP `409` (`release-plan-blocked` or `migration-version-collision`) and audits `AuditDenied`

## ADDED Requirements

### Requirement: Shared GitHub OIDC verifier and CI-brokered deploy job endpoints

`lotan-server` SHALL verify GitHub OIDC JWTs via a shared `internal/huboidc` verifier for both release steps and CI-brokered `github_workflow` deploy jobs. Dispatching a `github_workflow` adapter via `POST /api/v1/repos/{repoId}/deploy` SHALL persist a single-use nonce hash, trigger the configured workflow on `workflow_ref`, and return HTTP `202` with the job id. `POST /api/v1/deploy-jobs/{jobId}/claim` and `POST /api/v1/deploy-jobs/{jobId}/result` SHALL accept only valid GitHub OIDC tokens (`AuthOIDC`), verifying `iss`, `aud`, `exp`, `nbf`, `event_name == "workflow_dispatch"`, `repository`, `ref`, `workflow_ref`, and constant-time nonce match on claim (`409` on replay) and matching claimed `run_id` on result. `GET /api/v1/repos/{repoId}/deploy-jobs/{jobId}` SHALL expose read-only job state to `RoleAdmin` and scoped `RoleSupervisor`. Repo-level blanket deploy authorization SHALL NOT waive `never_blanket` adapters or `never_unattended` deploy beads, which SHALL strictly require per-run `RoleAdmin` approval.

#### Scenario: High-blast `never_blanket` Terraform root refuses blanket deploy authorization

- **WHEN** `tehomio/tevel` has an active repo-level blanket deploy grant and a deploy targets an adapter marked `never_blanket = true` (such as `vault/prod`) without a per-run `RoleAdmin` approval
- **THEN** `POST /api/v1/repos/{repoId}/deploy` refuses with HTTP `409` citing `never_blanket`, dispatches no workflow, and records a `denied` audit entry
- **AND** a routine Terraform adapter (`never_blanket = false`, such as `homelab`) succeeds under the same blanket grant with HTTP `202`, claims once via GitHub OIDC (`409` on replay), and reports its non-secret result via `/result`

### Requirement: Structured wake outcomes, consecutive-skip escalation, and host MCP health probes

`SupervisorAck` on `SupervisorConnect` SHALL carry optional `outcome` (`"ok"`, `"skipped"`, or `"degraded"`, with empty treated as `"ok"` for older runtimes) and bounded `reason`. `lotan-server` SHALL project `wakes_delivered`, `wakes_skipped`, and `wakes_dropped` counters on `SupervisorInfo`, SHALL escalate `supervisor-wake-skipped` after `N` (default `3`) consecutive skipped/degraded/dropped wakes for the same `(flow, target)`, and SHALL escalate `alert-watermark-stale` when an enabled alert source's watermark stops advancing beyond `watermark_stale_after`. On the supervisor host, `supervisorrun` SHALL periodically probe configured MCP servers and open/prune a `supervisor-mcp-unhealthy` level escalation on consecutive probe failures.

#### Scenario: Consecutive skipped wakes and unhealthy MCP server escalate deterministically

- **WHEN** a host MCP server fails consecutive health probes and the supervisor answers 3 consecutive alert wakes with `SupervisorAck{outcome: "skipped", reason: "mcp-server-unhealthy:zaphon"}`
- **THEN** `supervisorrun` opens `supervisor-mcp-unhealthy`, `GET /api/v1/supervisors` increments `wakes_skipped`, and `lotan-server` raises a `supervisor-wake-skipped` escalation
- **AND** once the MCP server recovers and the next wake returns `outcome: "ok"`, the escalation prunes and the consecutive-skip counter resets

### Requirement: Operator drain hold state and removal suppression memory

`hub_drains` SHALL persist `hold_closeout`, `hold_reason`, and `held_by`. `PUT /api/v1/repos/{repoId}/drains/{beadId}/hold` SHALL be strictly `RoleAdmin`-only (`403` for `RoleSupervisor` and `RoleWorker`), allowing operators to park or release a drain. `POST /api/v1/repos/{repoId}/drains` SHALL accept `hold_closeout` and `hold_reason`, requiring `RoleAdmin` whenever `hold_closeout = true` (`403` for `RoleSupervisor`). When a `RoleAdmin` deletes a drain via `DELETE /api/v1/repos/{repoId}/drains/{beadId}`, `lotan-server` SHALL record operator-removal suppression memory in `hub_flow_state` (`unblock-suppress`) until the bead closes or a `RoleAdmin` explicitly re-drains it. `HubActionRelay.admitHubDrain` SHALL refuse operator-suppressed or held drains and SHALL always append new drains using `nextDrainRank`, never rank `0`.

#### Scenario: Supervisor cannot un-hold or re-admit an operator-removed epic drain

- **WHEN** an admin removes epic `E1` via `DELETE /api/v1/repos/{repoId}/drains/E1` and parks epic `E2` via `PUT /api/v1/repos/{repoId}/drains/E2/hold` with `hold_closeout = true`
- **THEN** `RoleSupervisor` calling `PUT .../drains/E2/hold` is refused `403` with a `denied` audit row, `UnblockFlow` attempting to re-admit `E1` is refused as operator-suppressed, and admitting an unsuppressed blocker `B3` appends `B3` at `nextDrainRank` rather than rank `0`

### Requirement: Distributed hub lock serialization across leases and deploys

`lotan-server` SHALL persist TTL-backed mutual-exclusion locks in `hub_locks` keyed by `lock_key` across both `hubdispatch` leases (via `lock:<key>` bead labels) and `hubdeploy` adapters (via `lock_key`). At most one live lease or deploy job SHALL hold a given `lock_key` at a time; locks SHALL renew alongside `LeaseRenew`, release on lease/deploy completion or abort, and expire automatically if orphaned past `expires_at`. `GET /api/v1/locks` SHALL list live locks for `RoleAdmin` and scoped `RoleSupervisor`.

#### Scenario: Two Terraform beads carrying the same `lock:` label serialize cleanly

- **WHEN** two ready beads `B1` and `B2` both carry `lock:tf-homelab` alongside an unlocked bead `B3`
- **THEN** `hubdispatch` leases `B1` and `B3` concurrently while deferring `B2`, and a `POST /api/v1/repos/{repoId}/deploy` for an adapter with `lock_key = "tf-homelab"` returns HTTP `409 lock-held` until `B1`'s lease completes or expires

### Requirement: Timestamped hubstore migration registration without sequence collisions

`hubstore` SHALL keep `schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)` unchanged and legacy sequential versions immutable, while registering all new migrations one-file-per-migration (`internal/hubstore/migration_<YYYYMMDDNN>_<slug>.go`) with `YYYYMMDDNN` integer versions executed in ascending version order. Duplicate or non-positive versions SHALL fail fast. The AST migration collision checker (`migrations_check.go`) SHALL scan all `internal/hubstore/migration*.go` files, validating both legacy sequential and `YYYYMMDDNN` integer versions for duplicates without requiring contiguity between timestamped versions.

#### Scenario: Parallel timestamped migrations apply in order and remain downgrade-safe

- **WHEN** two branches each add a distinct `migration_<YYYYMMDDNN>_<slug>.go` file
- **THEN** `hubstore` applies them in ascending integer order into existing `schema_migrations`, the AST detector reports zero collisions, and an older `lotan-server` binary continues to read `schema_migrations` without schema errors
