# Proposal: Managed Supervisor Runtime (`supervisor-runtime`)

## Problem

Today `lotan-supervisor` runs inside an interactive agent pane (`pi` in `herdr-core`/`zellij`/`tmux`), which conflates deterministic operational plumbing (heartbeats, Vault token renewal, `/tmp` hygiene, 10-minute status tables) with LLM judgment turns. Long-lived supervisor panes suffer from unbounded context growth, lossy harness auto-compaction that drops active deploy/closeout state, fragile pane-scraping/keystroke resets (`[compact]`), and poor remote observability (requiring raw terminal attach rather than structured approvals and live state in the Hub UI).

## Scope

### In scope
- **Go supervisor runner (`internal/supervisorrun`, `lotan supervisor run`):** Owns deterministic background plumbing (Hub/local heartbeat, Vault renew, `/tmp` cleanup, 10-minute drain/usage status snapshot), externalized operational state (`~/.lotan/supervisor/runtime-state.json`), and a pluggable `HarnessDriver` boundary driving `pi --mode rpc` as a headless subprocess for LLM judgment turns only.
- **Local interactive TUI (`lotan supervisor attach`):** Connects to the running supervisor over a private Unix domain socket (`~/.lotan/supervisor/attach.sock`, `0600` in `0700` dir) for live chat/wake streaming, approval responses, status inspection, and manual trim/recycle.
- **Hybrid context bounding (`.lotan/harness/lotan/` + runner):** Pi extension hooks (`on("context")`, `on("session_before_compact")`) gated by `LOTAN_SUPERVISOR_RUNTIME=1` disable lossy auto-compaction and perform chunked turn-boundary trimming (~70k → ~45–50k tokens) while pinning system instructions, active skills, and compact state; the Go runner performs clean session recycles on idle or skill/plugin fingerprint changes, deferred while any subagent or human prompt is active.
- **Plugin-registry / skill-fingerprint interface:** Define a clean `PluginRegistry` / `PluginSnapshot` boundary consumed by the runner now (with a default adapter over `SupervisorSkill` fingerprinting) so `supervisor-plugins` plugs in without runner rewrites.
- **Hub gRPC relay, HTTP+SSE API, and native Hub UI (`proto/lotan/hub/v1/`, `internal/hubserver/`, `internal/hubui/`):** Outbound gRPC `SupervisorConnect` stream from `lotan supervisor run` to `lotan-server`, per-supervisor HTTP+SSE endpoints, and a native Supervisor screen in `hubui` (live chat/wake stream, inline deploy/release approvals, context token meter, active skills/plugins, in-flight subagents, 10-minute status snapshot, and manual trim/recycle controls).
- **Local-only `[supervisor.runtime]` config (`internal/config`):** Strictly local-only configuration (refused in committed `.agents/lotan.toml`); `[compact]` remains untouched and strictly scoped to legacy single-repo scheduler panes.

### Out of scope
- Implementing the `supervisor-plugins` discovery/manifest/loader system itself (this change consumes its interface and sequences Build integration behind `supervisor-plugins`).
- Removing legacy pane-based `lotan supervisor heartbeat` HTTP reporting or `[compact]` for single-repo scheduler panes.
- Non-Pi harness RPC driver implementations beyond defining and testing the `HarnessDriver` interface (Pi is the v1 driver).
- Rewriting worker-pane execution (`internal/worker/`, `internal/conductor/`).

## Settled decisions

1. **Runtime architecture:** Lotan-managed runner (`lotan supervisor run`) in Go owns deterministic plumbing and drives a bounded-context agent runtime for judgment turns.
2. **Harness & interaction model:** Pi-first behind a clean harness-driver boundary; Go runner owns `pi --mode rpc` as a headless subprocess + a new `lotan supervisor attach` TUI client.
3. **Context bounding strategy:** Hybrid — chunked sliding window (pin system + active skills + compact state; trim ~70k -> ~45-50k on turn boundaries to preserve prompt cache, disable lossy auto-compaction) + clean session recycle on idle or skill/plugin upgrades.
4. **In-flight state & recycles:** Externalize operational state (in-flight deploys/closeouts, pending human prompts, reset counters) to `~/.lotan/supervisor/runtime-state.json`; defer hard recycles while any subagent or human prompt is active.
5. **Deterministic vs LLM boundary:** Heartbeat, Vault renew, `/tmp` cleanup, and 10m drain/usage status table run deterministically in Go; wake the LLM only on actionable events/anomalies or human input.
6. **Hub Web UI:** Native structured Supervisor screen in `hubui` — live chat/wake stream, inline deploy/release approvals, context token meter, active skills/plugins, in-flight subagents, 10m status snapshot, and manual trim/recycle controls (alongside `lotan supervisor attach` TUI).
7. **Hub transport:** `lotan supervisor run` connects outbound to `lotan-server` over gRPC (same relay pattern as `lotan` clients; works across remote hosts/NAT), and `hubserver` exposes HTTP+SSE to `hubui`.
8. **`supervisor-plugins` & `[compact]`:** Design against a clean plugin-registry/fingerprint interface now and sequence Build beads behind `supervisor-plugins`; keep `[compact]` strictly for legacy single-repo scheduler panes.

## Blast-radius & rollback summary

- **Expand-then-contract:** Every protobuf, HTTP, SSE, CLI, config, and Pi extension surface is strictly additive. Existing `lotan loop` clients, `lotan supervisor heartbeat` HTTP callers, `[compact]` panes, and interactive/worker Pi sessions are unaffected.
- **Mixed-version compatibility:** A new `lotan-server` continues serving legacy `POST /api/v1/supervisors/heartbeat` alongside gRPC `SupervisorConnect`. A `lotan supervisor run` pointed at an older `lotan-server` lacking `SupervisorConnect` receives gRPC `Unimplemented`, logs one warning, falls back to local-only + HTTP heartbeat mode, and stays operational via `lotan supervisor attach`.
- **Rollback:** Stop `lotan supervisor run` (sends clean offline deregistration), resume a legacy interactive supervisor pane (`lotan supervisor heartbeat`), and leave `~/.lotan/supervisor/runtime-state.json` inert. No database migrations or irreversible state mutations occur.

## Sequencing with `supervisor-plugins`

- Build tasks that define the Go runner, `HarnessDriver`/Pi RPC driver, `runtime-state.json`, local attach TUI, Pi context-windowing extension, Hub proto/server/UI, and the `PluginRegistry` interface can proceed immediately against the default `StaticSkillPluginRegistry` adapter.
- The Build integration bead that wires `supervisor-plugins`'s live plugin registry, plugin wake triggers, and dynamic plugin list into `internal/supervisorrun` is explicitly sequenced behind `supervisor-plugins` landing on `main`.
