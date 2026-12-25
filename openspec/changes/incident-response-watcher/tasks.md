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
- **Files:** `internal/hubstore/migrations.go`, `internal/hubstore/store.go`, `internal/hubstore/store_test.go`, `internal/hubstore/incidents_store.go`, `internal/hubstore/incidents_store_test.go`
- **Scope:** Add dialect-neutral migration `v15` (`hub_incidents` including `parent_incident_id`, `postmortem_bead_id`, `resolved_count`, and `source_kind = 'self'`; `hub_incident_events` including `'correlated'`, `'change_correlated'`, `'postmortem_requested'`; `hub_incident_checks`; `hub_incident_actions`; `hub_notification_log` including `'postmortem_due'`), `IncidentStore` CRUD, fingerprint upsert/reopen, parent/child blast-radius linkage, resolution-count window queries, action window/cooldown/circuit queries, notification dedup/quiet-hours hold-and-flush queue, `PruneIncidents` retention, `DeleteRepo` transactional cleanup, and Postgres table drop-list update in `internal/hubstore/store_test.go`. (If timestamped `YYYYMMDDNN` migration loader is already on `main`, register as `migration_<YYYYMMDDNN>_incidents.go`.)
- **Acceptance:** Unit tests verify SQLite migration, idempotent upsert/reopen, parent/child grouping, recurrence queries, circuit/window queries, quiet-hours hold/flush, `PruneIncidents`, and `DeleteRepo` cleanup.

### 3. `watcher-plugins-core` — Neutral watcher plugin interfaces, built-ins, external protocol, and parameter allowlist
- **Owner:** `senior-engineer`
- **Depends on:** none
- **Files:** `internal/watcher/`, `internal/watcher/builtin/`, `internal/watcher/extplugin/`
- **Scope:** Implement `ProbePlugin`, `LogQueryPlugin`, `MetricQueryPlugin`, `SilencePlugin`, `ChangeProvider`, `RemediationPlugin`, `NotifierPlugin`, typed `ParamSchema` allowlist validator (rejecting shell metacharacters), symlink-friendly `SecretResolver`, redaction + `<untrusted-flow-data>` framing, compiled-in providers (`http` including `arr_command` & `arr_manual_import`, `promql` including capacity-runway queries, `loki`, `alertmanager`, pure-Go `k8s` REST for probes/logs/Flux+VSO recent-change transitions, `discord`/`slack`/`webhook` notifiers with SSRF `DialContext` guard), and `external-http` + runner-only `external-exec`/`external-mcp` adapters (including `change_query`).
- **Acceptance:** Unit tests cover every built-in plugin against `httptest` fakes, `k8s` `ChangeProvider`, `external-http`/`external-exec` (zero shell, scrubbed env, 64 KiB cap), SSRF blocking of private/loopback/link-local IPs, secret redaction, and fail-closed `ParamSchema` validation.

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
- **Scope:** Extend `SupervisorConfig` with `[watcher]`, `[watcher.self_monitor]`, `[watcher.postmortem]`, `[watcher.topology]`, `[watcher.quiet_hours]`, `[watcher.providers.*]`, `[watcher.checks.*]`, `[watcher.remediations.*]`, and `[notifiers.*]`. Update `validateAlertsFlow` (`supervisor_config.go`) so `[flows.alerts] enabled = true` succeeds when `[watcher] enabled = true` even with zero `[alerts.sources.*]`/`[alerts.webhooks.*]`. Default `require_approval = true` on Tier 1 playbooks. Reject unknown keys, cyclic `[watcher.topology]` `depends_on` graphs, invalid durations/timezones/regexes, conflicting `*_file`/`*_env`, and server-side `external-exec`/`external-mcp` plugins with `exit 2`. Keep `internal/config/enterprise.go` `committableKeys` unchanged.
- **Acceptance:** Unit tests verify TOML decoding, watcher-only `[flows.alerts]` validity, acyclic topology validation, defaults (`require_approval = true`), symlink secret reading, and fail-closed validation.

### 6. `hub-watcher-dispatch-and-coordinator` — Hub WatchDispatcher, AlertsFlow/DefectsFlow subscriber refactor, Tier 0/1/2 + SRE intelligence engine, and NotifierHub
- **Owner:** `senior-engineer`
- **Depends on:** `proto-watch-jobs`, `hubstore-v15-incidents`, `watcher-plugins-core`, `incident-telemetry`, `watcher-config-schema`
- **Files:** `internal/hubserver/service.go`, `internal/hubserver/registry.go`, `internal/supervisorflows/alerts.go`, `internal/hubsupervisor/host.go`, `internal/hubsupervisor/defects_host.go`, `internal/hubsupervisor/watcher_dispatch.go`, `internal/hubsupervisor/watcher_coordinator.go`, `internal/hubsupervisor/notifier_hub.go`, `internal/hubsupervisor/watcher_test.go`
- **Scope:** Wire `mode = "watcher-runner"` and `watch_capabilities` into `Service.Register`/`Connect` (never enrolling `watcher-runner` in `hubdispatch`). Implement `WatchDispatcher` (tag/plugin/repo matching, deadlines, abort, off-loop queue). Refactor `Host.IngestAlertWebhook` so `AlertsFlow` always persists `hub_incidents` and notifies `IncidentSubscriber`s; convert `defects_host.go` into an `IncidentSubscriber`. Extend `Host.QueueApprovalDecided` and `Host.ApprovalDecided` (`host.go`) to route `"incident-remediate"` decisions (both approved and rejected) to `WatcherCoordinator`. Implement `WatcherCoordinator`: patrol scheduling, `SilencePlugin`, blast-radius correlation (`parent_incident_id` + retroactive adoption within `storm_window` suppressing child cards/beads/alerts), automatic Tier 0 recent-change correlation (`ChangeProvider` `WatchJob` + hub-native deploy/PR history), Tier 1 approval-gated flow creating `hub_approvals` kind `"incident-remediate"`, backoff/window/circuit-breaker, Tier 2 deduped bead escalation, `[watcher.postmortem]` toil-reduction bead/wake trigger on resolved `sev1` or `>= N` recurrences, and `[watcher.self_monitor]` runner-offline (`sev1`) / stale-check (`sev2`) self-incidents. Implement `NotifierHub` (quiet-hours hold/flush, dedup, routing for incidents, pending approvals, `postmortem_due`, and `needs_decision` escalations).
- **Acceptance:** Unit tests cover `WatchJob` dispatch/timeout/restart reconciliation, `DefectsFlow` subscription without duplicate beads, blast-radius storm grouping, recent-change correlation, postmortem toil-reduction filing, runner-offline/stale-check self-incidents, maintenance suppression, quiet-hours hold vs `sev1` bypass, approval-gated & opt-in Tier 1 playbooks, circuit breaker, and `NotifierHub` delivery.

### 7. `hub-incidents-http-api` — Hub HTTP/SSE incident APIs, approval-decide hook, RBAC tiers, and server wiring
- **Owner:** `mid-engineer`
- **Depends on:** `hub-watcher-dispatch-and-coordinator`
- **Files:** `internal/hubserver/http.go`, `internal/hubserver/api.go`, `internal/hubserver/auth.go`, `internal/hubserver/tiers.go`, `internal/hubserver/notify.go`, `internal/hubserver/supervisor_actions.go`, `internal/hubserver/incidents.go`, `internal/hubserver/incidents_test.go`, `internal/hubcmd/hubcmd.go`, `internal/hubcmd/supervisor_wire.go`, `internal/itaudit/manifests.go`
- **Scope:** Register the 8 incident/watcher HTTP routes, wrap incident writes in `NotifyStore` (`notify.go`) for `ChangeIncidents` SSE, and handle `approvalKindIncidentRemediate` in `handleApprovalDecide` (`RoleAdmin` + OIDC step-up to approve, `RoleOperator` allowed to reject, queuing `Host.QueueApprovalDecided`). Filter `GET /api/v1/watcher/runners` via `allowsRepo(r, ...)` and wire `viewerRoutes`, `operatorRoutes`, `stepUpRoutes`, `humanOnlyRoute`, `supervisorRoute`, `supervisorAdmitted`, and `scopedAdminAdmitted`. Wire daily `PruneIncidents` and `WatcherCoordinator`/`NotifierHub` in `hubcmd/hubcmd.go` and `hubcmd/supervisor_wire.go`. Register initial `unit-only:incident-api-pending-it` entries for the 8 routes in `internal/itaudit/manifests.go` so `mise run go:test` passes standalone prior to Task 11.
- **Acceptance:** Auth-matrix HTTP tests verify role/OIDC-step-up enforcement, repo scoping, approval decide → `WatchJob` dispatch, SSE events, `hub_action_audit` rows, and `mise run go:test` (including `itaudit`) passes standalone.

### 8. `watcher-cli-standalone-and-compose` — `lotan watcher` CLI (standalone SQLite, runner daemon, operator verbs) and self-hosted compose bundle
- **Owner:** `mid-engineer`
- **Depends on:** `hub-incidents-http-api`
- **Files:** `internal/cli/dispatch.go`, `internal/cli/watcher_cmd.go`, `internal/cli/watcher_cmd_test.go`, `internal/watcher/standalone.go`, `internal/watcher/runner_client.go`, `internal/itaudit/manifests.go`, `cmd/lotan/Dockerfile.watcher-runner`, `deploy/docker-compose.watcher.yml`, `deploy/watcher.example.toml`, `docs/watcher-self-hosted.md`
- **Scope:** Add `lotan watcher run|runner|status|incidents|show|checks|runners|trigger|approve|reject` (`lotan.watcher.*/v1` JSON, exit `0`/`1`/`2`). Implement `StandaloneEngine` over local SQLite reusing migration `v15` (tracking local pending approvals in `hub_incident_actions` `status = 'pending_approval'` without seeding `hub_repos`, decided directly by `lotan watcher approve|reject --local <db>`) and gRPC `RunnerClient` (`mode = "watcher-runner"`, reconnect, heartbeat, local `secret_ref` resolution). Register initial `unit-only:watcher-cli-pending-it` entry for `"watcher"` in `internal/itaudit/manifests.go` (ordered after Task 7 to avoid parallel edits to `manifests.go`). Add distroless `Dockerfile.watcher-runner`, `deploy/docker-compose.watcher.yml` (`standalone` + `hub` profiles), `deploy/watcher.example.toml`, and `docs/watcher-self-hosted.md`.
- **Acceptance:** CLI unit tests verify standalone `--once --json`, local approve/reject, runner reconnect + `WatchJob` execution against fake hub, `yamllint` passes on compose YAML, and `mise run go:test` (including `itaudit`) passes standalone.

### 9. `hubui-incidents-and-approvals` — Hub Web UI Incidents tab and `incident-remediate` approval cards
- **Owner:** `ux-designer`
- **Depends on:** `hub-incidents-http-api`
- **Files:** `internal/hubui/web/src/types.ts`, `internal/hubui/web/src/api.ts`, `internal/hubui/web/src/hub.ts`, `internal/hubui/web/src/screens/RepoPage.tsx`, `internal/hubui/web/src/screens/Incidents.tsx`, `internal/hubui/web/src/screens/Supervisors.tsx`, `internal/hubui/web/src/components/`, `internal/hubui/web/test/incidents.test.tsx`, `internal/hubui/web/e2e/incidents.spec.ts`
- **Scope:** Add `Incidents` tab to `RepoPage` with live check health strip, runner-offline alert banner, filterable incident list showing parent/child blast-radius grouping, timeline drawer displaying correlated recent changes and postmortem bead links, resolve/suppress/run-check actions, SSE `incidents` refresh, and `incident-remediate` card rendering in `Supervisors.tsx` (and shared approval components) alongside pending PR/deploy approvals. Annotate tests with `// @spec-ref:` for `lotan/web`.
- **Acceptance:** `mise run hubui:build`, `mise run hubui:test`, and `mise run hubui:verify` (Playwright + axe-core WCAG 2.2 AA, dark+light, desktop+mobile, zero console errors) pass.

### 10. `skill-alerts-watcher-guidance` — Update `lotan-supervisor-alerts` skill for incident-watcher Tier 0/1/2 + postmortem workflow
- **Owner:** `mid-engineer`
- **Depends on:** `watcher-cli-standalone-and-compose`
- **Files:** `.lotan/skills/lotan-supervisor-alerts.md`, `.lotan/skills/lotan-supervisor-alerts/evals/evals.json`
- **Scope:** Update `lotan-supervisor-alerts` to inspect hub incidents (including correlated recent changes and parent/child blast-radius grouping) via `lotan watcher incidents|show|checks`, honor approval-gated Tier 1 cards, escalate rejected/circuit-open incidents to deduplicated Tier 2 beads, and handle `postmortem` wakes by filing/enriching deduplicated toil-reduction beads. Run `mise run go:skills:lint` AND mandatory `lotan skill eval prepare --affected origin/main`, `run --approve-model-run --parallel 4 --max-cost-usd 25`, `score --plan <dir> --json` per `AGENTS.md`.
- **Acceptance:** `mise run go:skills:lint` and `lotan skill eval score --json` pass (0 invalid, 0 missing; score report attached to PR/bead).

### 11. `integration-tests-and-manifests` — `IT-HUB-25`, `IT-SUP-15`, `IT-HUB-09`/`IT-LIVE-04` updates, and sealed `itaudit` manifest
- **Owner:** `mid-engineer`
- **Depends on:** `watcher-cli-standalone-and-compose`, `hubui-incidents-and-approvals`
- **Files:** `internal/itest/seam_hub_watcher_test.go`, `internal/itest/seam_supervisor_watcher_test.go`, `internal/itest/seam_hub_test.go`, `internal/itest/live/seam_postgres_live_test.go`, `internal/itaudit/manifests.go`
- **Scope:** Implement `IT-HUB-25` (including blast-radius grouping, `ChangeProvider` recent-change correlation, postmortem/toil-reduction bead filing, and runner-offline/stale-check self-monitoring), `IT-SUP-15`, extend `IT-HUB-09` (`AlertsFlow` → `DefectsFlow` subscriber) and `IT-LIVE-04` (Postgres migration `v15`), and upgrade the temporary `unit-only:*` entries for all 8 routes and the `watcher` command in `internal/itaudit/manifests.go` to `it:IT-HUB-25` and `it:IT-SUP-15`.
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

### T3. `tevel-p1-vault-and-vso-roles` — Declared Vault secret-registry paths & VSO reader roles for `lotan-watcher-runner` and `lotan-server` notifiers
- **Owner:** `infra-devops-engineer`
- **Depends on:** none
- **Files:** `infra/layers/50-platform/terraform/vault/prod/secret-registry/paths/lotan-watcher-runner.yaml`, `infra/layers/50-platform/terraform/vault/prod/secret-registry/paths/grafana.yaml`, `infra/layers/50-platform/terraform/vault/prod/secret-registry/paths/lotan-server.yaml`, `infra/layers/50-platform/terraform/vault/prod/secret-registry/readers/vault-registry/lotan-watcher-runner.yaml`, `infra/layers/50-platform/terraform/vault/prod/secret-registry/readers/vault-registry/lotan-server.yaml`, `infra/catalog/services/lotan-server.yaml`, `infra/layers/50-platform/terraform/grafana/service-accounts.tf`, `docs/secrets.md`
- **Scope:** Provision a dedicated **read-only** Grafana service-account token (`grafana/watcher-ro-token`, separate from admin TF token). Declare new issuer paths in `secret-registry/paths/*.yaml` (`lotan-watcher-runner/hub-token`, `grafana/watcher-ro-token`, `lotan-server/notifiers` or canonical `discord/webhooks/*`). Add `secret-registry/readers/vault-registry/lotan-watcher-runner.yaml` (generating `vso-infra-lotan-watcher-runner`) reading its hub token, read-only Grafana SA token, and the **existing canonical `*arr` issuer paths** (`prowlarr/api-key`, `sonarr/api-key`, `radarr/api-key`, `bazarr/api-key`). Update `secret-registry/readers/vault-registry/lotan-server.yaml`, `infra/catalog/services/lotan-server.yaml`, and `docs/secrets.md`. Gate on `mise run vault:registry:check` and `terraform validate`/`plan`.

### T4. `tevel-p1-watcher-runner-chart` — Flux Helm chart, read-only RBAC, and narrow NetworkPolicies for `lotan-watcher-runner`
- **Owner:** `infra-devops-engineer`
- **Depends on:** `tevel-p1-vault-and-vso-roles`
- **Files:** `infra/layers/50-platform/lotan-watcher-runner/`, `infra/layers/50-platform/kustomization.yaml`, `infra/catalog/services/lotan-watcher-runner.yaml`, `infra/instances/observability/network-policies/`, `infra/layers/60-apps/prowlarr/`, `infra/layers/60-apps/sonarr/`, `infra/layers/60-apps/radarr/`, `infra/instances/asherah/network-policies/`
- **Scope:** Create distroless non-root `lotan-watcher-runner` Helm chart in `infra` with read-only `ClusterRole` (`agent-probe-read` scope plus explicit `get,list` on `vaultdynamicsecrets` under `secrets.hashicorp.com`; zero `secrets` read, zero `impersonate`, zero writes), VSO `VaultStaticSecret`s reading the declared registry paths, strict default-deny egress (`dns:53`, `lotan-server.infra:7420`, K8s API `:6443`, `observability` Mimir/Loki/Grafana, `media` `*arr`, `asherah` `prod-zaphon:8080`), and matching target-side ingress NetworkPolicy client entries.

### T5. `tevel-p1-lotan-server-readonly-config` — Phase 1 read-only patrol checks, SRE topology/postmortem/self-monitor, `[tevel-maint:]` silence provider, quiet hours, and Discord notifier on `lotan-server`
- **Owner:** `infra-devops-engineer`
- **Depends on:** `tevel-p1-vault-and-vso-roles`, `tevel-p1-watcher-runner-chart`
- **Files:** `infra/layers/50-platform/lotan-server/chart/templates/configmap-supervisor.yaml`, `infra/layers/50-platform/lotan-server/chart/templates/deployment.yaml`, `infra/layers/50-platform/lotan-server/chart/templates/vault-secrets.yaml`, `infra/layers/50-platform/lotan-server/chart/values.yaml`, `infra/layers/50-platform/lotan-server/helmrelease.yaml`, `docs/runbooks/media-arr-health.md`, `tests/python/infra/test_lotan_server_chart.py`
- **Scope:** Update `configmap-supervisor.yaml` guard (allowing `[flows.alerts]` when `[watcher]` is enabled without requiring `[alerts.sources.*]`/`[alerts.webhooks.*]`), render `[notifiers.discord_ops]`, `[watcher]`, `[watcher.self_monitor]`, `[watcher.postmortem]`, `[watcher.topology]` (`prowlarr`/`sonarr`/`radarr` → `postgres`/`vault`/`cluster`), `[watcher.quiet_hours]` (`23:00–07:00 America/Los_Angeles`), `[watcher.providers.*]`, and Phase 1 read-only checks (`k8s_flux_vso_health`, `prowlarr_health`, `sonarr_radarr_queue`, `qbittorrent_tunnel`, and `capacity_runway_disks` PromQL forecast) with zero Tier 1 remediations enabled. Mount notifier VSO secret at `/var/run/lotan-notifiers/` (matching `/var/run/lotan-github` for live symlink rotation without overlapping `/run/lotan` `emptyDir`). Assert `networkpolicy-egress.yaml` remains unchanged.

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
- **Files:** `infra/layers/50-platform/terraform/grafana/notifications.tf`, `infra/layers/50-platform/terraform/vault/prod/secret-registry/paths/lotan-server.yaml`, `infra/layers/50-platform/terraform/vault/prod/secret-registry/readers/vault-registry/lotan-server.yaml`, `infra/catalog/services/lotan-server.yaml`, `docs/secrets.md`, `infra/layers/50-platform/lotan-server/helmrelease.yaml`, `infra/layers/50-platform/lotan-server/chart/templates/vault-secrets.yaml`, `infra/layers/50-platform/lotan-server/chart/templates/networkpolicy.yaml`
- **Scope:** Declare the Phase 3 Grafana webhook Bearer secret in `secret-registry/` (`mise run vault:registry:check`), add Grafana webhook contact point targeting `POST /api/v1/alerts/webhook/grafana`, permit narrow ingress from `observability/grafana` on `:7420`, enable `[alerts.webhooks.grafana]`, and retire redundant Discord MCP polling for Grafana-origin alerts (keeping Discord ingest only for non-Grafana sources).

### T10. `tevel-p3-rollout` — `[post-merge]` Apply Phase 3 Grafana webhook Terraform and verify unified incident timeline
- **Owner:** `infra-devops-engineer`
- **Labels:** `post-merge`, `deploy`
- **Depends on:** `tevel-p3-grafana-webhook-unification`
- **Scope:** Post-merge Terraform apply + Flux reconcile; fire a synthetic Grafana test alert and verify single `hub_incidents` row, quiet-hours handling, Discord notification, and clean resolution with zero duplicate beads.
