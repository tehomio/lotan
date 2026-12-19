# Design: Managed Supervisor Runtime (`supervisor-runtime`)

## Architecture & Component Diagram

```
                      +-----------------------------------+
                      |          lotan-server Hub         |
                      |  HubService (gRPC + bearer auth)  |
                      |  HTTP+SSE /api/v1/supervisors/*   |
                      +--------+-----------------+--------+
                               ^                 |
       Outbound gRPC           |                 | HTTP + SSE (session cookie)
       SupervisorConnect       |                 v
       (works across NAT)      |        +-----------------+
                               |        | hubui (React)   |
+------------------------------+--+     | /supervisors    |
| lotan supervisor run (Go)       |     | Supervisors.tsx |
| package internal/supervisorrun  |     +-----------------+
|                                 |
|  +---------------------------+  |     +---------------------------+
|  | Deterministic Loops       |  |     | lotan supervisor attach   |
|  | - Heartbeat (Hub + local) |  |     | (local TUI client)        |
|  | - Vault renew (opt-in)    |  |     +-------------+-------------+
|  | - /tmp cleanup (>70/80%)  |  |                   |
|  | - 10m status snapshot     |  |    Unix socket (0600 in 0700 dir)
|  +------------+--------------+  |    ~/.lotan/supervisor/attach.sock
|               | anomalies/wakes |                   |
|               v                 |<------------------+
|  +---------------------------+  |
|  | Orchestrator & Event Bus  |<---> ~/.lotan/supervisor/runtime-state.json
|  | - Wake coalescing         |  |   (0600, flock, atomic WriteFileAt)
|  | - Approval state machine  |  |
|  | - Recycle gate (deferred  |  |
|  |   if subagents/approvals) |  |<--- PluginRegistry interface
|  +------------+--------------+  |     (wired to supervisor-plugins)
|               | HarnessDriver   |
|               v                 |
|  +---------------------------+  |
|  | PiRPCDriver               |  |
|  | (stdin/stdout NDJSON)     |  |
|  +------------+--------------+  |
+---------------+-----------------+
                | subprocess (LOTAN_SUPERVISOR_RUNTIME=1)
                v
+---------------------------------+
| pi --mode rpc                   |
|  + Lotan Pi extension           |
|    src/supervisor-context.ts    |
|    - on("session_before_compact") -> cancel: true
|    - on("context") -> chunked trim 70k -> 45-50k
|      (pin system + skills + compact state)
+---------------------------------+
```

### Route Trade-offs Considered

1. **Recommended — Go runner owning `pi --mode rpc` + outbound Hub gRPC `SupervisorConnect`:** Clean separation of deterministic Go loops from LLM judgment turns, zero pane scraping, NAT-friendly outbound gRPC matching `internal/hubclient`, and structured Hub UI + local Unix TUI.
2. **Rejected — Extending pane-based `[compact]` + WebSocket terminal attach:** Keeps fragile keystroke injection, cannot cleanly suppress lossy auto-compaction or separate deterministic plumbing from LLM turns, and forces operators to parse raw terminal output for deploy approvals. (Would only be preferable if Pi lacked `--mode rpc`.)
3. **Rejected — Running the supervisor inside `lotan-server`:** Couples hub availability to workstation credentials (Vault, SSH, local git/bd, MCP servers) and breaks multi-host supervision.

---

## Core Interfaces & Contracts

### 1. Local-only Configuration (`internal/config/supervisor.go`)

Add `Runtime SupervisorRuntime` (`toml:"runtime"`) to `config.Supervisor` (strictly local-only; absent from `committableKeys`, refused before decode in `.agents/lotan.toml`).

```go
type SupervisorRuntime struct {
    Harness            string     `toml:"harness"`              // default "pi"
    Command            StringList `toml:"command"`              // default ["pi", "--mode", "rpc"]
    Model              string     `toml:"model"`                // optional model override
    TrimHighTokens     int        `toml:"trim_high_tokens"`     // default 70000 (range 20000..400000)
    TrimTargetTokens   int        `toml:"trim_target_tokens"`   // default 48000 (< TrimHighTokens)
    IdleRecycleMinutes int        `toml:"idle_recycle_minutes"` // default 45 (0 disables idle recycle)
    StatusIntervalSec  int        `toml:"status_interval_sec"`  // default 600 (60..86400)
    TmpCleanupEnabled  bool       `toml:"tmp_cleanup_enabled"`  // default true
    VaultRenewEnabled  bool       `toml:"vault_renew_enabled"`  // default false (opt-in)
    VaultAddress       string     `toml:"vault_address"`        // optional; never holds token
}
```

Standalone loader `config.LoadSupervisorRuntime(home string) (SupervisorRuntime, error)` mirrors `LoadSupervisorAlerts` and `LoadSupervisorRenovate` (`internal/config/supervisor.go`), reading `~/.lotan/config.toml` through `readUserGlobalLayer`. Path helpers added to `internal/config/supervisor.go`:
- `SupervisorRuntimeStatePath(home)` -> `~/.lotan/supervisor/runtime-state.json`
- `SupervisorAttachSocketPath(home, id)` -> `~/.lotan/supervisor/attach-<sanitized-id>.sock` (with `attach.sock` symlink-free default when a single default supervisor runs)

`[compact]` (`internal/config/types.go`) is untouched and remains exclusively for legacy single-repo scheduler panes.

### 2. Harness Driver Boundary & Pi RPC Driver (`internal/supervisorrun/driver.go`, `pi_rpc.go`)

```go
type DriverEventKind string

const (
    EventAgentStart    DriverEventKind = "agent_start"
    EventAgentEnd      DriverEventKind = "agent_end"
    EventTextDelta     DriverEventKind = "text_delta"
    EventMessageEnd    DriverEventKind = "message_end"
    EventToolStart     DriverEventKind = "tool_start"
    EventToolEnd       DriverEventKind = "tool_end"
    EventContextStats  DriverEventKind = "context_stats"
    EventSubagentState DriverEventKind = "subagent_state"
    EventProcessExit   DriverEventKind = "process_exit"
)

type DriverEvent struct {
    Kind         DriverEventKind
    Timestamp    time.Time
    Text         string
    ToolName     string
    SubagentID   string
    SubagentInfo *SubagentRecord
    Context      *ContextMeter
    Err          string
}

type HarnessDriver interface {
    Start(ctx context.Context, env []string) error
    Prompt(ctx context.Context, text string) error
    Steer(ctx context.Context, text string) error
    Abort(ctx context.Context) error
    NewSession(ctx context.Context, bootstrapPrompt string) error
    TrimContext(ctx context.Context) error
    Events() <-chan DriverEvent
    Close(ctx context.Context) error
}
```

**`PiRPCDriver`** spawns `pi --mode rpc` (or configured `Command`) with `LOTAN_SUPERVISOR_RUNTIME=1`, `LOTAN_SUPERVISOR_STATE_FILE`, `LOTAN_SUPERVISOR_TRIM_HIGH_TOKENS`, and `LOTAN_SUPERVISOR_TRIM_TARGET_TOKENS` in the subprocess env (never passing Hub bearer tokens or Vault tokens).
- Writes NDJSON commands (`prompt`, `steer`, `abort`, `new_session`, `get_state`) to stdin under a mutex; correlates request IDs with `response` lines.
- Parses stdout NDJSON events into `DriverEvent` on a bounded channel; stderr is captured to a ring buffer for diagnostics (scrubbed of secret patterns).
- Tracks `activeTurn` boolean from `agent_start`/`agent_end`. On unexpected subprocess exit, emits `EventProcessExit` so the runner restarts with exponential backoff (1s → 30s) and re-hydrates from `runtime-state.json`.

### 3. Externalized Operational State (`internal/supervisorrun/state.go`)

Stored at `~/.lotan/supervisor/runtime-state.json` (`0600` inside `0700` `~/.lotan/supervisor/`), using the exact `fspath.OpenPrivateDir`, `fspath.CreatePrivateRegular`, `unix.Flock` (`runtime-state.lock`), and atomic `fspath.WriteFileAt` pattern from `internal/supervisor/registry.go`.

```json
{
  "schema_version": 1,
  "supervisor_id": "host:default",
  "updated_at": "2026-12-16T18:00:00Z",
  "session_generation": 4,
  "plugin_fingerprint": "a1b2c3...",
  "recycle_pending": false,
  "recycle_reason": "",
  "context": {
    "estimated_tokens": 52400,
    "trim_high_tokens": 70000,
    "trim_target_tokens": 48000,
    "trim_count": 3,
    "last_trim_at": "2026-12-16T17:50:00Z"
  },
  "active_skills": ["lotan-supervisor", "lotan-supervisor-alerts"],
  "active_plugins": [
    {"name": "alerts", "version": "1", "enabled": true}
  ],
  "in_flight_subagents": [
    {
      "id": "sub-1",
      "kind": "deploy",
      "repo": "/path/to/repo",
      "target": "epic-123",
      "persona": "release-mechanic",
      "started_at": "2026-12-16T17:55:00Z",
      "status": "running"
    }
  ],
  "pending_approvals": [
    {
      "id": "apr-1",
      "kind": "deploy",
      "repo": "/path/to/repo",
      "summary": "Deploy service X to prod",
      "details": "...",
      "created_at": "2026-12-16T17:58:00Z"
    }
  ],
  "reset_counters": {
    "repo:branch": 1
  },
  "last_status_snapshot": {
    "generated_at": "2026-12-16T18:00:00Z",
    "summary_text": "...",
    "instances": []
  }
}
```

**Recycle deferral invariant:** `CanRecycle()` returns `true` iff `!activeTurn && len(InFlightSubagents) == 0 && len(PendingApprovals) == 0`. Whenever an idle timer, skill/plugin fingerprint change, or operator recycle arrives while `CanRecycle()` is false, the runner sets `recycle_pending = true` with `recycle_reason` and executes `NewSession` immediately upon the transition that drains all blockers to zero.

### 4. Lotan Pi Extension Context Windowing (`.lotan/harness/lotan/src/supervisor-context.ts`)

Registered from `.lotan/harness/lotan/index.ts` alongside `registerUsageStatus`, `registerReviewerRouting`, and `registerSkillDiscovery`.
- **Activation guard:** No-op unless `env.LOTAN_SUPERVISOR_RUNTIME === "1"`. Interactive and worker Pi sessions experience zero behavioral change.
- **`on("session_before_compact")`:** Always returns `{ cancel: true }` to disable lossy built-in auto-compaction.
- **`on("context")`:** Inspects the outgoing message array on turn boundaries:
  1. Estimates total tokens from recorded assistant message usage plus a deterministic byte/4 fallback for unmeasured messages.
  2. When `estimatedTokens <= trimHighTokens` (default 70,000) and no manual trim flag is set, returns messages unmodified (100% prompt-cache preservation).
  3. When `estimatedTokens > trimHighTokens` (or manual trim requested), computes the **pinned prefix** (system prompt + active skill injections) and **compact state summary** (read safely from `LOTAN_SUPERVISOR_STATE_FILE`, capped at 4 KiB), then drops the oldest contiguous chunk of completed turns (never splitting a `tool_call`/`tool_result` pair) until `estimatedTokens <= trimTargetTokens` (default 48,000).
  4. Emits updated token/trim telemetry so `PiRPCDriver` updates `runtime-state.json` and pushes `ContextMeter` to Hub/TUI.

### 5. Plugin Registry / Skill Fingerprint Interface (`internal/supervisorrun/plugins.go`)

```go
type PluginDescriptor struct {
    Name        string
    Version     string
    Enabled     bool
    SkillPaths  []string
    Fingerprint string
}

type PluginSnapshot struct {
    Fingerprint  string // deterministic SHA-256 hex over core supervisor skill + enabled plugins
    ActiveSkills []string
    Plugins      []PluginDescriptor
}

type PluginRegistry interface {
    Snapshot(ctx context.Context) (PluginSnapshot, error)
}
```

- **Default adapter:** `LivePluginRegistry` (`internal/supervisorrun/plugins.go`) reloads the effective config on every snapshot and reports the built-in plugins (`config.BuiltinSupervisorPlugins`) and custom `[supervisor.plugins.<name>]` plugins, fingerprinting the `SupervisorSkill` surface plus each enabled plugin. The earlier `StaticSkillPluginRegistry` is removed.
- **Post-`supervisor-plugins` integration:** `supervisor-plugins` provides an implementation of `PluginRegistry` (and optional wake event source); the runner watches `Snapshot.Fingerprint` on every cycle and schedules a deferred clean recycle when it changes.

### 6. Deterministic Loops vs LLM Wakes (`internal/supervisorrun/loops.go`)

| Loop | Cadence | Runs in Go (0 tokens) | Wakes LLM only when |
|---|---|---|---|
| Hub & local heartbeat | 10s (gRPC) / 5m (local registry) | `SupervisorConnect` heartbeat + `supervisor.UpsertRegistry` | Never |
| Vault renew | 10m (when `vault_renew_enabled`) | `vault token renew` / `vault token lookup` (tokens never logged) | Renewal fails / interactive re-auth needed (surfaces approval/alert) |
| `/tmp` cleanup | 10m (when `tmp_cleanup_enabled`) | Prune dead temp/pytest dirs untouched >2h when tmpfs >70% (skipping bind mounts) | Usage remains >80% after cleanup |
| 10m status snapshot | `status_interval_sec` (default 600s) | Collects Hub/local drain status + `~/.lotan/usage.json`; updates `runtime-state.json` & Hub/TUI | Actionable anomaly: stalled/exhausted/parked run, `pr-open`/`awaiting-release-pr`/`release-failed` closeout, or alert/renovate trigger |
| Human input / approvals | Immediate | Persists decision in `runtime-state.json` | Always (delivered as `Prompt` or `Steer`) |

### 7. Local Unix Attach Socket & TUI (`internal/supervisorrun/attach_server.go`, `internal/cli/supervisor_attach_cmd.go`)

- **Socket:** `~/.lotan/supervisor/attach-<id>.sock` created inside `fspath.OpenPrivateDir(SupervisorDir(home), true)` (`0700`), `chmod 0600` before `Listen` (or `umask` guarded), rejecting symlinks. On Linux, peer credentials (`SO_PEERCRED`) verify `peer.Uid == os.Geteuid()`.
- **Protocol:** Line-delimited JSON (NDJSON) frames over the Unix stream:
  - Server → Client: `snapshot` (full `RuntimeState` + recent 200 transcript entries), `event` (live chat delta, wake reason, tool call, approval created/resolved, context meter, status snapshot, recycle state).
  - Client → Server: `message` (`{text}`), `approval` (`{id, decision, note}`), `control` (`{action: "trim"|"recycle"|"wake"}`).
- **TUI (`lotan supervisor attach [--id ID]`):** Lightweight terminal UI rendering header (context token meter, active skills/plugins, in-flight subagents, recycle indicator), scrollable chat/wake log, inline approval prompts, and slash commands (`/trim`, `/recycle`, `/status`, `/approve <id>`, `/reject <id>`).

### 8. Protobuf / gRPC Relay, Hub HTTP+SSE & `hubui`

#### Protobuf (`proto/lotan/hub/v1/hub.proto` & `http.proto`)
Follows existing wire rules (no 64-bit ints, RFC 3339 UTC strings, Go duration strings):
- Additive RPC on `HubService`:
  ```protobuf
  rpc SupervisorConnect(stream SupervisorConnectRequest) returns (stream SupervisorConnectResponse);
  ```
- `SupervisorConnectRequest`: `oneof body { SupervisorHello hello = 1; Heartbeat heartbeat = 2; SupervisorRuntimeState state = 3; SupervisorEvent event = 4; SupervisorReply reply = 5; }`
- `SupervisorConnectResponse`: `oneof body { SupervisorCommand command = 1; }` where `SupervisorCommand` carries `request_id` and `oneof kind { SupervisorMessage message = 2; SupervisorApprovalDecision approval = 3; SupervisorControl control = 4; }`.
- `SupervisorInfo` (`http.proto`) gains additive `bool managed_runtime = 11; int32 context_tokens = 12; int32 context_high_tokens = 13; int32 pending_approvals = 14; int32 in_flight_subagents = 15;`.

#### `hubserver` (`internal/hubserver/supervisor_relay.go`, `http.go`, `api.go`)
All routes inherit existing `requireAuth` (bearer token / `lotan_session` `HttpOnly; SameSite=Strict` cookie) and `grpc.ChainStreamInterceptor(auth.stream)`:
- `GET /api/v1/supervisors/{supervisorId}/runtime` → `200 SupervisorRuntimeState` (or `404` / `409 supervisor-offline`)
- `GET /api/v1/supervisors/{supervisorId}/events` → per-supervisor SSE stream (`snapshot`, `event`, `: keepalive`), avoiding high-volume chat traffic on `/api/v1/events`
- `POST /api/v1/supervisors/{supervisorId}/messages` → relays `SupervisorMessage` over gRPC (`204` or mapped `ReplyErr`)
- `POST /api/v1/supervisors/{supervisorId}/approvals/{approvalId}` → relays `SupervisorApprovalDecision` (`204`)
- `POST /api/v1/supervisors/{supervisorId}/control` → relays `SupervisorControl` (`trim`, `recycle`, `wake`) (`204`)

#### `hubui` (`internal/hubui/web/src/screens/Supervisors.tsx`, `App.tsx`, `api.ts`, `types.ts`)
- Top nav link **Supervisor** (`/supervisors` and `/supervisors/:id`), showing badge count of pending approvals.
- Structured Supervisor screen:
  1. **Header bar:** supervisor selector, live/stale indicator, context token meter (`tokens / highTokens`, trim count, recycle-pending badge), and manual **Trim** / **Recycle** / **Wake** buttons.
  2. **Pending Approvals panel:** inline deploy/release approval cards with Approve / Reject actions + optional note.
  3. **Live Chat & Wake Stream:** scrollable transcript + wake markers + message composer.
  4. **Operational Sidebar:** Active Skills & Plugins (with fingerprint), In-Flight Subagents list, and latest 10-minute Status Snapshot table.

---

## Security, Failure Modes & Load-Bearing Assumptions

- **Auth & secrets:**
  - Local attach socket is `0600` in `0700` `~/.lotan/supervisor/` verified via `fspath.OpenPrivateDir` and `SO_PEERCRED` UID check.
  - Hub gRPC `SupervisorConnect` uses `hubclient`'s per-RPC bearer token metadata validated by `hubserver`'s `auth.stream` interceptor; Hub HTTP+SSE uses `requireAuth` (`lotan_session` cookie or bearer token).
  - Hub tokens and Vault tokens are never passed to the Pi subprocess environment, never written to `runtime-state.json`, and never echoed in logs or errors.
- **Failure modes:**
  - *Pi RPC crash:* Runner emits `EventProcessExit`, restarts Pi with backoff, and re-injects compact state from `runtime-state.json`.
  - *Hub unreachable / older Hub without `SupervisorConnect`:* Runner stays healthy locally, serves `lotan supervisor attach`, and reconnects with exponential backoff (or falls back to HTTP heartbeat on `codes.Unimplemented`).
  - *Corrupt `runtime-state.json`:* Treated as empty state on next write (matching `internal/supervisor/registry.go`), never crashing the runner.
  - *Slow SSE browser client:* Per-supervisor subscriber drops/resyncs cleanly without blocking the gRPC stream.
- **Load-bearing assumptions:**
  1. Stock `pi --mode rpc` supports `prompt`, `steer`, `abort`, `new_session`, and emits `agent_start`/`agent_end`/message/tool NDJSON events on stdout, and honours extension `on("context")` and `on("session_before_compact")` return values (`{ cancel: true }`).
  2. `supervisor-plugins` will expose a synchronous or context-aware snapshot returning active plugin descriptors and a deterministic content fingerprint matching `PluginRegistry`.

---

## Behavioral Testing Strategy (`docs/testing.md`)

Strictly behavior-driven (zero prose, config-inventory, or private-internal tests):
- **Config (`internal/config`):** Local-only layering, validation bounds (`trim_target_tokens < trim_high_tokens`), and committed-layer refusal for `[supervisor.runtime]`.
- **State & recycle gate (`internal/supervisorrun`):** Atomic flock writes, `0600`/`0700` permissions, symlink refusal via `fspath`, and recycle deferral/drain transitions when subagents or approvals are active.
- **Driver & deterministic loops (`internal/supervisorrun`):** Fake `HarnessDriver` and scripted fake RPC subprocess verifying NDJSON framing, crash restart, wake coalescing, `/tmp` threshold behavior, and zero-LLM-wake quiet 10m snapshots.
- **Pi extension (`.lotan/harness/lotan/test/`):** Unit tests invoking `supervisor-context.ts` handlers directly: no-op without `LOTAN_SUPERVISOR_RUNTIME=1`, `session_before_compact` returns `{ cancel: true }`, `context` leaves messages untouched below high watermark and trims oldest completed turns to target without splitting tool call/result pairs while pinning system/skills/state.
- **Hub relay & HTTP+SSE (`internal/hubserver`):** End-to-end gRPC `SupervisorConnect` + HTTP `/messages`, `/approvals/{id}`, `/control`, and SSE `/events` tests with bearer-auth enforcement and offline/timeout error mapping.
- **Hub UI (`internal/hubui/web`):** Vitest component tests for `Supervisors.tsx` covering approval submission, chat send, context meter rendering, recycle-pending state, and manual trim/recycle API calls.
