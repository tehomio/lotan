# Proposal: Incident Response Watcher (`incident-response-watcher`)

## Problem

Today `lotan-server`'s `flows.alerts` flow is purely reactive to external alert feeds (primarily Discord `alerts-*` channels fed by Grafana). That leaves four critical operational gaps across homelab and general production deployments:

1. **Silent application- and control-plane degradations go undetected:**
   - App-level failures without Grafana alerts — such as Prowlarr → Sonarr/Radarr `401 Unauthorized` after `VaultStaticSecret` key rotation (where Prowlarr's 6h sync skips redacted `apiKey` diffs and needs `ApplicationIndexerSync` with `forceSync: true`), completed downloads stuck in `importBlocked`/`importPending`, unhealthy `VaultStaticSecret`/`VaultDynamicSecret` syncs, or silent `exportarr`/Minecraft/Zaphon degradation — never trigger triage.
2. **Webhook hijacking, non-durable escalations, and silent operator stalls:**
   - When `flows.defects` is enabled, `Host.IngestAlertWebhook` (`internal/hubsupervisor/host.go:530-532`) short-circuits to `ingestAlertDefects`, bypassing `AlertsFlow`.
   - Escalations are stored only in thin-supervisor local `runtime-state.json` (zero `hubstore` persistence), and `lotan-server` has **no outbound push notification plane** (`internal/notify` is wired only to local `internal/scheduler/`), causing `needs-human` escalations and pending approvals to stall silently (tracked in `lotan-q2i0l`).
3. **Hardcoded backend coupling & hub trust-boundary tension:**
   - Operators run diverse telemetry stacks (Grafana/Loki/Mimir, Prometheus, Datadog, CloudWatch, Splunk, custom tools). Log searching, metric queries, probes, silences, notifications, and remediations must sit behind neutral plugin interfaces rather than hardcoding Grafana/Loki/Discord.
   - `lotan-server` runs distroless/non-root (`automountServiceAccountToken: false`, zero K8s RBAC, strict default-deny internal egress). Giving the hub direct cluster/media/host access would collapse its security boundary.
4. **No governed, approval-gated remediation ladder or standalone devex:**
   - Operators have no bounded Tier 0 (observe/diagnose) → Tier 1 (safe idempotent remediation, approval-gated by default alongside pending PRs/deploys) → Tier 2 (deduplicated bead + escalation) workflow, nor a self-hosted / no-server way to run the watcher locally.

## Live evidence

Read-only probes executed against `tehomio/tevel` (`services01` k3s cluster) on 2026-12-25 via `mise run kube:probe`:

```sh
$ cd /home/aaron/projects/tevel && mise run kube:probe -- get deploy,po -n infra -l app.kubernetes.io/name=lotan-server -o wide
NAME                           READY   UP-TO-DATE   AVAILABLE   AGE     CONTAINERS     IMAGES                                                 SELECTOR
deployment.apps/lotan-server   1/1     1            1           7d23h   lotan-server   registry.infra.internal.tehom.io/lotan-server:0.27.3   app.kubernetes.io/instance=lotan-server,app.kubernetes.io/name=lotan-server

NAME                                READY   STATUS    RESTARTS   AGE     IP            NODE         NOMINATED NODE   READINESS GATES
pod/lotan-server-6846f9759b-xrrcs   1/1     Running   0          3h23m   10.42.2.104   services01   <none>           <none>

$ cd /home/aaron/projects/tevel && mise run kube:probe -- get po -n media -o wide
NAME                            READY   STATUS    RESTARTS       AGE    IP           NODE         NOMINATED NODE   READINESS GATES
bazarr-7bd5dc6864-56ws6         2/2     Running   1 (25m ago)    2d2h   10.42.2.37   services01   <none>           <none>
flaresolverr-794884f57f-lbmzw   1/1     Running   0              2d2h   10.42.2.35   services01   <none>           <none>
jellyfin-0                      1/1     Running   11 (21h ago)   2d2h   10.42.2.31   services01   <none>           <none>
prowlarr-74c448cc-td6k7         2/2     Running   12 (26h ago)   2d2h   10.42.2.40   services01   <none>           <none>
radarr-66b6f7bcb8-8m6v2         2/2     Running   12 (26h ago)   2d2h   10.42.2.41   services01   <none>           <none>
seerr-5c578bcc7f-7vblg          1/1     Running   0              2d2h   10.42.2.30   services01   <none>           <none>
sonarr-64799699fd-ch2ff         2/2     Running   13 (21h ago)   2d2h   10.42.2.27   services01   <none>           <none>

$ cd /home/aaron/projects/tevel && mise run kube:probe -- get vaultstaticsecrets -A --no-headers | wc -l
70
```

Additional grounded findings across `tehomio/tevel` and `tehomio/lotan`:
- `media` pods (`prowlarr`, `sonarr`, `radarr`, `jellyfin`) accumulated 11–13 restarts in 2d2h while `exportarr` is already scraped into Mimir, yet **zero Grafana alert rules** cover `media`, `zaphon`/Minecraft, or any of the **70 `VaultStaticSecret`s** (VSO has no Prometheus scrape).
- `lotan-server` in `tevel` (`infra/layers/50-platform/lotan-server/chart/templates/networkpolicy-egress.yaml`) blocks all internal egress except DNS, Postgres, Dolt, Vault, and Traefik OIDC, while already permitting public IPv4 TCP `:443` egress.
- `tevel`'s maintenance CLI (`.config/mise/scripts/maintenance.py`) stores active maintenance windows strictly in Grafana Alertmanager Silences (`/api/alertmanager/grafana/api/v2/silences`) with comment tag `[tevel-maint:<id> scope=<scope> ...]`.
- `qbittorrent01` already runs `openvpn-watchdog.timer` (2m probe → restart `openvpn@client` + `docker restart qbittorrent`), but `alloy_enable_journal_logs: false` in `group_vars/qbittorrent/main.yml` hides OpenVPN/watchdog journal logs from Loki.

## Scope

### In scope (`tehomio/lotan`)
- **Unified `flows.alerts` incident engine + migration `v15`:** Extend `flows.alerts` in-place with durable SQLite/Postgres tables (`hub_incidents`, `hub_incident_events`, `hub_incident_checks`, `hub_incident_actions`, `hub_notification_log`) and refactor `defects_host.go` into an `IncidentSubscriber` so `AlertsFlow` owns canonical alert/probe persistence without breaking `DefectsFlow` closed-loop regression tracking.
- **Pluggable provider architecture:** Neutral Go interfaces (`ProbePlugin`, `LogQueryPlugin`, `MetricQueryPlugin`, `SilencePlugin`, `ChangeProvider`, `RemediationPlugin`, `NotifierPlugin`), compiled-in built-ins (`http` including `arr_command`/`arr_manual_import`, `promql`, `loki`, `alertmanager`, pure-Go `k8s` probes/logs/Flux+VSO change history, `discord`/`slack`/`webhook` notifiers with SSRF guard), plus generic external plugins (`external-http` JSON-RPC; runner/worker-only `external-exec` and `external-mcp`).
- **Hub-as-control-plane-only + push `WatchJob` over `HubService.Connect`:** Additive `proto/lotan/hub/v1/hub.proto` messages (`WatchRunnerCapabilities`, `WatchRunnerCapacity`, `WatchJob`, `WatchJobAck`, `WatchJobResult`, `AbortWatchJob`) dispatching beadless probe/telemetry/change/silence/remediation jobs to `lotan watcher runner` pods or watch-capable LAN workers.
- **3-tier autonomy with approval-gated Tier 1 by default:** Tier 0 observe & diagnose; Tier 1 opt-in idempotent runtime playbooks with pre-check, post-verify, exponential backoff, max attempts/window, circuit breaker, and **`require_approval = true` by default** (creating `hub_approvals` kind `"incident-remediate"` surfaced alongside pending PRs/deploys and pushed via `NotifierPlugin`, with optional explicit `require_approval = false` in trusted config); Tier 2 deduplicated `bd` bead + operator escalation.
- **SRE operational intelligence (folded into `WatcherCoordinator`):**
  - **Blast-radius correlation:** Declarative `[watcher.topology]` service dependency graph grouping downstream failures under `parent_incident_id` to suppress alert/approval/bead storms while a root service incident is open.
  - **Automatic recent-change correlation:** Pluggable `ChangeProvider` + hub-native deploy/PR history automatically attached to Tier 0 evidence on new root incidents (e.g., linking recent VSO secret rotations, Flux reconciles, or merged PRs directly to failures).
  - **Post-incident learning & toil elimination:** Configurable `[watcher.postmortem]` triggering on resolved `sev1` incidents or recurring incidents (`>= N` resolutions in a rolling window) to synthesize a postmortem summary and file one deduplicated preventative engineering bead.
  - **Meta-monitoring ("who watches the watcher"):** Built-in `[watcher.self_monitor]` opening a hub-origin `sev1` incident when required runners go offline past `runner_offline_after` or a `sev2` incident when enabled checks go stale, auto-resolving on recovery.
- **Server-side `NotifierPlugin` plane + maintenance/quiet-hours engine:** Reusable outbound notifications for incidents, pending approvals, `needs_decision` escalations (solving `lotan-q2i0l`), and postmortem triggers, honoring pluggable `SilencePlugin` maintenance windows and configurable quiet hours (holding non-`sev1` notifications until morning while `sev1` always pages).
- **Hub HTTP/SSE APIs, Hub UI, OTel metrics, CLI & self-hosted DevEx:** 8 authenticated Hub HTTP routes, `ChangeIncidents` SSE, Repo `Incidents` tab (with blast-radius grouping, change correlation, postmortem links, runner-offline status) + `incident-remediate` approval cards, bounded-cardinality `lotan.incident.*` OTel metrics, `lotan watcher run` (no-server local SQLite mode), `lotan watcher runner`, vendored `Dockerfile.watcher-runner` + `deploy/docker-compose.watcher.yml`, and updated `lotan-supervisor-alerts` skill.

### In scope (`tehomio/tevel` — companion epic & child beads)
- **Phase 1 (Read-only patrol + blind spots + SRE baselines):** Enable `alloy_enable_journal_logs: true` on `qbittorrent01`; add Grafana alert rules for `media` (`exportarr`), `zaphon`/Minecraft/`mc-backup`, and VSO/Flux scrape hardening; provision least-privilege Vault/VSO roles (`vso-infra-lotan-watcher-runner`, notifier secret for `vso-infra-lotan-server`); deploy `lotan-watcher-runner` in `infra` with read-only K8s RBAC (`agent-probe-read` scope + `vaultdynamicsecrets`) and narrow egress NetworkPolicies (plus companion ingress rules on `observability`/`media`/`asherah`); enable read-only Phase 1 patrol checks (`media`, `flux`/`vso`/`k8s`, `qbittorrent01`, PromQL `predict_linear` disk/DB capacity-runway checks), service dependency topology, postmortem/toil loop, runner self-monitoring, `[tevel-maint:]` silence provider, quiet hours (`23:00–07:00 PT`), and Discord notifier on `lotan-server` (with **zero** new `lotan-server` internal egress).
- **Phase 2 (Approval-gated Tier 1):** Enable `prowlarr_force_sync` and `arr_manual_import` playbooks with `require_approval = true` and verify approve/reject/post-verify flow in Hub UI + Discord.
- **Phase 3 (Unified reactive ingest):** Route Grafana Unified Alerting webhook directly to `POST /api/v1/alerts/webhook/grafana` on `lotan-server` and retire redundant Discord MCP polling for Grafana-origin alerts.

### Out of scope
- Granting SSH keys, Proxmox API credentials, or host-mutation capabilities to automated runners (`qbittorrent01` stays on host `openvpn-watchdog` + Loki journal logs + Tier 2 escalation).
- Permitting Tier 1 auto-remediation to touch Terraform, Helm, Vault policies, secrets, VM reboots, or destructive/stateful operations.
- Multi-replica active-active HA for `lotan-server` (single-leader invariant retained; DB idempotency keys still ensure clean restart recovery).
- Loading executable check/remediation definitions or credentials from untrusted git branches (operator `--supervisor-config` TOML remains the sole trust root).

## Settled decisions

1. **Flow structure:** Extend `flows.alerts` in-place from day 1 with durable Postgres/SQLite incident tables (`hub_incidents`, `hub_incident_events`, `hub_incident_checks`, `hub_incident_actions`, `hub_notification_log`) and refactor `defects_host.go` to subscribe to alert/incident events rather than hijacking `IngestAlertWebhook`.
2. **Hub boundary:** Hub-as-control-plane-only — `lotan-server` keeps distroless non-root, `automountServiceAccountToken: false`, zero K8s RBAC, and zero new internal NetworkPolicy egress.
3. **Plugin architecture:** Neutral Go plugin interfaces (`ProbePlugin`, `LogQueryPlugin`, `MetricQueryPlugin`, `SilencePlugin`, `RemediationPlugin`, `NotifierPlugin`) with compiled-in built-ins (`http`, `promql`, `loki`, `alertmanager`, `k8s`, `webhook`/`discord`/`slack`) PLUS a generic external plugin protocol (HTTP/JSON RPC and worker-side exec/MCP) so any backend can be swapped without editing `lotan` core.
4. **Notifications:** Pluggable server-side `NotifierPlugin` plane on `lotan-server` (reusable for `needs_decision` escalations and pending approvals, addressing `lotan-q2i0l`), using existing public `:443` egress for Discord/Slack/webhook targets with application-layer SSRF protection.
5. **Runner topology & self-hosted DevEx:** Dedicated lightweight in-cluster `lotan watcher-runner` pod for 24/7 deterministic probes & Tier 1 HTTP actions + existing LAN workers / thin supervisor for Tier 0/2 agentic LLM triage & repo fixes; PLUS first-class no-server standalone mode (`lotan watcher run --config ...` over local SQLite) and vendored self-hosted `docker-compose.watcher.yml` deployment bundle.
6. **Hub ↔ Runner transport:** Push-based beadless `WatchJob` dispatch over existing `HubService.Connect` gRPC stream (`proto/lotan/hub/v1/hub.proto`).
7. **Autonomy & guardrails (Tier 1 approval-gated by default):** Strict 3-tier ladder. Tier 0 = observe & diagnose. Tier 1 = narrow opt-in allowlist of safe idempotent runtime actions with pre-check, post-verify, cooldown, max-attempts, and circuit breaker, **defaulting to `require_approval = true`** so Tier 1 escalates to the operator for permission via `hub_approvals` decision cards (surfaced alongside pending PRs/deploy approvals in Hub UI, CLI, and pushed via `NotifierPlugin`), with optional explicit `require_approval = false` override per playbook in trusted config. Never Terraform/Helm/destructive/VM-reboot/SSH at Tier 1; `qbittorrent01` relies on host `openvpn-watchdog` + Loki journal logs (`alloy_enable_journal_logs: true`) + Tier 2 escalation. Tier 2 = deduplicated `bd` bead + forensic evidence + operator escalation (and repo PRs gated via existing approval/PR flow).
8. **Maintenance & quiet hours:** Pluggable `SilencePlugin` (Alertmanager `/api/v2/silences` in `tevel`): active maintenance windows (`tevel-maint:*`) record checks as suppressed with zero remediations or alerts; quiet hours (`23:00–07:00 PT`) still run Tier 0 observe/diagnose and evaluate Tier 1 while holding non-`sev1` notifications until morning (`sev1` always pages).
9. **Config & cross-repo publish:** Declare providers, checks, and Tier 1 remediation allowlists strictly in trusted `--supervisor-config` TOML (rendered by `tevel`'s Helm chart; read-only `runbook_ref` pointers to `docs/runbooks/*.md`). Publish OpenSpec + `tehomio/lotan` epic/beads in `tehomio/lotan` AND create the corresponding `tehomio/tevel` epic and child beads in `/home/aaron/projects/tevel` during publish.
10. **SRE intelligence folded in:** Include (a) blast-radius correlation (`parent_incident_id` + `[watcher.topology]` service `depends_on` graph), (b) automatic recent-change correlation (pluggable `ChangeProvider` + hub-native deploy/PR history), (c) post-incident learning & toil-elimination loop (`[watcher.postmortem]` filing deduplicated preventative beads on resolved `sev1` or `>= N` recurrences), and (d) hub-side meta-monitoring (`[watcher.self_monitor]` alerting on offline runners/stale checks) plus PromQL capacity-runway checks in `tevel`. SLO/error-budget burn-rate coupling to `deploy_hold` remains deferred to a follow-up epic.
