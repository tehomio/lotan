# Design: Supervisor Vault & Operational Autonomy (`supervisor-vault-and-ops-autonomy`)

## 1. Context, Codebase Anchors & Route Trade-Offs

This change builds directly on `lotan-cxpa7` (`supervisor-release-control`), `lotan-q1xvd` (`drain-deploy-authorization`), `lotan-p129y` (`hub-vault-preflight-seeding`), and `lotan-xc5p6` (`agentic-release-pipeline`).

Key live codebase anchors verified in this repository:
- Vault client & server token lookup: `internal/hubvault/vault.go:49-85`, `internal/hubvault/vault.go:399-416` (`serverToken`), `internal/hubcmd/supervisor_config.go:788-856` (`applyVault`).
- Supervisor local Vault renewer: `internal/cli/supervisor_run_cmd.go:173-189`, `internal/supervisorrun/vault.go:1-292`.
- Alert source validation & wake relay: `internal/hubcmd/supervisor_config.go:1226-1305` (line `1277` checks only `raw.Transport == "http"`), `internal/hubserver/supervisor_relay.go:167-333`, `internal/supervisorrun/hub_bridge.go:336-380`, `internal/hubsupervisor/host.go:530-619`.
- Drain admission, closeout & post-merge selection: `internal/hubstore/store.go:118-131`, `555-635`, `internal/hubserver/dispatch_api.go:201-370`, `internal/hubsupervisor/unblock_adapter.go:180-241`, `internal/selection/postmerge.go:15-125`, `internal/hubcloseout/runner.go:460-540`.
- Migrations: `internal/hubstore/migrations.go:1-439` (`schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`).
- Deploy executor, service env & disk tuning: `internal/hubdeploy/executor.go:84-415`, `internal/service/service.go:108-315`, `internal/cli/service_cmd.go:1-265`, `internal/cli/update_cmd.go:80-160`, `internal/config/disk.go:47-160`.
- Auth tiers & structural audit manifests: `internal/hubserver/auth.go:730-890`, `internal/itaudit/manifests.go:42-175`.

### Architectural Route Trade-Offs

| Seam | Chosen Route | Rejected Route(s) & When Rejected Would Be Preferable |
| --- | --- | --- |
| **Pillar 1a: Vault auth** | **Native pure-Go `kubernetes` & `approle` login inside `internal/hubvault`** behind `serverToken(ctx)`, caching the active token in memory with automatic renewal and re-login on `403`/expiry/max-TTL. | *Rejected A:* External Vault Agent sidecar writing `token_file`. Adds another container, shared `emptyDir` token file on disk, and sidecar lifecycle coupling. *Preferable only* if a cluster mandates Vault Agent templating for non-lotan binaries. *Rejected B:* Shelling out to `vault login`. Violates distroless `lotan-server` image invariants (no `vault` binary, no shell). |
| **Pillar 1b: OIDC & CI deploys** | **Extract `cxpa7`'s `release_claims.go` into shared `internal/huboidc`** and add `kind = "github_workflow"` directly to `hubdeploy.Executor` with `never_blanket` floor. | *Rejected:* Second standalone OIDC verifier or reusing `ReleaseController` for ad-hoc deploys. Duplicates security-critical JWKS/nonce logic and couples routine deploys to release-plan state machines. *Preferable only* if deploys were forbidden outside release plans. |
| **Pillar 3 & 5c: Drain holds & locks persistence** | **One additive `YYYYMMDDNN` migration** adding `hub_drains.{hold_closeout, hold_reason, held_by}` (with defaults, downgrade-safe because `hubstore` uses explicit `drainCols`) + `hub_locks` table; suppression memory and wake-health counters in existing `hub_flow_state`. | *Rejected A:* Zero-migration JSON-only storage in `hub_flow_state` for locks and drain holds. Loses atomic SQL PK mutual exclusion for `hub_locks` across replicas and forces N+1 reads on every drain list/dispatch tick. *Preferable only* if zero DDL were strictly mandated. *Rejected B:* Separate tables for suppression memory and wake counters. Unnecessary schema surface for low-volume per-repo maps that `hub_flow_state` already serves. |
| **Pillar 4: Migration coordination** | **Keep `schema_migrations (version INTEGER PRIMARY KEY)` intact** and register one file per migration using `YYYYMMDDNN` integer versions (`int4` valid through 2147), sorted ascending. | *Rejected:* Switch `version` column to `TEXT` or add a slug column. Breaks older `lotan-server` binaries scanning `INTEGER` in `cxpa7` §4 Postgres downgrade tests (`old -> new -> old -> new`). *Preferable only* across a coordinated breaking major version. |

---

## 2. Pillar 1: Non-Interactive Vault Auth & CI-Brokered OIDC Deploys

### 2.1 Pure-Go `kubernetes` & `approle` Auth (`internal/hubvault/auth.go`, `vault.go`)

Extend `hubvault.Config` (backwards-compatible; zero `AuthMethod` defaults to `"token"`):
```go
const (
    AuthMethodToken      = "token"      // default; existing Token / TokenFile behavior
    AuthMethodKubernetes = "kubernetes" // POST /v1/auth/<mount>/login {role, jwt}
    AuthMethodAppRole    = "approle"    // POST /v1/auth/<mount>/login {role_id, secret_id}
)

type Config struct {
    // ... existing fields ...
    AuthMethod        string // "token" (default) | "kubernetes" | "approle"
    K8sMount          string // default "kubernetes"
    K8sRole           string // required when AuthMethod == "kubernetes"
    K8sJWTFile        string // default "/var/run/secrets/kubernetes.io/serviceaccount/token"
    AppRoleMount      string // default "approle"
    RoleIDFile        string // required when AuthMethod == "approle"
    SecretIDFile      string // required when AuthMethod == "approle"
    MaxReauthFailures int    // default 3 (range 1..20)
}
```

**Token lifecycle inside `Client`:**
- `serverToken(ctx context.Context) (string, error)` replaces the no-context `serverToken()` across `Renew`, `MintLeaseToken`, `RevokeAccessor`, and `withOpToken` (`lotan-p129y`).
- For `AuthMethodToken`: unchanged behavior (re-read `TokenFile` or return `Token`).
- For `AuthMethodKubernetes` / `AuthMethodAppRole`:
  - Protected by `authMu sync.Mutex` (with single-flight login so concurrent callers share one login RPC):
    1. If cached token is non-empty and `now.Before(cachedExpiresAt.Add(-renewMargin))` (where `renewMargin = min(ttl/4, 5*time.Minute)`), return cached token.
    2. Otherwise login:
       - `kubernetes`: re-read `K8sJWTFile` afresh on every login (`maxJWTBytes = 64 KiB`, `O_NOFOLLOW` not required for K8s projected `..data` symlinks, regular-file check after open), `POST /v1/auth/<k8s_mount>/login` with `{"role": c.k8sRole, "jwt": jwt}`. Immediately zero/discard `jwt` bytes in memory; never persist or log.
       - `approle`: re-read `RoleIDFile` and `SecretIDFile` afresh on every login (`maxTokenFileBytes = 4 KiB`), `POST /v1/auth/<approle_mount>/login` with `{"role_id": ..., "secret_id": ...}`.
    3. Cache `client_token`, `renewable`, and `expiresAt = now + lease_duration` strictly in memory; reset `consecutiveLoginFails = 0`.
  - **Automatic re-login on `403` / expiry / max-TTL:**
    - Helper `c.doWithServerToken(ctx, method, path, body)` retries **at most once** when `authMethod != AuthMethodToken` and Vault responds `403` (or `400` mentioning `"not renewable"` / `"max ttl"` during `Renew`): it invalidates the cached token (only if it matches the token that failed, preventing thundering-herd invalidation), calls `login(ctx)`, and replays the request.
    - `Renew(ctx)`: if `lookup-self` or `renew-self` returns `403`, `renewable == false`, or `max ttl`, automatically performs `relogin(ctx)`. Only when `consecutiveLoginFails >= maxReauthFailures` (default `3`) does `Renew` return `ErrReauth` to wake the supervisor; earlier transient login failures return a normal transient error.
- **Hub-mode `supervisorrun` local Vault renewer (`internal/config/supervisor_plugins.go:148-163`, `internal/cli/supervisor_run_cmd.go:173,253`):**
  - Add `[supervisor.vault] local_renew_in_hub_mode = false` (default `false`) on `SupervisorVault`.
  - When `[server] enabled = true` (thin/hub mode), `supervisorrun` keeps local `HTTPVaultRenewer` disabled by default (preserving `if !thin` while allowing explicit opt-in via `thin && sup.Vault.LocalRenewInHubMode`, and updating `validateSupervisorStartup` to validate Vault config when that opt-in is enabled). Standalone mode (`[server] enabled = false`) is unchanged.

### 2.2 Shared `internal/huboidc` & CI-Brokered `github_workflow` Deploy Adapter

**Package `internal/huboidc` (extracted from `lotan-cxpa7`'s `internal/hubserver/release_claims.go`):**
- `Verifier`: fetches & caches GitHub OIDC JWKS (`https://token.actions.githubusercontent.com/.well-known/jwks`, bounded TTL + key-ID miss refresh with rate limit), validates RS256 signature, `iss == "https://token.actions.githubusercontent.com"`, `aud == "lotan-hub"` (configurable), `exp`, `nbf`, and returns typed `Claims{Repository, Ref, WorkflowRef, EventName, RunID, SHA, JobWorkflowRef}`.
- `NonceStore` / `GenerateNonce() (raw, sha256Hex string)` + `VerifyNonce(raw, expectedHash string) bool` (constant-time `subtle.ConstantTimeCompare` over SHA-256 digests).
- Both `cxpa7`'s `/api/v1/release-steps/{stepId}/{claim,result}` and this change's `/api/v1/deploy-jobs/{jobId}/{claim,result}` call `huboidc.Verifier` directly.

**CI-brokered deploy adapter (`internal/hubdeploy/ci_adapter.go`, `executor.go`):**
Extend `DeployAdapterConfig` additively:
```go
const (
    AdapterKindLocal          = "local"           // default; existing Command execution
    AdapterKindGitHubWorkflow = "github_workflow" // CI-brokered OIDC workflow dispatch
)

type DeployAdapterConfig struct {
    // ... existing fields ...
    Kind           string        // "" or "local" | "github_workflow"
    WorkflowRepo   string        // e.g. "tehomio/tevel" (required for github_workflow)
    WorkflowFile   string        // e.g. "deploy_tf_homelab.yml" (required for github_workflow)
    WorkflowRef    string        // default "main" (branch/ref dispatched & pinned in OIDC check)
    WorkflowTarget string        // logical target passed to workflow input, e.g. "tf/homelab"
    NeverBlanket   bool          // when true, blanket deploy auth (q1xvd) NEVER waives approval
    LockKey        string        // optional hub_locks key (e.g. "tf-homelab")
    LockTTL        time.Duration // optional; default max(Timeout+2m, 15m)
}
```
Validation rules in `DeployAdapterConfig.Validate()` (startup exit `2` on violation):
- `kind == "local"` (or empty): unchanged rules (`command` required, `workflow_*` forbidden).
- `kind == "github_workflow"`: `command` and `vault_policy` MUST be empty (the hub never holds or mints a Vault credential for CI jobs); `workflow_repo` (`owner/repo`), `workflow_file` (safe filename matching `^[A-Za-z0-9._-]+\.ya?ml$`), and `workflow_target` are required; requires a server `[forge]` at runtime (`ValidateWithRuntime`).
- `lock_key`, when set, must match `^[a-z0-9][a-z0-9._:-]{0,63}$`.

**Approval tier boundary (`never_blanket` floor):**
In `Executor.Execute`, `DeployFlow`, `DeployRunner`, and `handleDeploy`:
```go
// Blanket deploy auth (lotan-q1xvd) can authorize routine adapters (e.g., homelab, dns,
// buckets, unifi, guests, authentik), but NEVER waives adapters marked never_blanket
// or deploy beads carrying a never_unattended guardrail token (vault/prod, database, github).
blanketAllowed := req.BlanketAuth && !cfg.NeverBlanket && !req.NeverBlanket
if (cfg.RequireApproval || blast.Dangerous || cfg.NeverBlanket) && req.Approval != ApprovalApproved && !blanketAllowed {
    return Result{BlastRadius: blast}, fmt.Errorf("%w (...)", ErrApprovalRequired)
}
```
When `cfg.NeverBlanket == true`, the error detail explicitly cites `"never_blanket: requires per-run RoleAdmin approval"` even if an active `hub_deploy_auth` grant exists.

**CI-brokered execution lifecycle (`POST /api/v1/repos/{repoId}/deploy` -> `deploy_jobs`):**
1. Preconditions checked in exact order: adapter lookup -> `DeployHold` (`409 deploy-hold`) -> `VerifyCommit` -> approval + `NeverBlanket` floor (`409 approval-required`) -> `lotan-p129y` Vault pre-flight (`409 vault-preflight-failed`) -> acquire `hub_locks` for `cfg.LockKey` if set (`409 lock-held` naming current lock owner).
2. Generate `job_id` + single-use nonce (`huboidc.GenerateNonce`), persist job record in `hub_flow_state` (`flow_name = "deploy-job"`, `state_key = job_id`, status `dispatched`, `nonce_hash`, `expected_repo`, `expected_workflow_ref`, `expected_ref`, `target`, `lock_key`, `dispatched_at`, `claim_deadline = now + 15m`), then call `hubforge.DispatchWorkflow(ctx, cfg.WorkflowRepo, cfg.WorkflowFile, cfg.WorkflowRef, inputs{"job_id": job_id, "nonce": rawNonce, "target": cfg.WorkflowTarget, "deploy_sha": req.DeploySHA})`. Return HTTP `202 Accepted` with `{jobId, status: "dispatched", workflowRepo, workflowFile, target}`.
3. **Claim (`POST /api/v1/deploy-jobs/{jobId}/claim`, `Auth: AuthOIDC`):**
   - Verifies GitHub OIDC JWT via `huboidc.Verifier`: `iss`, `aud`, `exp`, `nbf`, `event_name == "workflow_dispatch"`, `repository == job.ExpectedRepo`, `ref == "refs/heads/"+job.ExpectedRef`, `workflow_ref` matches `job.ExpectedWorkflowFile` on `job.ExpectedRef`.
   - Verifies body `nonce` against `job.NonceHash` in constant time and checks `now <= job.ClaimDeadline`.
   - Atomically transitions `dispatched` -> `running`, stores `claims.RunID`, clears `nonce_hash`, and returns `{jobId, target, deploySha}`. Any second claim or expired nonce returns `409` and audits `deploy.ci_claim` (`denied`).
   - Only after `200 OK` does the workflow log into Vault via `jwt-github` with its own narrow root role.
4. **Result (`POST /api/v1/deploy-jobs/{jobId}/result`, `Auth: AuthOIDC`):**
   - Verifies OIDC token and asserts `claims.RunID == job.ClaimedRunID`.
   - Stores terminal status (`succeeded` | `failed`), bounded non-secret summary (e.g., Terraform add/change/destroy counts & resource addresses, never values), releases `hub_locks` for `owner_id = job_id`, audits `deploy.ci_result`, and wakes supervisor on failure.
5. **Reaper / claim timeout:** a periodic sweep releases `hub_locks` and marks `dispatched` jobs `expired` if unclaimed past `claim_deadline` (15m) or `running` jobs `failed` if `LockTTL` expires and GitHub Actions reports the `run_id` concluded/failed.

---

## 3. Pillar 2: Fail-Loud Supervisor Health & MCP/Wake Diagnostics

### 3.1 Fail-Closed MCP Alert Config Validation
- In `internal/hubcmd/supervisor_config.go:1277`: change `raw.Transport == "http"` to `(raw.Transport == "http" || raw.Transport == "mcp")`, rejecting any enabled multi-repo `--supervisor-config` `mcp` alert source missing both `target_repo` and `channel_repos` with exit `2`.
- In local config (`internal/config/supervisor.go` `validateAlertSource`): do **NOT** reject omitted `target_repo`/`channel_repos` (canonical `cli/spec.md` and `IT-SUP-05` intentionally allow repo-less `~/.lotan/config.toml` alert sources that inherit `--repo`). Instead, enforce non-empty `target_repo || channel_repos` in `validateSupervisorStartup` (`internal/cli/supervisor_run_cmd.go`) ONLY when running standalone without a repository (`repoRoot == ""`).

### 3.2 Host-Side Periodic MCP Health Probe (`internal/supervisorrun/mcp_health.go`)
- Runs in `supervisorrun` on a bounded cadence (default `5m`, configurable `[supervisor.runtime] mcp_health_interval_seconds`, `30..3600`, `0` disables) whenever any configured MCP server is bound in the active supervisor harness config or alert sources.
- Uses a pluggable `MCPProber` interface (default invokes the configured MCP command/endpoint lightweight `initialize` / `tools/list` JSON-RPC ping with a `10s` timeout, zero secrets logged).
- Tracks consecutive probe failures per MCP server name; at `>= 2` consecutive failures, opens/refreshes a level escalation `kind = "supervisor-mcp-unhealthy"`, `dedup_key = "mcp:unhealthy:<server>"`, `severity = "escalation"`, and automatically prunes it when the next probe succeeds.

### 3.3 Structured Wake Outcome Acks & Hub Skip/Staleness Escalations
- **Wire contract (`proto/lotan/hub/v1/hub.proto:1477`):**
  ```protobuf
  message SupervisorAck {
    // Structured wake/command outcome: "ok" (default when empty), "skipped", or "degraded".
    string outcome = 1;
    // Bounded non-secret reason (max 256 bytes) when outcome is "skipped" or "degraded".
    string reason = 2;
  }
  ```
  - Backwards compatibility: older supervisors send empty `SupervisorAck{}` -> `outcome == ""` is interpreted as `"ok"`.
- **Host side (`internal/supervisorrun/hub_bridge.go:336-380`, `runner.go:792`):**
  - `Dispatcher.Wake` returns `(WakeOutcome, error)` where `WakeOutcome{Status: "ok"|"skipped"|"degraded", Reason: string}`:
    - `"ok"`: wake queued/delivered to healthy session.
    - `"skipped"`: wake could not be acted on (e.g., target MCP server currently unhealthy, harness turn wedged/queue full, dedup-suppressed without action).
    - `"degraded"`: wake queued while runtime is degraded (e.g., MCP probe failing or context trim pending).
  - `hub_bridge.go` populates `SupervisorAck{Outcome, Reason}` (scrubbed & capped at 256 bytes).
- **Hub side (`internal/hubserver/supervisor_relay.go`, `internal/hubsupervisor/wake_health.go`):**
  - `SendSupervisorWake` tracks pending wake request IDs on `supConn` (asynchronously with a `10s` ack timeout so the flow tick never blocks) and updates atomic per-supervisor counters projected into `SupervisorInfo` in `internal/hubserver/registry.go`:
    - `wakes_delivered` (field `20`), `wakes_skipped` (field `21`), `wakes_dropped` (field `22`).
  - `WakeHealthTracker` (`internal/hubsupervisor/wake_health.go`, persisted in `hub_flow_state` under `flow_name = "wake-health"`):
    - Counts consecutive `skipped`/`degraded`/dropped outcomes per `(flow, target)`. When consecutive skips reach `wake_skip_escalation_threshold` (default `3`, configurable `1..20`), emits a `needs_decision` escalation `kind = "supervisor-wake-skipped"` (and records `audit` + SSE `supervisors`) and resets on the next `"ok"` ack.
    - Checks alert source watermarks (`alerts-state` in `hub_flow_state`): if an enabled source's last successful watermark advance exceeds `watermark_stale_after` (default `max(3*poll_interval, 30m)`), emits `kind = "alert-watermark-stale"` once per stale window and clears on advance.

---

## 4. Pillar 3: Drain Hold State, Operator Suppression & Post-Merge Chore Decoupling

### 4.1 First-Class `hub_drains` Hold State & Operator Suppression Memory
- **`hub_drains` additive columns (in §5 migration):**
  - `hold_closeout INTEGER NOT NULL DEFAULT 0`
  - `hold_reason TEXT NOT NULL DEFAULT ''`
  - `held_by TEXT NOT NULL DEFAULT ''`
- **Semantics when `hold_closeout == true`:**
  1. **Implementation continues:** `hubdispatch` continues leasing pre-merge child implementation beads onto `epic/<id>` normally so epics can be built early while parked.
  2. **Acceptance, eval nudges & closeout suppressed:** `hubdispatch/acceptance.go` skips dispatching `workflow = "acceptance"` for held drains; `hubcloseout/runner.go` skips opening/merging integration PRs, eval nudges, and epic closure for held drains (`DrainCloseout` stays untouched or shows held status in `DrainView.hold_closeout`/`hold_reason`).
  3. **Admin-owned control:** `PUT /api/v1/repos/{repoId}/drains/{beadId}/hold` is strictly `RoleAdmin` (`humanOnlyRoute` in `internal/hubserver/auth.go`), accepting `{holdCloseout: bool, reason: string}` (max 256 bytes), auditing `drain.hold` / `drain.unhold`, and waking `hubdispatch` on release. `POST /api/v1/repos/{repoId}/drains` accepts `hold_closeout` + `hold_reason` (setting `held_by = actor(r)`), and **requires `RoleAdmin` whenever `hold_closeout == true`** (refusing `RoleSupervisor` with `403` and a `denied` audit row, matching `override: true` on PR merge).
- **Operator-removal suppression memory (`hub_flow_state` `flow_name = "unblock-suppress"`, `state_key = hub_repo_id`):**
  - When a `RoleAdmin` calls `DELETE /api/v1/repos/{repoId}/drains/{beadId}` (`handleHubDrainRemove`), the hub audits `drain.remove` and records `{bead_id: {removed_by, removed_at}}` in `unblock-suppress`.
  - When a `RoleAdmin` explicitly re-adds `bead_id` via `POST /api/v1/repos/{repoId}/drains`, that entry is cleared from `unblock-suppress`.
  - `HubActionRelay.admitHubDrain` (`internal/hubsupervisor/unblock_adapter.go:180-241`):
    1. Refuses (`ErrRelayRefused: "operator-suppressed"`) if `bead_id` is in `unblock-suppress` or is currently a held drain (`hold_closeout == true`), auditing `drain.add` (`denied`).
    2. Always computes `Rank: nextDrainRank(existing)` (appending at the end of the drain list, NEVER rank `0`!).
    3. Prunes `unblock-suppress` entries whose bead is `closed` in Dolt.

### 4.2 Non-Blocking `post-merge-chore` Decoupling (`internal/selection/postmerge.go`, `internal/hubcloseout/runner.go`)
- Add constant `PostMergeChoreLabel = "post-merge-chore"` (`IsPostMergeChore` matches bare `post-merge-chore` or `phase:post-merge-chore`, case-insensitive).
- **Classification precedence:**
  - `post-merge` (without `post-merge-chore`) remains a **blocking post-merge deploy**: parent epic enters closeout stage `post-merge` and stays open until all blocking post-merge children close.
  - `post-merge-chore` (e.g., Miro architecture sync, non-critical follow-up docs) is a **non-blocking post-merge chore**:
    - Excluded from pre-merge work (still withheld until `epic/<id>` merges to `main`, never dispatched onto `epic/<id>`).
    - Excluded from blocking parent epic closure once `epic/<id> -> main` merges and `[release]`/OpenSpec archive pass!
    - When `hubcloseout` (`internal/hubcloseout/runner.go`) or standalone closeout (`internal/scheduler/{epicclose,epiccloseout}.go`) finishes integration merge and only `post-merge-chore` children remain unfinished:
      1. For each remaining `post-merge-chore` child `C`, call `DetachChildToDiscoveredFrom(childID, parentID)` — implemented in `internal/beads/beads.go` (`bd dep remove <child> <parent> && bd dep add <child> <parent> --type discovered-from`) and `internal/doltbeads/client.go` (adding `depDiscoveredFrom = "discovered-from"` to `AddDep` and atomically dropping the `parent-child` row + inserting `discovered-from` in one SQL transaction) — preserving `C`'s `post-merge-chore` label and adding a merge-SHA handoff note so workers/supervisors can still run it targeting `main`.
      2. Close parent epic `E` immediately with integration facts and remove `E` from active drains — natively unblocking any downstream epic in Dolt `bd ready` that carried `blocks -> E`.

---

## 5. Pillar 4: Automated Migration Number Coordination & This Epic's Single Migration

### 5.1 Timestamped Registry (`internal/hubstore/migrations.go`)
- **`schema_migrations` DDL stays 100% untouched:** `CREATE TABLE IF NOT EXISTS schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`.
- Legacy `v1..v8` (and any sequential `v9..v12` merged before this epic) remain immutable inside `var migrations = []migration{...}`.
- Add registration helper in `internal/hubstore/migrations.go`:
  ```go
  var registeredMigrations []migration

  // registerMigration registers a standalone migration_<YYYYMMDDNN>_<slug>.go file.
  // Panics on non-positive version or duplicate version across migrations/registeredMigrations.
  func registerMigration(m migration) { ... }

  func allMigrations() []migration { ... } // returns copy of migrations + registeredMigrations sorted ascending by version
  ```
- Every new migration lives in its own file `internal/hubstore/migration_<YYYYMMDDNN>_<slug>.go` calling `init() { registerMigration(migration{version: 2026122401, ...}) }`.
- `YYYYMMDDNN` fits signed 32-bit `INTEGER` (`int4` max `2,147,483,647`, valid through year `2147`).
- **Update `lotan-xc5p6`'s AST migration detector (`internal/releaseplan/migrations_check.go`):**
  - Scan every non-test `internal/hubstore/migration*.go` file (`migrations.go` + `migration_*.go`).
  - Extract every integer `version: <N>` literal inside `migration{...}` composite literals.
  - Accept legacy sequential versions (`1..99999999`) AND `YYYYMMDDNN` versions (`2000010100..2147483647`).
  - Flag duplicate version numbers within a PR or across open candidate PRs (`migration-version-collision`), and reject any new sequential version (`< 2000010100`) colliding with `<= max(legacyMainVersions)`. Do NOT require contiguity between `YYYYMMDDNN` timestamps.

### 5.2 This Epic's Single Additive Migration (`internal/hubstore/migration_YYYYMMDDNN_ops_autonomy.go`)
Shared SQLite + Postgres DDL (concrete date assigned at implementation time, e.g., `2026122401`), downgrade-safe (`hubstore/store.go:555` uses explicit `drainCols`):
```sql
ALTER TABLE hub_drains ADD COLUMN hold_closeout INTEGER NOT NULL DEFAULT 0;
ALTER TABLE hub_drains ADD COLUMN hold_reason TEXT NOT NULL DEFAULT '';
ALTER TABLE hub_drains ADD COLUMN held_by TEXT NOT NULL DEFAULT '';

CREATE TABLE hub_locks (
  lock_key    TEXT PRIMARY KEY,
  owner_kind  TEXT NOT NULL CHECK (owner_kind IN ('lease', 'deploy')),
  owner_id    TEXT NOT NULL,
  hub_repo_id TEXT NOT NULL DEFAULT '',
  acquired_at TEXT NOT NULL,
  expires_at  TEXT NOT NULL
);
CREATE INDEX idx_hub_locks_expires ON hub_locks (expires_at);
CREATE INDEX idx_hub_locks_owner ON hub_locks (owner_kind, owner_id);
```
`hubstore.Store` adds:
- `SetDrainHold(ctx, hubRepoID, beadID string, hold bool, reason, heldBy string) error`
- `AcquireLock(ctx, lock Lock) (acquired bool, holder Lock, err error)` (single transaction: delete expired `expires_at <= now` for `lock_key`, then insert or update-if-same-owner; returns `(false, existingHolder, nil)` on PK conflict)
- `RenewLock(ctx, lockKey, ownerKind, ownerID string, expiresAt time.Time) (bool, error)`
- `ReleaseLock(ctx, lockKey, ownerKind, ownerID string) error`
- `ReleaseLocksByOwner(ctx, ownerKind, ownerID string) error`
- `ListLocks(ctx, hubRepoID string, now time.Time) ([]Lock, error)` (filters `expires_at > now`)
- `DeleteRepo` (`internal/hubstore/store.go:509-515`) explicitly executes `DELETE FROM hub_locks WHERE hub_repo_id = ?` alongside other non-FK repo tables.

---

## 6. Pillar 5b & 5c: Host/Daemon Config Drift & `lock:<key>` Serialization

### 6.1 `lotan service refresh` & Auto-Refresh on `lotan update` (`internal/service`, `internal/cli`)
- Add `(m Manager) Refresh(u Unit) error` in `internal/service/service.go`:
  - Validates `u` and requires `m.IsInstalled(u.Key)` (else `ErrNotInstalled`).
  - On Linux (`systemd-user`): atomically rewrites `service.env` (`0600`) via `m.writeEnvFile(u.Key, u.Env)` and refreshes the template unit if executable changed (`daemon-reload`), WITHOUT altering unit enablement and WITHOUT stopping/killing worker panes (`KillMode=process`).
  - On macOS (`launchd`): atomically rewrites the plist's `EnvironmentVariables` and `ProgramArguments` preserving `AbandonProcessGroup=true`.
- Add CLI verb `lotan service refresh [TARGET ... | --all] [--json]` (`internal/cli/service_cmd.go`), capturing live `PATH` and multiplexer variables (`CaptureEnv`) and re-rendering every targeted installed unit (default `--all` refreshes all installed units).
- Hook `lotan update` (`internal/cli/update_cmd.go`) after a successful binary swap (and during `--assets-only` when units exist): run non-fatal best-effort `service refresh --all` over installed units, recording any refresh warnings in `updateDocument` without aborting or rolling back the swap.

### 6.2 Operational Tuning Allowlist in Fleet Host Settings (`internal/lifecycleconfig/host_setting.go`, `internal/update/hub_follow.go`, `internal/hubserver/fleet_target.go`)
- Extend `lotan-cxpa7`'s compiled host-setting allowlist (and hub-side target validation in `internal/hubserver/fleet_target.go` + host-side application in `internal/update/hub_follow.go`) so entries may target either:
  - Per-repo `lifecycle.toml` keys (existing `cxpa7`: `acceptance.mode`), OR
  - Host-level `~/.lotan/config.toml` non-secret operational tuning keys (`scope: "host-config"`), starting with:
    - `disk.gocache_max_gib`: float64 in `[0.5, 500.0]` (matching `internal/config/disk.go:48`).
- **Strict security invariants:**
  - Allowlist is compiled into the binary; unknown keys or any key under `server`, `vault`, `forge`, `worker.env`, `worker.command`, `supervisor.alerts`, or `sandbox` are unconditionally refused.
  - Written via `fspath.WriteFileAt` atomic temp-rename with mode `0600`, preserving all existing tables and comments/keys safely (read-modify-write TOML preserving unrelated sections) and re-validating standalone via a new `config.ValidateUserGlobalConfig(path)` (`internal/config/user_global.go`, which does NOT require a git repository layout unlike repo-scoped `config.Load`) before atomic rename. If validation fails, the original `~/.lotan/config.toml` is untouched.

### 6.3 Distributed `lock:<key>` Mutual Exclusion (`hubdispatch` + `hubdeploy`)
- **Bead label syntax:** `lock:<key>` (case-insensitive prefix `lock:`, normalized lowercase `<key>` matching `^[a-z0-9][a-z0-9._:-]{0,63}$`, e.g., `lock:tf-homelab`). Multiple `lock:` labels on one bead are sorted lexicographically before acquisition to eliminate deadlocks.
- **`hubdispatch` integration (`internal/hubdispatch/locks.go`, `dispatcher.go`, `leases.go`):**
  - Before claiming/leasing a candidate bead carrying `lock:<key>` labels, acquire all its locks in `hub_locks` (`owner_kind = "lease"`, `owner_id = lease_id`, `expires_at = lease.ExpiresAt`). If any lock is held by another active lease or deploy job, rollback any acquired locks for this attempt and skip the candidate for this tick (work-conserving: other unlocked beads still dispatch!).
  - On `LeaseRenew`: renew all `hub_locks` owned by `("lease", lease_id)` to the new `expires_at`.
  - On `LeaseReport`, `AbortLease`, `LeaseAck{accepted: false}`, ack timeout, or lease expiry: call `ReleaseLocksByOwner(ctx, "lease", lease_id)`.
- **`hubdeploy` integration:**
  - Adapters declaring `lock_key = "tf-homelab"` acquire `("deploy", job_id_or_run_id)` before local execution or CI workflow dispatch, and release on completion, failure, or claim/TTL timeout.
  - Paired in `tevel` companion workflows with GitHub Actions `concurrency: { group: tf-<root>, cancel-in-progress: false }` as defense-in-depth against manual GitHub UI triggers.

---

## 7. Proto, HTTP API & `internal/itaudit/manifests.go` Audit

### Protobuf Deltas (Verified Conflict-Free Against `q1xvd`, `p129y`, `cxpa7`, `xc5p6`, `rmmq`, Phase 1)
All additive, zero 64-bit integer types:
- `proto/lotan/hub/v1/hub.proto`:
  - `SupervisorAck` (currently empty): `string outcome = 1;`, `string reason = 2;`
  - `DrainView` (existing `1..23`): `bool hold_closeout = 24;`, `string hold_reason = 25;`
  - *(Zero new fields on `RegisterResponse`, `ConnectRequest`, `ConnectResponse`, `SupervisorConnectRequest`, or `SupervisorConnectResponse` — reuses `cxpa7`'s `FleetTarget` and existing `SupervisorReply`.)*
- `proto/lotan/hub/v1/http.proto`:
  - `SupervisorInfo` (existing `1..18`, field `19` reserved by Phase 1 `credential_role`): `int32 wakes_delivered = 20;`, `int32 wakes_skipped = 21;`, `int32 wakes_dropped = 22;`
  - `HubDrainEntry` (existing `1..12`): `bool hold_closeout = 13;`, `string hold_reason = 14;`, `string held_by = 15;`
  - `HubDrainAddRequest` (existing `1..4`): `bool hold_closeout = 5;`, `string hold_reason = 6;`
  - New `message HubDrainHoldRequest { bool hold_closeout = 1; string reason = 2; }`

### HTTP Routes & Auth Tiers (`internal/hubserver/http.go`, `auth.go`, `internal/itaudit/manifests.go`)

| Route | Auth Tier (`manifests.go`) | `RoleSupervisor` | `RoleWorker` | Bound IT |
| --- | --- | --- | --- | --- |
| `POST /api/v1/deploy-jobs/{jobId}/claim` | `AuthOIDC` (from `cxpa7`) | refused `401` (OIDC only) | refused `401` | `it:IT-HUB-15` |
| `POST /api/v1/deploy-jobs/{jobId}/result` | `AuthOIDC` (from `cxpa7`) | refused `401` (OIDC only) | refused `401` | `it:IT-HUB-15` |
| `GET /api/v1/repos/{repoId}/deploy-jobs/{jobId}` | `AuthAdmin` | allowed (repo-scoped) | refused `403` | `it:IT-HUB-15` |
| `PUT /api/v1/repos/{repoId}/drains/{beadId}/hold` | `AuthAdmin` | refused `403` (`humanOnlyRoute`) | refused `403` | `it:IT-HUB-13` |
| `GET /api/v1/locks` | `AuthAdmin` | allowed (`?hub_repo_id=` scoped) | refused `403` | `it:IT-HUB-02` |

---

## 8. Security, Threat Model, Blast Radius & Rollback

### Threat Model & Hard Invariants
1. **Vault K8s SA JWT & AppRole secret non-persistence:** Projected SA JWTs and AppRole secret IDs are read directly from mounted files into memory, sent only over `netutil` TLS (no redirects, no `VAULT_SKIP_VERIFY`), and never written to disk, SQLite/Postgres, `hub_action_audit`, or `slog` output.
2. **GitHub OIDC claim forgery / replay:** Every `/deploy-jobs/{jobId}/claim` verifies RS256 JWKS signature, exact `iss`, `aud`, `exp`, `nbf`, `event_name == "workflow_dispatch"`, `repository`, `ref`, `workflow_ref`, and constant-time SHA-256 `nonce`. Claim transitions `dispatched -> running` atomically (`409` on replay) and binds `run_id` for `/result`. Hub bearer tokens are rejected on `AuthOIDC` routes; OIDC tokens are rejected on all hub routes.
3. **High-blast Terraform root escalation (`never_blanket` floor):** Even when an operator grants `lotan-q1xvd` blanket deploy auth on `tehomio/tevel`, any adapter marked `never_blanket = true` (e.g., `vault/prod`, `database`, `github`) or bead carrying `never_unattended` MUST require per-run `RoleAdmin` approval. Blanket grants can NEVER silently authorize Vault/DB/GitHub root mutations.
4. **Fleet host config tampering:** `host_setting.go` restricts `~/.lotan/config.toml` writes to a compiled non-secret numeric/enum allowlist (`disk.gocache_max_gib`), range-checked, re-validated via `config.ValidateUserGlobalConfig`, and written atomically `0600`. A compromised hub cannot inject commands, env vars, tokens, or sandbox weakenings into worker hosts.
5. **Supervisor un-parking an operator-held drain:** `PUT .../drains/{beadId}/hold` is `humanOnlyRoute`, and `UnblockFlow` honors `unblock-suppress`; a supervisor cannot override an operator's decision to hold or remove a drain.

### Blast Radius, Safe Rollout (Expand-Then-Contract) & Rollback
- **Expand-then-contract rollout:**
  1. Ship `lotan` `v0.24.0+` with defaults preserving backward compatibility (`auth_method = "token"` default, `hold_closeout = false`, `hub_locks` empty until `lock:<key>` labels/adapters are used, old `SupervisorAck{}` treated as `"ok"`).
  2. Roll out `lotan-server` first (additive migration `YYYYMMDDNN` is downgrade-safe on Postgres and SQLite), then upgrade host `lotan` binaries (auto-refreshing `service.env`).
  3. Post-merge in `tevel`: mount K8s SA token and switch `[vault]` from `token_file` to `auth_method = "kubernetes"`; apply `vault/prod` for `jwt-github` roles and enable `github_workflow` deploy adapters with `never_blanket = true` on `vault/prod`, `database`, `github`.
- **Reversible vs. irreversible:**
  - *Reversible:* switching `[vault] auth_method` back to `"token"`, toggling `hold_closeout`, disabling `github_workflow` adapters, rolling back `lotan-server` to `v0.23.x` (extra `hub_drains` columns have defaults and are ignored by explicit `drainCols`; `hub_locks` is untouched by older binaries; `schema_migrations` stays `INTEGER`).
  - *Irreversible side effect (mitigated):* already-executed Terraform applies in CI jobs cannot be automatically reverted by binary rollback; mitigated by `never_blanket` per-run human approval on high-blast roots and GitHub Actions `concurrency` serialization.

### Load-Bearing Assumptions
1. `lotan-cxpa7` (`supervisor-release-control`) lands first with `AuthOIDC`, `hubforge.DispatchWorkflow`, `release_claims.go`, and `host_setting.go`.
2. `hubstore` queries on `hub_drains` continue to use explicit column lists (`drainCols` in `internal/hubstore/store.go:555`), never `SELECT *`, preserving Postgres downgrade compatibility.
3. Vault in `tevel` has the `kubernetes` auth mount reachable from `lotan-server`'s pod network and `jwt-github` OIDC mount reachable from GitHub Actions runners.
4. `post-merge-chore` detachment is implemented explicitly via `DetachChildToDiscoveredFrom` on both `internal/beads` (`bd dep remove` + `bd dep add --type discovered-from`) and `internal/doltbeads` (adding `depDiscoveredFrom = "discovered-from"` and atomic `parent-child` -> `discovered-from` transition).

---

## 9. Failure Modes

| Case | Handling (Fail-Closed) |
| --- | --- |
| Vault K8s SA token rotates or expires mid-flight | `serverToken(ctx)` re-reads `K8sJWTFile` on every login and retries once on `403`/max-TTL before returning transient error; escalates `ErrReauth` only after `max_reauth_failures` (default `3`) consecutive login failures. |
| Enabled `alerts` source (`transport = "mcp"`) in `--supervisor-config` (or standalone user-scope startup with `repoRoot == ""`) lacks `target_repo` and `channel_repos` | Startup exits `2` naming the source key (repo-scoped local `~/.lotan/config.toml` continues inheriting `--repo`). |
| Host MCP server hangs or dies | Periodic `supervisorrun` probe times out (`10s`), opens `supervisor-mcp-unhealthy` after 2 consecutive failures, and returns `SupervisorAck{outcome: "skipped", reason: "mcp-server-unhealthy:<srv>"}` for MCP alert wakes; hub escalates after `N=3` skips. |
| CI deploy workflow never starts or crashes after claiming | Unclaimed job expires at `claim_deadline` (`15m`), voiding nonce and releasing `hub_locks`; claimed job whose `LockTTL` expires checks GitHub run state, marks `failed`, releases lock, and wakes supervisor. |
| Duplicate or forged OIDC claim | `401` on bad signature/issuer/audience/workflow_ref/nonce; `409` on second claim; zero target released; `denied` audit row recorded. |
| Two beads or a bead + deploy target the same `lock:<key>` | Second attempt gets `acquired=false` (dispatcher skips bead for this tick while dispatching unlocked beads; HTTP `/deploy` returns `409 lock-held`). |
| `hub_drains` hold set while acceptance/closeout is due | Acceptance dispatch and closeout PR merge are skipped; pre-merge implementation beads continue building onto `epic/<id>`. |
| `lotan update` hits an unavailable systemd/launchd user session during `service refresh` | Warns in `updateDocument` without failing or rolling back the binary swap. |

---

## 10. Testing Strategy, IT Impact & `[spec_tests]` Binding Plan

Per `docs/testing.md`, all tests assert observable behavior through public contracts with zero `time.Sleep`, zero prose tests, and zero config-inventory tests:
- **Unit tests (`mise run go:test:race`):**
  - `internal/hubvault/`: `kubernetes` & `approle` login, SA JWT re-read, in-memory cache hit, `403`/max-TTL single re-login retry, `max_reauth_failures` escalation threshold, zero token leak.
  - `internal/huboidc/`: RS256 JWKS verification, claim mismatches (`iss`/`aud`/`ref`/`workflow_ref`/`event_name`), constant-time nonce validation & single-use replay rejection.
  - `internal/hubstore/` & `internal/releaseplan/`: `YYYYMMDDNN` migration registration, ascending sort, duplicate panic, AST detector scanning `migration*.go` (legacy + timestamped + collisions), `SetDrainHold`, `AcquireLock`/`RenewLock`/`ReleaseLock`/expiry race.
  - `internal/hubdeploy/`: `github_workflow` validation, `NeverBlanket` floor precedence against active blanket auth, `LockKey` acquire/release/conflict.
  - `internal/supervisorrun/` & `internal/hubsupervisor/`: hub-mode Vault renewer disabled by default, MCP health probe fail/recover, structured `SupervisorAck`, consecutive-skip `N=3` + watermark-staleness escalation, `unblock-suppress` memory + `nextDrainRank`.
  - `internal/selection/` & `internal/hubcloseout/`: `post-merge-chore` vs blocking `post-merge` classification, parent epic closure detaching chores, `hold_closeout` suppression.
  - `internal/service/`, `internal/cli/`, `internal/lifecycleconfig/`: `service refresh` (`systemd-user` & `launchd` via fake runner), `update` auto-refresh warning-on-error, `host_setting.go` `disk.gocache_max_gib` range check + atomic `0600` + secret-key refusal.
- **Hub UI gates:** `mise run hubui:build`, `mise run hubui:test`, `mise run hubui:verify` (Playwright + axe-core WCAG 2.2 AA).
- **Mandatory skill evals (per `AGENTS.md`):** modifying `.lotan/skills/*.md` requires `mise run go:adapters:render`, `mise run go:skills:lint`, `mise run go:adapters:check`, and full `lotan skill eval prepare --affected origin/main`, `run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 25`, `score --plan <dir> --json`.

### IT Impact (**STRICTLY 0 net-new Tier-1 scenarios** — stays within 60/60 ceiling)

| Action | Scenario ID | File | Added Coverage |
| --- | --- | --- | --- |
| `update` | `IT-HUB-09` | `internal/itest/seam_hub_test.go` | `hubvault` `kubernetes` & `approle` login/re-login/escalation threshold; fail-closed exit `2` on enabled `mcp` alert source missing `target_repo`/`channel_repos`. |
| `update` | `IT-HUB-15` | `internal/itest/seam_hub_test.go` | CI-brokered `github_workflow` deploy adapter (`202` dispatch -> OIDC `/claim` + `409` replay -> `/result` -> `GET /deploy-jobs/{id}`); `never_blanket` root refuses blanket auth (`409`) while routine root succeeds under blanket auth. |
| `update` | `IT-SUP-05` | `internal/itest/seam_supervisor_test.go` | Hub-mode `supervisorrun` disables local `[supervisor.vault]` renewal by default (`local_renew_in_hub_mode = false`); standalone mode keeps renewal. |
| `update` | `IT-SUP-14` | `internal/itest/seam_supervisor_test.go` | Host-side MCP health probe (`supervisor-mcp-unhealthy`) and structured `SupervisorAck{outcome, reason}` returned on `SupervisorConnect` wakes. |
| `update` | `IT-HUB-08` | `internal/itest/seam_hub_test.go` | Hub consecutive-skip (`N=3`) & watermark-staleness escalation, plus `SupervisorInfo.{wakes_delivered, wakes_skipped, wakes_dropped}` counters. |
| `update` | `IT-HUB-13` | `internal/itest/seam_hub_test.go` | `PUT .../drains/{id}/hold` (`RoleAdmin` only, `403` for supervisor), `hold_closeout` suppressing acceptance/closeout while building children, operator `DELETE` suppression memory preventing `UnblockFlow` re-admission + `nextDrainRank`. |
| `update` | `IT-HUB-10` | `internal/itest/seam_hub_test.go` | `post-merge-chore` detaches on PR merge and closes parent epic to unblock downstream epic, while blocking `post-merge` deploy stays in stage `post-merge`. |
| `update` | `IT-COND-07` | `internal/itest/seam_conductor_test.go` | Standalone scheduler parity for `post-merge-chore` vs blocking `post-merge`. |
| `update` | `IT-HUB-02` | `internal/itest/seam_hub_test.go` | `hub_locks` mutual exclusion for `lock:<key>` beads and deploy adapters (`409 lock-held`, TTL expiry reclaim) and `GET /api/v1/locks`. |
| `update` | `IT-HUB-03` | `internal/itest/seam_hub_test.go` | Fleet host setting `disk.gocache_max_gib` atomic `0600` write + unknown/secret key refusal; `lotan service refresh` re-rendering `0600` `service.env`. |
| `update` | `IT-LIVE-04` | `internal/itest/live/seam_postgres_live_test.go` | Tier-2 Postgres: `YYYYMMDDNN` migration registration (`schema_migrations` intact, old/new/old/new downgrade safe), `hub_drains.hold_closeout` round-trip, concurrent `hub_locks` racing across two Postgres connections. |

### `[spec_tests]` Binding Plan

Before archive, new/updated assertions bind via existing `IT-*` scenarios (and `Invariant` where a requirement is not yet in canonical specs, matching `drain-deploy-authorization` and `user-scope-default-install`); at archive, SpecRefs bind as follows:

| Capability & Requirement | Bound By / Verification |
| --- | --- |
| `configuration`: `Non-interactive Vault authentication methods in server configuration`, `Pluggable alert source validation` (MODIFIED) | `IT-HUB-09` |
| `configuration`: `CI-brokered deploy adapters, blanket-auth floor, and lock keys` | `IT-HUB-15`, `IT-HUB-02` |
| `configuration`: `Hub-mode supervisor disables local Vault renewal by default` | `IT-SUP-05` |
| `configuration`: `Operational host tuning settings in fleet target allowlist`; `worker`: `Host fleet targets apply allowlisted operational config.toml tuning keys` | `IT-HUB-03` |
| `supervisor-server-actions`: `Vault self-renewal and per-lease worker token brokering` (MODIFIED) | `IT-HUB-09`, `IT-LIVE-04` |
| `supervisor-server-actions`: `Shared GitHub OIDC verifier and CI-brokered deploy job endpoints` | `IT-HUB-15` |
| `supervisor-server-actions`: `Structured wake outcomes, consecutive-skip escalation, and host MCP health probes` | `IT-SUP-14`, `IT-HUB-08` |
| `supervisor-server-actions`: `Operator drain hold state and removal suppression memory` | `IT-HUB-13` |
| `supervisor-server-actions`: `Distributed hub lock serialization across leases and deploys` | `IT-HUB-02`, `IT-LIVE-04` |
| `supervisor-server-actions`: `Timestamped hubstore migration registration without sequence collisions` | `IT-LIVE-04` + unit `@spec-ref:` in `internal/hubstore/migrations_test.go` & `internal/releaseplan/releaseplan_test.go` |
| `admission`: `Post-merge epic children...` (MODIFIED), `Two-phase epic closeout...` (MODIFIED) | `IT-HUB-10`, `IT-HUB-13`, `IT-COND-07` |
| `cli`: `Pure-Go Vault HTTP token renewal in lotan supervisor run` (MODIFIED) | `IT-SUP-05` |
| `cli`: `lotan service refresh and post-update service.env refresh` | `IT-HUB-03` + unit `@spec-ref:` in `internal/cli/service_cmd_test.go` & `update_cmd_test.go` |
| `cli`: `Drain hold, CI deploy job status, and lock inspection CLI verbs` | `IT-HUB-13`, `IT-HUB-15`, `IT-HUB-02` |
| `web`: `Hub Web UI surfaces drain holds, wake health counters, and CI-brokered deploy tiers` | `.agents/spec-waivers.toml` waiver (`hubui-playwright-vitest`: verified by `mise run hubui:test` + `mise run hubui:verify`, outside Go `test_globs`) |
| Companion `tevel` K8s/Vault/OIDC workflows & skill evals | External repo (`tevel`) & `lotan skill eval score` (not in Go `test_globs`; no waiver needed because specs stay strictly on `lotan` public contracts) |
