# Tasks: Incident Response Watcher (`incident-response-watcher`)

Dependency-ordered work packages split cleanly between `tehomio/lotan` (generic platform, plugins, control plane, UI, CLI, self-hosted DevEx) and `tehomio/tevel` (homelab phased rollout, Vault/RBAC/NetworkPolicies, blind-spot alerting, playbooks).

---

## Part 1: `tehomio/lotan` (Primary Epic — All Pre-Merge)

### 1. `proto-watch-jobs` — Additive WatchJob & WatchRunnerCapabilities proto wire contract
- **Owner:** `junior-engineer`
- **Depends on:** none
- **Files:** `proto/lotan/hub/v1/hub.proto`, `internal/hubpb/`
- **Scope:** Add `RegisterRequest.watch_capabilities = 11`, `ConnectRequest` fields `13..15` (preserving `12` for `vault_probe`), `ConnectResponse` fields `11..12` (preserving `9` for `vault_probe_result`), and `WatchRunnerCapabilities`, `WatchRunnerCapacity`, `WatchJob`, `WatchJobAck`, `WatchJobResult`, `AbortWatchJob` (`int32`/`uint32` only, RFC 3339 UTC strings, Go duration strings). Regenerate via `mise run go:generate`.
- **Acceptance:** `mise run repo:lint` (`buf lint`) and `mise run go:test` pass with zero breaking changes.

### 2. `hubstore-v15-incidents` — Hubstore migration v15 incident, check, action, and notification tables
- **Owner:** `mid-engineer`
- **Depends on:** none
- **Files:** `internal/hubstore/migrations.go`, `internal/hubstore/store.go`, `internal/hubstore/incidents_store.go`, `internal/hubstore/incidents_store_test.go`
- **Scope:** Add dialect-neutral migration `v15` (`hub_incidents`, `hub_incident_events`, `hub_incident_checks`, `hub_incident_actions`, `hub_notification_log`), `IncidentStore` CRUD, fingerprint upsert/reopen, action window/cooldown/circuit queries, notification dedup/quiet-hours hold-and-flush queue, `PruneIncidents` retention, and `DeleteRepo` transactional cleanup. (If timestamped `YYYYMMDDNN` migration loader is already on `main`, register as `migration_<YYYYMMDDNN>_incidents.go`.)
- **Acceptance:** Unit tests verify SQLite migration, idempotent upsert/reopen, circuit/window queries, quiet-hours hold/flush, `PruneIncidents`, and `DeleteRepo` cleanup.

### 3. `watcher-plugins-core` — Neutral watcher plugin interfaces, built-ins, external protocol, and parameter allowlist
- **Owner:** `senior-engineer`
- **Depends on:** none
- **Files:** `internal/watcher/`, `internal/watcher/builtin/`, `internal/watcher/extplugin/`
- **Scope:** Implement `ProbePlugin`, `LogQueryPlugin`, `MetricQueryPlugin`, `SilencePlugin`, `RemediationPlugin`, `NotifierPlugin`, typed `ParamSchema` allowlist validator (rejecting shell metacharacters), symlink-friendly `SecretResolver`, redaction + `<untrusted-flow-data>` framing, compiled-in providers (`http` including `arr_command` & `arr_manual_import`, `promql`, `loki`, `alertmanager`, pure-Go `k8s` REST, `discord`/`slack`/`webhook` notifiers with SSRF `DialContext` guard), and `external-http` + runner-only `external-exec`/`external-mcp` adapters.
- **Acceptance:** Unit tests cover every built-in plugin against `httptest` fakes, `external-http`/`external-exec` (zero shell, scrubbed env, 64 KiB cap), SSRF blocking of private/loopback/link-local IPs, secret redaction, and fail-closed `ParamSchema` validation.

### 4. `incident-telemetry` — Bounded-cardinality `lotan.incident.*` OTel metrics
- **Owner:** `junior-engineer`
- **Depends on:** none
- **Files:** `internal/telemetry/incidents.go`, `internal/telemetry/incidents_test.go`
- **Scope:** Implement the 6 `lotan.incident.*` OTel instruments (`checks`, `check.duration`, `open`, `remediations`, `notifications`, `runners.connected`) with per-repo cardinality caps (32 checks/playbooks, 16 notifiers → `"other"`) matching `internal/telemetry/devops.go`.
- **Acceptance:** Unit tests verify metric names, bounded attributes, overflow to `"other"`, and absence of high-cardinality identifiers.

### 5. `watcher-config-schema` — Trusted `--supervisor-config` `[watcher]` and `[notifiers]` schema & validation
- **Owner:** `mid-engineer`
- **Depends on:** `watcher-plugins-core`
- **Files:** `internal/hubcmd/supervisor_config.go`, `internal/hubcmd/watcher_config.go`, `internal/hubcmd/watcher_config_test.go`
- **Scope:** Extend `SupervisorConfig` with `[watcher]`, `[watcher.quiet_hours]`, `[watcher.providers.*]`, `[watcher.checks.*]`, `[watcher.remediations.*]`, and `[notifiers.*]`. Default `require_approval = true` on Tier 1 playbooks. Reject unknown keys, invalid durations/timezones/regexes, conflicting `*_file`/`*_env`, and server-side `external-exec`/`external-mcp` plugins with `exit 2`. Keep `internal/config/enterprise.go` `committableKeys` unchanged.
- **Acceptance:** Unit tests verify TOML decoding, defaults (`require_approval = true`), symlink secret reading, and fail-closed validation.

### 6. `hub-watcher-dispatch-and-coordinator` — Hub WatchDispatcher, AlertsFlow/DefectsFlow subscriber refactor, Tier 0/1/2 engine, and NotifierHub
- **Owner:** `senior-engineer`
- **Depends on:** `proto-watch-jobs`, `hubstore-v15-incidents`, `watcher-plugins-core`, `incident-telemetry`, `watcher-config-schema`
- **Files:** `internal/hubserver/service.go`, `internal/hubserver/registry.go`, `internal/supervisorflows/alerts.go`, `internal/hubsupervisor/host.go`, `internal/hubsupervisor/defects_host.go`, `internal/hubsupervisor/watcher_dispatch.go`, `internal/hubsupervisor/watcher_coordinator.go`, `internal/hubsupervisor/notifier_hub.go`, `internal/hubsupervisor/watcher_test.go`
- **Scope:** Wire `mode = "watcher-runner"` and `watch_capabilities` into `Service.Register`/`Connect` (never enrolling `watcher-runner` in `hubdispatch`). Implement `WatchDispatcher` (tag/plugin/repo matching, deadlines, abort, off-loop queue). Refactor `Host.IngestAlertWebhook` so `AlertsFlow` always persists `hub_incidents` and notifies `IncidentSubscriber`s; convert `defects_host.go` into an `IncidentSubscriber`. Implement `WatcherCoordinator` (patrol scheduling, `SilencePlugin`, Tier 1 approval-gated flow creating `hub_approvals` kind `"incident-remediate"`, backoff/window/circuit-breaker, Tier 2 deduped bead escalation) and `NotifierHub` (quiet-hours hold/flush, dedup, routing for incidents, pending approvals, and `needs_decision` escalations).
- **Acceptance:** Unit tests cover `WatchJob` dispatch/timeout/restart reconciliation, `DefectsFlow` subscription without duplicate beads, maintenance suppression, quiet-hours hold vs `sev1` bypass, approval-gated & opt-in Tier 1 playbooks, circuit breaker, and `NotifierHub` delivery.

### 7. `hub-incidents-http-api` — Hub HTTP/SSE incident APIs, approval-decide hook, RBAC tiers, and server wiring
- **Owner:** `mid-engineer`
- **Depends on:** `hub-watcher-dispatch-and-coordinator`
- **Files:** `internal/hubserver/http.go`, `internal/hubserver/api.go`, `internal/hubserver/auth.go`, `internal/hubserver/tiers.go`, `internal/hubserver/supervisor_actions.go`, `internal/hubserver/incidents.go`, `internal/hubserver/incidents_test.go`, `internal/hubcmd/serve.go`
- **Scope:** Register the 8 incident/watcher HTTP routes, `ChangeIncidents` SSE event, and `approvalKindIncidentRemediate` in `handleApprovalDecide` (`RoleAdmin` + OIDC step-up to approve, `RoleOperator` allowed to reject, queuing `Host.QueueApprovalDecided`). Wire `viewerRoutes`, `operatorRoutes`, `stepUpRoutes`, `humanOnlyRoute`, `supervisorRoute`, `scopedAdminAdmitted`, daily `PruneIncidents`, and `WatcherCoordinator`/`NotifierHub` in `hubcmd/serve.go`.
- **Acceptance:** Auth-matrix HTTP tests verify role/OIDC-step-up enforcement, repo scoping, approval decide → `WatchJob` dispatch, SSE events, and `hub_action_audit` rows.

### 8. `watcher-cli-standalone-and-compose` — `lotan watcher` CLI (standalone SQLite, runner daemon, operator verbs) and self-hosted compose bundle
- **Owner:** `mid-engineer`
- **Depends on:** `proto-watch-jobs`, `hubstore-v15-incidents`, `watcher-plugins-core`, `watcher-config-schema`
- **Files:** `internal/cli/dispatch.go`, `internal/cli/watcher_cmd.go`, `internal/cli/watcher_cmd_test.go`, `internal/watcher/standalone.go`, `internal/watcher/runner_client.go`, `cmd/lotan/Dockerfile.watcher-runner`, `deploy/docker-compose.watcher.yml`, `deploy/watcher.example.toml`, `docs/watcher-self-hosted.md`
- **Scope:** Add `lotan watcher run|runner|status|incidents|show|checks|runners|trigger|approve|reject` (`lotan.watcher.*/v1` JSON, exit `0`/`1`/`2`). Implement `StandaloneEngine` (no-server local SQLite reusing migration `v15`) and gRPC `RunnerClient` (`mode = "watcher-runner"`, reconnect, heartbeat, local `secret_ref` resolution). Add distroless `Dockerfile.watcher-runner`, `deploy/docker-compose.watcher.yml` (`standalone` + `hub` profiles), `deploy/watcher.example.toml`, and `docs/watcher-self-hosted.md`.
- **Acceptance:** CLI unit tests verify standalone `--once --json`, local approve/reject, runner reconnect + `WatchJob` execution against fake hub, and `yamllint` passes on compose YAML.

### 9. `hubui-incidents-and-approvals` — Hub Web UI Incidents tab and `incident-remediate` approval cards
- **Owner:** `ux-designer`
- **Depends on:** `hub-incidents-http-api`
- **Files:** `internal/hubui/web/src/types.ts`, `internal/hubui/web/src/api.ts`, `internal/hubui/web/src/hub.ts`, `internal/hubui/web/src/screens/RepoPage.tsx`, `internal/hubui/web/src/screens/Incidents.tsx`, `internal/hubui/web/src/components/`, `internal/hubui/web/test/incidents.test.tsx`, `internal/hubui/web/e2e/incidents.spec.ts`
- **Scope:** Add `Incidents` tab to `RepoPage` with live check health strip, filterable incident list, timeline drawer, resolve/suppress/run-check actions, SSE `incidents` refresh, and `incident-remediate` card rendering alongside pending PR/deploy approvals. Annotate tests with `// @spec-ref:` for `lotan/web`.
- **Acceptance:** `mise run hubui:build`, `mise run hubui:test`, and `mise run hubui:verify` (Playwright + axe-core WCAG 2.2 AA, dark+light, desktop+mobile, zero console errors) pass.

### 10. `skill-alerts-watcher-guidance` — Update `lotan-supervisor-alerts` skill for incident-watcher Tier 0/1/2 workflow
- **Owner:** `mid-engineer`
- **Depends on:** `watcher-cli-standalone-and-compose`
- **Files:** `.lotan/skills/lotan-supervisor-alerts.md`, `.lotan/skills/lotan-supervisor-alerts/evals/evals.json`
- **Scope:** Update `lotan-supervisor-alerts` to inspect hub incidents via `lotan watcher incidents|show|checks`, honor approval-gated Tier 1 cards, and escalate rejected/circuit-open incidents to deduplicated Tier 2 beads. Run `mise run go:skills:lint` AND mandatory `lotan skill eval prepare --affected origin/main`, `run --approve-model-run --parallel 4 --max-cost-usd 25`, `score --plan <dir> --json` per `AGENTS.md`.
- **Acceptance:** `mise run go:skills:lint` and `lotan skill eval score --json` pass (0 invalid, 0 missing; score report attached to PR/bead).

### 11. `integration-tests-and-manifests` — `IT-HUB-25`, `IT-SUP-15`, `IT-HUB-09`/`IT-LIVE-04` updates, and sealed `itaudit` manifest
- **Owner:** `mid-engineer`
- **Depends on:** `hub-incidents-http-api`, `watcher-cli-standalone-and-compose`, `hubui-incidents-and-approvals`
- **Files:** `internal/itest/seam_hub_watcher_test.go`, `internal/itest/seam_supervisor_watcher_test.go`, `internal/itest/seam_hub_test.go`, `internal/itest/live/seam_postgres_live_test.go`, `internal/itaudit/manifests.go`
- **Scope:** Implement `IT-HUB-25`, `IT-SUP-15`, extend `IT-HUB-09` (`AlertsFlow` → `DefectsFlow` subscriber) and `IT-LIVE-04` (Postgres migration `v15`), and seal all 8 new routes + `watcher` command in `internal/itaudit/manifests.go`.
- **Acceptance:** `mise run go:test:it`, `mise run go:it:audit` (0 errors, ≤ 50 Tier-1 scenarios), `lotan spec check` (100% SpecRefs coverage, 0 waivers), and `mise run go:lint` pass.

---

## Part 2: `tehomio/tevel` (Companion Epic — Phased Homelab Rollout)

Cross-repo prerequisite: `tehomio/lotan` release containing Part 1 published with `lotan-server` and `lotan-watcher-runner` images mirrored to the internal registry. Live Terraform/Ansible/Flux apply tasks are marked `post-merge`.

### Phase 1: Read-Only Patrol, Forensic Triage, Blind-Spot Alerting & Discord Reporting

### T1. `tevel-p1-qbittorrent-journal-logs` — Enable Alloy journal logs on `qbittorrent01`
- **Owner:** `infra-devops-engineer` (or `junior-engineer`)
- **Depends on:** none
- **Files:** `infra/ansible/playbooks/group_vars/qbittorrent/main.yml`, `docs/runbooks/qbittorrent-tunnel-stall.md`
- **Scope:** Set `alloy_enable_journal_logs: true` so `openvpn@client` and `openvpn-watchdog` journal logs ship to Loki; document `{host="qbittorrent01", unit=~"openvpn.*"}` triage query in runbook. Keep VPN recovery strictly on host `openvpn-watchdog` (no automated SSH).

### T2. `tevel-p1-grafana-blindspots` — Close Grafana alerting blind spots for `media`, `zaphon`/Minecraft, and Flux/VSO
- **Owner:** `infra-devops-engineer`
- **Depends on:** none
- **Files:** `infra/layers/50-platform/terraform/grafana/alerting-media.tf`, `infra/layers/50-platform/terraform/grafana/alerting-zaphon.tf`, `infra/layers/50-platform/terraform/grafana/alerting-cluster.tf`, `infra/instances/infra/vault-secrets-operator/values.yaml`
- **Scope:** Add Grafana alert rules over existing `exportarr` Mimir metrics (`up{namespace="media"}`, `*arr` unhealthy/stalled queues), `zaphon`/Minecraft/`mc-backup` health, harden `FluxReconcileFailed` scrape-loss alerting, and enable VSO metrics scraping/alerting where supported (complementing direct K8s CRD checks).

### T3. `tevel-p1-vault-and-vso-roles` — Least-privilege Vault policies & VSO roles for `lotan-watcher-runner` and `lotan-server` notifiers
- **Owner:** `infra-devops-engineer`
- **Depends on:** none
- **Files:** `infra/layers/50-platform/terraform/vault/prod/lotan-watcher-runner.tf`, `infra/layers/50-platform/terraform/vault/prod/lotan-server.tf`, `infra/layers/50-platform/terraform/grafana/service-accounts.tf`
- **Scope:** Provision a dedicated **read-only** Grafana service-account token (separate from admin TF token), Vault policy/VSO role `vso-infra-lotan-watcher-runner` reading only `kv/data/lotan-watcher-runner/*` (`RoleWorker` hub token, `*arr` API keys, read-only Grafana SA token), and grant `vso-infra-lotan-server` read on `kv/data/lotan-server/notifiers` (Discord webhook URL).

### T4. `tevel-p1-watcher-runner-chart` — Flux Helm chart, read-only RBAC, and narrow NetworkPolicies for `lotan-watcher-runner`
- **Owner:** `infra-devops-engineer`
- **Depends on:** `tevel-p1-vault-and-vso-roles`
- **Files:** `infra/layers/50-platform/lotan-watcher-runner/`, `infra/layers/50-platform/kustomization.yaml`, `infra/catalog/services/lotan-watcher-runner.yaml`, `infra/instances/observability/network-policies/`, `infra/layers/60-apps/prowlarr/`, `infra/layers/60-apps/sonarr/`, `infra/layers/60-apps/radarr/`, `infra/instances/asherah/network-policies/`
- **Scope:** Create distroless non-root `lotan-watcher-runner` Helm chart in `infra` with read-only `ClusterRole` (`agent-probe-read` scope, zero `secrets`), VSO `VaultStaticSecret`s, strict default-deny egress (`dns:53`, `lotan-server.infra:7420`, K8s API `:6443`, `observability` Mimir/Loki/Grafana, `media` `*arr`, `asherah` `prod-zaphon:8080`), and matching target-side ingress NetworkPolicy client entries.

### T5. `tevel-p1-lotan-server-readonly-config` — Phase 1 read-only patrol checks, `[tevel-maint:]` silence provider, quiet hours, and Discord notifier on `lotan-server`
- **Owner:** `infra-devops-engineer`
- **Depends on:** `tevel-p1-vault-and-vso-roles`, `tevel-p1-watcher-runner-chart`
- **Files:** `infra/layers/50-platform/lotan-server/chart/templates/configmap-supervisor.yaml`, `infra/layers/50-platform/lotan-server/chart/templates/vault-secrets.yaml`, `infra/layers/50-platform/lotan-server/chart/values.yaml`, `infra/layers/50-platform/lotan-server/helmrelease.yaml`, `docs/runbooks/media-arr-health.md`, `tests/python/infra/test_lotan_server_chart.py`
- **Scope:** Render `[notifiers.discord_ops]`, `[watcher]`, `[watcher.quiet_hours]` (`23:00–07:00 America/Los_Angeles`), `[watcher.providers.*]`, and Phase 1 read-only checks (`k8s_flux_vso_health`, `prowlarr_health`, `sonarr_radarr_queue`, `qbittorrent_tunnel`) with zero Tier 1 remediations enabled. Assert `networkpolicy-egress.yaml` remains unchanged.

### T6. `tevel-p1-rollout` — `[post-merge]` Apply Phase 1 Vault/Grafana/Ansible/Flux rollout and verify read-only patrol
- **Owner:** `infra-devops-engineer`
- **Labels:** `post-merge`, `deploy`
- **Depends on:** `tevel-p1-qbittorrent-journal-logs`, `tevel-p1-grafana-blindspots`, `tevel-p1-lotan-server-readonly-config`
- **Scope:** Post-merge live apply of `vault/prod` and `grafana` Terraform, mint repo-scoped `RoleWorker` token for `lotan-watcher-runner`, run `qbittorrent01` Ansible Alloy playbook, reconcile Flux `lotan-server` + `lotan-watcher-runner`, and verify runner registration, checks, Loki journal logs, `[tevel-maint:]` suppression, and Discord notifications.

### Phase 2: Approval-Gated Tier 1 Remediation Playbooks

### T7. `tevel-p2-tier1-playbooks` — Enable approval-gated Tier 1 playbooks for Prowlarr sync and clean `*arr` ManualImport
- **Owner:** `infra-devops-engineer`
- **Depends on:** `tevel-p1-rollout`
- **Files:** `infra/layers/50-platform/lotan-server/helmrelease.yaml`, `infra/layers/50-platform/lotan-server/chart/templates/configmap-supervisor.yaml`, `docs/runbooks/media-arr-health.md`, `tests/python/infra/test_lotan_server_chart.py`
- **Scope:** Configure `[watcher.remediations.prowlarr_force_sync]` and `[watcher.remediations.arr_manual_import]` with explicit `require_approval = true`, strict `allowed_params`, cooldown/backoff, and circuit breakers.

### T8. `tevel-p2-rollout` — `[post-merge]` Reconcile Phase 2 playbooks and verify approval-gated remediation flow
- **Owner:** `infra-devops-engineer`
- **Labels:** `post-merge`, `deploy`
- **Depends on:** `tevel-p2-tier1-playbooks`
- **Scope:** Reconcile Flux `lotan-server` HelmRelease and verify an end-to-end `incident-remediate` approval card in Hub UI + Discord (both approve → `PreCheck`/`Execute`/`PostVerify` and reject → Tier 2 escalation).

### Phase 3: Unified Reactive Grafana Webhook Ingest

### T9. `tevel-p3-grafana-webhook-unification` — Route Grafana Unified Alerting webhook to `lotan-server` and unify reactive ingest
- **Owner:** `infra-devops-engineer`
- **Depends on:** `tevel-p2-rollout`
- **Files:** `infra/layers/50-platform/terraform/grafana/notifications.tf`, `infra/layers/50-platform/terraform/vault/prod/lotan-server.tf`, `infra/layers/50-platform/lotan-server/helmrelease.yaml`, `infra/layers/50-platform/lotan-server/chart/templates/vault-secrets.yaml`, `infra/layers/50-platform/lotan-server/chart/templates/networkpolicy.yaml`
- **Scope:** Add Grafana webhook contact point targeting `POST /api/v1/alerts/webhook/grafana` with per-source Vault Bearer secret, permit narrow ingress from `observability/grafana` on `:7420`, enable `[alerts.webhooks.grafana]`, and retire redundant Discord MCP polling for Grafana-origin alerts (keeping Discord ingest only for non-Grafana sources).

### T10. `tevel-p3-rollout` — `[post-merge]` Apply Phase 3 Grafana webhook Terraform and verify unified incident timeline
- **Owner:** `infra-devops-engineer`
- **Labels:** `post-merge`, `deploy`
- **Depends on:** `tevel-p3-grafana-webhook-unification`
- **Scope:** Post-merge Terraform apply + Flux reconcile; fire a synthetic Grafana test alert and verify single `hub_incidents` row, quiet-hours handling, Discord notification, and clean resolution with zero duplicate beads.
