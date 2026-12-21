# Proposal: Server-Hosted Supervisor Flows & LLM Alert Delegation (`server-supervisor-alerts`)

## Problem

When `0.14.0` (`server-backed-supervisor-actions`) cut `lotan supervisor run` over to thin mode under `[server] enabled = true`, it disabled all local deterministic flows (`Flows: nil` in `internal/cli/supervisor_run_cmd.go`), expecting `lotan-server` to run them. However, `lotan-server` (`internal/hubcmd/supervisor_config.go`, `internal/hubcmd/supervisor_wire.go`) only hosts `vault` and `ReleaseTrainWatcher`, and explicitly refuses `alerts`, `unblock`, `closeout`, `renovate`, and `deploy`.

Consequently, in thin-supervisor mode:
1. **Alert watching (and the other four deterministic flows) do not run at all.** Neither HTTP/OIDC feeds (such as `zaphon`'s `GET /api/v1/alerts/feed`), MCP poll wakes, nor push webhooks fire, leaving both Grafana alerts (e.g. `VaultPermissionDeniedBurst`) and GitHub CI/drift alerts (`terraform_drift`, `infra_tf_authentik` plan HELD) completely unhandled.
2. **Noisy and `needs-human` alerts silently rot.** Even when `AlertsFlow` previously ran locally, matching an existing open bead (`bead != nil` in `internal/supervisorflows/alerts.go`) suppressed all further LLM wakes forever (comments only). Meanwhile, `.lotan/skills/lotan-supervisor-alerts.md` neither delegated read-only live diagnosis to an isolated subagent (leading to generic uninvestigated bead stubs like `tevel-keoyec`) nor recorded durable supervisor escalations when labelling `needs-human` or handling held-plan CI alerts.
3. **Server flow state and secret loading are incomplete.** `AlertsFlow` and `RenovateFlow` persist state to local `~/.lotan/supervisor/*.json` files rather than `hubstore`, and OIDC/Bearer alert credentials lack symlink-friendly `*_file` secret loading for Kubernetes/Vault mounted secrets.

## Live evidence

Collected read-only on `2026-12-20` against `arinn-desktop` (`lotan` HEAD `bad6d50`), `tevel` tracker, and Grafana/Loki:

- **Thin supervisor has zero flows and no alerts state:**
  - `ls -la ~/.lotan/supervisor/` — `alerts-state.json` absent (`No such file or directory`).
  - `~/.lotan/supervisor/runtime-state.json` — `"flows"` absent; `active_plugins` lists all 8 built-in plugins enabled in `~/.lotan/config.toml` (including `alerts` with `transport = "mcp"`, `server = "zaphon"`), while `[server] enabled = true` activates thin mode.
  - `lotan supervisor escalation list --json` — 2 escalations (`tevel-8s2ijt.10` and `release-train` on `tehomio/zaphon`); zero alert escalations.
- **Open alert beads stalled pre-`0.14.0`:**
  - `bd show tevel-keoyec` (`VaultPermissionDeniedBurst`) — filed `2026-12-18` with generic guess (`"Needs read-only audit log check on foundation01"`), labelled `alert, flapping, needs-human, secrets`, last alert-watch comment `2026-12-18 19:36` (immediately before the `0.14.0` cutover on Dec 19).
  - `bd list --label alert --all` (in `tevel`) — `tevel-i2u19t` (`terraform_drift`) still open and stale while new `unifi: destructive (+0 ~2 -12)` drift and `infra_tf_authentik` held-plan alerts fired in Discord.
- **Live Vault permission-denied burst cause (Loki `{service_name="vault-audit"} |= "permission denied"`, 2h window):**
  - Rapid bursts of unauthenticated `read auth/token/lookup-self` (`auth.display_name=null`, `error="permission denied / invalid token"`) from `192.168.2.21` (`services02`, 5+ calls in ~100ms → 10+ audit records since each denied call logs request + response) and `192.168.1.122` (workstation).

## Scope

### In scope
- **Server-hosted deterministic flows (`internal/hubsupervisor`, `internal/hubcmd`, `internal/hubforge`, `internal/hubcloseout`):** Wire all five remaining flows (`alerts`, `unblock`, `closeout`, `renovate`, `deploy`) into `lotan-server` alongside existing `vault` and `release_train.watch`, with explicit `[flows.<name>] enabled = true` opt-in, optional per-repo overrides and trusted `[guardrails]` in `--supervisor-config`, fail-closed startup validation (exit `2`), and verified concurrent coexistence.
- **Durable flow state in `hubstore` (`internal/hubstore`, `internal/supervisorflows`):** Additive migration v3 adding `hub_flow_state(flow_name, state_key, schema_version, state_json, updated_at)` on SQLite and Postgres, plus `AlertsStateStore` and `RenovateStateStore` interfaces so `lotan-server` persists state in DB while local non-server mode keeps existing file state.
- **Authenticated Grafana/Alertmanager push webhook (`internal/hubserver`, `internal/hubsupervisor`):** `POST /api/v1/alerts/webhook/{source}` authenticated by a constant-time per-source Bearer token (`secret_file` XOR `secret_env`, scoped strictly to that route) OR `RoleAdmin`/authorized `RoleSupervisor` hub token, natively parsing Grafana Unified Alerting / Alertmanager JSON into `AlertsFlow` and auditing every call as `alert.webhook`.
- **Symlink-friendly `*_file` and `*_env` secret sourcing (`internal/config`, `internal/oidcclient`, `internal/supervisorflows`, `internal/hubcmd`):** Support mutually exclusive `*_file` / `*_env` credentials for HTTP alert Bearer tokens, OIDC `client_id` / `client_secret`, and webhook secrets with live reload on Kubernetes Secret symlink swaps.
- **Recurring-noise re-wakes & LLM diagnostic subagent delegation (`internal/supervisorflows`, `.lotan/skills/lotan-supervisor*.md`):** Add `alert-recurring-noise` wakes (default `>= 5` firings and `>= 6h` cooldown, resetting on resolution), require isolated read-only `capable`-tier diagnostic subagent triage before filing/updating alert beads (covering both Grafana and GitHub CI/drift held-plan alerts), require durable `lotan supervisor escalation record|update` for `needs-human`, held-plan, and `alert-recurring-noise` alerts, and update + run `lotan skill eval`.

### Out of scope
- Running `transport = "command"` alert sources on `lotan-server` (refused fail-closed to preserve untrusted-repo/host isolation).
- Moving `host_hygiene`, `self_release`, or `custom_plugin` flows into `lotan-server`.
- New gRPC protobuf definitions (existing `SupervisorConnect`, `SupervisorWake`, `PaneDigest`, `ClearExhausted`, `DrainAdd`, `KillPane`, and `ResetBranch` suffice).
- Editing `tevel` Helm/Terraform files inside this `lotan` repository (tracked as a cross-repo `tevel` follow-up bead enabling all server-hosted features once the `lotan-server` release lands).

## Settled decisions

1. **Scope — all remaining un-hosted server flows + LLM alert delegation:** Wire all five remaining deterministic supervisor flows (`alerts`, `unblock`, `closeout`, `renovate`, `deploy`) into `lotan-server` (`internal/hubsupervisor`, `internal/hubcmd`, `internal/hubstore`, `internal/hubserver`), alongside LLM alert triage/delegation and escalation improvements in `.lotan/skills/lotan-supervisor*.md`.
2. **Alert ingestion paths on `lotan-server`:** Support server-hosted `AlertsFlow` polling `http` feeds (Bearer + OIDC via `internal/oidcclient`, e.g. `zaphon` `GET /api/v1/alerts/feed`) and `mcp` wake delegation (`alerts-mcp-poll` `SupervisorWake` to connected thin supervisors), PLUS an authenticated push webhook endpoint `POST /api/v1/alerts/webhook/{source}` on `lotan-server`.
3. **Webhook auth & payload schema:** Authenticate `POST /api/v1/alerts/webhook/{source}` with a per-source Bearer token (sourced from `secret_file` or `secret_env` in `[alerts.webhooks.<name>]` in `--supervisor-config`, constant-time check, scoped strictly to that webhook route) OR a `RoleSupervisor`/`RoleAdmin` hub bearer token. Accept Grafana Unified Alerting / Alertmanager JSON payloads natively (`alerts[]` with `status`, `fingerprint`, `labels`, `annotations`, `startsAt`, `generatorURL`), feeding into the same `AlertsFlow` dedup/comment/re-wake/wake pipeline.
4. **LLM alert delegation, recurring-noise re-wake, and `needs-human` escalations:**
   - Re-wake with `alert-recurring-noise` when an open alert bead accumulates >= `noise_rewake_occurrences` (default `5`) firings AND >= `noise_rewake_cooldown` (default `6h`) since the last wake (configurable; resets on resolution).
   - Supervisor LLM delegates every `new-alert` and `alert-recurring-noise` wake (covering both Grafana alerts like `VaultPermissionDeniedBurst` and GitHub CI/drift alerts like `terraform_drift` / `infra_tf_authentik` plan HELD) to an isolated read-only diagnostic subagent (`capable` tier) that must gather live evidence before filing or updating a bead.
   - Always create or update a durable supervisor escalation record (`lotan supervisor escalation record|update`) whenever an alert bead is labelled `needs-human`, represents a held-plan operator action, or triggers `alert-recurring-noise`.
5. **Durable state & secret sourcing in `lotan-server`:** Persist server-hosted flow state (`alerts` watermarks, processed IDs, episodes, re-wake counters, and `renovate` state) in `hubstore` via additive migration v3 (SQLite + Postgres). Allow both `*_file` (mounted k8s/Vault secret files) and `*_env` secret sourcing for OIDC/Bearer alert source credentials and webhook secrets in `--supervisor-config`.
6. **Explicit opt-in & fail-closed validation in `--supervisor-config`:** Require explicit opt-in via `[flows.<name>] enabled = true` (default `false`; `[flows.vault]` retains its default `true` when `[vault]` is configured for backwards compatibility). Support optional per-repo override tables and trusted `[guardrails]` (`never_unattended`) in `--supervisor-config`, failing closed (exit `2`) at startup if an enabled flow lacks its required server backend.
7. **Cross-repo `tevel` follow-up:** Track a follow-up `tevel` bead (outside `lotan` implementation tasks) to bump `lotan-server` and enable **all** server-hosted features (`vault`, `alerts` with `zaphon` OIDC HTTP feed + Grafana push webhook, `unblock`, `closeout`, `renovate`, `deploy`, and `release_train.watch`) in `tevel`'s Helm chart and Grafana Terraform stack once the `lotan-server` release lands.

## Blast-radius & rollback summary

- **Blast radius:** Additive `hubstore` migration v3 (`CREATE TABLE hub_flow_state`); backwards-compatible `--supervisor-config` (all 5 new flows default `enabled = false`, `[flows.vault]` keeps default `true` with `[vault]`); zero gRPC/proto breaking changes; local non-server `lotan supervisor run` unchanged.
- **Rollout (expand-then-contract):** Ship `lotan` / `lotan-server` release → deploy `lotan-server` in `tevel` (migration v3 applies automatically) → enable all 6 flows + `zaphon` OIDC feed + Grafana webhook in `tevel` → verify thin supervisor wakes and diagnostic subagent delegation.
- **Rollback:** Disable any individual flow via `[flows.<name>] enabled = false` (instant) or roll back `lotan-server` binary cleanly (`hub_flow_state` stays dormant and harmless to v2 queries).

## Affected Public Surfaces

- `lotan/supervisor-server-actions` (`openspec/specs/lotan/supervisor-server-actions/spec.md`) — opt-in server-hosted flows, `hub_flow_state` migration v3, `POST /api/v1/alerts/webhook/{source}`, `alert-recurring-noise`, symlink-friendly `*_file` secret loading, flow coexistence, and read-only diagnostic subagent alert triage + escalations.
- `lotan/payload` — updated `.lotan/skills/lotan-supervisor.md`, `.lotan/skills/lotan-supervisor-alerts.md`, generated adapters, and behavioral skill evals.
