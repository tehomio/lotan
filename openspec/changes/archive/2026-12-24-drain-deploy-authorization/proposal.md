# Proposal: Repo-Level Blanket Deploy Authorization (`drain-deploy-authorization`)

## Problem

Operators draining a repository (for example, letting an infrastructure repo like `tevel` deploy overnight across an 8-hour maintenance window) currently must approve every deploy individually:

1. **Worker-pane `lotan-deploy`** (`.lotan/skills/lotan-deploy.md`, `.beads/formulas/lotan-deploy.formula.toml`) requires a per-deploy `lotan ask` yes/no gate unless a per-bead `supervisor_deploy_approval` attestation already exists.
2. **Supervisor `DeployFlow`** (`internal/supervisorflows/deploy.go`) never attests auto-approvals (`decided_by` must be `operator` or `ask`) and always pauses on `[guardrails] never_unattended` or `require_approval = true`.
3. **Hub `hubdeploy.Executor` & `hubsupervisor.DeployRunner`** (`internal/hubdeploy/executor.go`, `internal/hubsupervisor/adapters.go`, `internal/hubserver/supervisor_actions.go`) refuse execution whenever `cfg.RequireApproval` or `blast.Dangerous` is true unless a human approved that specific deploy card.

There is no time-bounded, revocable, repo-level blanket deploy authorization that authorizes unattended deploys across a repository's drain fleet while preserving emergency `deploy_hold` stops, genuinely attended step-3 commands, strict admin-only trust boundaries, and full auditability.

## Scope

### In scope
- **Repo-level blanket deploy authorization data model & persistence:**
  - Standalone mode: `_scheduler` journal events `deploy_auth.granted` and `deploy_auth.revoked`, folded copy-on-write onto `RunState.DeployAuth` / `Board.DeployAuth` (`internal/events`, `internal/model`, `internal/store`).
  - Hub mode: SQLite + Postgres forward-only migration v12 creating `hub_deploy_auth` (`internal/hubstore`), with one active row per repository (re-granting replaces/extends with a new `grant_id`).
- **Mandatory TTL by default with explicit `--no-expiry` opt-in:**
  - Grants require `--for <duration>` or `--expires <RFC3339>` unless `--no-expiry` is explicitly passed; zero/negative durations and past timestamps are refused. Stored as UTC `expires_at` (`NULL` when `no_expiry = true`).
- **Live enforcement across both execution paths:**
  - Worker-pane `lotan-deploy` (deploy beads & post-merge Build handoffs): live check via `lotan drain deploy-auth --json` at step 2 (`approve`), fed in hub-worker mode by a gRPC `ConnectResponse.deploy_auth_state` push written atomically to a read-only sandbox directory mirror `<StateDir>/hub-state/deploy-auth.json` (zero worker token exposure).
  - Supervisor `DeployFlow`, `hubsupervisor.DeployRunner`, `hubserver.handleDeploy`, and `hubdeploy.Executor`: live authorization check waiving `require_approval` and `dangerous` `blast_radius` (never a `never_unattended` label, a release pipeline or `release-pr-merge` card, or an admin's release ownership), while unconditionally honoring `hub_release_train.deploy_hold` and preserving explicit operator card rejections.
- **CLI surface (`internal/cli`, `internal/drainstatus`):**
  - `lotan drain deploy-auth [repo]` (positional `[repo]` via `~/.lotan/repos.json` or `--repo`, matching `lotan drain start|stop|logs`): inspect (`--json`, schema `lotan.drain.deploy-auth/v1`), grant/extend (`--for` / `--expires` / `--no-expiry` / `--note`), and revoke (`--revoke` / `--note`).
  - Active/held deploy authorization surfaced in `lotan status` and `lotan drain status` (text and JSON).
  - `$LOTAN_RUN` write guard refusing grant/revoke from worker panes.
- **Hub HTTP/gRPC/SSE API & Hub UI (`proto/lotan/hub/v1/`, `internal/hubserver`, `internal/hubui/web`):**
  - `GET /api/v1/repos/{repoId}/deploy-auth` (readable by `RoleAdmin`, repo-scoped `RoleSupervisor`, and repo-scoped `RoleWorker`), `PUT` & `DELETE /api/v1/repos/{repoId}/deploy-auth` (strictly `RoleAdmin`-only), SSE `deploy-auth` event, `HubRepoInfo.deploy_auth`, `HubDrainList.deploy_auth`, and `ConnectResponse.deploy_auth_state`.
  - Hub UI badge + live remaining countdown + blocked-by-hold callout + preset/custom/no-expiry grant & `ConfirmDialog`-guarded revoke controls in `Overview` and `RepoPage`, verified by `mise run hubui:verify` (WCAG 2.2 AA, dark/light).
- **Auditability & structured attestation:**
  - Every blanket-authorized deploy still posts/logs its rollout plan, records a `supervisor_deploy_approval` bead attestation (`decided_by: "blanket"`, `grant_id`, `granted_by`, `granted_at`, `expires_at`, `note`), and writes `hub_action_audit` rows on grant, revoke, and execution.
- **Release-plan migration-gap rule (`internal/releaseplan`):**
  - `internal/releaseplan/migrations_check.go` no longer treats a gap in `internal/hubstore/migrations.go` versions as a collision: a reserved version may stay empty until a change lands, and a candidate may fill it after higher versions are live; only a version already on main or claimed by two candidates collides (canonical "Deterministic release-plan risk scoring and migration collision gate"). Implemented in commit 41dc08a3 (`internal/releaseplan/migrations_check.go`, `internal/releaseplan/releaseplan_test.go`, `docs/scheduler-release-pipeline.md`).
- **Tier-1 / Tier-2 integration tests & docs (`internal/itest`, `internal/itaudit`, `docs/`).**

### Out of scope
- Per-epic or per-bead drain deploy-auth toggles (authorization is strictly repo-level).
- Bypassing `hub_release_train.deploy_hold` (emergency stop always wins).
- Automating genuinely attended step-3 commands (manual VM commands, OIDC login, hardware checks still pause via `lotan ask`).
- Granting or inheriting deploy auth from `research-auto-drain`, `RoleSupervisor`, or `RoleWorker`.
- Introducing a new `RoleViewer` token role (not present in `internal/hubserver/auth.go`).

## Settled decisions

1. **Scope:** Repo-level blanket deploy authorization per repository/fleet (e.g. `tevel`), not per-epic drain entry; re-granting replaces/extends the active grant with a new `grant_id`.
2. **Execution paths:** Covers BOTH worker-pane `lotan-deploy` (deploy beads & post-merge handoffs) AND supervisor `DeployFlow` / Hub `hubdeploy.Executor`.
3. **Safety rails:** Deploy auth waives `require_approval` and a `dangerous` `blast_radius`. Superseded by lotan-q1xvd.13 (merge with main 0.22.0): it never waives a bead label carrying a `[guardrails] never_unattended` token, never satisfies a release pipeline (`release-plan-approve`, `release-promote`) or `release-pr-merge` card, and never runs a hosted deploy while an admin owns the release. Only emergency `deploy_hold` (`hub_release_train.deploy_hold`) and genuinely attended step-3 commands (manual VM commands, OIDC login, hardware checks) still stop/ask.
4. **TTL:** Required by default (`--for <dur>` or `--expires <RFC3339>`); infinite grants allowed only with an explicit `--no-expiry` flag. Stored as UTC `expires_at`.
5. **Live enforcement:** Checked live at deploy-gate time (both in `lotan-deploy` step 2 and in supervisor `DeployFlow` / `hubdeploy.Executor`), so mid-window revocation or expiry takes effect immediately even for already-running worker panes.
6. **CLI:** `lotan drain deploy-auth [repo]` (status / `--for` / `--expires` / `--no-expiry` / `--revoke` / `--note` / `--json`), plus status surfacing in `lotan status` and `lotan drain status`.
7. **Hub API & UI:** Full surface (Hub DB, HTTP/proto/SSE, Hub UI badge/countdown/expiry + grant/revoke controls in `Overview` and `RepoPage`).
8. **Trust & audit:** Human/admin-only (`GET` readable by worker/supervisor/admin; grant/revoke strictly `admin`-only, never `research-auto-drain` or `RoleSupervisor`). Rollout plan still posted; structured bead attestation (`decided_by: "blanket"`) + journal/audit log recorded.

## Blast-radius & rollback summary

- **Blast radius:** Expand-only across journal events, `hub_deploy_auth` table (migration v12), additive proto fields (`HubRepoInfo.deploy_auth`, `HubDrainList.deploy_auth`, `ConnectResponse.deploy_auth_state`), additive HTTP routes, RO sandbox mount `<StateDir>/hub-state`, and additive `omitempty` fields on `lotan.supervisor.deploy-approval/v1`. Zero breaking changes to existing tokens, drains, or older binaries.
- **Rollout order:** Deploy `lotan-server` first (applies migration v12, serves new routes, pushes `DeployAuthState`), then upgrade `lotan` CLI/worker binaries and skills.
- **Rollback:** Completely reversible without data loss. Rolling back `lotan-server` or `lotan` binaries stops honoring blanket grants (every deploy fails closed to per-deploy human approval); `hub_deploy_auth` rows and `_scheduler` `deploy_auth.*` events remain inert.

## Affected Public Surfaces

- `lotan/journal` — `deploy_auth.granted` and `deploy_auth.revoked` events on `_scheduler` and `Board.DeployAuth` fold.
- `lotan/cli` — `lotan drain deploy-auth [repo]` (`lotan.drain.deploy-auth/v1`) and deploy-auth surfacing in `lotan status` and `lotan drain status`.
- `lotan/worker` — live `lotan drain deploy-auth --json` check and `deploy_hold` stop in `lotan-deploy` step 2, RO `<StateDir>/hub-state` sandbox mount, and `decided_by: "blanket"` bead attestation.
- `lotan/supervisor-server-actions` — `hub_deploy_auth` persistence, `GET/PUT/DELETE /api/v1/repos/{repoId}/deploy-auth` RBAC/audit/SSE/gRPC push, and live blanket authorization in `DeployFlow`, `DeployRunner`, `handleDeploy`, and `hubdeploy.Executor` under `deploy_hold` precedence.
- `lotan/supervisor-server-actions` (release-plan gate) — `internal/releaseplan/migrations_check.go` migration-version collision check: a version gap is not a collision; only a version already on main or claimed by two candidates collides. Implemented in commit 41dc08a3.
- `lotan/web` — `HubRepoInfo.deploy_auth`, `HubDrainList.deploy_auth`, SSE `deploy-auth`, and `Overview` / `RepoPage` deploy-auth badge, countdown, and admin grant/revoke controls.
