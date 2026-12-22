# Design: Thin-Mode Supervisor Active LLM Unblocker & Judge (`supervisor-llm-unblocker-judge`)

## 1. Architecture Overview

This design restores pre-thin-shell (`32950b6c`) operational parity for `lotan-supervisor` while preserving the hub trust model: **read-only diagnosis is fast and wide** (Hub read APIs + ACP read-only telemetry MCPs + local read-only host tools inside an isolated `capable`-tier diagnostic subagent), while **every state mutation is server-governed, guardrail-checked, budget-capped, secret-scrubbed, and audited in `hub_action_audit`**.

```mermaid
flowchart LR
  Worker["Worker (hubclient)"] -->|"State w/ new lotan ask"| Hub["lotan-server"]
  Hub -->|"Connect Request: PaneTail / RunEvents"| Worker
  Hub -->|"SupervisorConnect: SupervisorWake (actionable question / judgeable wake)"| Sup["lotan supervisor run (thin)"]
  Sup -->|"Seed Disposition=triaging (240s delivery SLA, 10m queue cap)"| State["runtime-state.json"]
  Sup -->|"Delegate read-only diagnosis (capable tier)"| Sub["Diagnostic Subagent (read-only)"]
  Sub -->|"Local read-only: gh/bd/kubectl/ssh/vault metadata"| Env["Live Repo / Cluster / Host"]
  Sub -->|"ACP read-only MCP: Grafana/Loki/Prom"| Obs["Observability"]
  Sub -->|"Read-only CLI: fleet/bead show/run pane|logs/vault probe"| Hub
  Sup -->|"3-way Judge: answer / unblock / drain add / clear-exhausted / kill-pane / lease abort / bead create --dedup-key --fixes-bead --drain"| Hub
  Hub -->|"Rolling 24h caps + dedup + guardrails + audit"| DB["hubstore (hub_supervisor_budgets, hub_action_audit)"]
  State -->|"Only needs_decision counts toward badges; triaging quiet"| UI["Hub UI (Supervisors)"]
```

## 2. Wire Contracts (`proto/lotan/hub/v1/`)

Verified collision-free against `HEAD a4820cd6` and all active changes (`DrainView` 21–23 in PR #497; `ConnectRequest` 12 / `ConnectResponse` 8–9 in PR #540; `HubRepoInfo` 12 / `HubDrainList` 3 in `drain-deploy-authorization`).

### 2.1 `proto/lotan/hub/v1/hub.proto`
- **`Request` oneof (1..17 existing):**
  - `PaneTailRequest pane_tail = 18;`
  - `RunEventsRequest run_events = 19;`
- **`Reply` oneof (1..18 existing):**
  - `PaneTailResponse pane_tail = 19;`
  - `RunEventsResponse run_events = 20;`
- **New messages:**
  - `PaneTailRequest { string run_id = 1; int32 lines = 2; }` (`0` → `120`, clamped `1..500`).
  - `PaneTailResponse { string run_id = 1; string pane_id = 2; string text = 3; bool truncated = 4; }` (`text` secret-scrubbed + terminal-scrubbed, capped at `32 KiB`).
  - `RunEventsRequest { string run_id = 1; int32 limit = 2; }` (`0` → `50`, clamped `1..200`).
  - `RunEventView { int32 seq = 1; string ts = 2; string actor = 3; string event = 4; string data_json = 5; }` (`data_json` secret-scrubbed).
  - `RunEventsResponse { string run_id = 1; repeated RunEventView events = 2; bool truncated = 3; }` (capped at `64 KiB` serialized payload).
- **`SupervisorEscalation` (1..19 existing):**
  - Field `16` (`disposition`) accepts `"needs_decision"` (default/empty), `"parked"`, or `"triaging"`.
  - Add `string triage_delivered_at = 20;`, `string triage_deadline_at = 21;`, `bool triage_extended = 22;`.

### 2.2 `proto/lotan/hub/v1/http.proto`
- **`SupervisorInfo` (1..17 existing):** add `int32 triaging_escalations = 18;`. Field `16` (`open_escalations`) counts ONLY `"needs_decision"`/empty (excluding `"parked"` and `"triaging"`).
- **`LeaseAbortRequest` (1 existing):** add `bool override = 2;` (`RoleAdmin`-only).
- **New HTTP wrappers:**
  - `ClearExhaustedHTTPRequest { string run_id = 1; string reason = 2; bool override = 3; }`
  - `KillPaneHTTPRequest { string run_id = 1; string pane_id = 2; string reason = 3; bool override = 4; }`

## 3. Storage & Tracker Contracts

### 3.1 `hub_supervisor_budgets` (`internal/hubstore/`)
Additive migration `version: 5` (shared SQLite + Postgres DDL; if another epic merges a `v5` migration to `main` first, rebase cleanly to `max(version)+1` with zero table overlap):

```sql
CREATE TABLE IF NOT EXISTS hub_supervisor_budgets (
  entry_id       TEXT PRIMARY KEY,
  scope_key      TEXT NOT NULL,
  hub_repo_id    TEXT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  action         TEXT NOT NULL CHECK (action IN ('fix_bead', 'clear_exhausted', 'kill_pane', 'lease_abort')),
  target_key     TEXT NOT NULL,
  actor_role     TEXT NOT NULL DEFAULT '',
  actor_name     TEXT NOT NULL DEFAULT '',
  dedup_key      TEXT NOT NULL DEFAULT '',
  linked_bead_id TEXT NOT NULL DEFAULT '',
  fixes_bead_id  TEXT NOT NULL DEFAULT '',
  created_at     TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_hub_supervisor_budgets_window
  ON hub_supervisor_budgets (scope_key, action, target_key, created_at);
CREATE INDEX IF NOT EXISTS idx_hub_supervisor_budgets_dedup
  ON hub_supervisor_budgets (scope_key, dedup_key)
  WHERE dedup_key <> '';
```

For hub-managed repositories, `scope_key = hub_repo_id` and `hub_repo_id` is non-NULL (enabling `ON DELETE CASCADE`). For standalone clients (`hubRepoID == ""`), `scope_key = "client:" + clientId` and `hub_repo_id` is SQL `NULL` (satisfying the FK cleanly on SQLite and Postgres). `SupervisorStateStore` adds `RecordSupervisorBudget`, `CountSupervisorBudgetSince(ctx, scopeKey, action, targetKey, since)`, `FindActiveBudgetByDedup(ctx, scopeKey, dedupKey, since)`, and `PruneSupervisorBudgetsBefore` over `BudgetEntry` and `BudgetAction*` constants (`fix_bead`, `clear_exhausted`, `kill_pane`, `lease_abort`). Monotonic lifetime branch-reset counters stay on `hub_reset_counters`.

### 3.2 Dolt Read Methods (`internal/doltbeads/`)
- `Client.Comments(beadID string) ([]Comment, error)`: validates issue existence (`beads.ErrNotFound` if absent) and queries `comments(id, issue_id, author, text, created_at)` ordered by `created_at, id`.
- `Client.List(filter ListFilter) ([]beads.Record, error)`: filters by `Statuses` (default unfinished `status <> 'closed'`; `["all"]` returns all), `Label`, `IssueType`, `Parent`, `Query` (case-insensitive substring over id/title/labels), and `Limit` (`1..500`, default `100`), always excluding ephemeral wisps and hydrating labels/deps via `fetchRecords(..., listShape)`.

## 4. Worker Telemetry Relay & Hub Server Surface

### 4.1 Worker Relay (`internal/hubclient/`)
- `Actions.PaneTail(ctx, runID, lines)`: validates run ID and active pane (`ERROR_CODE_NOT_FOUND` / `ERROR_CODE_REFUSED` / `ERROR_CODE_UNAVAILABLE`), reads `ScreenReader` under 2s timeout, takes tail `clamp(lines, 1, 500)` (default `120`), scrubs via `term.ScrubTerminalText(redact.Secrets(text))`, caps UTF-8 safely at `32 KiB`, and sets `Truncated` when sliced/trimmed.
- `Actions.RunEvents(runID, limit)`: validates run ID, checks `os.Stat(Store.JournalPath(runID))` BEFORE reading (`journal.Read` returns `(nil, nil)` on missing files, so `errors.Is(err, os.ErrNotExist)` MUST return `ERROR_CODE_NOT_FOUND`), reads `journal.Read(path)`, takes tail `clamp(limit, 1, 200)` (default `50`), scrubs `Data` JSON / `Actor` / `Event` via `redact.Secrets`, drops oldest entries past `64 KiB`, and sets `Truncated`.
- Older workers without handlers `18`/`19` hit `dispatch.go`'s `default:` branch returning `ERROR_CODE_UNSUPPORTED`, translated by `lotan-server` to HTTP `501 unsupported`.

### 4.2 Scoped `RoleSupervisor` Discovery & Read Routes (`internal/hubserver/`)
- **Scoped discovery fix (`auth.go`, `dispatch_api.go`, `api.go`):** `supervisorAdmitted` admits `GET /api/v1/repos` and `GET /api/v1/clients` for repo-scoped `RoleSupervisor` tokens; `handleHubRepoList` and `handleClients` filter returned entries strictly to `p.AllowsRepo(repoName)`. (`leases`, `approvals`, and `audit` keep their `?hub_repo_id=` filter rule.)
- **New read-only routes** (all repo-scoped via `supervisorRoute`, registered in `internal/itaudit/manifests.go`; bead read routes type-assert an optional `BeadReader` interface `{List, Comments}` implemented by `*doltbeads.Client` so existing `BeadWriter` fakes remain unchanged):
  - `GET /api/v1/repos/{repoId}/beads?status=&label=&type=&parent=&q=&limit=`
  - `GET /api/v1/repos/{repoId}/beads/{beadId}` (record + deps + metadata + ordered `comments`, all text scrubbed via `redact.Secrets`)
  - `GET /api/v1/clients/{clientId}/runs/{runId}/pane-tail?lines=N`
  - `GET /api/v1/clients/{clientId}/runs/{runId}/events?limit=N`

### 4.3 Governed Mutating Endpoints, Rolling 24h Budgets, Dedup & Scrubbing
- **Budgets (`hubserver.Options.Budgets`, configured via `--supervisor-config` `[supervisor.budgets]`):**
  - Defaults: `max_fix_beads_per_24h = 3`, `max_clear_exhausted_per_24h = 1`, `max_kill_pane_per_24h = 1`, `max_lease_abort_per_24h = 1` (branch-reset remains cap `1` in `hub_reset_counters`).
  - Target keys: `fixesBead` (or `"repo"`) for `fix_bead`; `runId` for `clear_exhausted` and `kill_pane`; `lease.BeadID` for `lease_abort`.
  - Refusal: `409` `{"error":"budget-exceeded","action":...,"target":...,"used":N,"limit":M,"windowHours":24}` + `AuditDenied` row.
  - Admin override: `override: true` succeeds ONLY for `RoleAdmin`; `RoleSupervisor` sending `override: true` fails `403` + `AuditDenied`.
  - **Shared `UnblockFlow` cap:** `hubsupervisor.HubActionRelay` accepts an optional budget-store interface and `Budgets` config field wired from `hubcmd/supervisor_wire.go`; `ClearExhausted` and `KillPane` check and record against `hub_supervisor_budgets` (keyed by `hubRepoID` or `"client:" + clientID`), returning `supervisorflows.ErrRelayRefused` once the shared 24h cap is spent.
  - **Fail-closed store requirement:** Governed budget/audit routes (`clear-exhausted`, `kill-pane`, `drain-add`, `lease-abort`) return `503 unavailable` when `s.opts.Store == nil`.
- **Open fix-bead dedup & auto-drain guardrail (`POST /api/v1/repos/{repoId}/beads`):**
  - Accepts additive `dedupKey`, `fixesBead`, and `override`.
  - When `drain: true`: checks effective labels against `needs-human`, `needs-spec`, and server `Guardrails`/`GuardrailsForRepo` `never_unattended`; on violation returns `409 guardrail-blocked` + `AuditDenied` without creating the bead. Any `bug` fix bead without those guarded labels may `--drain`.
  - When `dedupKey != ""`: stamps `dedup:<key>` label; checks unfinished Dolt beads carrying `dedup:<key>` AND `FindActiveBudgetByDedup` (verifying linked bead is not `closed`); on collision returns `409` `{"error":"duplicate-fix-bead","existingBeadId":"<id>"}` + `AuditDenied`.
  - When `fixesBead != ""` or `dedupKey != ""`: checks `fix_bead` 24h budget (`targetKey = cmp.Or(fixesBead, "repo")`), and records `BudgetEntry` with `LinkedBeadID = rec.ID` after creation.
- **Governed `POST /api/v1/repos/{repoId}/drains` (`handleHubDrainAdd`):** checks `rec.Labels` against `needs-spec`, `needs-human`, and `never_unattended` → `409 guardrail-blocked` + `AuditDenied`; audits all outcomes (`action: "drain.add"`); records `SetBy = actor(r)`.
- **Governed `clear-exhausted`, `kill-pane`, `lease abort`:** verify repo scope, enforce 24h budget + admin-only `override`, and record `hub_action_audit` rows (`run.clear_exhausted`, `pane.kill`, `lease.abort`).
- **Secret scrubbing (`D3`):** `redact.Secrets` runs in `audit.go` (`Reason`, `DetailJSON`) and across all bead/drain/answer/action/relay handlers.

### 4.4 Immediate Worker Question Push (`hubserver/registry.go`, `service.go`, `supervisor_relay.go`)
- `Registry.SetState` diffs `Fleet.Questions` against the prior snapshot by `(run, question_id)` and returns newly appearing questions.
- `Service.handle(ConnectRequest_State)` asynchronously calls a repo-scoped wake helper `SendSupervisorWakeForRepo(ctx, nq.RepoName, wake)` in `supervisor_relay.go` with `Flow: "question"`, `Kind: "worker-question"`, and `DetailsJson` carrying `severity: "actionable"`, `client_id`, `repo_key`, `repo_name`, `run`, `bead`, `question_id`, `question`, `asked_by`, `options`, `asked_at`.
- `SendSupervisorWakeForRepo` checks `p.AllowsRepo(repoName)` directly (falling back to `s.opts.RepoName(ctx, wake.HubRepoId)` only when `repoName == ""`), so BOTH hub-managed and standalone clients strictly filter to authorized supervisors and fail closed without cross-repo broadcasts or drops. Older supervisors ignore the wake safely because `severity == "actionable"`.

## 5. Two-Phase Triage Lifecycle, Headless Questions & ACP MCP (`internal/supervisorrun/`)

1. **`"triaging"` escalation state (`state.go`, `escalations.go`, `runner.go`):**
   - `EscalationDispositionTriaging = "triaging"`, plus `TriageDeliveredAt`, `TriageDeadlineAt`, `TriageExtended`.
   - `ActiveEscalations()` and `SupervisorInfo.OpenEscalations` count ONLY `needs_decision` (hiding both `parked` and `triaging`); `SupervisorInfo.TriagingEscalations` reports the `"triaging"` count; `DefaultBootstrap` in `runner.go` separates `e.IsTriaging()` from `NeedsDecision()` on restart.
   - Judgeable server wakes (`non-transient-exhaustion`, `epic-wedged`, `branch-reset-exhausted`, `deploy-failed`, `blocked-run`) seed `"triaging"` when `triage_timeout_seconds > 0` and `driverUp`, with initial queue-starvation backstop `now + triage_max_queue_wait_seconds` (default `600s`).
   - On `flushWakes` delivery, `TriageDeliveredAt = now` and `TriageDeadlineAt = now + triage_timeout_seconds` (default `240s`). On prompt send failure or `!driverUp`, fail open immediately to `"needs_decision"`.
   - `ExtendTriage` (`lotan supervisor triage extend <id>`) extends `TriageDeadlineAt` by `+triage_extend_seconds` (default `180s`) at most once (`TriageExtended = true`; second call returns `ErrTriageAlreadyExtended`).
   - Unconditional 15s `reconcileTriage` promotes expired `"triaging"` records to `"needs_decision"` with a timeout diagnosis.
   - `lotan supervisor escalation update <id> --escalate` explicitly promotes `"triaging"` → `"needs_decision"` once the LLM confirms a genuine human gate.
2. **Headless `lotan ask` triage (`prompt_panes.go`, `question_triage.go`, `runner.go`):**
   - Remove the `Prompts.Launcher == nil` early-return guard so question triage runs on headless thin hosts too.
   - Pushed `flow="question", kind="worker-question"` wakes trigger immediate triage; the 15s poll stays as reconnect backstop.
   - Question triage uses the same delivery-anchored SLA (`question_triage_timeout_seconds`, default `240s`, `600s` queue backstop, 1x `+180s` extend).
   - When triage escalates or expires: if `Launcher != nil`, open the interactive prompt pane; if `Launcher == nil`, upsert a `"needs_decision"` escalation (`Flow: "question"`, `SuggestedAction: "reply"`, `Target: question_id`). When the question disappears from `PendingQuestions`, auto-resolve its headless escalation.
3. **Configurable ACP `mcpServers` (`internal/config/supervisor.go`, `internal/supervisorrun/agy_acp.go`):**
   - Local-only `[[supervisor.runtime.mcp_servers]]` (refused in committed `.agents/lotan.toml`) supporting `stdio` (`command`, `args`, `env`, `env_from`) and `http`/`sse` (`url` without userinfo, `headers_from`).
   - `AgyACPDriver` resolves `env_from`/`headers_from` from host env, registers resolved secret values in `stderrRing.secrets`, and passes `mcpServers` in `session/new`.

## 6. CLI, Hub UI & Supervisor Skills

- **CLI (`internal/cli/`):** Read-only `fleet`, `repos`, `drains`, `leases`, `bead list|show`, `run pane|logs` (dispatched ahead of `supervisor run` without breaking `supervisor run [--id ID]`); governed `drain add`, `clear-exhausted`, `kill-pane`, `lease abort`, `bead create --dedup-key|--fixes-bead|--override`; local `triage extend` and `escalation list --disposition triaging` / `update --escalate`. Never duplicates `lotan-6u2ms` (`unblock`, `bead close`) or PR #540 (`vault probe|status|seed`).
- **Hub UI (`internal/hubui/web/`, owned by `ux-designer`):** `Supervisors.tsx` strictly excludes `"triaging"` from operator attention badges and the Needs Decision panel, rendering a quiet collapsible secondary "Triaging" section below Parked showing deadline and extended state. Verified with `mise run hubui:verify` (WCAG 2.2 AA).
- **All 6 supervisor skills (`.lotan/skills/lotan-supervisor*.md`):** Restore full pre-thin-shell operational parity across `lotan-supervisor`, `unblock`, `deploy`, `closeout`, `alerts`, and `vault` (coordinating `vault` cleanly with PR #540), codifying the 3-way LLM judge, isolated read-only diagnostic subagent contract (local read-only tools + Hub read verbs + ACP MCPs; zero mutating verbs, zero secret reads), `"triaging"` SLA + 1x extend, and governed verbs. Validated via `mise run go:adapters:render`, `mise run go:skills:lint`, and mandatory live `lotan skill eval`.

## 7. Failure Modes, Compatibility & Rollback

- **Version skew:** Older workers return `ERROR_CODE_UNSUPPORTED` → HTTP `501 unsupported` on `PaneTail`/`RunEvents`; older supervisors ignore proto3 unknown fields (`SupervisorInfo` 18, `SupervisorEscalation` 20–22) and treat `severity="actionable"` pushed questions safely; older `runtime-state.json` files default empty disposition to `"needs_decision"`.
- **Fail-open safety:** Driver crash, prompt error, queue starvation (`10m`), or SLA expiry (`240s` + optional 1x `180s`) always promotes `"triaging"` items to `"needs_decision"` so no real operator block can hide silently.
- **Anti-thrash & guardrail defense:** Server-side `hub_supervisor_budgets` caps (shared between LLM and `UnblockFlow`), open fix-bead `dedup_key` collision checks, and `never_unattended`/`needs-human`/`needs-spec` refusals prevent infinite loops even if a prompt misbehaves.
- **Config/binary rollback:** Setting `triage_timeout_seconds = 0` and `question_triage_timeout_seconds = -1` restores immediate paging without binary rollback; rolling back `lotan-server` to v4 leaves the additive `hub_supervisor_budgets` table benignly untouched.

## 8. Testing Strategy & `## IT Impact`

Per [`docs/testing.md`](../../../docs/testing.md), fast unit tests cover SQLite store queries, Dolt `List`/`Comments`, secret scrubbing, budget/dedup/guardrail combinatorics, state-machine SLA transitions, CLI parsing, and Vitest UI filters. Real compiled seams are protected by two new Tier-1 integration journeys and one Tier-2 Postgres update (zero `time.Sleep`; Tier-1 total 41 → 43, within 25–45 target):

## IT Impact

| Action | IT ID | File | Boundary | Seam & Binding |
| --- | --- | --- | --- | --- |
| `add` | `IT-HUB-18` | `internal/itest/seam_hub_test.go` | `hub` | Real `lotan-server` (SQLite) + fake Dolt SQL + real worker-mode `lotan` loop: scoped `RoleSupervisor` `/repos` & `/clients` filtering; `GET /beads` & `/beads/{id}` with scrubbed comments; `PaneTail`/`RunEvents` relay (and `501 unsupported` fallback); `drain add` & `bead create --drain` `409 guardrail-blocked`; `hub_supervisor_budgets` 24h caps (`409 budget-exceeded`) across `fix_bead`, `clear_exhausted` (shared with `UnblockFlow`), `kill_pane`, `lease_abort` + `RoleAdmin` override / `RoleSupervisor` `403`; `dedup_key` `409 duplicate-fix-bead` returning `existingBeadId`; immediate `SupervisorWake` (`flow="question"`) push on new worker `lotan ask`; secret redaction across audit/notes/relays. Bound initially via `Invariant: "wiring:supervisor-llm-unblocker-judge-hub"` (rebind to canonical `SpecRefs` on archive). |
| `add` | `IT-SUP-12` | `internal/itest/seam_supervisor_test.go` | `supervisor` | Real compiled `lotan supervisor run` (headless, `Launcher == nil`) + `lotan-server` + `agy` shim (`shims_test.go`; exact fake-clock `240s`/`600s`/`+180s` math stays in `internal/supervisorrun/runner_test.go`): judgeable wake seeds `"triaging"` (excluded from `OpenEscalations`, counted in `TriagingEscalations`); real `lotan supervisor triage extend` extends once and refuses 2nd call; short `triage_timeout_seconds` fails open to `"needs_decision"`; `escalation update --escalate` promotes `"triaging"` to `"needs_decision"`; headless Hub-pushed `lotan ask` triages, opens `"needs_decision"` escalation on timeout/escalate, and auto-resolves once answered; `agy` shim verifies configured `mcpServers` in `session/new` with `env_from` values redacted from stderr; committed `.agents/lotan.toml` triage/MCP keys exit `2`. Bound initially via `Invariant: "wiring:supervisor-llm-unblocker-judge-runtime"` (rebind to canonical `SpecRefs` on archive). |
| `update` | `IT-LIVE-04` | `internal/itest/live/seam_postgres_live_test.go` | `live` | Extend Postgres Tier-2 journey to exercise migration v5 `hub_supervisor_budgets` CRUD (both hub-repo scoped with `hub_repo_id` non-NULL and standalone `"client:<id>"` with `hub_repo_id` NULL), rolling-window counts, `FindActiveBudgetByDedup`, and `ON DELETE CASCADE` on repo deletion. |
