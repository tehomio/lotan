# Proposal: Full `agy` Worker Orchestration (`agy-full-orchestration`)

## Problem

While `lotan supervisor run` already defaults to `agy` (`agy acp`), full worker orchestration (Build, Research, Acceptance, and Main-Sync panes) remains blocked on `pi`:

1. **`[worker] harness = "agy"` is currently ignored and rewritten to `pi`** (`internal/config/load.go:411`, `internal/config/types.go:1389`, `internal/harness/adapter.go:79`).
2. **Worker pane interaction relies on fragile TUI keystroke injection (`Mux.WriteChars`) and screen scraping (`Mux.DumpScreen`)** across `brief.go`, `refreshphase.go`, `reviewloop.go`, `throttlephase.go`, `stalls.go`, `lifecycle_cmd.go`, and `hub_client.go`, which breaks on `agy` and `headless` panes.
3. **Upstream `agy` `invoke_subagent` does not expose Claude models or 4-layer `agy-tiers.toml` `(model, effort)` pinning**, preventing exact tier enforcement, per-repo overlay persona routing, and cross-family Claude review inside `agy` panes.
4. **Fleet throttling only wires `agy` Gemini buckets (`gemini-5h`/`gemini-weekly`)** via `conductor.AgyUsage.Observation` (`internal/conductor/agy.go:94`), leaving `3p-5h`/`3p-weekly` unwired for fleet admission and forced handoffs, while `[usage.api_budget]` USD/token caps have no fail-closed guard when configured for `agy` workers (which do not expose billed token counts).
5. **OS sandboxes (`internal/sandbox/sandbox.go:336`) unconditionally mask `~/.gemini`**, preventing sandboxed `agy` workers from authenticating or loading `~/.gemini/config/plugins/lotan/` while protecting host conversation history, MCP OAuth tokens, and the shared `agy` daemon.
6. **Two Wave 1 user-scope/adapter defects break `agy` discovery and tool boundaries today:** P0 `lotan-o6rnk` (`adapters.RenderUserGeminiSkills` omits core skills like `lotan-research`/`lotan-drain` and all `.lotan/workflows/*.md` such as `lotan-build` from `~/.gemini/config/plugins/lotan/skills/`), and `addAgy` (`internal/adapters/render.go:428-484`) emits legacy IDE tool names (`list_dir`, `grep_search`, `find_by_name`, `write_to_file`, `replace_file_content`), grants write/edit tools to read-only author personas (`architecture-diagrammer`, `architect`, `principal-architect`), omits MCP tools for `architecture-diagrammer`, and omits `## Tool binding` and `## Step protocol` from `.lotan/adapters/templates/agy-persona.md.tmpl`.

## Scope

### In scope
- **Wave 1 prerequisites (`lotan-o6rnk` + `addAgy` fixes):**
  - Expand `adapters.RenderUserGeminiSkills` (`internal/adapters/skill.go`) to publish all non-excluded `.lotan/skills/*.md` and `.lotan/workflows/*.md` into `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md` with absolute core pointers, preserving `disable-model-invocation: true`, lint-first preambles, `verify`, and `retireObsolete` cleanup.
  - Fix `addAgy` (`internal/adapters/render.go`), `.lotan/adapters/templates/agy-persona.md.tmpl`, and `internal/personaaudit/boundaries.go` to emit canonical `agy` CLI tool names (`read_file`, `write_file`, `edit_file`, `run_command`, `call_mcp_tool`, `list_resources`, `read_resource`, `invoke_subagent`), honor `adapter.toml` `excludeTools`/MCP grants, include `## Tool binding` + `## Step protocol`, and audit both canonical and legacy mutating tools.
- **Shared ACP transport (`internal/agyacp`) & `lotan worker` ACP wrapper:**
  - Extract the JSON-RPC 2.0 ACP client from `internal/supervisorrun/agy_acp.go` into shared `internal/agyacp`.
  - Promote `[worker] harness = "agy"` as a first-class harness (`internal/config`, `internal/harness/agy.go`) covering Build, Research, Acceptance, and Main-Sync (`lotan worker --oneshot`).
  - Run `lotan worker` wrapping sandboxed `agy acp --process-per-session` over stdio JSON-RPC 2.0 inside the normal multiplexer pane, streaming structured logs to stdout + `<StateRunDir>/worker-stream.jsonl`, reading atomic run-directory steering IPC (`steer-*.json`) to replace `Mux.WriteChars`, and publishing `<StateRunDir>/worker-heartbeat.json` to replace `Mux.DumpScreen` in stalls, pane activity, and Hub `PaneDigest`.
  - Add `lotan attach --run <run-id> [--follow] [--steer TEXT]` for live ACP worker inspection and steering while keeping bare `lotan attach [--max-priority N]` unchanged.
- **In-pane subagent broker & cross-family failover (`internal/subagent`, `lotan subagent run|mcp`):**
  - Implement a Lotan subagent broker backed by 4-layer `agy-tiers.toml` + `tiers.toml` + `adapter.toml` + per-repo overlay agents + read-only `~/.lotan/usage.json`.
  - Prefer `agy` `3p-*` Claude (`agy --no-server -p --model claude-opus-5-5-*`) for cross-family reviews, automatically fail over to `pi -p` Anthropic when `3p-*` is exhausted/halted/429, and degrade to same-family `agy` Gemini only if both Claude pools are unavailable.
- **Dual-family `agy` quota throttling & fail-closed API budget guard:**
  - Wire both `agy-gemini` (`gemini-5h`/`gemini-weekly`) and `agy-claude` (`3p-5h`/`3p-weekly`) into `conductor.AgyUsage`, `throttle.FleetController`, admission, and 95% forced handoff.
  - Fail closed at config load (exit `2`) whenever `[usage.api_budget]` defines any positive USD/token cap alongside `[worker] harness = "agy"`.
- **First-class `agy` OS sandbox confinement (`internal/sandbox`):**
  - Support `[worker] harness = "agy"` in both Linux `bwrap` (including `network = "isolated"` via `pasta` and `network = "proxy-only"` via `_sandbox-proxy-bridge`) and macOS `sandbox-exec`: keep host `~/.gemini` denied by default (hiding host conversations, brain, history, daemon, MCP OAuth tokens, and `mcp_config.json`), stage only read-only credentials and `~/.gemini/config/plugins/lotan` with an isolated per-run writable `app-data-dir`, enforce `--process-per-session` / `--no-server`, and optionally mount `~/.pi/agent/auth.json` read-only when `[antigravity] pi_failover = true`.

### Out of scope / Non-goals
- Replacing `evalcore.PiRunner` for `lotan {bench,skill eval,persona eval,context eval}` (explicitly Phase 2; out of scope for this change).
- Replacing `lotan loop` or `lotan-server` as the deterministic Go outer scheduler and control plane.
- Changing `[worker] harness` built-in default from `"pi"` to `"agy"` for existing Pi fleets (operators opt into `[worker] harness = "agy"` per repo or in `~/.lotan/config.toml`; flipping the global default is a separate release-train decision once soaked).
- Modifying Hub gRPC/protobuf wire schemas (`proto/lotan/hub/v1/hub.proto`) or adding new `lotan-server` database migrations.
- Modifying harness-neutral prose under `.lotan/skills/` or `.lotan/workflows/` (`agy`-specific delegation instructions live in `.lotan/adapters/templates/agy-persona.md.tmpl` and ACP `systemPrompt.append`).

## Settled decisions

1. **Outer control plane:** Keep `lotan loop` + `lotan-server` as the deterministic Go outer scheduler and control plane; move 100% of worker orchestration (Build, Research, Acceptance, Main-Sync, alongside the already-migrated Supervisor) onto `agy` as a first-class worker harness (`[worker] harness = "agy"`).
2. **Worker pane transport:** Run `lotan worker` wrapping `agy acp` (generalizing `internal/supervisorrun/agy_acp.go`) inside the normal multiplexer pane (`herdr-core`/`zellij`/`tmux`/`headless`). Operators inspect live workers and answer prompts via the Hub Web UI, `lotan attach`, and structured streamed logs — eliminating fragile `WriteChars`/`DumpScreen` TUI scraping while preserving `--no-server` sandbox isolation.
3. **In-pane subagent routing & cross-family failover:** Implement a Lotan subagent broker (CLI/MCP tool backed by 4-layer `agy-tiers.toml` + live quota snapshot) so Build/Research panes enforce exact `(model, effort)` pinning, per-repo overlays, and cross-family review without waiting on upstream `agy` `invoke_subagent` Claude support. Cross-family Claude reviews prefer `agy` `3p-*` Claude (`agy --no-server -p --model claude-opus-5-5-*` / `agy acp`) first, automatically failing over to Pi Anthropic (`pi -p`) if `3p-*` is exhausted/halted/429, and degrading to same-family Gemini only if both Claude pools are unavailable.
4. **Quota & billing posture:** Wire both `agy` subscription quota families (`gemini-5h`/`gemini-weekly` and `3p-5h`/`3p-weekly`) into fleet throttling, admission, and forced-handoff retirement. `agy` workers operate in subscription billing mode; fail closed with exit `2` / clear error when `[usage.api_budget]` hard USD/token caps are configured for `agy` workers until `agy` exposes billed token counts.
5. **OS sandbox confinement:** Keep Lotan's fail-closed `bwrap`/Seatbelt OS sandbox intact and add first-class `agy` sandbox support (staged read-only credentials & plugin assets, isolated per-run writable `app-data-dir`, mandatory `--no-server` / `--process-per-session`, and verified proxy/isolated network operation).
6. **Eval/bench scope boundary:** Keep `evalcore.PiRunner` for `lotan {bench,skill eval,persona eval,context eval}` in Phase 1 (out of scope for this change; tracked separately if full `pi` binary removal is desired later).
7. **Wave 1 prerequisites folded in:** Fold P0 `lotan-o6rnk` (publish all core skills and `.lotan/workflows/` into `~/.gemini/config/plugins/lotan/skills/`) and `addAgy` persona tool-name / read-only / MCP / `Step protocol` fixes into this epic as Wave 1 prerequisites.

## Blast Radius & Rollback Summary

- **Blast radius:** Purely additive for existing `pi`, `claude`, `codex`, and `generic` fleets (zero proto, DB, or journal schema breaks). Existing `lotan supervisor run` behavior is preserved identically while sharing `internal/agyacp`. Wave 1 expands `~/.gemini/config/plugins/lotan/skills/` and updates rendered `.agents/agy-agents/agy-*.md` + `~/.gemini/config/plugins/lotan/agents/agy-*.md`.
- **Safe rollout (expand-then-contract):** Land Wave 1 prerequisites and shared `internal/agyacp` first (safe immediately on `main`); opt individual repos/workstations into `[worker] harness = "agy"` in `~/.lotan/repos/<key>/config.toml` or `~/.lotan/config.toml`; verify live under `bwrap`/`sandbox-exec`; keep `pi` fully intact for cross-family failover and instant fallback.
- **Rollback:** Fully reversible without data loss. Setting `[worker] harness = "pi"` in local config reverts worker orchestration immediately to Pi; restoring a prior `lotan` binary via `lotan rollback apply --host` cleanly retires newly expanded marker-bearing `~/.gemini/config/plugins/lotan/skills/*/SKILL.md` wrappers through existing `retireObsolete` (`internal/install/reconcile.go:738`).
