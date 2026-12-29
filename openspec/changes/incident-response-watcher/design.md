# Design: Incident Response Watcher (`incident-response-watcher`)

## 1. Architecture & Control-Plane / Data-Plane Split

`lotan-server` operates strictly as the **Incident Control Plane**, while lightweight runners (`lotan watcher runner` pods or watch-capable LAN workers) operate as the **Data Plane**, and `lotan watcher run` provides a single-process **no-server standalone mode** sharing the exact same plugin registry, state machine, and SQLite schema.

```
                         ┌────────────────────────────────────────────────────────────┐
  Grafana / Alertmanager │             lotan-server (Control Plane)                   │
  Webhooks ─────────────►│  [flows.alerts] AlertsFlow + WatcherCoordinator            │
                         │    ├─ IncidentStore (Postgres/SQLite migration v15)        │
  Hub Web UI / CLI ─────►│    ├─ IncidentSubscriber ──► DefectsFlow (no hijack)       │
  (Incidents + Approvals)│    ├─ hub_approvals (kind="incident-remediate")            │
                         │    ├─ NotifierHub (public :443, SSRF-guarded) ──► Discord  │
                         │    └─ WatchDispatcher (over HubService.Connect gRPC)       │
                         └───────────────────────────┬────────────────────────────────┘
                                                     │ Push WatchJob / Recv WatchJobResult
                         ┌───────────────────────────┴────────────────────────────────┐
                         ▼                                                            ▼
     ┌────────────────────────────────────────┐           ┌──────────────────────────────────────┐
     │ lotan-watcher-runner (in-cluster pod)  │           │ LAN Worker / Thin Supervisor         │
     │ - Read-only K8s RBAC (agent-probe-read)│           │ - Agentic Tier 0 forensic diagnosis  │
     │ - Narrow egress: observability, media, │           │ - Tier 2 repo fix beads / PRs        │
     │   asherah, kube-apiserver, lotan-server│           │ - Optional external-exec/MCP plugins │
     │ - Local VSO secret_refs (never on hub) │           └──────────────────────────────────────┘
     │ - Built-in plugins: http, promql,      │
     │   loki, alertmanager, k8s              │
     └────────────────────────────────────────┘
```

### Route Decision & Load-Bearing Assumptions
- **Chosen:** Hub-as-control-plane + push `WatchJob` over `HubService.Connect` + in-place `flows.alerts` extension + server-side public-only `NotifierPlugin`. Rejected alternatives: (a) direct hub probing/remediation (violates `lotan-server`'s zero-RBAC, zero-internal-egress boundary), (b) separate watcher daemon (duplicates OIDC, RBAC, `hub_approvals`, `hub_action_audit`, Hub UI, and Dolt bead integration).
- **Single-leader hub:** `lotan-server` remains `replicas: 1` (`Recreate`); Postgres advisory lock (`internal/hubstore/migrations.go`) serializes migration `v15`, and deterministic idempotency keys make restarts safe.
- **Proto field reservations:** Respects `hub-vault-preflight-seeding` reservations (`ConnectRequest = 12` `vault_probe`, `ConnectResponse = 9` `vault_probe_result`).
- **Runner holds target secrets locally:** Target API keys (`prowlarr`, `sonarr`, `radarr`, read-only Grafana SA token) live only on the runner and are referenced in `WatchJob.spec_json` by logical `secret_ref` name — never persisted on or transmitted through `lotan-server`.

---

## 2. Proto Wire Contract (`proto/lotan/hub/v1/hub.proto`)

Strictly additive changes honoring proto rules (no 64-bit integers, RFC 3339 UTC strings, Go duration strings, zero new RPCs):
- `RegisterRequest`: add `WatchRunnerCapabilities watch_capabilities = 11;` (update `mode` doc to `"standalone"`, `"worker"`, or `"watcher-runner"`).
- `ConnectRequest.body` (`oneof`, keeping `12` reserved for `vault_probe`):
  - `WatchJobAck watch_job_ack = 13;`
  - `WatchJobResult watch_job_result = 14;`
  - `WatchRunnerCapacity watch_runner_capacity = 15;`
- `ConnectResponse.body` (`oneof`, keeping `9` reserved for `vault_probe_result`):
  - `WatchJob dispatch_watch_job = 11;`
  - `AbortWatchJob abort_watch_job = 12;`

```protobuf
message WatchRunnerCapabilities {
  repeated string plugins = 1;       // e.g. "http", "promql", "loki", "alertmanager", "k8s", "ext:tool"
  repeated string tags = 2;          // [a-z0-9._-]+, e.g. "in-cluster", "media", "lan"
  int32 max_concurrent = 3;          // 1..64
  string os = 4;
  string arch = 5;
}

message WatchRunnerCapacity {
  int32 free_slots = 1;
  repeated string active_job_ids = 2;
  WatchRunnerCapabilities capabilities = 3;
  string hold_reason = 4;
}

message WatchJob {
  string job_id = 1;
  uint32 attempt = 2;
  string hub_repo_id = 3;
  string incident_id = 4;
  string kind = 5;                   // "probe"|"log_query"|"metric_query"|"change_query"|"silence_check"|"remediate"
  string plugin = 6;
  string target_name = 7;
  string spec_json = 8;              // allowlisted params + secret_ref names (<= 32 KiB; never raw secrets)
  string timeout = 9;
  string issued_at = 10;
  string deadline_at = 11;
  string approval_id = 12;           // hub_approvals.approval_id when approval-gated
  LeaseVaultToken vault_token = 13;  // optional ephemeral brokered Vault token; never persisted/logged
}

message WatchJobAck {
  string job_id = 1;
  uint32 attempt = 2;
  bool accepted = 3;
  string reason = 4;
}

message WatchJobResult {
  string job_id = 1;
  uint32 attempt = 2;
  string status = 3;                 // "ok"|"degraded"|"failing"|"suppressed"|"error"|"timeout"|"refused"
  string severity = 4;               // "info"|"sev3"|"sev2"|"sev1"
  string summary = 5;                // <= 512 bytes, scrubbed
  string fingerprint_hint = 6;
  string evidence_json = 7;          // <= 64 KiB, scrubbed
  int32 duration_ms = 8;
  string completed_at = 9;
  string error = 10;
  bool truncated = 11;
  bool pre_check_passed = 12;
  bool post_verify_passed = 13;
  bool silenced = 14;
  string silence_reason = 15;
}

message AbortWatchJob {
  string job_id = 1;
  uint32 attempt = 2;
  string reason = 3;
}
```

### Registration & Stream Auth (`internal/hubserver/service.go`)
- `mode == "watcher-runner"` authenticates with a standard `RoleWorker` token (`hub_tokens.role = 'worker'`), enforces `authorizeRepo(ctx, req.GetRepoName())` fail-closed, does **not** require `RepoTrackerInfo`, and is **never** enrolled in `hubdispatch.Dispatcher` (zero bead leases dispatched to it).
- `mode == "worker"` with non-nil `watch_capabilities` attaches to both `hubdispatch.Dispatcher` and `WatchDispatcher`.
- Incoming `WatchJobAck`, `WatchJobResult`, and `WatchRunnerCapacity` frames drain on a dedicated off-loop queue (matching `attachDispatch`) so watch processing never blocks heartbeats.

---

## 3. Durable Hubstore Schema (Migration `v15`)

Appended in `internal/hubstore/migrations.go` (if `supervisor-vault-and-ops-autonomy`'s `YYYYMMDDNN` migration loader lands first, register as `internal/hubstore/migration_<YYYYMMDDNN>_incidents.go` with identical DDL). Dialect-neutral across SQLite and Postgres; zero foreign keys to `hub_repos` so standalone `lotan watcher run` reuses the exact schema without seeding `hub_repos`, while `sqlStore.DeleteRepo` deletes all 5 tables by `hub_repo_id` inside its transaction.

```sql
CREATE TABLE hub_incidents (
  incident_id          TEXT PRIMARY KEY,
  hub_repo_id          TEXT NOT NULL,
  fingerprint          TEXT NOT NULL,
  parent_incident_id   TEXT NOT NULL DEFAULT '',
  source               TEXT NOT NULL,
  source_kind          TEXT NOT NULL CHECK (source_kind IN ('probe','webhook','poll','manual','self')),
  service              TEXT NOT NULL DEFAULT '',
  check_name           TEXT NOT NULL DEFAULT '',
  severity             TEXT NOT NULL CHECK (severity IN ('sev1','sev2','sev3','info')),
  status               TEXT NOT NULL CHECK (status IN ('open','triaging','awaiting_approval','remediating','resolved','suppressed','escalated')),
  title                TEXT NOT NULL,
  summary              TEXT NOT NULL DEFAULT '',
  diagnosis            TEXT NOT NULL DEFAULT '',
  runbook_ref          TEXT NOT NULL DEFAULT '',
  bead_id              TEXT NOT NULL DEFAULT '',
  postmortem_bead_id   TEXT NOT NULL DEFAULT '',
  approval_id          TEXT NOT NULL DEFAULT '',
  escalation_key       TEXT NOT NULL DEFAULT '',
  occurrence_count     INTEGER NOT NULL DEFAULT 1,
  resolved_count       INTEGER NOT NULL DEFAULT 0,
  remediation_attempts INTEGER NOT NULL DEFAULT 0,
  circuit_open_until   TEXT,
  suppressed_by        TEXT NOT NULL DEFAULT '',
  first_seen_at        TEXT NOT NULL,
  last_seen_at         TEXT NOT NULL,
  resolved_at          TEXT,
  updated_at           TEXT NOT NULL,
  evidence_json        TEXT NOT NULL DEFAULT '{}',
  UNIQUE (hub_repo_id, fingerprint)
);
CREATE INDEX idx_hub_incidents_repo_status ON hub_incidents (hub_repo_id, status, last_seen_at DESC);
CREATE INDEX idx_hub_incidents_parent ON hub_incidents (parent_incident_id) WHERE parent_incident_id <> '';
CREATE INDEX idx_hub_incidents_seen ON hub_incidents (last_seen_at);

CREATE TABLE hub_incident_events (
  event_id    TEXT PRIMARY KEY,
  incident_id TEXT NOT NULL REFERENCES hub_incidents(incident_id) ON DELETE CASCADE,
  hub_repo_id TEXT NOT NULL,
  kind        TEXT NOT NULL CHECK (kind IN (
                'detected','recurred','suppressed','correlated','change_correlated','triaged',
                'approval_requested','approval_decided',
                'remediation_dispatched','remediation_succeeded','remediation_failed',
                'circuit_tripped','escalated','bead_linked','postmortem_requested',
                'resolved','reopened','comment'
              )),
  actor       TEXT NOT NULL DEFAULT '',
  summary     TEXT NOT NULL DEFAULT '',
  detail_json TEXT NOT NULL DEFAULT '{}',
  occurred_at TEXT NOT NULL
);
CREATE INDEX idx_hub_incident_events_incident ON hub_incident_events (incident_id, occurred_at DESC);
CREATE INDEX idx_hub_incident_events_repo_time ON hub_incident_events (hub_repo_id, occurred_at DESC);

CREATE TABLE hub_incident_checks (
  check_run_id         TEXT PRIMARY KEY,
  hub_repo_id          TEXT NOT NULL,
  check_name           TEXT NOT NULL,
  plugin               TEXT NOT NULL,
  runner_client_id     TEXT NOT NULL DEFAULT '',
  status               TEXT NOT NULL CHECK (status IN ('ok','degraded','failing','suppressed','error','timeout')),
  severity             TEXT NOT NULL DEFAULT 'info' CHECK (severity IN ('sev1','sev2','sev3','info')),
  consecutive_failures INTEGER NOT NULL DEFAULT 0,
  suppressed_by        TEXT NOT NULL DEFAULT '',
  incident_id          TEXT NOT NULL DEFAULT '',
  duration_ms          INTEGER NOT NULL DEFAULT 0,
  summary              TEXT NOT NULL DEFAULT '',
  evidence_json        TEXT NOT NULL DEFAULT '{}',
  checked_at           TEXT NOT NULL
);
CREATE INDEX idx_hub_incident_checks_repo_name ON hub_incident_checks (hub_repo_id, check_name, checked_at DESC);
CREATE INDEX idx_hub_incident_checks_time ON hub_incident_checks (checked_at);

CREATE TABLE hub_incident_actions (
  action_id        TEXT PRIMARY KEY,
  incident_id      TEXT NOT NULL REFERENCES hub_incidents(incident_id) ON DELETE CASCADE,
  hub_repo_id      TEXT NOT NULL,
  playbook         TEXT NOT NULL,
  plugin           TEXT NOT NULL,
  target_ref       TEXT NOT NULL DEFAULT '',
  tier             INTEGER NOT NULL CHECK (tier IN (0, 1, 2)),
  status           TEXT NOT NULL CHECK (status IN (
                     'pending_approval','approved','rejected','dispatched',
                     'succeeded','failed','suppressed','cooldown_blocked',
                     'circuit_open','aborted'
                   )),
  approval_id      TEXT NOT NULL DEFAULT '',
  job_id           TEXT NOT NULL DEFAULT '',
  runner_client_id TEXT NOT NULL DEFAULT '',
  pre_check_ok     INTEGER,
  post_verify_ok   INTEGER,
  actor            TEXT NOT NULL DEFAULT '',
  error_message    TEXT NOT NULL DEFAULT '',
  params_json      TEXT NOT NULL DEFAULT '{}',
  result_json      TEXT NOT NULL DEFAULT '{}',
  started_at       TEXT NOT NULL,
  completed_at     TEXT
);
CREATE INDEX idx_hub_incident_actions_incident ON hub_incident_actions (incident_id, started_at DESC);
CREATE INDEX idx_hub_incident_actions_playbook ON hub_incident_actions (hub_repo_id, playbook, target_ref, started_at DESC);
CREATE INDEX idx_hub_incident_actions_approval ON hub_incident_actions (approval_id) WHERE approval_id <> '';

CREATE TABLE hub_notification_log (
  notification_id TEXT PRIMARY KEY,
  hub_repo_id     TEXT NOT NULL DEFAULT '',
  notifier        TEXT NOT NULL,
  event_kind      TEXT NOT NULL CHECK (event_kind IN (
                    'incident_opened','incident_resolved','incident_escalated',
                    'approval_pending','escalation_needs_decision','postmortem_due','digest'
                  )),
  dedup_key       TEXT NOT NULL,
  severity        TEXT NOT NULL CHECK (severity IN ('sev1','sev2','sev3','info')),
  status          TEXT NOT NULL CHECK (status IN ('pending','held_quiet','sent','failed','suppressed')),
  attempts        INTEGER NOT NULL DEFAULT 0,
  last_error      TEXT NOT NULL DEFAULT '',
  payload_json    TEXT NOT NULL DEFAULT '{}',
  hold_until      TEXT,
  created_at      TEXT NOT NULL,
  sent_at         TEXT
);
CREATE INDEX idx_hub_notification_log_dedup ON hub_notification_log (notifier, dedup_key, created_at DESC);
CREATE INDEX idx_hub_notification_log_queue ON hub_notification_log (status, hold_until, created_at);
CREATE INDEX idx_hub_notification_log_repo ON hub_notification_log (hub_repo_id, created_at DESC);
```

### `AlertsFlow` / `DefectsFlow` Refactor & Restart Idempotency
- **Unified ingest (`internal/hubsupervisor/host.go`, `defects_host.go`):** Remove the `h.defectsManaged()` hijack in `Host.IngestAlertWebhook`. `AlertsFlow` always persists the canonical `hub_incidents` row, appends `hub_incident_events`, evaluates silences/remediations/notifications, and invokes registered `IncidentSubscriber` hooks. `HubDefectsAdapter` subscribes to `IncidentSubscriber` to drive `DefectsFlow.IngestEvent` and `AdoptAlertBead` without duplicating beads or bypassing incident tracking.
- **Idempotency across restarts:**
  - `UpsertIncident` keys on `UNIQUE (hub_repo_id, fingerprint)` — reopening a `resolved` incident increments `occurrence_count`, resets `status = 'open'`, and logs a `'reopened'` event.
  - Pending Tier 1 approval cards on `lotan-server` use deterministic `hub_approvals.target_ref = "<incident_id>:<playbook>:<attempt>"`, checked before insert so restarts never open duplicate approval cards.
  - **Standalone no-server approval storage (`lotan watcher run`):** Because `hub_approvals` enforces a foreign key to `hub_repos` under `PRAGMA foreign_keys = 1`, `StandaloneEngine` tracks local pending approvals solely via `hub_incident_actions` (`status = 'pending_approval'`, zero FK to `hub_repos`), and `lotan watcher approve|reject --local <db>` decides those action rows directly without seeding `hub_repos`.
  - Any `hub_incident_actions` row left `dispatched` past `deadline_at` on startup reconciles to `aborted` without blind retry.
  - `held_quiet` notification rows survive restart and flush automatically once `now >= hold_until`.
- **Daily pruning (`Store.PruneIncidents`):** Resolved/suppressed incidents after `90d`, check runs after `14d` (keeping latest row per `(hub_repo_id, check_name)` so failure streaks survive), and terminal notifications after `30d`.

---

## 4. Neutral Plugin Architecture & External Plugin Protocol

### Package Layout
- `internal/watcher/`: neutral Go plugin interfaces (`ProbePlugin`, `LogQueryPlugin`, `MetricQueryPlugin`, `SilencePlugin`, `ChangeProvider`, `RemediationPlugin`, `NotifierPlugin`), registry, typed `ParamSchema` validator, symlink-friendly `SecretResolver`, redaction/taint framing, Tier 0/1/2 state machine, blast-radius correlation, quiet-hours engine, `StandaloneEngine`, and `RunnerClient`.
- `internal/watcher/builtin/`: compiled-in zero-dependency Go providers:
  - `http`: HTTP/JSON probes + allowlisted Tier 1 actions (`arr_command` e.g. Prowlarr `ApplicationIndexerSync` with `forceSync: true`, and `arr_manual_import` with strict `rejections == []` `PreCheck` and queue-clearance `PostVerify`).
  - `promql`: Prometheus/Mimir instant query (`MetricQueryPlugin` + threshold `ProbePlugin`, supporting both health thresholds and `predict_linear` capacity-runway forecasting).
  - `loki`: Loki `/loki/api/v1/query_range` (`LogQueryPlugin`, bounded line/byte limits).
  - `alertmanager`: Alertmanager/Grafana `/api/v2/silences` (`SilencePlugin`, matching comment tag prefix e.g. `[tevel-maint:`).
  - `k8s`: pure-Go Kubernetes REST client over in-cluster SA token or kubeconfig (`ProbePlugin`, pod `LogQueryPlugin`, and `ChangeProvider` inspecting Pods/CrashLoopBackOff/OOMKills, Flux `Kustomization`/`HelmRelease` status & `lastAppliedRevision` transitions, and VSO `VaultStaticSecret`/`VaultDynamicSecret` sync status & rotation timestamps — zero `kubectl` exec).
  - `notifier`: `discord`, `slack`, and generic `webhook` (optional HMAC-SHA256 header) with custom `DialContext` SSRF guard refusing RFC1918, loopback, link-local (`169.254.0.0/16`, `fe80::/10`), CGNAT (`100.64.0.0/10`), and multicast IPs on `lotan-server`.
- `internal/watcher/extplugin/`:
  - `external-http`: generic HTTP/JSON-RPC adapter (`POST <endpoint>/v1/lotan-watcher/<capability>` where `capability` includes `probe|log_query|metric_query|change_query|silence|remediate_precheck|remediate_execute|remediate_postverify|notify`, schema `lotan.watcher.plugin.req/v1` ≤ 32 KiB → `lotan.watcher.plugin.resp/v1` ≤ 64 KiB, `DisallowUnknownFields`, Bearer auth via `secret_file`/`secret_env`).
  - `external-exec` and `external-mcp`: **runner/worker-only** (hub startup exits `2` if configured on `lotan-server`). `external-exec` invokes a static absolute binary path directly via `exec.CommandContext` (zero shell, scrubbed env + explicit `env_allow`, stdin JSON → stdout JSON ≤ 64 KiB); `external-mcp` invokes an allowlisted MCP tool on the runner/worker and scrubs/frames output.
- `internal/hubsupervisor/watcher_dispatch.go`, `watcher_coordinator.go`, `notifier_hub.go`: hub-side job routing, patrol scheduler, blast-radius & change correlation, approval-gated remediation coordinator, postmortem/toil loop, runner/check self-monitor, and outbound notification hub.

### SRE Intelligence & Storm / Toil Controls
- **Blast-radius correlation (`[watcher.topology]`):** Optional declarative `services.<name>.depends_on = [...]` graph (validated acyclic at startup). When a child service fails while a transitive dependency already has an active root incident (or when a root fails within `storm_window` after child incidents opened), child incidents link via `parent_incident_id`, log `'correlated'`, and suppress duplicate Tier 1 approval cards, Tier 2 beads, and outbound notifications while the root incident remains open. When the root resolves, linked children re-evaluate on the next check cycle.
- **Automatic recent-change correlation (`ChangeProvider` + hub-native history):** When any root incident opens, `WatcherCoordinator` gathers recent changes within `change_lookback` (default `60m`) from both hub-native sources (`hub_action_audit` deploy/merge events, `hub_deploy_soaks`, recent `hubforge` merged PRs — zero new hub egress) and any configured runner `ChangeProvider`s (e.g., `k8s` Flux `lastAppliedRevision` / VSO `lastRotation` timestamps, or external ArgoCD/Terraform/feature-flag plugins). The bounded, scrubbed change list is persisted under `evidence_json.recent_changes` with a `'change_correlated'` event and included in notifications, approval cards, and Tier 0 wakes.
- **Post-incident learning & toil elimination (`[watcher.postmortem]`):** When a root incident transitions to `resolved` (incrementing `resolved_count`) and either its severity matches `on_severities` (default `["sev1"]`) or its resolutions/remediations within `recurrence_window` (default `336h` / 14d) reach `recurrence_threshold` (default `3`), `WatcherCoordinator` compiles a structured postmortem summary (first/last seen, MTTR, root cause, correlated recent changes, Tier 1 actions, blast radius), files or updates **one deduplicated preventative engineering bead** (`postmortem_bead_id`), logs `'postmortem_requested'`, emits a thin-supervisor postmortem wake, and sends a `postmortem_due` notification.
- **Meta-monitoring (`[watcher.self_monitor]`):** `lotan-server` monitors its own data plane with zero external dependencies: if zero runners matching an enabled check's `runner_tags` are connected for `runner_offline_after` (default `5m`), `WatcherCoordinator` opens a `source_kind = "self"` `sev1` incident and pages immediately (bypassing quiet hours); if an enabled check has no results for `check_stale_multiplier * interval` (default `3`), it opens a `source_kind = "self"` `sev2` incident. Both auto-resolve once matching runners reconnect and checks resume.

### Three-Tier Autonomy & Anti-Thrash Controls
1. **Tier 0 (Observe & Diagnose):** Patrol checks run on runner schedules; on reaching `failure_threshold` consecutive failures (not silenced by `SilencePlugin`), hub opens/updates `hub_incidents`, optionally dispatches correlated `LogQueryPlugin` / `MetricQueryPlugin` `WatchJob`s (e.g. Loki logs for `prowlarr` or `qbittorrent01` `openvpn.*`), and wakes thin supervisor for read-only forensic diagnosis when needed.
2. **Tier 1 (Safe Idempotent Remediation — Approval-Gated by Default):**
   - Playbooks are strictly opt-in in trusted `--supervisor-config` and enforce `cooldown`, `backoff_multiplier`, `max_attempts_per_window` over `attempt_window`, and `circuit_breaker_duration`.
   - **Default `require_approval = true`:** When eligible (not silenced, not in cooldown, circuit closed), hub creates a `hub_approvals` card (`kind = "incident-remediate"`, `target_ref = "<incident_id>:<playbook>:<attempt>"`), marks the incident `awaiting_approval`, and pushes an `approval_pending` notification via `NotifierHub` (surfaced alongside pending PRs and deploy approvals in Hub UI, CLI, and Discord).
   - Approving (`RoleAdmin` + OIDC step-up) dispatches `WatchJob(kind="remediate")` with `approval_id`; the runner executes `PreCheck` → `Execute` → `PostVerify` (validating `allowed_params` again locally). Passing `PostVerify` resolves the incident and emits `incident_resolved`.
   - Playbooks with explicit `require_approval = false` in trusted config execute unattended under the same `PreCheck`/`PostVerify`/cooldown/circuit-breaker invariants.
   - Rejecting an approval card, failing `PreCheck`/`PostVerify`, or tripping the circuit breaker escalates immediately to **Tier 2** without retrying.
3. **Tier 2 (Escalate / Deduplicated Bead / PR):** Creates or updates one deduplicated Dolt bead (carrying forensic evidence, `runbook_ref`, and prior Tier 1 action outcomes), emits `incident_escalated` via `NotifierHub`, and lets normal worker/PR/deploy approval flows handle any repo or infrastructure fix.

### Maintenance Windows & Quiet Hours
- Before opening a new patrol incident or dispatching any Tier 1 remediation, the coordinator evaluates the configured `SilencePlugin` (cached short-TTL per tick or queried on the target runner). Matching maintenance silences (`[tevel-maint:...]`) record `hub_incident_checks.status = 'suppressed'`, skip remediations, and suppress outbound alerts.
- During `[watcher.quiet_hours]` (`23:00–07:00 America/Los_Angeles` in `tevel`), Tier 0 checks/diagnosis and Tier 1 evaluation continue normally; non-`sev1` notifications are persisted as `status = 'held_quiet'` with `hold_until` set to window end and flushed as a morning digest, while `sev1` (and any `bypass_severities`) pages immediately.

---

## 5. Configuration Schema (`--supervisor-config` TOML)

All watcher and notifier tables are strictly server/operator-local (`--supervisor-config` or standalone `lotan watcher run --config`); `internal/config/enterprise.go` `committableKeys` MUST NOT include `watcher` or `notifiers`. `validateAlertsFlow` (`internal/hubcmd/supervisor_config.go`) is updated so `[flows.alerts] enabled = true` is satisfied when `[watcher] enabled = true` even if zero `[alerts.sources.*]`/`[alerts.webhooks.*]` are configured. Startup validation fails closed (`exit 2`) on unknown keys, invalid durations/timezones/regexes, conflicting `*_file`/`*_env`, or `external-exec`/`external-mcp` configured on `lotan-server`.

```toml
[flows.alerts]
enabled = true

[notifiers.discord_ops]
enabled = true
plugin = "discord"                              # discord | slack | webhook | external-http
webhook_url_file = "/var/run/lotan-notifiers/discord-ops-url"
events = ["incident_opened", "incident_escalated", "incident_resolved", "approval_pending", "escalation_needs_decision", "digest"]
min_severity = "sev3"
repos = ["tehomio/tevel", "tehomio/lotan"]
repeat_interval = "4h"
timeout = "10s"

[watcher]
enabled = true
default_check_interval = "5m"
job_timeout = "45s"
change_lookback = "60m"
change_providers = ["k8s_cluster"]
incident_retention_days = 90
check_retention_days = 14
notification_retention_days = 30
silence_provider = "grafana_alertmanager"

[watcher.self_monitor]
enabled = true
runner_offline_after = "5m"
check_stale_multiplier = 3

[watcher.postmortem]
enabled = true
on_severities = ["sev1"]
recurrence_threshold = 3
recurrence_window = "336h"                      # 14d
auto_file_bead = true
bead_labels = ["postmortem", "toil-reduction"]

[watcher.topology]
storm_window = "5m"
[watcher.topology.services.prowlarr]
depends_on = ["postgres", "vault", "cluster"]
[watcher.topology.services.sonarr]
depends_on = ["postgres", "prowlarr", "qbittorrent", "cluster"]
[watcher.topology.services.radarr]
depends_on = ["postgres", "prowlarr", "qbittorrent", "cluster"]

[watcher.quiet_hours]
enabled = true
timezone = "America/Los_Angeles"
start = "23:00"
end = "07:00"
bypass_severities = ["sev1"]
morning_digest = true

[watcher.providers.grafana_alertmanager]
plugin = "alertmanager"
runner_tags = ["in-cluster"]
endpoint = "http://grafana.observability.svc.cluster.local:3000/api/alertmanager/grafana/api/v2/silences"
secret_ref = "grafana_sa_token"
tag_prefix = "[tevel-maint:"

[watcher.providers.mimir]
plugin = "promql"
runner_tags = ["in-cluster"]
endpoint = "http://mimir.observability.svc.cluster.local:9009/prometheus"

[watcher.providers.loki]
plugin = "loki"
runner_tags = ["in-cluster"]
endpoint = "http://loki.observability.svc.cluster.local:3100"

[watcher.providers.k8s_cluster]
plugin = "k8s"
runner_tags = ["in-cluster"]

[watcher.checks.k8s_flux_vso_health]
enabled = true
repo = "tehomio/tevel"
service = "cluster"
plugin = "k8s"
provider = "k8s_cluster"
runner_tags = ["in-cluster"]
interval = "3m"
failure_threshold = 2
severity = "sev2"
runbook_ref = "docs/runbooks/flux-rollout.md"
[watcher.checks.k8s_flux_vso_health.params]
check_kind = "flux_and_vso"
namespaces = ["infra", "observability", "media", "prod", "asherah"]

[watcher.checks.prowlarr_health]
enabled = true
repo = "tehomio/tevel"
service = "prowlarr"
plugin = "http"
runner_tags = ["in-cluster", "media"]
interval = "5m"
failure_threshold = 2
severity = "sev3"
runbook_ref = "docs/runbooks/media-arr-health.md"
remediation = "prowlarr_force_sync"
[watcher.checks.prowlarr_health.params]
url = "http://prowlarr.media.svc.cluster.local:9696/api/v1/health"
auth_header = "X-Api-Key"
secret_ref = "prowlarr_api_key"
expect_status = 200
expect_empty_array = true
diagnose_loki_query = "{namespace=\"media\", app=\"prowlarr\"} |= \"error\""

[watcher.checks.sonarr_radarr_queue]
enabled = true
repo = "tehomio/tevel"
service = "sonarr"
plugin = "http"
runner_tags = ["in-cluster", "media"]
interval = "10m"
failure_threshold = 2
severity = "sev3"
runbook_ref = "docs/runbooks/media-arr-health.md"
remediation = "arr_manual_import"
[watcher.checks.sonarr_radarr_queue.params]
url = "http://sonarr.media.svc.cluster.local:8989/api/v3/queue?includeUnknownSeriesItems=false"
auth_header = "X-Api-Key"
secret_ref = "sonarr_api_key"
check_kind = "arr_stalled_import"

[watcher.checks.qbittorrent_tunnel]
enabled = true
repo = "tehomio/tevel"
service = "qbittorrent"
plugin = "promql"
provider = "mimir"
runner_tags = ["in-cluster"]
interval = "5m"
failure_threshold = 3
severity = "sev2"
runbook_ref = "docs/runbooks/qbittorrent-tunnel-stall.md"
[watcher.checks.qbittorrent_tunnel.params]
query = "sum(rate(node_network_receive_bytes_total{instance=\"qbittorrent01\", device=\"tun0\"}[10m]) + rate(node_network_transmit_bytes_total{instance=\"qbittorrent01\", device=\"tun0\"}[10m])) or vector(0)"
operator = "lt"
threshold = 1.0
diagnose_loki_query = "{host=\"qbittorrent01\", unit=~\"openvpn.*\"}"

[watcher.checks.capacity_runway_disks]
enabled = true
repo = "tehomio/tevel"
service = "storage"
plugin = "promql"
provider = "mimir"
runner_tags = ["in-cluster"]
interval = "30m"
failure_threshold = 2
severity = "sev3"
runbook_ref = "docs/runbooks/db-local-storage.md"
[watcher.checks.capacity_runway_disks.params]
query = "count(predict_linear(node_filesystem_avail_bytes{fstype!~\"tmpfs|overlay\"}[24h], 7*86400) < 0) or vector(0)"
operator = "gt"
threshold = 0.0

[watcher.remediations.prowlarr_force_sync]
enabled = true
repo = "tehomio/tevel"
plugin = "http"
action = "arr_command"
runner_tags = ["in-cluster", "media"]
require_approval = true                         # DEFAULT true
cooldown = "30m"
backoff_multiplier = 2
max_attempts_per_window = 2
attempt_window = "6h"
circuit_breaker_duration = "12h"
timeout = "30s"
runbook_ref = "docs/runbooks/media-arr-health.md"
[watcher.remediations.prowlarr_force_sync.fixed_params]
base_url = "http://prowlarr.media.svc.cluster.local:9696"
api_version = "v1"
command_name = "ApplicationIndexerSync"
force_sync = true
secret_ref = "prowlarr_api_key"
post_verify_path = "/api/v1/health"
post_verify_delay = "15s"

[watcher.remediations.arr_manual_import]
enabled = true
repo = "tehomio/tevel"
plugin = "http"
action = "arr_manual_import"
runner_tags = ["in-cluster", "media"]
require_approval = true                         # DEFAULT true
cooldown = "1h"
backoff_multiplier = 2
max_attempts_per_window = 2
attempt_window = "12h"
circuit_breaker_duration = "24h"
timeout = "45s"
runbook_ref = "docs/runbooks/media-arr-health.md"
[watcher.remediations.arr_manual_import.fixed_params]
base_url = "http://sonarr.media.svc.cluster.local:8989"
api_version = "v3"
secret_ref = "sonarr_api_key"
require_zero_rejections = true
[watcher.remediations.arr_manual_import.allowed_params.download_id]
type = "string"
required = true
pattern = "^[A-Fa-f0-9]{16,64}$"
```

---

## 6. Security, Blast-Radius & Rollback Analysis

### Least-Privilege Security Matrix (`tehomio/tevel`)
- **`lotan-server` (unchanged):** Distroless non-root `65532:65532`, `automountServiceAccountToken: false`, **zero K8s RBAC**, **zero new internal egress** in `lotan-server/chart/templates/networkpolicy-egress.yaml`. Gains only read-only VSO secret mounted at `/var/run/lotan-notifiers/` (matching `/var/run/lotan-github` for in-place symlink rotation without overlapping `/run/lotan` `emptyDir`) and, in Phase 3, narrow ingress on `:7420` from `observability/grafana` for webhook push.
- **`lotan-watcher-runner` (new in-cluster pod in `infra`):** Distroless static Go image (`65532:65532`, `readOnlyRootFilesystem: true`, `capabilities.drop: ["ALL"]`, `seccompProfile: RuntimeDefault`), dedicated ServiceAccount bound to a **read-only** `ClusterRole` mirroring `agent-probe-read` (`tevel/infra/layers/40-cluster/agent-probe/agent-probe.yaml`: zero `secrets` read, zero `impersonate`, zero writes) **plus** `get,list` on `vaultdynamicsecrets` under `secrets.hashicorp.com`.
- **NetworkPolicies (both egress on runner AND companion ingress on targets):**
  - `lotan-watcher-runner` egress: `kube-dns:53`, `lotan-server.infra:7420`, K8s API (`:6443` read-only), `observability` (`mimir:9009`, `loki:3100`, `grafana:3000`), `media` (`prowlarr:9696`, `sonarr:8989`, `radarr:7878`, `bazarr:6767`), `asherah` (`prod-zaphon:8080`). **Zero** egress to Postgres, Dolt, Vault, Proxmox, SSH, or internet.
  - Companion target ingress rules in `tevel`: add `infra/lotan-watcher-runner` to `observability/network-policies`, `media` (`prowlarr`/`sonarr`/`radarr` `networkPolicy.clients`), and `asherah/network-policies` (`prod-zaphon:8080`).
- **Vault / VSO declared secret registry (`tevel` `secret-registry/`):** All VSO roles and reader policies follow `tevel`'s CI-enforced secret registry (`infra/layers/50-platform/terraform/vault/prod/secret-registry.tf`, gated by `mise run vault:registry:check`):
  - Declare new issuer paths in `secret-registry/paths/*.yaml`: `lotan-watcher-runner/hub-token`, `grafana/watcher-ro-token` (dedicated **read-only** Grafana service-account token, never the admin TF token), `lotan-server/notifiers` (or existing `discord/webhooks/*` path), and Phase 3 `lotan-server/grafana-webhook`.
  - Add `secret-registry/readers/vault-registry/lotan-watcher-runner.yaml` (generating `vso-infra-lotan-watcher-runner`) reading its hub token, read-only Grafana SA token, and the **existing canonical `*arr` issuer paths** (`prowlarr/api-key`, `sonarr/api-key`, `radarr/api-key`, `bazarr/api-key` — zero secret duplication).
  - Update `secret-registry/readers/vault-registry/lotan-server.yaml`, `infra/catalog/services/lotan-server.yaml`, and `docs/secrets.md`. `lotan-server` never reads target app API keys; `lotan-watcher-runner` never reads hub DB, Dolt, GitHub forge, admin token, or Vault broker credentials.
- **Injection & privilege defenses:** Dual-side `ParamSchema` validation (rejecting shell metacharacters), zero shell execution, 64 KiB/512 B scrubbed evidence bounds framed in `<untrusted-flow-data>`, `RoleAdmin` + OIDC step-up required to approve `incident-remediate` cards (`RoleWorker`/`RoleSupervisor` refused `403`), and server-side SSRF `DialContext` guard on `NotifierPlugin`.

### Rollback Plan
- **Hub rollback:** Migration `v15` adds 5 new tables and alters zero existing tables; proto changes are additive. Roll back by removing `[watcher]`/`[notifiers]` from `configmap-supervisor.yaml` and reverting the `lotan-server` image tag.
- **Instant kill switches:** Scale `lotan-watcher-runner` to `replicas: 0` (halts all cluster probes/Tier 1 immediately) or toggle `[watcher] enabled = false` / `require_approval = true`.

---

## 7. Hub HTTP/SSE APIs, Observability, Hub UI & Self-Hosted DevEx

- **HTTP routes & RBAC (`internal/hubserver/`):**
  - Read (`viewerRoutes` + `supervisorRoute` + `scopedAdminAdmitted`): `GET /api/v1/repos/{repoId}/incidents`, `GET /api/v1/repos/{repoId}/incidents/{incidentId}`, `GET /api/v1/repos/{repoId}/watcher/checks`, `GET /api/v1/watcher/runners` (collection route explicitly allowed in `supervisorRoute`/`supervisorAdmitted`/`scopedAdminAdmitted` and filtered per-row via `allowsRepo(r, ...)`).
  - Operator actions (`operatorRoutes` + `supervisorRoute`, audited): `POST /api/v1/repos/{repoId}/incidents/{incidentId}/resolve`, `POST /api/v1/repos/{repoId}/incidents/{incidentId}/suppress`, `POST /api/v1/repos/{repoId}/watcher/run-check`.
  - Admin-only (`stepUpRoutes` + `humanOnlyRoute`, audited): `POST /api/v1/repos/{repoId}/incidents/{incidentId}/remediate`, plus existing `POST /api/v1/approvals/{approvalId}/decide` for `kind = "incident-remediate"` (admin + OIDC step-up for `approve`, operator permitted for `reject`).
  - SSE: new `ChangeIncidents = "incidents"` event emitted via `NotifyStore` (`internal/hubserver/notify.go`).
- **Bounded-cardinality OTel metrics (`internal/telemetry/incidents.go`):** 6 instruments (`lotan.incident.checks`, `lotan.incident.check.duration`, `lotan.incident.open`, `lotan.incident.remediations`, `lotan.incident.notifications`, `lotan.incident.runners.connected`), capped at 32 checks/playbooks per repo and 16 notifiers overflowing to `"other"`, zero high-cardinality IDs.
- **Hub UI (`internal/hubui/web/`):** New `Incidents` tab on `RepoPage` (`Incidents.tsx`) with check health strip, incident list/timeline drawer, resolve/suppress/run-check actions, live SSE updates, and `incident-remediate` decision cards rendered alongside pending PRs and deploy approvals (WCAG 2.2 AA, dark+light, desktop+mobile via `mise run hubui:verify`).
- **CLI & Self-Hosted DevEx:**
  - `lotan watcher run --config <path> [--db <path>] [--once] [--json]`: no-server standalone mode over local SQLite (reusing migration `v15` schema, all built-in + external plugins, silences, quiet hours, notifications, and local approval workflow).
  - `lotan watcher runner --hub <url> --token-file <path> --config <path>`: lightweight gRPC runner daemon (`mode = "watcher-runner"`).
  - `lotan watcher status|incidents|show|checks|runners|trigger|approve|reject [--hub-repo <id>] [--local <db>] [--json]` (`lotan.watcher.*/v1`).
  - Vendored `cmd/lotan/Dockerfile.watcher-runner`, `deploy/docker-compose.watcher.yml` (`standalone` and `hub` profiles), `deploy/watcher.example.toml`, and `docs/watcher-self-hosted.md`.

---

## 8. Testing Strategy, IT Impact & `[spec_tests]` Binding Plan

Per `docs/testing.md` (behavior-driven policy, anti-over-mocking real seams, Tier-1 budget ≤ 50 soft / 60 hard; currently 45 scenarios → 47 after adding 2 consolidated journeys):

### Unit Tests (`mise run go:test`, default boundary)
- `internal/hubstore/incidents_store_test.go`: v14→v15 migration, fingerprint upsert/reopen, action window/cooldown/circuit queries, quiet-hours hold/flush queue, `PruneIncidents`, `DeleteRepo` cleanup.
- `internal/watcher/.../*_test.go`: all 6 built-in plugins against `httptest` fakes, `external-http` and `external-exec` (zero-shell, env scrub, 64 KiB cap), SSRF dial rejection of private/loopback/link-local IPs, secret redaction, fail-closed `ParamSchema` validation.
- `internal/hubcmd/watcher_config_test.go`: TOML decoding, `require_approval = true` default, symlink secret files, exit-2 rejection of unknown keys/bad regexes/server-side exec plugins.
- `internal/hubsupervisor/watcher_test.go` & `internal/hubserver/incidents_test.go`: WatchDispatcher routing/timeouts/restart reconciliation, DefectsFlow subscriber, Tier 1 approval/opt-in/circuit-breaker state machine, HTTP auth matrix (`viewer`/`operator`/`admin`/OIDC step-up/`supervisor`/`worker`).
- `internal/telemetry/incidents_test.go`: bounded cardinality overflow to `"other"`.
- `internal/cli/watcher_cmd_test.go`: standalone `--once --json`, local approve/reject, runner reconnect.
- `internal/hubui/web/test/incidents.test.tsx` & `e2e/incidents.spec.ts`: Vitest + Playwright/axe-core WCAG 2.2 AA (`mise run hubui:test && mise run hubui:verify`).
- `.lotan/skills/lotan-supervisor-alerts`: mandatory `mise run go:skills:lint` + `lotan skill eval prepare/run/score` per `AGENTS.md`.

### IT Impact
- **add `IT-HUB-25`** (`internal/itest/seam_hub_watcher_test.go`, `Boundary: "hub"`, `MaxDuration: 15s`): boots real `lotan-server` + `lotan watcher runner` over gRPC + loopback fake targets/Alertmanager/Discord webhook; verifies runner auth/scoping (zero bead leases), `WatchJob` patrol → durable `hub_incidents` across restart, blast-radius topology grouping (`parent_incident_id` suppressing child storms while root is open), automatic Tier 0 recent-change correlation (`ChangeProvider` + hub deploy/PR history in `evidence_json.recent_changes`), maintenance silence suppression, quiet-hours hold vs `sev1` page, default `require_approval = true` `incident-remediate` card + `403` for non-admin + `RoleAdmin` approve → `PreCheck`/`Execute`/`PostVerify` + failed post-verify/reject → circuit breaker & Tier 2 bead escalation, opt-in `require_approval = false`, postmortem/toil-reduction bead filing on resolved `sev1` or `>= N` recurrences, hub-side self-monitor (`runner_offline_after` → `source_kind = "self"` `sev1` incident + auto-resolve on reconnect), `NotifierPlugin` for `escalation_needs_decision` + SSRF block, and bounded `lotan.incident.*` OTel metrics.
- **add `IT-SUP-15`** (`internal/itest/seam_supervisor_watcher_test.go`, `Boundary: "supervisor"`, `MaxDuration: 15s`): verifies no-server `lotan watcher run --once --json` over local SQLite with built-in + `external-http` + `external-exec` (scrubbed env) plugins, execution of the shipped `deploy/docker-compose.watcher.yml` standalone command against `deploy/watcher.example.toml` with loopback fakes, `lotan.watcher.*/v1` JSON CLI verbs (`run`, `status`, `incidents`, `checks`), and fail-closed `exit 2` startup config validation (local `approve`/`reject` is covered by `internal/cli/watcher_cmd_test.go`).
- **update `IT-HUB-09`** (`internal/itest/seam_hub_test.go`): verify unified `AlertsFlow` → `DefectsFlow` `IncidentSubscriber` webhook path persists `hub_incidents` and correlates defects without hijacking or duplicating beads.
- **update `IT-LIVE-04`** (`internal/itest/live/seam_postgres_live_test.go`): verify Postgres migration `v15`, `(hub_repo_id, fingerprint)` uniqueness, `PruneIncidents`, and `DeleteRepo` cleanup.
- **retire:** none.

### `[spec_tests]` Binding Plan (`require_every_spec = true`, zero waivers)
| Spec Capability | Requirement Title | Binding |
|---|---|---|
| `lotan/supervisor-server-actions` | Durable incident ledger (migration v15) and subscriber-based DefectsFlow integration | `SpecRefs` in `IT-HUB-25`, `IT-HUB-09`, `IT-LIVE-04` |
| `lotan/supervisor-server-actions` | Push-based beadless WatchJob dispatch over HubService.Connect | `SpecRefs` in `IT-HUB-25` |
| `lotan/supervisor-server-actions` | Three-tier incident autonomy with approval-gated Tier 1 remediation by default | `SpecRefs` in `IT-HUB-25` |
| `lotan/supervisor-server-actions` | Pluggable maintenance silence suppression and quiet-hours notification holding | `SpecRefs` in `IT-HUB-25` |
| `lotan/supervisor-server-actions` | Reusable server-side NotifierPlugin plane with SSRF protection | `SpecRefs` in `IT-HUB-25` |
| `lotan/supervisor-server-actions` | Blast-radius correlation, automatic recent-change correlation, postmortem toil loop, and watcher self-monitoring | `SpecRefs` in `IT-HUB-25` |
| `lotan/supervisor-server-actions` | Authenticated incident, check, and watcher-runner HTTP/SSE APIs | `SpecRefs` in `IT-HUB-25` |
| `lotan/configuration` | Trusted server-side watcher and notifier configuration with fail-closed validation | `SpecRefs` in `IT-HUB-25`, `IT-SUP-15` |
| `lotan/cli` | Standalone no-server watcher execution and hub-connected runner CLI | `SpecRefs` in `IT-SUP-15`, `IT-HUB-25` |
| `lotan/web` | Hub dashboard Incidents tab and incident-remediate approval cards | `// @spec-ref:` in `internal/hubui/web/test/incidents.test.tsx` & `e2e/incidents.spec.ts` |
| `lotan/observability` | Bounded-cardinality lotan.incident.* OpenTelemetry metrics | `SpecRefs` in `IT-HUB-25` |
| `lotan/payload` | Incident-watcher triage guidance in lotan-supervisor-alerts skill and self-hosted compose bundle | `SpecRefs` in `IT-SUP-15` + skill eval suite |

Update `internal/itaudit/manifests.go` (`repoManifest.Routes` for all 8 routes mapped to `it:IT-HUB-25`, `repoManifest.Commands["watcher"] = "it:IT-SUP-15"`). Verify `mise run go:it:audit` passes cleanly (47/50 Tier-1 scenarios).
