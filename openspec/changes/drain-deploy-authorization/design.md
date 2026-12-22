# Design: Repo-Level Blanket Deploy Authorization (`drain-deploy-authorization`)

## Architecture Overview

Blanket deploy authorization is a **single repo-scoped grant** persisted in the authoritative state store for each deployment mode and evaluated **live at deploy-gate time** against UTC wall clock and `hub_release_train.deploy_hold`:

```
Operator (CLI / Hub UI, RoleAdmin)
  ├── Standalone mode ──▶ _scheduler journal (deploy_auth.granted / deploy_auth.revoked)
  │                          ├──▶ Board.DeployAuth (local CLI, status, local DeployFlow)
  │                          └──▶ Worker pane: `lotan drain deploy-auth --json` (reads _scheduler)
  └── Hub mode ─────────▶ PUT/DELETE /api/v1/repos/{repoId}/deploy-auth (RoleAdmin only)
                             ├──▶ hub_deploy_auth (SQLite / Postgres migration v5)
                             ├──▶ hub_action_audit + SSE `deploy-auth` (Hub UI Overview & RepoPage)
                             ├──▶ Supervisor DeployFlow / DeployRunner / handleDeploy / hubdeploy.Executor
                             └──▶ gRPC ConnectResponse.deploy_auth_state push
                                    └──▶ host hubclient atomic rename: <StateDir>/hub-state/deploy-auth.json
                                           └──▶ RO sandbox dir mount (<StateDir>/hub-state)
                                                  └──▶ Worker pane: `lotan drain deploy-auth --json`
```

### Key Architectural Decision: Live Hub Mirror (Route H2) vs. Token Exposure

Inside a sandboxed worker pane (`[worker.sandbox]` on `bwrap` or `sandbox-exec`), `internal/sandbox/sandbox.go` masks `[server] token_file` and `admin_token_file`, and `network = "isolated"` blocks direct access to the host `lotan-server` port. Unmasking `server.token` inside the sandbox would let a compromised worker hijack gRPC leases or spoof heartbeats.

Instead, we use **gRPC push + read-only directory mirror**:
1. `lotan-server` pushes `ConnectResponse.deploy_auth_state` to connected workers of `{repoId}` immediately on `Connect`, on every `PUT`/`DELETE .../deploy-auth`, on every `deploy_hold` toggle (`handleReleaseTrainHolds`), and periodically on `LeaseRenew` / 30s heartbeat refresh.
2. Host `hubclient` atomically writes `<StateDir>/hub-state/deploy-auth.json` (temp file + `os.Rename` inside `<StateDir>/hub-state/`), and rewrites `connected: false` immediately on stream disconnect.
3. `internal/sandbox` mounts the **directory** `<StateDir>/hub-state` read-only (`ps.privateRO` in `bwrap.go` and `seatbelt.go`). Binding the directory (never the single file) avoids Linux `bwrap` bind-mount inode pinning so atomic renames are visible instantaneously inside the sandbox while writes from the sandbox fail with `EROFS`/`EPERM`.

## Data Models & Contracts

### 1. Standalone Journal & Fold (`internal/events`, `internal/model`, `internal/store`)

- Events on `_scheduler` (`Actor: events.ActorHuman`):
  - `deploy_auth.granted`: `grant_id` (non-empty), `granted_by`, `expires_at` (RFC 3339 UTC, omitted when `no_expiry` is true), `no_expiry` (bool), `note` (max 256 bytes).
  - `deploy_auth.revoked`: `grant_id` (optional), `revoked_by`, `reason` (max 256 bytes).
- `model.DeployAuth` (copy-on-write on `RunState.DeployAuth` and `Board.DeployAuth`, preserved unnarrowed through `Board.ForDomain`):
  - `GrantID`, `GrantedBy`, `GrantedAt`, `ExpiresAt`, `NoExpiry`, `Note`, `RevokedAt`, `RevokedBy`, `RevokeNote`.
  - `ActiveAt(now time.Time) bool`: returns `false` if nil, empty `GrantID`, non-empty `RevokedAt`, or `!NoExpiry` with missing/unparseable `ExpiresAt` or `!now.Before(exp)` (fail closed).
  - `StatusAt(now time.Time) string`: `"none"`, `"revoked"`, `"expired"`, or `"active"`.
- Fold rules:
  - `deploy_auth.granted`: requires non-empty `grant_id` and either `no_expiry == true` or valid RFC 3339 `expires_at` (malformed records are ignored fail-closed). Replaces `state.DeployAuth` with a fresh allocation (clearing prior revocation fields).
  - `deploy_auth.revoked`: no-op if nil or already revoked or if non-empty `grant_id != state.DeployAuth.GrantID`; otherwise allocates a copy setting `RevokedAt`, `RevokedBy`, `RevokeNote`.

### 2. Hub DB Migration v5 (`internal/hubstore`)

Shared DDL for SQLite and Postgres (`migrations.go` version 5):
```sql
CREATE TABLE hub_deploy_auth (
  hub_repo_id  TEXT PRIMARY KEY REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  grant_id     TEXT NOT NULL,
  granted_by   TEXT NOT NULL,
  granted_at   TEXT NOT NULL,
  expires_at   TEXT,
  no_expiry    INTEGER NOT NULL DEFAULT 0,
  note         TEXT NOT NULL DEFAULT '',
  revoked_by   TEXT NOT NULL DEFAULT '',
  revoked_at   TEXT,
  revoke_note  TEXT NOT NULL DEFAULT ''
)
```
`SupervisorStateStore` methods:
- `GetDeployAuth(ctx, hubRepoID) (DeployAuth, error)` (`ErrNotFound` when absent).
- `PutDeployAuth(ctx, d DeployAuth) (DeployAuth, error)` (generates `grant_id` if empty, upserts replacing prior row and clearing `revoked_*`, returns `ErrNotFound` on unknown `hub_repo_id` FK).
- `RevokeDeployAuth(ctx, hubRepoID, by, note string, now time.Time) (DeployAuth, bool, error)` (`bool` reports whether an active grant was revoked; idempotent when none/already revoked).

### 3. Proto, HTTP API & RBAC (`proto/lotan/hub/v1/`, `internal/hubserver`)

- `http.proto` (additive): `HubDeployAuthGrant`, `HubDeployAuthStatus` (`active`, `effective`, `status`, `deploy_hold`, `hold_reason`, `grant`, `revoked_*`, `evaluated_at`), `HubDeployAuthGrantRequest` (`duration`, `expires_at`, `no_expiry`, `note`), `HubDeployAuthRevokeRequest` (`note`), `HubRepoInfo.deploy_auth = 12`, `HubDrainList.deploy_auth = 3`.
- `hub.proto` (additive): `DeployAuthState` and `ConnectResponse.deploy_auth_state = 8`.
- HTTP routes & RBAC (`internal/hubserver/auth.go`, `deploy_auth.go`, `http.go`):
  - `GET /api/v1/repos/{repoId}/deploy-auth`: `RoleAdmin` (all repos), `RoleSupervisor` (repo-scoped via `supervisorRoute`), `RoleWorker` (repo-scoped narrow read-only exception in `requireAuth` checking `p.AllowsRepo(repo.RepoName)`). Joins `hub_deploy_auth` with `hub_release_train.deploy_hold` + `hold_reason`.
  - `PUT /api/v1/repos/{repoId}/deploy-auth`: strictly `RoleAdmin` (`humanOnlyRoute` + `requireHuman`). Validates exactly one of `duration > 0`, future `expires_at`, or `no_expiry == true`, and `len(note) <= 256` (else 400). Persists, audits `deploy_auth.grant`, emits SSE `deploy-auth`, broadcasts `DeployAuthState` to connected workers of `{repoId}`.
  - `DELETE /api/v1/repos/{repoId}/deploy-auth`: strictly `RoleAdmin` (`humanOnlyRoute` + `requireHuman`). Revokes active grant (idempotent 200 if already inactive), audits `deploy_auth.revoke`, emits SSE `deploy-auth`, broadcasts `DeployAuthState`.
  - `handleReleaseTrainHolds`: broadcasts `DeployAuthState` whenever `deploy_hold` or `hold_reason` changes.
  - *(Note: `internal/hubserver/auth.go` has no `RoleViewer` role today; if added later it joins the `GET` allowlist without altering the `PUT`/`DELETE` `RoleAdmin` invariant.)*

### 4. CLI & Worker Mirror (`internal/cli`, `internal/hubclient`, `internal/drainstatus`)

- Command: `lotan drain deploy-auth [repo]` (positional `[repo]` via `~/.lotan/repos.json` or `--repo`, mutually exclusive, matching `lotan drain start|stop|logs`).
  - Grant/replace: `--for <Go duration>` | `--expires <RFC3339>` | `--no-expiry` (exactly one required), optional `--note` (max 256 bytes). Invalid/past/conflicting flags exit `2`.
  - Revoke: `--revoke [--note "..."]`, mutually exclusive with TTL flags.
  - Inspect: no mutation flags; `--json` emits `lotan.drain.deploy-auth/v1` (`schema`, `source`, `repo_root`, `hub_repo_id`, `active`, `effective`, `status`, `deploy_hold`, `hold_reason`, `reason`, `evaluated_at`, `grant`, `revoked_*`).
  - Worker-pane guard: when `$LOTAN_RUN` is non-empty, any mutation flag exits `2` immediately.
  - Read routing:
    1. If `$LOTAN_HUB_LEASE != ""`: read `<StateDir>/hub-state/deploy-auth.json` (`source: "hub-mirror"`). Fail closed (`effective: false`) if missing, unparseable, `connected == false`, `now - observed_at > max(2*stale_after, 2m)`, `deploy_hold == true`, or grant expired/revoked.
    2. Else if `[server] mode == "worker"`: call `GET /api/v1/repos/{repoId}/deploy-auth` (`source: "hub"`).
    3. Else (standalone): load `_scheduler` via `buildWorkerClientConfig` + `st.LoadRun(config.SchedulerRunID)` (`source: "standalone"`).
- `lotan status` (`board_cmd.go`) and `lotan drain status` (`drainstatus` + `drain_hub.go`): surface active or held deploy authorization in text (rendered even when 0 drains are active) and JSON (standalone snake_case `deploy_auth` omitted when `none`; hub-mode `protojson` `deployAuth` on `HubDrainList`).

### 5. Worker Skill & Supervisor / Executor Integration

- **Worker-pane `lotan-deploy`** (`.lotan/skills/lotan-deploy.md`, `.beads/formulas/lotan-deploy.formula.toml` v6):
  - Step 2 (`approve`) runs `lotan drain deploy-auth --json` live.
  - If `deploy_hold == true`: stop/block reporting `hold_reason` (never execute).
  - Existing `supervisor_deploy_approval` bead attestation accepts `decided_by` in `{"operator", "ask", "blanket"}`; when `decided_by == "blanket"`, re-verifies live that `effective == true` and `deploy_hold == false`.
  - When `effective == true`: posts/logs full rollout plan from `prepare`, records `supervisor_deploy_approval` metadata (`decided_by: "blanket"`, `grant_id`, `granted_by`, `granted_at`, `expires_at`, `note`) + comment on bead (if set), reports `deploy.approved` with `grant_id`, skips step-2 `lotan ask`, and proceeds to step 3 (`execute-verify`).
  - When `effective == false`: fails closed to normal single yes/no `lotan ask`.
  - Step 3 (`execute-verify`) still calls `lotan ask` for genuinely attended operator commands (manual VM commands, OIDC login, hardware checks).
- **Supervisor `DeployFlow` & `hubdeploy.Executor` (`internal/supervisorflows`, `internal/hubsupervisor`, `internal/hubdeploy`, `internal/hubserver`):**
  - `DeployDecidedByBlanket = "blanket"`; additive `omitempty` fields `GrantID`, `GrantedBy`, `GrantedAt`, `ExpiresAt` on `DeployAttestation` (`schema: "lotan.supervisor.deploy-approval/v1"`).
  - `DeployBead` carries `DeployHold bool` and `BlanketAuth *BlanketDeployAuth` populated live by `prodDeploySource` (local) and `ServerDeploySource` (hub).
  - `DeployFlow.one` & `settle`: `DeployHold == true` suppresses blanket settlement and `WakeDeployExec` without spending `execKey`; explicit `DeployRejected` is never overridden; active `BlanketAuth` when `!DeployHold` settles pending cards waiving `require_approval`, `never_unattended`, and `dangerous` `blast_radius`, and `attest` writes `decided_by: "blanket"` + grant provenance.
  - `DeployRunner.run` and `hubserver.handleDeploy` re-read `hub_release_train` and `hub_deploy_auth` **live** immediately before `hubdeploy.Executor.Execute`, passing `DeployHold`, `BlanketAuth`, `BlanketGrantID`, auditing `decidedBy: "blanket"` + `grantId`, and failing closed (`ErrDeployHold` / `ErrApprovalRequired`) if held, revoked, or expired mid-flight.
  - `hubdeploy.Executor.Execute`: checks `req.DeployHold` unconditionally first (`ErrDeployHold`), then authorizes `(cfg.RequireApproval || blast.Dangerous)` when `req.Approval == ApprovalApproved || req.BlanketAuth`.

### 6. Hub UI (`internal/hubui/web`)

- `DeployAuthPanel` + compact status badge/countdown component shared by `Overview` (`SharedRepoPanel`, fed by `HubRepoInfo.deployAuth`) and `RepoPage` (refreshed via SSE `deploy-auth` and `release-train`).
- Non-color status cue (shield icon + text), live remaining countdown (or `"No expiry"`), grantor, note, explicit `"Blocked by deploy hold"` alert when held, duration presets (`1h`, `4h`, `8h`, `24h`), custom duration/RFC 3339 input, explicit `"No expiry"` opt-in guarded by `ConfirmDialog`, optional note, and `ConfirmDialog`-guarded Revoke button.

## Failure Modes & Trust Boundaries

| Failure / Threat | Handling |
|---|---|
| Worker self-grant attempt | Refused by `$LOTAN_RUN` CLI guard (exit 2), HTTP `403` for `RoleWorker`, masked server/admin tokens, and RO `<StateDir>/hub-state` sandbox mount. |
| Standalone residual risk | In standalone mode, `sandbox.Spec.SchedulerRunDir` is mounted RW for `lotan molecule` (`molecule.poured`). Standalone therefore relies on the CLI guard rather than an OS write boundary against a compromised same-UID local worker; Hub mode provides the OS-enforced boundary. |
| `RoleSupervisor` or `research-auto-drain` escalation | `PUT`/`DELETE` require `RoleAdmin` (`humanOnlyRoute` + `requireHuman`, 403 + audit); `research-auto-drain` never touches deploy auth. |
| Hub unreachable / worker crash | `hubclient` writes `connected: false` on disconnect; crash trips `observed_at` staleness ceiling (`max(2*stale_after, 2m)`). Both fail closed (`effective: false`) to `lotan ask`. |
| Emergency `deploy_hold` | Checked first unconditionally in `hubdeploy.Executor`, `DeployFlow`, `DeployRunner`, `handleDeploy`, and pushed over gRPC `Connect` to worker mirror for `lotan-deploy` step 2. |
| Mid-flight revocation / expiry | Checked live at `lotan-deploy` step 2 and live before `Executor.Execute`. Already-executing step-3 commands finish safely; no new deploy begins. |

## Testing Strategy

Per [`docs/testing.md`](../../../docs/testing.md), tests assert observable behavior through public contracts, never prose/config structure or `time.Sleep`:
- **Unit tests:** cover every package contract (event/fold/ActiveAt boundaries, migration v5 & hubstore CRUD, `DeployFlow` & `hubdeploy.Executor` precedence matrix, `hubserver` RBAC/TTL/audit/SSE/gRPC push, `hubclient` mirror atomic write & disconnect, `bwrap`/`seatbelt` RO mount + token masking, `cli` flags/`$LOTAN_RUN` guard/mirror fail-closed, `hubsupervisor` live revocation fail-closed).
- **Hub UI gates:** `mise run hubui:build`, `mise run hubui:test`, and `mise run hubui:verify` (Playwright + axe-core WCAG 2.2 AA, dark/light, clean console).
- **Skill evaluation gate (mandatory per `AGENTS.md`):** modifying `.lotan/skills/lotan-deploy.md` requires `mise run go:adapters:render`, `mise run go:skills:lint`, and `lotan skill eval prepare --affected origin/main`, `run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 10`, and `score --plan <dir> --json`.

## IT Impact

- **Add `IT-TRUST-06`** (`internal/itest/seam_trust_test.go`, Boundary: `trust`, Invariant: `wiring:blanket-deploy-auth-cli` while `drain-deploy-authorization` is unarchived, matching the `IT-TRUST-04` precedent; rebind on archive to `openspec/specs/lotan/cli/spec.md#lotan drain deploy-auth manages repo-level blanket deploy authorization` and `openspec/specs/lotan/journal/spec.md#Repo-level blanket deploy authorization events and fold`): real `lotan` binary standalone grant/extend/revoke/inspect lifecycle, exit-2 TTL & `$LOTAN_RUN` refusals, `status`/`drain status` surfacing, and hidden-`HOME` worker read.
- **Add `IT-HUB-12`** (`internal/itest/seam_hub_test.go`, Boundary: `hub`, Invariant: `isolation:blanket-deploy-auth-hub-mirror` while unarchived; rebind on archive to `openspec/specs/lotan/supervisor-server-actions/spec.md#Hub blanket deploy authorization persistence, RBAC API, and live worker push` and `openspec/specs/lotan/worker/spec.md#Worker-pane lotan-deploy enforces live blanket deploy authorization and deploy_hold`): real `lotan-server` (SQLite) + real worker-mode `lotan` client verifying RBAC (`admin` vs `supervisor` vs scoped/cross-repo `worker`), live gRPC `DeployAuthState` mirror push on grant/`deploy_hold`/revoke via `WaitFor`, and fail-closed on hub shutdown.
- **Add `IT-SUP-08`** (`internal/itest/seam_supervisor_test.go`, Boundary: `supervisor`, Invariant: `wiring:blanket-deploy-auth-supervisor` while unarchived; rebind on archive to `openspec/specs/lotan/supervisor-server-actions/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence`): real `lotan-server` with server-hosted `DeployFlow` + `DeployRunner` + `hubdeploy.Executor` verifying dangerous/`never_unattended` deploy waits without grant, executes + attests `decided_by: "blanket"` + audits `grantId` when granted, and stays blocked (`409 deploy-hold`) under `deploy_hold`.
- **Update Tier-2 live journeys:** `IT-LIVE-04` (`internal/itest/live/seam_postgres_live_test.go`) adds Postgres `hub_deploy_auth` round-trip after migration v5; `IT-LIVE-03` (`internal/itest/live/seam_sandbox_live_test.go`) verifies sandboxed child sees live host-renamed `<StateDir>/hub-state/deploy-auth.json` and fails with `EROFS`/`EPERM` on write.
- **Budget check:** Tier-1 count grows from 41 to 44 (within the 25–45 target; below 50 warn / 60 fail). `internal/itaudit/manifests.go` registers `GET`/`PUT`/`DELETE /api/v1/repos/{repoId}/deploy-auth` in Wave 2 (`unitSupActions`) and seals them to `it:IT-HUB-12` in Wave 5.
