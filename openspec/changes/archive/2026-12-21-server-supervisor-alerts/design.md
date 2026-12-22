# Design: Server-Hosted Supervisor Flows & LLM Alert Delegation (`server-supervisor-alerts`)

## 1. Architectural Route Comparison & Load-Bearing Assumptions

### Durable flow state route comparison
- **Route A (Chosen): Single `hub_flow_state` JSON-document table in `hubstore` migration v3**, keyed by `(flow_name, state_key)` (e.g. `('alerts', 'poll:<src>')`, `('alerts', 'webhook:<src>')`, `('renovate', 'default')`).
  - Identical SQLite + Postgres DDL (zero dialect divergence), automatically inherited by `hubserver.NotifyStore`, isolates per-source webhook pushes from poll ticks, and lets internal schema-versioned flow state evolve without DDL migrations.
- **Route B (Rejected): Normalized typed tables** (`hub_alert_sources`, `hub_alert_processed`, `hub_alert_episodes`, `hub_renovate_prs`). Adds 4 tables and 15+ store methods across SQLite/Postgres/fakes with no SQL query consumer (`hub_action_audit` already serves queryable audit rows).
- **Route C (Rejected): JSON files under `--workspace-dir`.** Fails stateless Kubernetes restarts and Postgres-backed deployments.

### Load-bearing assumptions
1. Single active `lotan-server` writer per `hubstore` (`internal/hubstore/store.go:24`); per-source in-process mutexes in `AlertsFlow` and `Host` per-flow semaphores serialize writes without distributed row locks.
2. Untrusted-repo isolation remains absolute: `lotan-server` never executes scripts, git hooks (`core.hooksPath=/dev/null`), or `transport = "command"` alert sources; `openspecarchive` and `blastradius` execute Go-native.
3. Pure-Go `hubforge.Client` is the sole server forge; `CloseoutFlow` and `RenovateFlow` require `[forge]` or `--forge-*` and never invoke `gh`.
4. No protobuf/wire changes are needed; existing `SupervisorConnect`, `SupervisorWake`, `PaneDigest`, `ClearExhausted`, `DrainAdd`, `KillPane`, and `ResetBranch` cover every server-to-worker and server-to-supervisor interaction.

---

## 2. `hubstore` Migration v3 (`internal/hubstore/`)

Append `version: 3` to `migrations` in `internal/hubstore/migrations.go` (shared `statements`, identical on SQLite and Postgres):
```sql
CREATE TABLE hub_flow_state (
  flow_name      TEXT NOT NULL,
  state_key      TEXT NOT NULL,
  schema_version INTEGER NOT NULL DEFAULT 1,
  state_json     TEXT NOT NULL DEFAULT '{}',
  updated_at     TEXT NOT NULL,
  PRIMARY KEY (flow_name, state_key)
)
```

Add to `internal/hubstore/supervisor_state.go` (`SupervisorStateStore`, embedded in `Store` and inherited by `hubserver.NotifyStore`):
```go
type FlowState struct {
	FlowName      string
	StateKey      string
	SchemaVersion int
	StateJSON     string // "{}" when empty
	UpdatedAt     time.Time
}

GetFlowState(ctx context.Context, flowName, stateKey string) (FlowState, error) // ErrNotFound when absent
PutFlowState(ctx context.Context, fs FlowState) error                           // ON CONFLICT DO UPDATE
ListFlowStates(ctx context.Context, flowName string) ([]FlowState, error)       // ORDER BY state_key
DeleteFlowState(ctx context.Context, flowName, stateKey string) error           // idempotent no-op if absent
```

---

## 3. `--supervisor-config` Schema, Secret Sourcing & Fail-Closed Validation

Anchor: `internal/hubcmd/supervisor_config.go`, `internal/hubcmd/hubcmd.go`. Unknown keys continue to fail closed (`md.Undecoded()` → exit `2`).

### Trusted TOML surface
- `[guardrails]`: `never_unattended = [...]`.
- `[flows.<name>] enabled = true|false`: allowed names `vault`, `alerts`, `unblock`, `closeout`, `renovate`, `deploy`. Default `false`, except `vault` retains default `true` when `[vault]` is present (backwards-compatible).
- `[alerts]`: `poll_interval` (Go duration `60s..24h`) XOR `poll_interval_seconds` (`60..86400`, default `600`), `lookback_hours` (`1..168`, default `24`), `drain_mode` (`auto|ask|bead-only`, default `auto`), `max_drain_priority` (`0..4`), `noise_rewake_occurrences` (`0` disables or `1..1000`, default `5`), `noise_rewake_cooldown` (Go duration `1m..168h` in whole minutes, default `"6h"`).
- `[alerts.sources.<name>]`: `enabled`, `provider` (`discord|datadog|slack|custom`), `transport` (`http|mcp`; `command` refused on server), `endpoint`, `server`, `credential_env` XOR `credential_file` XOR `[alerts.sources.<name>.oidc]`, `channel_patterns`, `exclude_channels`, `target_repo` (`hub_repo_id` or `owner/repo`), `channel_repos`, `drain_mode`, `max_drain_priority`, `parent_epic`.
- `[alerts.sources.<name>.oidc]`: `issuer` XOR `token_url`, `client_id_env` XOR `client_id_file`, `client_secret_env` XOR `client_secret_file`, `token_auth_method` (`client_secret_basic|client_secret_post`), `scopes`, `audience`.
- `[alerts.webhooks.<name>]`: name matches `^[a-z0-9][a-z0-9._-]{0,63}$`, `enabled` (default `true`), `secret_file` XOR `secret_env`, optional `channel` (defaults to `<name>`), `channel_patterns`, `exclude_channels`, `target_repo`, `channel_repos`, `drain_mode`, `max_drain_priority`, `parent_epic`.
- `[unblock]`, `[closeout]`, `[renovate]`, `[deploy]` (including optional `default_adapter` validated against `[deploy.adapters]`).
- `[repos."owner/repo"]`: optional per-repo overrides (`guardrails.never_unattended` unioned with top-level; `closeout.{enabled,terminal_gate}`; `renovate.{enabled,auto_merge_majors,merge_method,max_fix_attempts,authors,labels}`; `deploy.{enabled,require_approval,adapter}`). Keys normalized lowercase.

### Live-rotating secret sourcing (`*_file` vs `*_env`)
- At parse time: `*_file` paths expand `~` via `expandHome` with **no disk I/O**.
- At use time (OIDC token mint, HTTP feed poll, webhook auth): opened via symlink-following `os.Open` + `io.LimitReader(f, 4096+1)` (matching `hubforge/auth.go` so Kubernetes `..data` Secret swaps take effect live without pod restart), whitespace-trimmed, rejected if empty or containing control/whitespace chars, never echoed in logs or errors.

### Fail-closed startup checks (exit `2`)
1. Unknown flow name under `[flows.*]`, or `[flows.vault] enabled = true` without `[vault]`.
2. `[flows.alerts] enabled = true` with zero enabled `[alerts.sources.*]` and zero enabled `[alerts.webhooks.*]`; or `[alerts.webhooks.*]` configured while `[flows.alerts]` is disabled.
3. Any `[alerts.sources.*]` with `transport = "command"`.
4. Any enabled HTTP alert source or webhook with neither `target_repo` nor `channel_repos`.
5. Credential XOR violations (`credential_env`/`credential_file`/`oidc`; OIDC `client_id_*` / `client_secret_*`; webhook `secret_file`/`secret_env`).
6. `SupervisorConfig.ValidateWithRuntime(hasForge bool)` in `hubcmd.go`: `[flows.closeout]` or `[flows.renovate]` enabled without server forge (`[forge]` or `--forge-*`).
7. `[deploy] default_adapter` or `[repos.<r>.deploy] adapter` naming an unknown adapter.

---

## 4. `internal/config`, `internal/oidcclient`, and `internal/supervisorflows`

- **`internal/config/supervisor.go`**:
  - Add `CredentialFile` to `AlertSource` (mutually exclusive with `CredentialEnv` and `OIDC`).
  - Add `ClientIDFile`, `ClientSecretFile` to `AlertSourceOIDC` (exact XOR with `*_env`).
  - Add `NoiseRewakeOccurrences` (default `5`, `0` or `1..1000`) and `NoiseRewakeCooldownMinutes` (default `360`, `1..10080`) to `SupervisorAlerts`.
- **`internal/oidcclient/provider.go`**:
  - Add `ClientIDFile`, `ClientSecretFile` to `Config` and optional `ReadFile` test seam to `Options`.
  - Resolve credentials per `Token`/`mint` via env or symlink-following capped 4 KiB file read (live rotation, no secret echo in errors).
- **`internal/supervisorflows/alerts_feed.go`**:
  - Forward `ClientIDFile`/`ClientSecretFile` to `oidcclient.Config`; support fail-closed `CredentialFile` read alongside `CredentialEnv`.
- **`internal/supervisorflows/alerts.go`**:
  - Add `AlertsWakeRecurringNoise = "alert-recurring-noise"`.
  - Add `AlertsStateStore` (`LoadSource`, `SaveSource`, `ListSources`, `DeleteSource`) and optional `StateStore` field on `AlertsFlow`. When `nil`, keep existing local `alerts-state.json` + `flock` path unchanged.
  - Partition poll state (`poll:<name>`) from webhook state (`webhook:<name>`) under per-key mutex; `Tick` prunes only disabled `poll:*` keys and never touches `webhook:*`.
  - Extend `alertState` with `OccurrencesSinceWake`, `LastWakeAt`, `TotalOccurrences` (`omitempty`):
    - Resolution clears `ss.Alerts[key]` (resetting all counters) and comments resolution on open bead.
    - New firing (`bead == nil && !as.Woken`) sets `LastWakeAt = now`, `OccurrencesSinceWake = 0`, `TotalOccurrences++`, emits `new-alert`.
    - Firing on open bead (`bead != nil`) increments `Pending`, `TotalOccurrences`, `OccurrencesSinceWake`; posts rate-limited `[alert-watch] Still firing` comment; if `NoiseRewakeOccurrences > 0 && OccurrencesSinceWake >= NoiseRewakeOccurrences && now.Sub(lastWake) >= cooldown`, emits `WakeException{Kind: AlertsWakeRecurringNoise, Severity: WakeEscalate, Repo: repo, Target: bead.ID, ...}` with timestamped `DedupKey` and resets `OccurrencesSinceWake = 0`, `LastWakeAt = now`.
  - Expose `AlertsFlow.IngestMessages(ctx, env, sourceName, stateKey, src, msgs) (AlertsIngestResult, error)` sharing the exact filter/route/dedup/comment/re-wake/wake pipeline with `Tick`, and add optional `GuardrailsForRepo func(repo string) config.Guardrails` on `AlertsFlow` so per-repo `[repos.<r>.guardrails]` tokens apply alongside global `[guardrails]`.
- **`internal/supervisorflows/deploy.go`**:
  - Add optional `RequireApproval *bool` and `NeverUnattended []string` fields on `DeployBead`, honored in `DeployFlow.publish` and `DeployFlow.settle` (unioning per-bead `NeverUnattended` with `env.Guardrails.NeverUnattended` and overriding `env.Config.Deploy.RequireApproval` when non-nil) so per-repo deploy/guardrail overrides fail closed.
- **`internal/supervisorflows/renovate.go`**:
  - Add `RenovateStateStore` (`Load`, `Save`) and optional `StateStore` on `RenovateFlow` (local `renovate-state.json` preserved when `nil`).

---

## 5. Server-Side Flow Adapters & Coexistence (`internal/hubsupervisor/`, `internal/hubforge/`, `internal/hubcloseout/`)

Shared helper `resolveRepo(ctx, st, ref)` matches `hub_repos` by exact `HubRepoID` then case-insensitive `RepoName` (`owner/repo`).

1. **`AlertsFlow` (`alerts_adapter.go`)**:
   - `HubAlertsStateStore` → `hub_flow_state` (`flow_name = "alerts"`).
   - `DoltAlertBeads` → `doltbeads.Unfinished` (filtering `source:<name>`) and `doltbeads.Comment`.
   - `WebhookRegistry` → constant-time symlink-friendly `secret_file`/`secret_env` check + `AllowsSupervisor` repo-scope check.
   - `Host.IngestAlertWebhook(ctx, source, msgs)` → calls `AlertsFlow.IngestMessages` (`stateKey = "webhook:" + source`), normalizes each returned wake with `w.Normalize(supervisorflows.AlertsFlowName, h.o.Now())`, and routes through `Host.route` (`WakeSink` + `Replay` buffer).
   - `AlertsFeedClient{Home: ""}` keeps OIDC token cache in memory only (no `~/.lotan` writes on server). MCP sources emit `alerts-mcp-poll` `SupervisorWake` to connected thin supervisors.
2. **`UnblockFlow` (`unblock_adapter.go`)**:
   - `HubActionRelay` wraps `ServiceRelay` + `hubstore` + `Registry` + `Trackers` + `Dispatcher.Wake()` + `Guardrails`. Routes `DrainAdd` for hub-dispatched repos (`"hub:<id>"` or `Registry.Dispatched(clientID)`) directly to `hub_drains` (refusing `needs-spec`, `needs-human`, `never_unattended`) + `hub_action_audit` + `Dispatcher.Wake()`; relays standalone clients via `ServiceRelay`.
   - `ServerUnblockSource`: reads live clients from `Registry.List`/`State`, queries `Request_PaneDigest` over `Caller.Call` (ignoring `ErrRelayUnsupported` once-logged), computes per-repo blocked drained beads once per `hubRepoID` (`ClientID: "hub:" + repo.HubRepoID`) from `hub_drains` + `doltbeads`, and delegates `ResetBranch` to `RelayUnblockSource` (sharing `hub_reset_counters` `reset:<repo>:<branch>`).
3. **`CloseoutFlow` (`closeout_adapter.go`, `hubforge/client.go`, `hubcloseout/archive.go`)**:
   - Export pure-Go `CIState`, `MarkReady`, and `CreatePR` on `*hubforge.Client`.
   - Add `Mirrors.AcquireWorktree(ctx, repo, ref) (*ManagedWorktree, error)` (idempotent `Close()` releasing per-repo mutex + pruning detached hookless worktree); refactor `WithWorktree` onto it.
   - `ServerCloseoutSource` enumerates drained epics in closeout stages (`pr-open`, `awaiting-release-pr`, `release-failed`) and finished research drains (`set_by == "research"`, 0 unfinished children); `CloseEpic` closes in Dolt + removes drain idempotently + publishes `ChangeDrains`.
   - `ServerCloseoutGit` uses `Mirrors.WithContext` (`ChangeActive`) and `Mirrors.AcquireWorktree` + Go-native `openspecarchive.Archive` + merge-only `git merge --no-edit` + fast-forward push + `hubforge.Client.CreatePR`. `ServerCloseoutGH` delegates directly to `hubforge.Client`.
4. **`RenovateFlow` (`renovate_adapter.go`)**:
   - `HubRenovateStateStore` → `hub_flow_state` row `("renovate", "default")`.
   - `DoltFixBeads` → `doltbeads.Unfinished` (`renovate-fix`) + `doltbeads.Create`.
   - `ServerRenovateTargets` → `hubstore.ListRepos` merged with `[repos.<name>.renovate]` / `[repos.<name>.guardrails]`, bound to `ServerForge` (release-train gated) and `ClientID: "hub:" + repo.HubRepoID`.
5. **`DeployFlow` (`deploy_adapter.go`, `adapters.go`, `host.go`)**:
   - `ServerDeploySource` (`DeploySource` + `DeployAttester`): scans `hub_drains` + `hub_leases` + `doltbeads` (returning `*DeployListError` on partial repo failures), uses stable `DeployBead.ClientID = repo.HubRepoID` for card IDs and real worker `ClientID`s on `DeployDependent`, populates per-repo `DeployBead.RequireApproval` and `DeployBead.NeverUnattended` from `[repos.<r>.deploy]`/`[repos.<r>.guardrails]`, evaluates Go-native `blastradius.Evaluate`, reads `HeadCommit` via `Mirrors.WithContext`, and persists attestations via `doltbeads.SetMetadata` + `Comment`.
   - Add `Approvals.OnChange` callback wired to `ChangeApprovals` SSE, wire `DeployRunner` into `Host` when `[flows.deploy]` + adapters are configured, and add buffered `Host.QueueApprovalDecided(a)` drained inside `Host.Run` so HTTP `/decide` never blocks on deploy execution.

### Concurrent coexistence invariants (all 6 flows + `hubcloseout.Runner` + `ReleaseTrainWatcher` + `PRCloseoutWorker` + `Dispatcher`)
- **Mirror locking:** Every git/mirror consumer acquires per-repo `Mirrors.lock(hubRepoID)`; `DirectForges` (`hubforge`) never touches mirrors → zero lock contention or deadlock.
- **`CloseoutFlow` vs `hubcloseout.Runner` & `PRCloseoutWorker`:** `hubcloseout.Runner` opens missing PRs, advances `closeout_json`, and closes post-release epics; `CloseoutFlow` archives OpenSpec, merges `origin/main` (merge-only), normalizes titles, merges PRs through `ServerForge` (release-train gate), and nudges/merges Release Please PRs. Both use hookless worktrees, fast-forward-only pushes, and idempotent Dolt close / drain removal.
- **Approvals isolation:** Disjoint ID prefixes (`deploy-*` owned by `DeployFlow`, random hex for ad-hoc `POST /deploy`, `release-train-*` for watcher); first-decision-wins enforced in SQL `WHERE status = 'pending'`.
- **Flow state isolation:** Partitioned by `(flow_name, state_key)` (`poll:*`, `webhook:*`, `default`) with per-key in-process mutexes.

---

## 6. Push Webhook Route (`internal/hubserver/`)

- Expose `(*Server).Call(ctx, clientID, req) (*hubpb.Reply, error)` in `http.go` (delegating to `s.svc.Call`).
- Register `POST /api/v1/alerts/webhook/{source}` via `Options.AlertWebhooks` (`AlertWebhookHandler`: `Authenticate(ctx, source, token) (bool, error)`, `AllowsSupervisor(ctx, source, allowsRepo func(string) bool) (bool, error)`, `Ingest(ctx, source string, msgs []supervisorflows.AlertsFeedMessage) (supervisorflows.AlertsIngestResult, error)` — using shared types so `hubserver` and `hubsupervisor` stay parallel-compilable).
- **Scoped auth in `requireAuth` (`auth.go`):**
  1. Hub auth (`RoleAdmin` allowed; `RoleSupervisor` allowed if `AllowsSupervisor` passes; `RoleWorker` → `403` audited denied).
  2. If unauthenticated and `Authorization: Bearer <tok>` present, check `AlertWebhooks.Authenticate(ctx, source, tok)` in constant time; on match attach `Principal{Role: "webhook", Name: "webhook:" + source}` strictly for this route. Webhook secrets are never consulted by `httpPrincipal` or `grpcPrincipal` (fail `401` on all other routes and other `{source}` names).
- **Grafana/Alertmanager parser (`alerts_webhook.go`):** 1 MiB body cap (`413`), max 200 alerts (`400`), accepts `alerts[]` (`status: firing|resolved`, `fingerprint`, `labels`, `annotations`, `startsAt`, `endsAt`, `generatorURL`, `valueString`), assigns unique per-delivery `m.ID = "wh:" + deliveryID + ":" + i` and `m.Timestamp = now` so repeat Grafana notifications for a still-firing alert are not dropped by `Processed` and properly count toward `alert-recurring-noise`. Every call writes `hub_action_audit` (`action = "alert.webhook"`) and returns `200 {"source", "received", "processed", "wakes"}`.

---

## 7. Supervisor Skills & Behavioral Evals (`.lotan/skills/`)

- Update `.lotan/skills/lotan-supervisor.md` and `.lotan/skills/lotan-supervisor-alerts.md`:
  - Require delegating every `new-alert` and `alert-recurring-noise` wake (both Grafana alerts and GitHub CI/drift held-plan alerts) to an isolated **read-only diagnostic subagent (`capable` tier)** that gathers live evidence (Grafana/Loki/Prometheus/Tempo, CI run logs / held plan details, existing beads/PRs) before any bead write.
  - Specify `alert-recurring-noise` triage: compare live evidence against the open bead, update the bead via `lotan supervisor bead update`, and always update or create a durable escalation record.
  - Mandate `lotan supervisor escalation record|update` for every `needs-human` alert bead, held-plan operator action, or `alert-recurring-noise` wake (never leave only in chat prose; never auto-drain `needs-human`/`never_unattended`).
- Modernize `.lotan/skills/lotan-supervisor-alerts/evals/` (fixtures, `evals.json`, `graders/check.py`) from legacy `bd` calls to thin-supervisor `lotan supervisor` verbs + new cases for diagnostic subagent delegation, `alert-recurring-noise`, held-plan CI drift, and `needs-human` escalations. Run `mise run go:adapters:render && mise run go:adapters:check`, `mise run go:skills:lint`, and mandatory `lotan skill eval prepare/run/score` per `AGENTS.md`.

---

## 8. Testing Strategy & IT Impact

Per `docs/testing.md`, unit tests remain the default boundary for config validation, OIDC/file secret loading, recurring-noise math, webhook auth/parsing, and flow adapters (`mise run go:test:race`).

## IT Impact

- **Action:** `add` 2 Tier-1 journeys in `internal/itest/seam_hub_test.go` (34 → 36 Tier-1 scenarios, within the 25–45 budget) and `update` 1 Tier-2 journey in `internal/itest/live/seam_postgres_live_test.go`.
- **`IT-HUB-08`** (`Boundary: "hub"`, `SpecRefs: [openspec/specs/lotan/supervisor-server-actions/spec.md#Authenticated alert push webhook and recurring-noise re-wake, openspec/specs/lotan/supervisor-server-actions/spec.md#Symlink-friendly file and environment secret sourcing for alert feeds and webhooks]`): compiled `lotan-server` with `[flows.alerts]` hosting a loopback OIDC HTTP feed (symlink-swapped `client_secret_file`) + Grafana push webhook (`secret_file`), verifying token isolation (`200`/`401`/`403`), `SupervisorConnect` wakes (`new-alert`, `alert-recurring-noise`, resolution), and `hub_flow_state` survival across process restart.
- **`IT-HUB-09`** (`Boundary: "hub"`, `SpecRefs: [openspec/specs/lotan/supervisor-server-actions/spec.md#Opt-in server-hosted deterministic supervisor flows and durable flow state, openspec/specs/lotan/supervisor-server-actions/spec.md#Safe coexistence of server-hosted flows over shared hub backends]`): verifies fail-closed exit `2` without forge, then runs all 6 flows + `release_train.watch` concurrently over loopback Dolt + fake GitHub REST + real bare Git upstream (release-train hold, Renovate fix bead + drain, DeployFlow card → approve → `DeployRunner`, UnblockFlow pane digest/clear).
- **`IT-LIVE-04` (update):** add `hub_flow_state` migration v3 `PutFlowState`/`GetFlowState`/`ListFlowStates`/`DeleteFlowState` check on real Postgres.
- Zero `time.Sleep` in `internal/itest/`; pass `mise run go:test:it` and `mise run go:it:audit`.
