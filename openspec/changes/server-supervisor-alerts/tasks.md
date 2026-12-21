# Tasks: Server-Hosted Supervisor Flows & LLM Alert Delegation (`server-supervisor-alerts`)

Tasks are dependency-ordered and file-disjoint. Engineer owners follow lifecycle `package_owners` (lowest capable engineer tier).

## 1. Storage, Config & Core Flow Primitives

- [ ] 1.1 **T1 — Add `hub_flow_state` migration v3 and Store methods** (`junior-engineer`, depends on: none)
  - Files: `internal/hubstore/migrations.go`, `internal/hubstore/supervisor_state.go`, `internal/hubstore/store_test.go`
  - Scope: Append additive migration v3 creating `hub_flow_state(flow_name, state_key, schema_version, state_json, updated_at)` with `PRIMARY KEY (flow_name, state_key)` (identical SQLite + Postgres DDL). Add `FlowState` and `GetFlowState`, `PutFlowState` (`ON CONFLICT DO UPDATE`), `ListFlowStates`, `DeleteFlowState` to `SupervisorStateStore` and `sqlStore`.
  - Verification: `go test -race ./internal/hubstore/...` covering fresh migration v3, idempotent re-open, Put/Get/List/Delete, overwrite semantics, and `ErrNotFound`.

- [ ] 1.2 **T2 — Add `*_file` secret sourcing and `noise_rewake` config to `config`, `oidcclient`, and `alerts_feed`** (`mid-engineer`, depends on: none)
  - Files: `internal/config/supervisor.go`, `internal/config/supervisor_test.go`, `internal/oidcclient/provider.go`, `internal/oidcclient/provider_test.go`, `internal/supervisorflows/alerts_feed.go`, `internal/supervisorflows/alerts_feed_test.go`
  - Scope: Add `CredentialFile` (mutually exclusive with `CredentialEnv`/`OIDC`), `ClientIDFile`/`ClientSecretFile` (exact XOR with `*_env`), and `NoiseRewakeOccurrences` (default `5`, `0` or `1..1000`) / `NoiseRewakeCooldownMinutes` (default `360`, `1..10080`) in `internal/config`. Add symlink-friendly capped 4 KiB file credential reading on every `Token`/mint in `internal/oidcclient` (with `ReadFile` test seam, zero secret leakage in errors). Wire `ClientIDFile`, `ClientSecretFile`, and fail-closed `CredentialFile` in `alerts_feed.go`.
  - Verification: `go test -race ./internal/config/... ./internal/oidcclient/... ./internal/supervisorflows/...` verifying XOR validation, live symlink rotation, fail-closed missing/empty files, and non-leaking errors.

- [ ] 1.3 **T3 — Decouple `AlertsFlow`/`RenovateFlow` state stores, add `IngestMessages` and `alert-recurring-noise`** (`mid-engineer`, depends on: T2)
  - Files: `internal/supervisorflows/alerts.go`, `internal/supervisorflows/alerts_test.go`, `internal/supervisorflows/renovate.go`, `internal/supervisorflows/renovate_test.go`
  - Scope: Add `AlertsWakeRecurringNoise = "alert-recurring-noise"`, `AlertsStateStore`, per-key mutexes partitioning `poll:<name>` vs `webhook:<name>` (pruning only disabled `poll:*`), recurring-noise tracking (`OccurrencesSinceWake`, `LastWakeAt`, `TotalOccurrences`, resetting on wake and resolution), and `AlertsFlow.IngestMessages`. Add `RenovateStateStore` on `RenovateFlow`. Preserve local JSON file paths when `StateStore == nil`.
  - Verification: `go test -race ./internal/supervisorflows/...` covering recurring-noise threshold + cooldown + reset + disabled (`0`), `IngestMessages` parity with `Tick`, `webhook:*` preservation across poll pruning, and `StateStore` round-trips.

- [ ] 1.4 **T4 — Export `hubforge` closeout methods and `Mirrors.AcquireWorktree`** (`junior-engineer`, depends on: none)
  - Files: `internal/hubforge/client.go`, `internal/hubforge/client_test.go`, `internal/hubcloseout/archive.go`, `internal/hubcloseout/mirror_test.go`
  - Scope: Export pure-Go `CIState`, `MarkReady`, and `CreatePR` on `*hubforge.Client`. Add `ManagedWorktree` (idempotent `Close()` pruning worktree and releasing per-repo mutex) and `(*Mirrors).AcquireWorktree`; refactor `WithWorktree` to delegate to it.
  - Verification: `go test -race ./internal/hubforge/... ./internal/hubcloseout/...` verifying REST/GraphQL closeout methods, error scrubbing, and concurrent `AcquireWorktree` serialization + cleanup.

## 2. Server Webhook, Flow Adapters & `hubcmd` Wiring

- [ ] 2.1 **T5 — Add `POST /api/v1/alerts/webhook/{source}`, scoped auth, Grafana parser, and `Server.Call`** (`mid-engineer`, depends on: T1, T3)
  - Files: `internal/hubserver/http.go`, `internal/hubserver/auth.go`, `internal/hubserver/alerts_webhook.go`, `internal/hubserver/alerts_webhook_test.go`, `internal/hubserver/auth_test.go`
  - Scope: Export `(*Server).Call` delegating to `s.svc.Call`. Add `AlertWebhookHandler` / `Options.AlertWebhooks` and `POST /api/v1/alerts/webhook/{source}` with dedicated `requireAuth` branch accepting constant-time per-source webhook Bearer token (strictly scoped to that route/source, never accepted elsewhere) OR `RoleAdmin`/authorized `RoleSupervisor` token (`RoleWorker` → `403`). Parse Grafana Unified Alerting / Alertmanager JSON (1 MiB cap, max 200 alerts, per-delivery IDs so repeat firings increment recurring-noise counters), audit as `alert.webhook`, return `200 {source,received,processed,wakes}`.
  - Verification: `go test -race ./internal/hubserver/...` verifying token isolation (`200`/`401`/`403`), Grafana firing/repeat/resolved mapping, size/count caps (`413`/`400`), and audit rows for `ok`/`denied`/`failed`.

- [ ] 2.2 **T6 — Implement server-side adapters for `alerts`, `unblock`, `closeout`, `renovate`, and `deploy` flows** (`senior-engineer`, depends on: T1, T3, T4)
  - Files: `internal/hubsupervisor/host.go`, `internal/hubsupervisor/adapters.go`, `internal/hubsupervisor/alerts_adapter.go`, `internal/hubsupervisor/unblock_adapter.go`, `internal/hubsupervisor/closeout_adapter.go`, `internal/hubsupervisor/renovate_adapter.go`, `internal/hubsupervisor/deploy_adapter.go`, `internal/hubsupervisor/host_test.go`, `internal/hubsupervisor/adapters_flow_test.go`
  - Scope: Implement `HubAlertsStateStore`, `DoltAlertBeads`, `WebhookRegistry`, `Host.IngestAlertWebhook`; `HubActionRelay` + `ServerUnblockSource`; `ServerCloseoutSource` + `ServerCloseoutGit` + `ServerCloseoutGH`; `HubRenovateStateStore` + `DoltFixBeads` + `ServerRenovateTargets`; `ServerDeploySource` (Go-native `blastradius`, stable `ClientID = hubRepoID`, `DeployAttester`); `Approvals.OnChange` SSE callback and non-blocking `Host.QueueApprovalDecided`.
  - Verification: `go test -race ./internal/hubsupervisor/...` covering every adapter plus a concurrent coexistence test running all 6 flows + `ReleaseTrainWatcher` + `DeployRunner` together without lock contention, approval collision, or state corruption.

- [ ] 2.3 **T7 — Extend `--supervisor-config` schema, fail-closed validation, and wire all 6 flows in `hubcmd`** (`mid-engineer`, depends on: T2, T5, T6)
  - Files: `internal/hubcmd/supervisor_config.go`, `internal/hubcmd/supervisor_config_test.go`, `internal/hubcmd/supervisor_wire.go`, `internal/hubcmd/hubcmd.go`, `internal/hubcmd/hubcmd_test.go`
  - Scope: Extend `--supervisor-config` with `[guardrails]`, `[flows.{vault,alerts,unblock,closeout,renovate,deploy}]`, `[alerts]` / `[alerts.sources.*]` / `[alerts.webhooks.*]`, `[unblock]`, `[closeout]`, `[renovate]`, `[deploy]`, and `[repos.<owner/repo>.*]`. Enforce explicit opt-in (`vault` keeps default `true` with `[vault]`), `~`-expansion without disk I/O, refusal of unknown keys and `transport = "command"`, and `ValidateWithRuntime(hasForge)` exiting `2` on missing backends. Wire all 6 flows, `HubActionRelay`, `AlertWebhooks`, `ApprovalDecided`, `Approvals.OnChange`, `MaxBranchResets`, and `DeployRunner` in `supervisor_wire.go` and `hubcmd.go`.
  - Verification: `go test -race ./internal/hubcmd/...` verifying backwards-compatible `[vault]`-only configs, exit-`2` refusals, and full wiring of all 6 flows + webhook route + approval-triggered deploys.

## 3. Skills, Evals & Integration Journeys

- [ ] 3.1 **T8 — Update supervisor/alerts skills and behavioral evals for diagnostic subagent delegation and escalations** (`mid-engineer`, depends on: T3)
  - Files: `.lotan/skills/lotan-supervisor.md`, `.lotan/skills/lotan-supervisor-alerts.md`, `.lotan/skills/lotan-supervisor-alerts/evals/evals.json`, `.lotan/skills/lotan-supervisor-alerts/evals/graders/check.py`, `.lotan/skills/lotan-supervisor-alerts/evals/fixtures/`, `.agents/skills/lotan-supervisor/SKILL.md`, `.agents/skills/lotan-supervisor-alerts/SKILL.md`
  - Scope: Require isolated read-only diagnostic subagent (`capable` tier) on every `new-alert` and `alert-recurring-noise` wake (Grafana + GitHub CI/drift held-plan alerts), specify `alert-recurring-noise` triage, and mandate `lotan supervisor escalation record|update` for `needs-human`, held-plan, and recurring-noise alerts. Modernize eval fixtures/graders from legacy `bd` to thin-supervisor `lotan supervisor` verbs and add behavioral cases.
  - Verification: `mise run go:adapters:render && mise run go:adapters:check`, `mise run go:skills:lint`, and mandatory `lotan skill eval prepare --affected origin/main`, `run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 10`, and `score --plan <dir> --json` (attach score report).

- [ ] 3.2 **T9 — Add Tier-1 `IT-HUB-08`/`IT-HUB-09` and update Tier-2 `IT-LIVE-04`** (`mid-engineer`, depends on: T7)
  - Files: `internal/itest/seam_hub_test.go`, `internal/itest/live/seam_postgres_live_test.go`
  - Scope: Add `IT-HUB-08` (real `lotan-server` OIDC `client_secret_file` symlink swap + Grafana webhook token isolation + `SupervisorConnect` `new-alert`/`alert-recurring-noise`/resolution + `hub_flow_state` survival across restart) and `IT-HUB-09` (exit `2` without forge + all 6 flows + `release_train.watch` concurrent coexistence). Extend `IT-LIVE-04` for Postgres `hub_flow_state` migration v3. Zero `time.Sleep`.
  - Verification: `mise run go:test:it`, `mise run go:it:audit`, `mise run go:test:race`, `mise run go:lint`.

## Cross-Repo Follow-Up (Outside `lotan` Epic)
- Once the `lotan-server` release containing T1–T9 is tagged, track a `tevel` bead to bump `lotan-server` and enable **all** server-hosted features (`vault`, `alerts` with `zaphon` OIDC HTTP feed + Grafana push webhook, `unblock`, `closeout`, `renovate`, `deploy`, and `release_train.watch`) in `tevel`'s `lotan-server` Helm chart and Grafana alerting Terraform stack.
