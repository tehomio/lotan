# Tasks: Supervisor Vault & Operational Autonomy (`supervisor-vault-and-ops-autonomy`)

Target release: `v0.24.0+`. This epic is **blocked by `lotan-cxpa7`** (`supervisor-release-control`). Packages in the same wave touch strictly disjoint files so they can build and test in parallel.

> **Immediate standalone `no-spec` relief (NOT blocked on `lotan-cxpa7`, filed separately alongside already-open `lotan-033h2`):**
> - Standalone patch A: fix `HubActionRelay.admitHubDrain` (`internal/hubsupervisor/unblock_adapter.go:223`) missing `Rank` so auto-admitted blockers append via `nextDrainRank` instead of hijacking rank `0`.
> - Standalone patch B: fix `internal/refresh/primary.go` + `internal/scheduler/mainsync.go` disjoint-dirty-file fast-forward + `main-sync` circuit breaker (stopping the 68x `tevel`/`zaphon` thrash).

## Wave 1 — Foundations (all file-disjoint)

- [ ] 1.1 **`pkg-migration-registry`: timestamped `YYYYMMDDNN` migration registry & AST collision detector** (`mid-engineer`, depends on: none)
  - Files: `internal/hubstore/migrations.go`, `internal/hubstore/migrations_test.go`, `internal/releaseplan/migrations_check.go`, `internal/releaseplan/releaseplan_test.go`
  - Scope: Keep `schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)` and legacy `v1..vN` immutable; add `registerMigration` + `allMigrations()` sorted ascending with duplicate/non-positive validation; update `lotan-xc5p6`'s `migrations_check.go` to scan `internal/hubstore/migration*.go` accepting both legacy sequential and `YYYYMMDDNN` integer literals while flagging duplicates/collisions.
  - Acceptance: Legacy + `YYYYMMDDNN` migrations execute in ascending order with zero `ALTER TABLE`; duplicate versions fail fast; AST detector flags duplicate `YYYYMMDDNN` across PRs without falsely flagging non-contiguous dates.
  - Verify: `mise run go:test:race -- ./internal/hubstore/... ./internal/releaseplan/... && mise run go:lint`

- [ ] 1.2 **`pkg-hubvault-noninteractive-auth`: pure-Go `kubernetes` & `approle` Vault auth + auto re-login** (`senior-engineer`, depends on: none)
  - Files: `internal/hubvault/auth.go`, `internal/hubvault/auth_test.go`, `internal/hubvault/vault.go`, `internal/hubvault/vault_test.go`, `internal/hubvault/probe.go` (if `lotan-p129y`'s `Client.Status` calls `serverToken()` directly)
  - Scope: Add `auth_method = "token"|"kubernetes"|"approle"` behind `serverToken(ctx)` with single-flight login, projected SA JWT re-read per login, in-memory token cache, proactive renewal, single automatic re-login on `403`/expiry/max-TTL, and `ErrReauth` escalation only after `max_reauth_failures` (default `3`) consecutive login failures. Zero token/JWT bytes logged or persisted.
  - Acceptance: Fake Vault tests prove SA JWT rotation re-login, AppRole login, `403`/max-TTL silent recovery, escalation only on Nth consecutive login failure, and zero secret echo.
  - Verify: `mise run go:test:race -- ./internal/hubvault/... && mise run go:lint`

- [ ] 1.3 **`pkg-huboidc-extract`: shared `internal/huboidc` GitHub OIDC verifier & nonce engine** (`senior-engineer`, depends on: none)
  - Files: `internal/huboidc/*.go` (new), `internal/hubserver/release_claims.go`, `internal/hubserver/release_claims_test.go`
  - Scope: Extract `lotan-cxpa7`'s JWKS fetcher/RS256 verifier, `iss`/`aud`/`exp`/`nbf`/`repository`/`ref`/`workflow_ref`/`event_name` claim checks, and constant-time SHA-256 single-use nonce helpers into `internal/huboidc`; rewire `release_claims.go` onto it with zero behavior change.
  - Acceptance: All existing `cxpa7` `release_claims_test.go` cases stay green; new `internal/huboidc` unit tests cover key rotation, claim mismatch refusal, and nonce verification.
  - Verify: `mise run go:test:race -- ./internal/huboidc/... ./internal/hubserver/... && mise run go:lint`

- [ ] 1.4 **`pkg-ops-autonomy-proto`: additive protobuf wire fields** (`junior-engineer`, depends on: none)
  - Files: `proto/lotan/hub/v1/hub.proto`, `proto/lotan/hub/v1/http.proto`
  - Scope: Add conflict-free fields: `SupervisorAck.{outcome=1, reason=2}`, `DrainView.{hold_closeout=24, hold_reason=25}`, `SupervisorInfo.{wakes_delivered=20, wakes_skipped=21, wakes_dropped=22}`, `HubDrainEntry.{hold_closeout=13, hold_reason=14, held_by=15}`, `HubDrainAddRequest.{hold_closeout=5, hold_reason=6}`, `HubDrainHoldRequest`. No 64-bit integer types.
  - Acceptance: `mise run go:generate` regenerates `internal/hubpb` cleanly and `buf lint` passes with zero breaking-change warnings.
  - Verify: `mise run go:generate && mise run repo:lint && mise run go:test -- ./internal/hubpb/...`

- [ ] 1.5 **`pkg-postmerge-chore-selection`: separate `post-merge-chore` from blocking `post-merge`** (`mid-engineer`, depends on: none)
  - Files: `internal/selection/postmerge.go`, `internal/selection/postmerge_test.go`, `internal/selection/epicclose.go`, `internal/selection/epicclose_test.go`, `internal/drainstatus/drainstatus.go`, `internal/drainstatus/drainstatus_test.go`
  - Scope: Add `PostMergeChoreLabel` (`post-merge-chore` / `phase:post-merge-chore`), `IsPostMergeChore`, `PostMergeBlockingSet`, and `PostMergeChoreSet`; withhold chores until PR merge while allowing parent epic closure once only `post-merge-chore` children remain.
  - Acceptance: Unit tests confirm blocking `post-merge` deploys still hold epic closeout in stage `post-merge`, whereas `post-merge-chore`-only remainders allow parent epic closure on merge.
  - Verify: `mise run go:test:race -- ./internal/selection/... ./internal/drainstatus/... && mise run go:lint`

- [ ] 1.6 **`pkg-beads-chore-detach`: `DetachChildToDiscoveredFrom` in `beads` & `doltbeads`** (`mid-engineer`, depends on: none)
  - Files: `internal/beads/beads.go`, `internal/beads/beads_test.go`, `internal/doltbeads/client.go`, `internal/doltbeads/client_test.go`
  - Scope: Add `DetachChildToDiscoveredFrom(childID, parentID string) error` on `beads.Client` (`bd dep remove <child> <parent>` + `bd dep add <child> <parent> --type discovered-from`) and `doltbeads.Client` (extend `AddDep` with `depDiscoveredFrom = "discovered-from"` and atomically delete the `parent-child` edge + insert `discovered-from` in one transaction, recomputing `is_blocked`).
  - Acceptance: Unit tests verify detaching a `post-merge-chore` child removes epic containment while preserving a `discovered-from` edge and leaves downstream `bd ready` unblocked once the parent closes.
  - Verify: `mise run go:test:race -- ./internal/beads/... ./internal/doltbeads/... && mise run go:lint`

## Wave 2 — Store Migration, Deploy Adapter, Runtime & Service Refresh (all file-disjoint)

- [ ] 2.1 **`pkg-ops-autonomy-store`: additive `YYYYMMDDNN` migration for drain holds & `hub_locks`** (`mid-engineer`, depends on: `pkg-migration-registry`)
  - Files: `internal/hubstore/migration_<YYYYMMDDNN>_ops_autonomy.go` (new), `internal/hubstore/locks.go` (new), `internal/hubstore/locks_test.go` (new), `internal/hubstore/store.go`, `internal/hubstore/store_test.go`
  - Scope: Dogfood Pillar 4 with one additive `YYYYMMDDNN` migration adding `hub_drains.{hold_closeout, hold_reason, held_by}` and `hub_locks`; implement `SetDrainHold`, `AcquireLock`, `RenewLock`, `ReleaseLock`, `ReleaseLocksByOwner`, `ListLocks`; execute `DELETE FROM hub_locks WHERE hub_repo_id = ?` in `DeleteRepo`; add `"hub_locks"` to `postgresBackend` teardown in `store_test.go`.
  - Acceptance: SQLite (and Postgres helper) tests verify atomic mutual exclusion, TTL expiry reclaim, re-entrant same-owner renewal, and downgrade-safe explicit `drainCols` reads.
  - Verify: `mise run go:test:race -- ./internal/hubstore/... && mise run go:lint`

- [ ] 2.2 **`pkg-hubdeploy-ci-adapter`: CI-brokered `github_workflow` deploy adapter, `never_blanket` floor & locks** (`senior-engineer`, depends on: `pkg-huboidc-extract`)
  - Files: `internal/hubdeploy/executor.go`, `internal/hubdeploy/ci_adapter.go` (new), `internal/hubdeploy/ci_adapter_test.go` (new), `internal/hubdeploy/executor_test.go`
  - Scope: Extend `DeployAdapterConfig` with `Kind` (`local`|`github_workflow`), `WorkflowRepo`, `WorkflowFile`, `WorkflowRef`, `WorkflowTarget`, `NeverBlanket`, `LockKey`, `LockTTL` + narrow `LockManager` & `WorkflowDispatcher` interfaces; enforce `NeverBlanket` / `never_unattended` floor so blanket deploy auth never waives high-blast roots; acquire/release `LockKey` around deploy execution/dispatch.
  - Acceptance: Unit tests cover `github_workflow` validation (refusing `command` or `vault_policy`), `NeverBlanket` refusing blanket auth (`ErrApprovalRequired`) while routine roots pass under blanket auth, and `ErrLockHeld` contention.
  - Verify: `mise run go:test:race -- ./internal/hubdeploy/... && mise run go:lint`

- [ ] 2.3 **`pkg-supervisorrun-vault-and-mcp`: hub-mode Vault opt-in, MCP health probe & structured wake ack** (`mid-engineer`, depends on: `pkg-ops-autonomy-proto`)
  - Files: `internal/config/supervisor_plugins.go`, `internal/config/supervisor_plugins_test.go`, `internal/supervisorrun/hub_bridge.go`, `internal/supervisorrun/hub_bridge_test.go`, `internal/supervisorrun/mcp_health.go` (new), `internal/supervisorrun/mcp_health_test.go` (new), `internal/supervisorrun/runner.go`, `internal/supervisorrun/runner_test.go`, `internal/cli/supervisor_run_cmd.go`
  - Scope: Add `[supervisor.vault] local_renew_in_hub_mode = false` on `SupervisorVault` (preserving hub-mode skip by default, enabling local renewer + startup validation when explicitly opted in); enforce `target_repo || channel_repos` on standalone user-scope startup (`repoRoot == ""`) for enabled `transport = "mcp"` alert sources without breaking repo-less `~/.lotan/config.toml` that inherits `--repo`; add periodic MCP health probe emitting/pruning `supervisor-mcp-unhealthy` escalations; emit `SupervisorAck{outcome, reason}` from `hub_bridge.go`.
  - Acceptance: Hub-mode `supervisorrun` performs zero local Vault renewals by default and validates/wires it when `local_renew_in_hub_mode = true`; repo-less `~/.lotan/config.toml` with `--repo` still passes (`IT-SUP-05`); failing MCP probe opens `supervisor-mcp-unhealthy` and prunes on recovery; wake replies carry `ok|skipped|degraded` + scrubbed reason.
  - Verify: `mise run go:test:race -- ./internal/config/... ./internal/supervisorrun/... ./internal/cli/... && mise run go:lint`

- [ ] 2.4 **`pkg-service-refresh-and-host-config`: `lotan service refresh`, `update` auto-refresh & `config.toml` fleet allowlist** (`mid-engineer`, depends on: none)
  - Files: `internal/config/user_global.go` (new), `internal/config/user_global_test.go` (new), `internal/service/service.go`, `internal/service/service_test.go`, `internal/cli/service_cmd.go`, `internal/cli/service_cmd_test.go`, `internal/cli/update_cmd.go`, `internal/cli/update_cmd_test.go`, `internal/lifecycleconfig/host_setting.go`, `internal/lifecycleconfig/host_setting_test.go`, `internal/update/hub_follow.go`, `internal/update/hub_follow_test.go`
  - Scope: Add `config.ValidateUserGlobalConfig(path)` validating `~/.lotan/config.toml` without requiring a git repo; add `service.Manager.Refresh` + `lotan service refresh [TARGET...|--all] [--json]` re-rendering `0600` `service.env` (without stopping panes); invoke non-fatal `service refresh` after `lotan update` binary swap; extend `cxpa7`'s `host_setting.go` and `internal/update/hub_follow.go` to apply allowlisted host-scoped `~/.lotan/config.toml` tuning keys starting with `disk.gocache_max_gib` (`0.5..500`, atomic `0600`, re-validated via `config.ValidateUserGlobalConfig`).
  - Acceptance: Fake-runner tests cover Linux `systemd-user` & macOS `launchd` refresh; `update` warns without rolling back on unavailable service manager; `hub_follow.go` + `host_setting.go` write `disk.gocache_max_gib` `0600` and refuse out-of-range, unknown, or secret keys.
  - Verify: `mise run go:test:race -- ./internal/config/... ./internal/service/... ./internal/lifecycleconfig/... ./internal/update/... ./internal/cli/... && mise run go:lint`

## Wave 3 — Hub Dispatch, Closeout, Supervisor Flows & Server API (all file-disjoint)

- [ ] 3.1 **`pkg-dispatch-locks-and-holds`: `hubdispatch` `lock:<key>` serialization, hold suppression & chore detachment** (`senior-engineer`, depends on: `pkg-ops-autonomy-store`, `pkg-postmerge-chore-selection`, `pkg-beads-chore-detach`)
  - Files: `internal/hubdispatch/dispatcher.go`, `internal/hubdispatch/leases.go`, `internal/hubdispatch/acceptance.go`, `internal/hubdispatch/locks.go` (new), `internal/hubdispatch/dispatcher_test.go`, `internal/hubdispatch/acceptance_test.go`, `internal/hubcloseout/runner.go`, `internal/hubcloseout/runner_test.go`, `internal/scheduler/epicclose.go`, `internal/scheduler/epiccloseout.go`, `internal/scheduler/epiccloseout_test.go`
  - Scope: Enforce `lock:<key>` bead labels in `hubdispatch` via `hub_locks` (acquire on lease, renew on `LeaseRenew`, release on `LeaseReport`/`AbortLease`/refusal/expiry, work-conserving skip when locked); suppress acceptance dispatch and closeout/merge when `drain.HoldCloseout == true` while continuing to dispatch child beads; in both `hubcloseout` and standalone `internal/scheduler/{epicclose,epiccloseout}.go`, detach `post-merge-chore` children via `DetachChildToDiscoveredFrom` and close the parent epic on merge.
  - Acceptance: Two ready `lock:tf-homelab` beads never lease concurrently while unlocked beads still dispatch; held drains build children without triggering acceptance or PR merge; `post-merge-chore` detaches and closes parent epic in both hub and standalone modes while blocking `post-merge` holds in stage `post-merge`.
  - Verify: `mise run go:test:race -- ./internal/hubdispatch/... ./internal/hubcloseout/... ./internal/scheduler/... && mise run go:lint`

- [ ] 3.2 **`pkg-hubsupervisor-ops-autonomy`: wake-health escalations, operator suppression memory & CI deploy runner** (`senior-engineer`, depends on: `pkg-ops-autonomy-store`, `pkg-ops-autonomy-proto`, `pkg-hubdeploy-ci-adapter`)
  - Files: `internal/hubsupervisor/host.go`, `internal/hubsupervisor/host_test.go`, `internal/hubsupervisor/wake_health.go` (new), `internal/hubsupervisor/wake_health_test.go` (new), `internal/hubsupervisor/unblock_adapter.go`, `internal/hubsupervisor/unblock_adapter_test.go`, `internal/hubsupervisor/adapters.go`, `internal/hubsupervisor/adapters_flow_test.go`
  - Scope: Implement `WakeHealthTracker` (`hub_flow_state` `wake-health`) tracking consecutive wake skips (`N=3` default -> `supervisor-wake-skipped`) and alert watermark staleness (`alert-watermark-stale`); wire operator-removal suppression (`unblock-suppress`) into `HubActionRelay.admitHubDrain` (never re-admit suppressed/held epics, always append via `nextDrainRank`); extend `DeployRunner` for `github_workflow` async dispatch and `NeverBlanket` floor.
  - Acceptance: Consecutive skipped wakes escalate at threshold and reset on `"ok"`; stale watermark escalates once and clears on advance; suppressed/held epics are refused by `admitHubDrain`; `admitHubDrain` never writes rank `0` ahead of existing drains.
  - Verify: `mise run go:test:race -- ./internal/hubsupervisor/... && mise run go:lint`

- [ ] 3.3 **`pkg-hubserver-ops-api`: HTTP routes, OIDC deploy claim/result, drain hold, locks & wake counters** (`senior-engineer`, depends on: `pkg-ops-autonomy-store`, `pkg-ops-autonomy-proto`, `pkg-huboidc-extract`, `pkg-hubdeploy-ci-adapter`)
  - Files: `internal/hubserver/http.go`, `internal/hubserver/auth.go`, `internal/hubserver/dispatch_api.go`, `internal/hubserver/fleet_target.go`, `internal/hubserver/registry.go`, `internal/hubserver/supervisor_relay.go`, `internal/hubserver/supervisor_actions.go`, `internal/hubserver/deploy_jobs.go` (new), `internal/hubserver/deploy_jobs_test.go` (new), `internal/hubserver/locks_api.go` (new), `internal/hubserver/auth_test.go`, `internal/hubserver/dispatch_api_test.go`, `internal/itaudit/manifests.go`
  - Scope: Register `POST /api/v1/deploy-jobs/{jobId}/{claim,result}` (`AuthOIDC`), `GET /api/v1/repos/{repoId}/deploy-jobs/{jobId}` (admin/supervisor), `PUT /api/v1/repos/{repoId}/drains/{beadId}/hold` (`humanOnlyRoute`), and `GET /api/v1/locks` (admin/supervisor); enforce `RoleAdmin` when `POST /drains` sets `hold_closeout = true` (`403` for `RoleSupervisor`); record `unblock-suppress` on admin `DELETE /drains/{id}` and clear on admin `POST /drains`; project wake `delivered`/`skipped`/`dropped` counters onto `SupervisorInfo` in `registry.go`; admit allowlisted host-scoped `disk.gocache_max_gib` in `fleet_target.go`; map `ErrLockHeld` -> `409 lock-held` and `github_workflow` -> `202 Accepted`. Register new routes in `manifests.go` as `unit-only` (sealed to `IT-*` in 5.1).
  - Acceptance: Full RBAC/OIDC matrix tests pass; replay claim returns `409`; supervisor calling `PUT .../hold` returns `403` + `denied` audit; `mise run go:it:audit` passes.
  - Verify: `mise run go:test:race -- ./internal/hubserver/... && mise run go:it:audit && mise run go:lint`

## Wave 4 — Config Wiring, CLI, Hub UI & Skills (all file-disjoint)

- [ ] 4.1 **`pkg-hubcmd-ops-config`: trusted `--supervisor-config` parsing & server wiring** (`mid-engineer`, depends on: `pkg-hubvault-noninteractive-auth`, `pkg-dispatch-locks-and-holds`, `pkg-hubsupervisor-ops-autonomy`, `pkg-hubserver-ops-api`)
  - Files: `internal/hubcmd/supervisor_config.go`, `internal/hubcmd/supervisor_config_test.go`, `internal/hubcmd/supervisor_wire.go`, `internal/hubcmd/hubcmd.go`
  - Scope: Parse & validate `[vault]` `auth_method` + k8s/approle fields + `max_reauth_failures`; enforce `target_repo` or `channel_repos` on enabled `transport = "mcp"` alert sources (`supervisor_config.go:1277`); parse `[deploy.adapters.*]` `kind`, `workflow_*`, `never_blanket`, `lock_key`, `lock_ttl`; parse `[alerts]` `wake_skip_escalation_threshold` and `watermark_stale_after`; wire shared `huboidc.Verifier` and `hubstore` lock manager.
  - Acceptance: Invalid config combinations exit `2` naming the exact key without echoing secrets; valid configs wire end-to-end.
  - Verify: `mise run go:test:race -- ./internal/hubcmd/... && mise run go:lint`

- [ ] 4.2 **`pkg-ops-autonomy-cli`: drain hold, deploy-job status & lock inspection CLI** (`mid-engineer`, depends on: `pkg-hubserver-ops-api`)
  - Files: `internal/cli/drain_hub.go`, `internal/cli/drain_hub_test.go`, `internal/cli/drain_cmd.go`, `internal/cli/supervisor_server_actions.go`, `internal/cli/supervisor_server_actions_test.go`, `.agents/docs/reference/scheduler-cli.md`
  - Scope: Add `lotan drain add <id> --hold [--hold-reason "..."]`, `lotan drain hold <id> [--reason "..."]`, `lotan drain unhold <id>`, surface hold state in `lotan drain status` (text & JSON), add `lotan supervisor deploy status <job-id>` and `lotan supervisor locks [--hub-repo <id>]`.
  - Acceptance: CLI unit tests verify text & JSON output, flag validation, and HTTP error hints (`lock-held`, `never_blanket`).
  - Verify: `mise run go:test:race -- ./internal/cli/... && mise run go:lint`

- [ ] 4.3 **`pkg-hubui-ops-autonomy`: Hub UI drain hold controls, wake counters & CI deploy status** (`ux-designer`, depends on: `pkg-hubserver-ops-api`)
  - Files: `internal/hubui/web/`
  - Scope: Render drain hold badge + `ConfirmDialog`-guarded admin Hold/Unhold controls on `RepoPage`; render supervisor wake counters (`delivered`/`skipped`/`dropped`) on the Supervisors view (`Supervisors.tsx`); surface `never_blanket` floor badge and CI-brokered deploy job status on deploy cards.
  - Acceptance: Clean build, vitest pass, and Playwright + axe-core WCAG 2.2 AA clean console pass (dark & light themes).
  - Verify: `mise run hubui:build && mise run hubui:test && mise run hubui:verify`

- [ ] 4.4 **`pkg-ops-autonomy-skills`: supervisor, deploy & research skill updates + mandatory evals** (`mid-engineer`, depends on: `pkg-ops-autonomy-cli`)
  - Files: `.lotan/skills/lotan-supervisor.md`, `.lotan/skills/lotan-supervisor-alerts.md`, `.lotan/skills/lotan-deploy.md`, `.lotan/skills/lotan-research.md`, their eval files, rendered harness adapters
  - Scope: Update skills for `supervisor-mcp-unhealthy`/wake-skip escalations, `post-merge-chore` vs blocking `post-merge` labeling in `lotan-research`, `hold_closeout` parking, and CI-brokered `github_workflow` deploy handoff (never prompting for local Vault login).
  - **Standing eval gate (per `AGENTS.md`, no lint-only exemption):** MUST run `lotan skill eval prepare --affected origin/main`, `lotan skill eval run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 25`, and `lotan skill eval score --plan <dir> --json` and attach passing score report before merge.
  - Verify: `mise run go:adapters:render && mise run go:skills:lint && mise run go:adapters:check` + passing `lotan skill eval score`

## Wave 5 — Integration Tests, Manifest Sealing & Documentation

- [ ] 5.1 **`pkg-ops-autonomy-it-docs`: Tier-1/Tier-2 IT updates (0 net-new Tier-1), manifest sealing & docs** (`senior-engineer`, depends on: `pkg-hubcmd-ops-config`, `pkg-ops-autonomy-cli`, `pkg-hubui-ops-autonomy`, `pkg-ops-autonomy-skills`, `pkg-service-refresh-and-host-config`)
  - Files: `internal/itest/seam_hub_test.go`, `internal/itest/seam_supervisor_test.go`, `internal/itest/seam_conductor_test.go`, `internal/itest/live/seam_postgres_live_test.go`, `internal/itaudit/manifests.go`, `docs/scheduler-enterprise.md`, `docs/scheduler-web.md`, `docs/scheduler-go-internals.md`, `ARCHITECTURE.md`
  - Scope: Update `IT-HUB-09`, `IT-HUB-15`, `IT-HUB-13`, `IT-HUB-10`, `IT-HUB-03`, `IT-HUB-02`, `IT-HUB-08`, `IT-SUP-05`, `IT-SUP-14`, `IT-COND-07` (**0 net-new Tier-1 scenarios**) and Tier-2 `IT-LIVE-04`; seal all 5 new HTTP routes in `internal/itaudit/manifests.go` (`it:IT-HUB-15`, `it:IT-HUB-13`, `it:IT-HUB-02`); update docs and `ARCHITECTURE.md`.
  - Acceptance: Full Tier-1 IT suite green within budget (`<= 60` scenarios), `go:it:audit` passes with zero unsealed routes, `go:context:lint` and `repo:lint` pass.
  - Verify: `mise run go:test:it && mise run go:it:audit && mise run go:context:lint && mise run repo:lint`

## Post-Merge — Live Rollout & Companion Infrastructure

- [ ] 6.1 **`pkg-ops-autonomy-tevel-k8s-vault`: cut over `lotan-server` to Vault K8s auth & land `jwt-github` TF workflows** (`mid-engineer`, labels: `post-merge`, `needs-human`, depends on: `5.1`)
  - Scope (in `tehomio/tevel` after `v0.24.0+` ships):
    1. Mount projected ServiceAccount token on `lotan-server` Deployment (`deployment.yaml`) and bind `lotan-server` SA to Vault `kubernetes` auth role; switch `--supervisor-config` `[vault]` from static `token_file` to `auth_method = "kubernetes"`, verify 24h zero-reauth renewal, then retire static token secret.
    2. Human-applied `vault/prod` update creating narrow `jwt-github` OIDC roles per Terraform root (`homelab`, `dns`, `buckets`, `unifi`, `guests`, `authentik`, `vault-prod`, `database`, `github`).
    3. Add GitHub Actions `workflow_dispatch` workflows with `concurrency: { group: tf-<root>, cancel-in-progress: false }` and `/api/v1/deploy-jobs/{jobId}/{claim,result}` callbacks; configure `[deploy.adapters.*]` with `never_blanket = true` on `vault/prod`, `database`, `github` and `lock_key = "tf-<root>"`.
  - Verify: `lotan-server` Vault renewal succeeds via `auth_method = "kubernetes"` across pod restart; one routine TF root executes via CI-brokered OIDC job; `vault/prod` refuses blanket auth without per-run admin approval.

- [ ] 6.2 **`pkg-ops-autonomy-host-rollout`: fleet `service.env` refresh & hub-managed `disk.gocache_max_gib`** (`junior-engineer`, labels: `post-merge`, depends on: `6.1`)
  - Scope: Confirm `lotan update` auto-refreshed `0600` `service.env` on all worker hosts, publish `disk.gocache_max_gib` host tuning via fleet target, verify zero local `[supervisor.vault]` renewal wakes on hub-mode supervisors, and confirm `GET /api/v1/supervisors` wake counters + `GET /api/v1/locks`.
  - Verify: `lotan service status --json` clean across hosts; `lotan config --json` shows hub-delivered `disk.gocache_max_gib`.

- [ ] 6.3 **`pkg-ops-autonomy-miro-sync`: update Miro architecture board after merge** (`junior-engineer`, labels: `post-merge-chore`, depends on: `5.1`)
  - Scope: Run `docs-arch-miro-sync` on `main` to reflect non-interactive Vault auth, shared `huboidc` CI deploy broker, and `hub_locks` serialization on the `lotan` Miro board. (Non-blocking `post-merge-chore` — does not hold parent epic closure.)
  - Verify: Updated Miro frame verified visually and linked in commit/bead note.
