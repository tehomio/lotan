# Design: Full `agy` Worker Orchestration (`agy-full-orchestration`)

## Architecture Overview

Lotan keeps `lotan loop` and `lotan-server` as the deterministic Go outer control plane while promoting `agy` (`[worker] harness = "agy"`) to a first-class worker harness across Build, Research, Acceptance, and Main-Sync panes.

```
lotan loop (host, deterministic outer control plane)
  ├── conductor.AgyUsage (`agy usage --json` -> gemini-{5h,weekly} + 3p-{5h,weekly})
  │     ├── throttle.FleetController: agy-gemini + agy-claude independent shares/caps/halts/handoffs
  │     └── usage.PublishAgy -> ~/.lotan/usage.json (RO inside worker sandboxes)
  ├── scheduler
  │     ├── panemodel/paneorchestrator: 4-layer agy-tiers.toml + OrchestratorFloorForAgy
  │     ├── spawnpane / mainsync: harness.For("agy") -> lotan worker [--harness agy] [--oneshot] -- agy acp ...
  │     ├── deliverPaneMessage: atomic <StateRunDir>/steer-*.json (replaces Mux.WriteChars for ACP runs)
  │     └── stalls / paneactivity / hub PaneDigest: reads <StateRunDir>/worker-heartbeat.json (replaces Mux.DumpScreen)
  └── multiplexer pane (herdr-core | zellij | tmux | headless)
        └── lotan worker (trusted host wrapper process)
              ├── sandbox.Wrap (bwrap + pasta/proxy-bridge | sandbox-exec) + limits.Apply
              │     ├── ~/.gemini masked; isolated RW <StateRunDir>/agy-data as app-data-dir
              │     ├── RO staged antigravity-oauth-token-unified, installation_id, bin, builtin, plugins/lotan
              │     └── optional RO ~/.pi/agent/auth.json when "pi" in [antigravity] claude_review_order
              ├── internal/agyacp.Client (JSON-RPC 2.0 over stdin/stdout pipes into sandboxed `agy acp --process-per-session`)
              │     ├── initialize -> session/new (mcpServers: [lotan subagent mcp], systemPrompt.append) -> session/set_model -> session/prompt
              │     ├── watches <StateRunDir>/steer-*.json -> acpClient.Steer(ctx, text)
              │     ├── writes <StateRunDir>/worker-heartbeat.json + rolling worker-stream.jsonl + pane stdout
              │     └── fail-closed session/request_permission -> cancelled
              └── inside sandbox: agy acp --process-per-session
                    └── delegates personas via `lotan_run_subagent` MCP / `lotan subagent run`
                          ├── 4-layer agy-tiers.toml + adapter.toml + overlay agent + RO ~/.lotan/usage.json
                          ├── authoring: agy --no-server -p --agent agy[-ovl-<h8>]-<p> --model <m> --effort <e>
                          └── cross-family Claude review failover:
                                1) agy --no-server -p (3p-* Claude)
                                2) pi -p (Anthropic, on 3p-* exhausted/halted/429)
                                3) agy --no-server -p (same-family Gemini degradation)
```

---

## Route Trade-offs (Principal Architect Analysis)

### Decision Area A — Worker Pane Transport & Steering
- **Route 1 (Recommended): `lotan worker` runs on the host wrapping sandboxed `agy acp --process-per-session` over stdio JSON-RPC 2.0, with atomic run-directory IPC (`steer-*.json`, `worker-heartbeat.json`, `worker-stream.jsonl`).**
  - *Why:* `bwrap`/`sandbox-exec` transparently inherit stdin/stdout pipes, so `lotan worker` owns the ACP protocol session on the trusted host side without opening any network port or Unix socket inside the sandbox. Reuses the exact `0600` atomic run-dir IPC pattern already proven by `internal/worker/vault_probe.go`. Eliminates `WriteChars`/`DumpScreen` fragility across `herdr-core`, `zellij`, `tmux`, and `headless` identically.
- **Route 2 (Rejected): Interactive `agy` TUI inside the multiplexer pane using `WriteChars`/`DumpScreen`.**
  - *Why rejected:* Interactive `agy` TUI consumes escape sequences, breaks on `headless`, requires scraping screen text for 429/stall detection, cannot pass structured `mcpServers`/`systemPrompt.append`, and has no deterministic mid-turn prompt queue.
  - *When preferable:* Only if operators wanted to type directly into a raw interactive TUI instead of inspecting via Hub Web UI / `lotan attach --run` / streamed pane logs.
- **Route 3 (Rejected): Single long-lived shared `agy server` daemon with remote ACP sessions.**
  - *Why rejected:* Violates OS sandbox confinement (a single shared daemon outside `bwrap`/Seatbelt gives every worker shared host filesystem/credential access and cross-run state leakage).
  - *When preferable:* Only in single-tenant unsandboxed desktop environments where host-level isolation is explicitly unwanted.

### Decision Area B — In-Pane Subagent Routing & Cross-Family Failover
- **Route 1 (Recommended): Dedicated Lotan subagent broker (`internal/subagent`, exposed as both `lotan subagent run` CLI and `lotan subagent mcp` stdio MCP server wired into `agy acp` `session/new`).**
  - *Why:* Enforces 4-layer `agy-tiers.toml` `(model, effort)` pinning, per-repo overlay agents (`agy-ovl-<h8>-<name>`), persona read-only role boundaries, `LOTAN_SPAWN_BUDGET_SECONDS` timeouts, and deterministic `agy 3p-* -> pi -p -> agy gemini` failover inside the worker's own sandbox without waiting on upstream `agy` `invoke_subagent` Claude support.
- **Route 2 (Rejected): Wait for upstream `agy` `invoke_subagent` to add Claude models and per-repo tier overlays.**
  - *Why rejected:* Upstream `invoke_subagent` schema currently exposes only Gemini aliases (`inherit`, `flash`, `flash_lite`) with no Claude enum values, no 4-layer tier resolution, and no automatic `pi -p` failover.
  - *When preferable:* Once upstream `agy` natively supports arbitrary Claude model IDs, effort flags, and pluggable failover hooks, `lotan subagent run` can delegate to native subagent APIs behind the same CLI/MCP contract.

### Decision Area C — `agy` Sandbox Credential & State Isolation
- **Route 1 (Recommended): Deny `~/.gemini` by default; mount an isolated per-run RW `app-data-dir` under `<StateRunDir>` and overlay ONLY specific host credential/runtime files and `~/.gemini/config/plugins/lotan` strictly read-only (Linux `bwrap --ro-bind`; macOS Seatbelt read-only `file-read*` + symlinks inside `<StateRunDir>/agy-gemini`).**
  - *Why:* Zero secret copies are ever written into `StateRunDir` (so archiving runs never leaks OAuth tokens), host `conversations/`, `brain/`, `history.jsonl`, `mcp_oauth_tokens.json`, `daemon/`, `persistent_terminals/`, and `mcp_config.json` stay completely unreachable, and `--process-per-session` / `--no-server` prevents daemon socket probes.
- **Route 2 (Rejected): Copy `~/.gemini/antigravity-cli/antigravity-oauth-token-unified` into `<StateRunDir>` or bind-mount all of `~/.gemini` read-write.**
  - *Why rejected:* Copying OAuth tokens into `StateRunDir` creates a secret-at-rest leak vector during log collection/archival; binding all of `~/.gemini` RW exposes host conversation history, MCP OAuth tokens, and the host `agy` daemon socket to untrusted worker code.
  - *When preferable:* Only if a future `agy` release strictly requires in-place atomic rename of `antigravity-oauth-token-unified` during token refresh (mitigated by read-only token staging + host-side refresh or ephemeral `tmpfs` copy deleted on `Cleanup()`).

---

## Load-Bearing Assumptions

1. **`agy acp --process-per-session` and `agy --no-server -p` function with read-only `antigravity-oauth-token-unified` and a writable isolated `app-data-dir`.** If a future `agy` update requires writing back a refreshed OAuth token to `antigravity-oauth-token-unified` inside the sandbox, `sandbox` can stage an ephemeral `0600` copy in an in-memory `tmpfs` (never persisted to `StateRunDir`) without altering the outer contract.
2. **`agy acp` inherits stdio pipes cleanly through `bwrap` (and `pasta` + `bwrap`) and `sandbox-exec`.** Verified by the same stdio inheritance `lotan worker` already uses for `pi` and `claude` under `bwrap`/`pasta`/`sandbox-exec`.
3. **`agy usage --json` continues reporting `gemini-5h`, `gemini-weekly`, `3p-5h`, and `3p-weekly` buckets.** Parsed fail-closed by `internal/usage/agy.go`; missing buckets hold only the affected family without collapsing the other.
4. **Neutral core workflows (`.lotan/workflows/lotan-build.md`, `.lotan/skills/lotan-research.md`, `.lotan/workflows/lotan-epic-acceptance.md`) remain harness-neutral** (verified zero Pi-specific tool mentions); `agy`-specific delegation instructions live in `.lotan/adapters/templates/agy-persona.md.tmpl` and ACP `systemPrompt.append`.

---

## Component Contracts

### 1. Wave 1 Prerequisites: `RenderUserGeminiSkills` (`lotan-o6rnk`) & `addAgy` Fixes

#### 1a. Full Core Skills & Workflows in Gemini Plugin (`internal/adapters/skill.go`, `internal/install/scope.go`)
- Update `adapters.RenderUserGeminiSkills(entries []archive.Entry, coreRoot string) ([]archive.Entry, error)` (`internal/adapters/skill.go:142`):
  - Discover BOTH flat `.lotan/skills/<name>.md` AND flat `.lotan/workflows/<name>.md` entries in `entries`, skipping only `IsExcluded(name)` (`beads`, `openspec-*`), instead of filtering to `lotan-supervisor*` and `lotan-session-handoff`.
  - Render both `"skills"` and `"workflows"` through `r.tmpls["skills"]` (because `.lotan/adapters/templates/workflow.md.tmpl` lacks `{{pointer}}` and `{{preamble}}`) after `r.skillTokens(mapping, kind, name, "", dest)` and overwriting `mapping["pointer"]` with `` `<coreRoot>/.lotan/<kind>/<name>.md` `` (defaulting blank `coreRoot` to `~/.lotan/user-assets`; leaving `workflow.md.tmpl` unchanged for repo-scope renders), preserving YAML `description`, `disable-model-invocation: true`, and `UserScopeSkills` lint-first `preamble`.
  - Place at `UserGeminiSkillWrapperPath(name)` (`.lotan/harness/gemini/plugins/lotan/skills/<name>/SKILL.md`, installed to `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md`).
  - Existing `verifyWith` (`internal/install/verify.go:154`) and `retireObsolete` (`internal/install/reconcile.go:738`) automatically judge stray wrappers and retire stale marker-bearing `<name>/SKILL.md` entries on `lotan update --assets-only` and rollback.

#### 1b. Canonical `agy` Persona Tool Names, Read-Only Enforcement, MCP Grants, & `Step protocol` (`internal/adapters/render.go`, `.lotan/adapters/templates/agy-persona.md.tmpl`, `internal/personaaudit/boundaries.go`)
- In `internal/adapters/render.go:428-484` (`addAgy`):
  - Replace dead IDE tool names (`list_dir`, `grep_search`, `find_by_name`, `write_to_file`, `replace_file_content`) with canonical `agy` CLI tool names:
    - Base read tool for every persona: `read_file`.
    - Inspect `[persona.pi.<name>]` `excludeTools` and `tools` from `r.bindings[name].vals` (the single source of truth in `.lotan/adapters/adapter.toml`):
      - `role == "author"`:
        - Always grant `run_command`.
        - Grant `write_file` unless `excludeTools` contains `write` (`architecture-diagrammer` excluded).
        - Grant `edit_file` unless `excludeTools` contains `edit` (`architect`, `principal-architect`, `architecture-diagrammer` excluded).
        - Grant `call_mcp_tool, list_resources, read_resource` when `tools` declares any `mcp:` token (`architecture-diagrammer`) OR for orchestrator/research seats (`build-orchestrator`, `lotan-research`).
        - Grant `invoke_subagent` ONLY for `build-orchestrator` and `lotan-research`.
      - `role == "review"`:
        - Grant `run_command` ONLY when `r.reviewShell[name]` is true (`qa-breaker`).
        - Never grant `write_file`, `edit_file`, `invoke_subagent`, or MCP tools.
  - Update `isResearchSkill(name)` description from `"Run the canonical Shachar Research workflow."` to `"Run the canonical Lotan Research workflow."`.
- Update `.lotan/adapters/templates/agy-persona.md.tmpl` to render `## Context brief`, `## Tool binding` (documenting `agy` native tools `run_command`, `read_file`, `write_file`, `edit_file`, `call_mcp_tool`, plus `lotan_run_subagent` / `lotan subagent run` for delegating step personas), and `## Step protocol` (`LIVE CONFIRMATION`, `NAVIGATION`, `SPAWN BUDGET`, mirroring `.lotan/adapters/templates/persona.md.tmpl`), gated behind the same persona-only conditional token as `{{context_brief}}` so `agy-lotan-research.md` omits all three and `TestContextBriefOnPiAndAgyPersonasOnly` remains consistent.
- Update `internal/personaaudit/boundaries.go:22`:
  ```go
  agyMutating = []string{"run_command", "write_file", "edit_file", "write_to_file", "replace_file_content", "invoke_subagent"}
  ```
  and verify that `review` personas cannot hold any mutating tool (except `run_command` for `review_shell`), and non-orchestrator personas cannot hold `invoke_subagent`.
- Add `adapters.OrchestratorFloorForAgy(l *tiers.Ladder, family, persona string) error` in `internal/adapters/orchestrator_floor.go`, enforcing that `persona`'s `AgyBinding(persona, family).Model` is distinct from every mechanical persona's (`workflow-mechanic`, `release-mechanic`) model on `family`.

---

### 2. Shared `internal/agyacp` Protocol Package (`internal/agyacp/`, `internal/supervisorrun/agy_acp.go`)

Extract the protocol engine from `internal/supervisorrun/agy_acp.go` into `internal/agyacp/`:
- `agyacp.Config`:
  ```go
  type Config struct {
      Argv               []string          // full launch argv (may already be wrapped by sandbox + limits)
      Dir                string            // subprocess working directory & session/new cwd
      Env                []string          // complete child env (already scrubbed/prepared by caller)
      Model              string            // applied via session/set_model when non-empty
      SystemPromptAppend string            // sent on session/new _meta.antigravity.systemPrompt.append
      MCPServers         []any             // passed on session/new mcpServers (non-nil empty slice when none)
      ClientName         string            // initialize clientInfo.name ("lotan-supervisor" | "lotan-worker")
      ClientVersion      string            // initialize clientInfo.version
      ProcessGroup       bool              // Setpgid + -pgid kill on Close/crash
      StderrSecrets      []string          // values scrubbed from captured stderr ring
      EventBuffer        int               // default 256
      WaitDelay          time.Duration     // default 2s
  }
  ```
- `agyacp.Client` methods: `Start(ctx)`, `Prompt(ctx, text)`, `Steer(ctx, text)`, `Abort(ctx)`, `NewSession(ctx, bootstrapPrompt)`, `Close(ctx)`, `Events() <-chan Event`, `ActiveTurn() bool`, `Stderr() string`, `PID() int`, `ExitCode() int`.
- Preserves every hardened invariant from `internal/supervisorrun/agy_acp.go`: LF-only JSON framing (U+2028/U+2029 safe), bounded event pump dropping text deltas under backpressure, fail-closed `session/request_permission` cancellation, `acpMethodNotFound` for unknown server requests, `usage_update` -> `EventContextStats`, `tool_call`/`tool_call_update` -> `EventToolStart`/`EventToolEnd`/`EventSubagentState`, `session/prompt` turn queueing on `Steer`, and `EventProcessExit` with scrubbed stderr tail.
- `internal/supervisorrun/agy_acp.go` shrinks to a thin adapter wrapping `*agyacp.Client` behind `HarnessDriver`.

---

### 3. Configuration & Billing Posture (`internal/config/`, `internal/events/`)

- **Provider constants (`internal/events/vocabulary.go`):** Add `ProviderAgyGemini = "agy-gemini"` and `ProviderAgyClaude = "agy-claude"` beside `ProviderGoogleAIUltra`.
- **Multi-harness `[worker] harnesses` list & per-harness `[worker.profiles.<name>]` (`internal/config/load.go:411`, `internal/config/types.go:410,1389`):**
  - Mirror Lotan's existing `usage.auth_key`/`usage.auth_keys` pattern: add `Harnesses []string` (`toml:"harnesses"`) and `Profiles map[string]WorkerProfile` (`toml:"profiles"`, with `Command`, `ResearchCommand`, `AcceptanceCommand` — all local-only, refused in committed `.agents/lotan.toml`) to `config.Worker`.
  - Remove the deprecation warning and Pi-rewrite for `WorkerHarnessAgy`.
  - Normalize `Harnesses`: if `harnesses` is set, validate non-empty unique entries from `{pi, claude, codex, agy, generic}` and set `Harness = Harnesses[0]`; else normalize scalar `harness` to `Harnesses = []string{Harness}`. Helper `cfg.Worker.HasHarness(name)` and `cfg.Worker.CommandsFor(name)` (returns `[worker.profiles.<name>]` falling back to top-level `[worker]` commands for `Harnesses[0]`).
  - `requireHarnessCommand` validates each configured harness's commands (for `"agy"`, requires `argv[0]` to be `"agy"` or a literal absolute path to `agy`, `len(argv) >= 2 && argv[1] == "acp"`, and refuses `--server`).
  - Provider↔harness compatibility check: every provider in `[usage] auth_keys` MUST have at least one compatible harness in `cfg.Worker.Harnesses` (`agy-gemini`/`agy-claude` require `"agy"`; `anthropic`/`google-ai-ultra`/`openai-codex` require `"pi"`, `"claude"`, `"codex"`, or `"generic"`), else fail closed (exit `2`) naming `worker.harnesses` and `usage.auth_keys`.
- **Local-only `[antigravity] claude_review_order` (`internal/config/types.go:1160`, `internal/config/enterprise.go`):**
  - Add `ClaudeReviewOrder []string` (`toml:"claude_review_order" json:"claude_review_order"`, default `[]string{"agy", "pi"}`) to `config.Antigravity`, controlling cross-family Claude review backend preference (e.g., `["pi", "agy"]` for Neon-builder-on-`agy` + Claude-reviewer-on-`pi` workstations, `["agy", "pi"]` by default, or `["agy"]` for pure-`agy` fleets).
  - Validate as a non-empty unique list whose elements are in `{"agy", "pi"}` (else exit `2`). Not in `committableKeys` -> refused before decode in committed `.agents/lotan.toml` with exit `2`.
  - Helper `cfg.Antigravity.AllowsPiReviewFailover() bool` returns `slices.Contains(cfg.Antigravity.ClaudeReviewOrder, config.WorkerHarnessPi)`.
- **Default `auth_keys` & tier-ladder validation (`internal/config/usage.go`, `internal/config/tiers.go`):**
  - When `cfg.Worker.Harnesses` is strictly `["agy"]` and neither `usage.auth_keys` nor `usage.auth_key` was explicitly defined in any layer, default `cfg.Usage.AuthKeys` to `[]string{events.ProviderAgyGemini, events.ProviderAgyClaude}` (and `AuthKey = events.ProviderAgyGemini`). When multiple harnesses are listed (e.g. `["agy", "pi"]`) without explicit `auth_keys`, default to `[]string{events.ProviderAgyGemini, events.ProviderAnthropic}` if `"agy"` precedes `"pi"` (or `["anthropic"]` if `"pi"` is first).
  - In `validateTierRefs` (`internal/config/tiers.go:87`): for `"agy-gemini"` or `"agy-claude"`, call `l.ValidateAgy()` and verify `"gemini"` / `"claude"` is in `l.AgyFamilies()`; keep refusing `"antigravity-gemini"` with the migration error to `"google-ai-ultra"`.
- **Fail-closed `[usage.api_budget]` guard (`internal/config/usage.go`, `internal/config/load.go:1042`):**
  - Add `(b APIBudget) HasCaps() bool` (`MaxUSDPerRun > 0 || MaxUSDPerDay > 0 || MaxTokensPerRun > 0 || MaxTokensPerDay > 0`).
  - In `config.Load`: if `cfg.Worker.HasHarness(WorkerHarnessAgy) && cfg.Usage.APIBudget.HasCaps()`, return `errs.Configf` (exit `2`) naming `usage.api_budget` and `worker.harnesses`, explaining that `agy` operates in subscription billing mode and does not expose billed token counts.

---

### 4. `agy` Harness Adapter (`internal/harness/agy.go`)

- Add `KindAgy HarnessKind = config.WorkerHarnessAgy` and return `agyAdapter{}` from `harness.For(config.WorkerHarnessAgy)`.
- `agyAdapter.BuildLaunch(tmpl, lc)`:
  - Validates `tmpl` is an `agy acp` command (no `--server`).
  - Ensures `--process-per-session` is present in the `agy acp` flags.
  - For consumer repositories (`renderedDir(lc, ".agents")`), appends `--add-dir <renderedRoot>` when it exists.
  - Expands all standard placeholders (`{bead}`, `{title}`, `{worktree}`, `{run_dir}`, `{journal}`, `{repo}`, `{grants}`, `{base_branch}`, `{external_ref}`, `{model}`, `{effort}`).
  - Exports `LOTAN_AGY_FAMILY` (`"gemini"` for `agy-gemini`, `"claude"` for `agy-claude`) into `extraEnv`.
- Update `harness.LaunchEnv` (`internal/harness/adapter.go:90-97`) so `KindAgy` resolves adapter env via an env-only helper (or passes `[]string{string(KindAgy), "acp"}`) rather than calling `BuildLaunch([]string{"agy"}, lc)`, ensuring `LOTAN_AGY_FAMILY` is reliably exported when `lotan worker` calls `harness.LaunchEnv`.
- Export `ParseAgyACPWorkerArgv(argv []string) (AgyACPLaunchSpec, error)` separating:
  - `SubprocessArgv`: real `agy acp ...` flags (`--dangerously-skip-permissions`, `--process-per-session`, `--agent`, `--add-dir`, `--gemini-dir`, `--app-data-dir`, `--disable-telemetry`, etc.), ensuring `--process-per-session` is present and rejecting `--server`.
  - `Model`: extracted from `--model <id>` (applied via ACP `session/set_model`).
  - `Effort`: extracted from `--effort <level>` (metadata/validation).
  - `InitialPrompt`: joined trailing positional prompt argument(s) (sent via ACP `session/prompt`).

---

### 5. First-Class `agy` OS Sandbox Confinement (`internal/sandbox/`)

- Remove `".gemini"` from unconditional `sensitiveHome` (`internal/sandbox/sandbox.go:336`) and move it to a dedicated `geminiRootMask` applied for every non-`agy` harness identically to today.
- Extend `sandbox.Spec`:
  ```go
  AgyAppDataDir   string // per-run writable app-data-dir inside StateRunDir (0700)
  AllowPiFailover bool   // when Harness=="agy", RO-expose ~/.pi/agent/auth.json
  ```
- Define explicit read-only host staging allowlists (`internal/sandbox/agy.go`):
  - Under `<HomeDir>/.gemini/antigravity-cli`: `antigravity-oauth-token-unified`, `installation_id`, `bin`, `builtin` (regular files/dirs only; symlinks escaping `<HomeDir>/.gemini` or pointing into `~/.lotan` are refused).
  - Under `<HomeDir>/.gemini/config`: `plugins/lotan`, `config.json`, `skills.json`.
  - **Explicitly never exposed:** `conversations/`, `brain/`, `conversation_summaries.db*`, `history.jsonl`, `mcp_oauth_tokens.json*`, `daemon/`, `persistent_terminals/`, `log/`, `annotations/`, `mcp_config.json`.
- **Linux `bwrap` (`internal/sandbox/bwrap.go`):**
  1. Mask host `~/.gemini` with `--perms 0700 --tmpfs <home>/.gemini`.
  2. Bind isolated writable `AgyAppDataDir` at `<home>/.gemini/antigravity-cli`.
  3. Overlay each existing staged host file/dir inside `<home>/.gemini/antigravity-cli` and `<home>/.gemini/config` with `--ro-bind` (behind `--perms 0700 --dir` ancestors).
  4. When `spec.AllowPiFailover` is true and `~/.pi/agent/auth.json` exists, add `--ro-bind` for `~/.pi/agent/auth.json` after credential masks (keeping rest of `~/.pi` masked).
  5. Works seamlessly with `network = "isolated"` (`pasta` wrapping `bwrap`) and `network = "proxy-only"` (`--unshare-net` + `_sandbox-proxy-bridge`).
- **macOS `sandbox-exec` (`internal/sandbox/seatbelt.go`):**
  1. Keep `(deny file-read* file-write* (subpath "<home>/.gemini"))`.
  2. Allow `file-read-metadata` on `<home>/.gemini`, `antigravity-cli`, `config`, `config/plugins`.
  3. Allow `file-read*` (never `file-write*`) ONLY on the exact staged host files/dirs (plus `~/.pi/agent/auth.json` when `AllowPiFailover` is true).
  4. Stage `<StateRunDir>/agy-gemini/{antigravity-cli,config}` with symlinks to those read-only host files/dirs; export `LOTAN_AGY_GEMINI_DIR=<StateRunDir>/agy-gemini` and `LOTAN_AGY_APP_DATA_DIR=<StateRunDir>/agy-gemini/antigravity-cli` via `WrapResult.EnvOverrides` (so non-`agy` test probe binaries in `IT-LIVE-03` never receive unexpected CLI flags), and have `internal/worker/acp_runner.go` + `internal/subagent/broker.go` append `--gemini-dir`/`--app-data-dir` to `agy acp` / `agy --no-server -p` when those env vars are set.
  5. Zero secret bytes are ever copied into `StateRunDir`; `Cleanup` removes staging symlinks before archival.

---

### 6. `lotan worker` ACP Runner, Run-Directory Steering IPC, & Heartbeat (`internal/worker/`, `internal/scheduler/`, `internal/cli/`)

#### 6a. `lotan worker` ACP Mode (`internal/worker/acp_runner.go`, `internal/cli/worker_cmd.go`)
- Add `--harness <kind>` and `--oneshot` (for `main-sync`, which has no `--run` journal and exits when its single ACP turn completes) to `lotan worker`.
- When running an `agy acp` worker:
  1. Parse `AgyACPLaunchSpec` via `harness.ParseAgyACPWorkerArgv(argv)`.
  2. Prepare `AgyAppDataDir` (`0700` inside `StateRunDir`, or temp dir for `--oneshot`), apply `sandbox.Wrap` + `limits.Apply` to `SubprocessArgv` (with `--disable-telemetry` added when `TelemetryOff` is true).
  3. Build `mcpServers` for `session/new` containing `{"name": "lotan-subagent", "type": "stdio", "command": exePath, "args": ["subagent", "mcp"]}` (executes inside the worker's sandbox with the worker's env) plus `SystemPromptAppend` instructing `agy` to delegate step personas via `lotan_run_subagent` (or `lotan subagent run`).
  4. Start `*agyacp.Client`, write atomic `0600` `<StateRunDir>/worker-acp.json` (`schema: "lotan.worker.acp/v1"`, `pid`, `spawn`, `harness: "agy"`, `model`, `started_at`), and send `InitialPrompt`.
  5. **Event streaming & heartbeat:** On every `agyacp.Event`:
     - Print formatted, secret-scrubbed live progress lines to stdout (visible in `herdr-core`/`zellij`/`tmux` panes and `headless` logs).
     - Append NDJSON record to bounded rolling `<StateRunDir>/worker-stream.jsonl` (`0600`, max 4 MiB rotated once).
     - Atomically update `<StateRunDir>/worker-heartbeat.json` (`schema: "lotan.worker.heartbeat/v1"`, `spawn`, `event_seq`, `last_event_at`, `turn_active`, `last_event_kind`, `context_used_tokens`, `rate_limited`, `rate_limit_detail`, `state_digest`), throttled to 1 Hz + immediate flush on turn/tool/rate-limit transitions.
  6. **Steering IPC (`internal/worker/steer.go`):**
     - Poll `<StateRunDir>` (200 ms ticker) for `steer-*.json` (`schema: "lotan.worker.steer/v1"`, `id`, `kind`, `text`, `created_at`, max 16 KiB, `0600`).
     - Claim atomically via rename to `.acked`, call `acpClient.Steer(ctx, msg.Text)`, log to `worker-stream.jsonl`, and unlink.
  7. **Turn completion & signals:**
     - When `EventAgentEnd` fires and no unclaimed `steer-*.json` remains, cleanly close `acpClient` (`exit_code: 0` unless turn ended with error), remove `worker-acp.json`, fold `worker-usage.json`, journal `worker.finished`, and linger if `--linger`.
     - On `SIGINT`/`SIGTERM`/`SIGHUP`: call `acpClient.Abort` (3 s grace), `acpClient.Close` (killing `-pgid` if `ProcessGroup`), clean up sandbox + `worker-acp.json`, journal `worker.finished` with `-int(sig)`.

#### 6b. Eliminating `Mux.WriteChars` & `Mux.DumpScreen` for ACP Workers (`internal/scheduler/`, `internal/cli/`)
- **`internal/scheduler/deliver.go`:** `deliverPaneMessage(runDir, paneID, mux, kind, text)` checks for live `<runDir>/worker-acp.json`; if present, writes atomic `0600` `<runDir>/steer-<ts>-<rand>.json` instead of calling `mux.WriteChars(paneID, text)`. Wired into all four scheduler sites (`brief.go:67`, `refreshphase.go:339`, `reviewloop.go:280`, `throttlephase.go:281`) and `internal/cli/lifecycle_cmd.go:137` (`lotan brief`). Non-ACP panes keep `Mux.WriteChars` unchanged.
- **Heartbeat-backed stalls, activity, and Hub `PaneDigest`:**
  - `internal/scheduler/stalls.go` & `internal/scheduler/providerhold.go`: When `<runDir>/worker-heartbeat.json` matches `run.SpawnToken`, sample `event_seq` + `last_event_at` before/after `settle`: advancing `event_seq` clears stall; `rate_limited == true` calls a new `observePaneRateLimit` helper extracted from `observePaneScreen` in `internal/scheduler/providerhold.go` without `budget.ClassifyScreen`; unchanged `state_digest` confirms stall.
  - `internal/scheduler/paneactivity.go`: Add `workerHeartbeatActivity(runDir)` alongside git reflog / changed files / Pi & Claude session dirs.
  - `internal/hubclient/actions.go` (`Actions.PaneDigest`): Read `<a.Config.RunDir(run.RunID)>/worker-heartbeat.json` (matching `run.SpawnToken`) and hash `state_digest` before falling back to `a.ScreenReader`, so `headless` and `agy` ACP workers report real progress digests while `Actions.PaneTail` and `hubScreenReader` stay untouched.
- **Operator inspection & steering (`internal/cli/worker_attach_cmd.go`):**
  - Extend `lotan attach` with `--run <run-id>`, `--follow` (default `true` when attached to a live run), and `--steer <text>` (one-shot steer without streaming).
  - Refuses combining `--run` with any conductor-only flag declared on `conductAttachFlagSet` (`--max-priority`, `--interval`, `--max-ticks`, `--no-revive`, `--verbose`, `--no-reload`) with exit `2`.
  - Streams `<StateRunDir>/worker-stream.jsonl`, displays any pending `lotan ask` question, and accepts interactive lines (or `/answer <text>` / `/steer <text>` / `/quit`) writing atomic `steer-*.json` or calling the `lotan answer` journal writer. Bare `lotan attach [--max-priority N]` is 100% unchanged.

---

### 7. In-Pane Subagent Broker & Cross-Family Failover (`internal/subagent/`, `internal/cli/subagent_cmd.go`)

- **CLI:** `lotan [--repo TARGET] [--json] subagent run --persona <name> [--prompt TEXT | --prompt-file PATH] [--cwd DIR] [--family auto|gemini|claude] [--parent-family F] [--no-cross-family] [--timeout DUR] [--json]` and `lotan subagent mcp`.
- **Resolution & execution (`internal/subagent/broker.go`):**
  1. Resolve 4-layer ladder via `tiers.LoadLayered` + `ladder.ValidateAgy()` + `adapters.ValidatePersonaFloors(ladder)` (with the same sandbox permission fallback as `tiers resolve`).
  2. Read persona `role` (`"author"` | `"review"`) and `excludeTools` from `adapter.toml` (+ overlay manifest). Unknown persona -> exit `2`.
  3. Resolve `agy` agent name: `agy-ovl-<h8>-<persona>` when an overlay agent exists under `~/.gemini/config/plugins/lotan/agents/`, else `agy-<persona>`.
  4. Read live quota snapshot read-only from `~/.lotan/usage.json` (or `$LOTAN_USAGE_FILE`) via `usage.ReadSnapshot` (non-fatal if absent; treats absent snapshot as unknown/optimistic try).
  5. Compute target family: explicit `--family` if given; else if `role == "review"` and `!noCrossFamily`, `ladder.AgyCrossFamily(parentFamily)` (default `gemini -> claude`); else `parentFamily`.
  6. **Execution & configurable failover chain for `targetFamily == "claude"`:**
     - Iterate `cfg.Antigravity.ClaudeReviewOrder` (default `["agy", "pi"]`, e.g. `["pi", "agy"]` on a Neon-builder/`pi`-reviewer workstation, or `["agy"]` for pure-`agy`):
       - **Backend `"agy"` (`agy-3p`):** If snapshot `3p-*` `Allowance("claude", 1, 0)` has room (or snapshot absent), run `agy --no-server -p [--gemini-dir ...] [--app-data-dir ...] --agent <agyAgent> --model <b.Model> --effort <b.Effort> --output-format json <prompt>` (adding `--dangerously-skip-permissions` only when `role == "author"` or `qa-breaker`). If snapshot shows `3p-*` halted/exhausted, record skipped attempt (`reason: "quota-halted"`) and advance immediately. If subprocess returns HTTP 429 / `RESOURCE_EXHAUSTED` / quota exhaustion, record attempt and advance.
       - **Backend `"pi"` (`pi-anthropic`):** If `pi` is on `PATH`, persona has an `anthropic` Pi binding, and snapshot does not show every Pi `anthropic` account halted (>= 95%), run `pi -p --no-session --model anthropic/<b.Model> --thinking <b.Effort>` with the rendered persona prompt and `--tools` honoring `excludeTools` (no `edit`/`write` for review personas). On 429/auth-unavailable/exhaustion, record attempt and advance.
     - **Final degradation (`agy-gemini`):** If every configured backend in `claude_review_order` is exhausted/halted/unavailable, run `agy --no-server -p --agent <agyAgent> --model <gemini.Model> --effort <gemini.Effort> --output-format json <prompt>`, setting `cross_family: false, degraded: true`.
  7. Enforce timeout from `--timeout` else `$LOTAN_SPAWN_BUDGET_SECONDS` with `Setpgid: true` and `-pgid` kill on expiry.
  8. Emit `lotan.subagent.run/v1` JSON (or plain output text without `--json`), including `persona`, `role`, `requested_family`, `resolved_family`, `backend`, `model`, `effort`, `cross_family`, `degraded`, `attempts`, `exit_code`, and `output`.
- **MCP server (`internal/subagent/mcp.go`):** Thin stdio JSON-RPC 2.0 MCP server (`initialize`, `tools/list`, `tools/call`) exposing one tool `lotan_run_subagent(persona, prompt, cwd?, family?, no_cross_family?, timeout_seconds?)` that delegates directly to `subagent.Run`.

---

### 8. Dual-Family `agy` Subscription Throttling (`internal/conductor/agy.go`, `internal/cli/usage_wiring.go`, `internal/cli/conduct.go`)

- **`internal/conductor/agy.go`:**
  - Generalize `agyGeminiBuckets` to `agyBucketsForFamily(family string) []usage.AgyBucket` covering `"gemini"` (`gemini-5h`, `gemini-weekly`) and `"claude"` (`3p-5h`, `3p-weekly`).
  - Add `ObservedFamily(family string) bool` and `ObservationForFamily(family string, now time.Time) throttle.PooledObservation`; keep `Observed()` / `Observation(now)` delegating to `"gemini"`.
  - Publish `AgySample` into `~/.lotan/usage.json` whenever `a.publish` is true (including when `[worker] harness = "agy"` in subscription mode) so sandboxed `lotan subagent run` reads fresh `gemini-*` and `3p-*` buckets.
- **`internal/cli/conduct.go:510`:** Update `observesAgyUsage(cfg)` to return `cfg.Usage.Mode != config.UsageModeAPI && (cfg.Antigravity.PublishMixedCache || cfg.Worker.HasHarness(config.WorkerHarnessAgy))`.
- **`internal/cli/usage_wiring.go:191`:** Map:
  - `events.ProviderAgyGemini` -> `agyFleetProviderFor(k, weight, agy, "gemini", w.now)`
  - `events.ProviderAgyClaude` -> `agyFleetProviderFor(k, weight, agy, "claude", w.now)`
  - `events.ProviderGoogleAIUltra` -> `agyFleetProviderFor(k, weight, agy, "gemini", w.now)` (unchanged for Pi fleets)
- **`internal/scheduler/panemodel.go`, `paneorchestrator.go`, `spawnpane.go`, & `mainsync.go`:**
  - Add `s.harnessForProvider(provider string) string` selecting the first harness in `cfg.Worker.Harnesses` compatible with the headroom-chosen `provider` (`agy-gemini`/`agy-claude` -> `"agy"`; `anthropic`/`google-ai-ultra`/`openai-codex` -> first of `"pi"`, `"claude"`, `"codex"`, `"generic"`), and `cfg.Worker.CommandsFor(selectedHarness)` for that pane's command template.
  - When `selectedHarness == config.WorkerHarnessAgy`, `orchestratorBinding` loads the 4-layer `tiers.Ladder` + `ValidateAgy()`, resolves Build/Acceptance via `ladder.AgyBinding(persona, family)` and Research via `ladder.AgyResearchBinding(family)`, validates Build floor via `adapters.OrchestratorFloorForAgy`, maps `"agy-gemini"` <-> `"gemini"` and `"agy-claude"` <-> `"claude"`, and feeds `ThrottleOrders` per family for admission, soft caps, hardening, and 95% forced handoffs. When `selectedHarness == config.WorkerHarnessPi`, the pane launches normally via Pi on the same fleet!

---

## Security & Failure Modes

- **Zero secret leaks in `StateRunDir` or logs:** Credentials are staged strictly read-only (`--ro-bind` on Linux, `file-read*` + symlink on macOS); `agyacp` scrubs stderr tails; `worker-stream.jsonl` and `worker-heartbeat.json` carry zero auth tokens.
- **Host `~/.gemini` isolation:** Host `conversations/`, `brain/`, `history.jsonl`, `mcp_oauth_tokens.json`, `daemon/`, `persistent_terminals/`, and `mcp_config.json` are unreachable inside `bwrap` and Seatbelt sandboxes; `--server` is refused at config validation and `--process-per-session` / `--no-server` is mandatory.
- **Fail-closed billing guard:** `[usage.api_budget]` hard USD/token caps with `[worker] harness = "agy"` fail config load (exit `2`) before any pane spawns.
- **Fail-closed ACP permissions:** Any unexpected `session/request_permission` from `agy acp` is cancelled immediately so unattended workers never hang.
- **Process-group cleanup:** Both `lotan worker` (`pasta`/`bwrap`/`agy acp`) and `lotan subagent run` launch in `Setpgid: true` and reap `-pgid` on timeout or termination with zero orphaned processes.

---

## Behavioral Testing Strategy (`docs/testing.md`)

- **Wave 1 unit tests (`internal/adapters/skill_test.go`, `render_test.go`, `user_agents_test.go`, `orchestrator_floor_test.go`, `internal/install/gemini_test.go`, `expected_test.go`, `internal/personaaudit/audit_test.go`):**
  - Verify `RenderUserGeminiSkills` publishes core skills (`lotan-research`, `lotan-drain`), workflows (`lotan-build`), hidden skills (`disable-model-invocation: true`), lint-first `UserScopeSkills`, and that `retireObsolete` removes stale marker-bearing wrappers.
  - Verify `addAgy` emits canonical `agy` CLI tools, masks `write_file`/`edit_file` on `architecture-diagrammer`, masks `edit_file` on `architect`/`principal-architect`, grants Miro MCP tools to `architecture-diagrammer`, includes `## Tool binding` + `## Step protocol`, and `personaaudit` rejects both canonical and legacy mutating tools on review personas.
- **Protocol, config, harness, and sandbox unit tests (`internal/agyacp/client_test.go`, `internal/config/{load,tiers,usage}_test.go`, `internal/harness/agy_test.go`, `internal/sandbox/agy_test.go`):**
  - Scripted fake ACP child verifying handshake, `mcpServers`, `Steer`, `Abort`, `session/request_permission` fail-closed cancel, `usage_update`, and `ProcessGroup` teardown.
  - Config tests verifying `[worker] harness = "agy"` acceptance, `--server` refusal, `agy-gemini`/`agy-claude` tier validation, and `[usage.api_budget]` fail-closed exit `2`.
  - Sandbox argv/SBPL tests verifying `~/.gemini` masking for non-`agy`, isolated `AgyAppDataDir` + RO credential/plugin staging + hidden host `conversations/`/`daemon/`/`mcp_oauth_tokens.json`/`mcp_config.json` + optional RO `~/.pi/agent/auth.json` + `network = "isolated"` and `"proxy-only"`.
- **Worker, subagent broker, throttling, and scheduler unit tests (`internal/worker/{acp_runner,steer}_test.go`, `internal/subagent/{broker,mcp}_test.go`, `internal/conductor/agy_test.go`, `internal/scheduler/agy_acp_scheduler_test.go`, `internal/cli/{subagent_cmd,worker_attach_cmd}_test.go`):**
  - Full steering IPC round-trip (`brief`/`sync`/`review`/`handoff`), heartbeat stall detection (zero `DumpScreen`), `main-sync --oneshot`, dual-family `agy-gemini` + `agy-claude` throttle caps & forced handoffs, and all three failover legs (`agy-3p` -> `pi-anthropic` -> `agy-gemini` degradation) via scripted fake `agy`/`pi` executables.

---

## IT Impact

Current Tier-1 scenario count is **46** (warn threshold 50, fail ceiling 60). This change adds **2** Tier-1 scenarios (total **48**, safely inside budget) and updates **3** existing scenarios:

- **Add `IT-COND-12`** (`internal/itest/seam_conductor_test.go`, Boundary: `conductor`): End-to-end `[worker] harness = "agy"` worker orchestration through real compiled `lotan`: spawns Build + Research panes wrapping `agyShim` ACP mode, verifies `lotan subagent run` cross-family failover (`agy-3p` 429 -> `pi` Anthropic -> `agy-gemini` degradation), delivers scheduler reload brief and `lotan attach --run --steer` over `steer-*.json` with zero `WriteChars`, verifies heartbeat stall detection with zero `DumpScreen`, and completes cleanly.
- **Add `IT-THR-05`** (`internal/itest/seam_throttle_test.go`, Boundary: `throttle`): Dual-family `agy-gemini` + `agy-claude` throttling through real `lotan` + `agyShim` (`agy usage --json` reporting `gemini-*` and `3p-*` buckets): verifies independent per-family shares/caps and 95% `3p-5h` halt & forced handoff of `agy-claude` panes via `steer-*.json` while `agy-gemini` continues admitting work. The `[usage.api_budget]` fail-closed guard for `agy` is covered at the unit tier (`internal/config/worker_harnesses_test.go`).
- **Update `internal/itest/shims_test.go`:** Extend `agyShim` (`AgyState`) to support one-shot `agy --no-server -p` subagent calls (with configurable 429/quota-exhaustion fault injection per model family) and `agy usage --json` alongside existing `agy acp` mode.
- **Update `IT-ISO-07`** (`internal/itest/seam_isolation_test.go`): Refresh drift-review binding for modified `Bundled qa-breaker review persona with audited shell-review isolation` verifying canonical `write_file`/`edit_file` exclusion on `agy`.
- **Update `IT-LIVE-03`** (`internal/itest/live/seam_sandbox_live_test.go`, Tier-2 live): Add a sub-leg running a real `bwrap` (and `sandbox-exec` on macOS) probe with `Spec.Harness = "agy"` proving host `~/.gemini/antigravity-cli/{conversations,mcp_oauth_tokens.json}` and `~/.gemini/config/mcp_config.json` are unreadable, staged credentials and `plugins/lotan` are read-only, and per-run `AgyAppDataDir` is writable.
- **Retire:** none.

---

## Spec-Test Bindings

All new and modified canonical requirements bind directly to live Go unit or Tier-1 integration tests via `@spec-ref:` / `SpecRefs` (**zero new waivers** needed):

| Spec Ref | Bound Test(s) |
| --- | --- |
| `openspec/specs/lotan/payload/spec.md#User-scope Gemini plugin publishes all core skills and workflows` | `internal/adapters/skill_test.go`, `internal/install/gemini_test.go` |
| `openspec/specs/lotan/payload/spec.md#Canonical Agy persona tool names, read-only enforcement, MCP grants, and Step protocol` | `internal/adapters/render_test.go`, `internal/adapters/user_agents_test.go`, `internal/personaaudit/audit_test.go` |
| `openspec/specs/lotan/payload/spec.md#Bundled qa-breaker review persona with audited shell-review isolation` (MODIFIED) | `internal/itest/seam_isolation_test.go` (`IT-ISO-07`, updated), `internal/personaaudit/audit_test.go` |
| `openspec/specs/lotan/configuration/spec.md#Multi-harness [worker] harnesses list, first-class agy, and fail-closed API budget guard` | `internal/config/load_test.go`, `internal/config/usage_test.go`, `internal/config/worker_harnesses_test.go` |
| `openspec/specs/lotan/configuration/spec.md#Fleet providers are bound by the tier ladder` (MODIFIED) | `internal/config/tiers_test.go` (updated), `internal/config/research_persona_test.go` (updated) |
| `openspec/specs/lotan/worker/spec.md#Multi-harness worker execution` (MODIFIED) | `internal/harness/agy_test.go`, `internal/scheduler/panemodel_harness_test.go` (updated) |
| `openspec/specs/lotan/worker/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness` | `internal/worker/acp_runner_test.go`, `internal/worker/steer_test.go`, `internal/scheduler/agy_acp_scheduler_test.go`, `internal/itest/seam_conductor_test.go` (`IT-COND-12`) |
| `openspec/specs/lotan/worker/spec.md#First-class Agy OS sandbox confinement on bwrap and Seatbelt` | `internal/sandbox/agy_test.go`, `internal/itest/live/seam_sandbox_live_test.go` (`IT-LIVE-03`) |
| `openspec/specs/lotan/throttling/spec.md#Dual-family Agy subscription quota throttling and forced handoff` | `internal/conductor/agy_test.go`, `internal/cli/usage_wiring_test.go`, `internal/itest/seam_throttle_test.go` (`IT-THR-05`) |
| `openspec/specs/lotan/cli/spec.md#In-pane subagent broker CLI and MCP server with cross-family failover` | `internal/subagent/broker_test.go`, `internal/subagent/mcp_test.go`, `internal/cli/subagent_cmd_test.go`, `internal/itest/seam_conductor_test.go` (`IT-COND-12`) |
| `openspec/specs/lotan/cli/spec.md#Operator worker inspection and interactive steering via lotan attach --run` | `internal/cli/worker_attach_cmd_test.go`, `internal/itest/seam_conductor_test.go` (`IT-COND-12`) |
| `openspec/specs/lotan/observability/spec.md#Dynamic fleet operational metrics` | `internal/telemetry/fleet_test.go`, `internal/harness/select_telemetry_test.go`, `internal/throttle/fleet_telemetry_test.go`, `internal/scheduler/fleettelemetry_test.go`, `internal/worker/retry_telemetry_test.go` |
| `openspec/specs/lotan/observability/spec.md#Structured fleet audit log records (lotan.fleet.audit/v1)` | `internal/audit/audit_test.go`, `internal/harness/select_telemetry_test.go`, `internal/throttle/fleet_telemetry_test.go`, `internal/scheduler/fleettelemetry_test.go`, `internal/worker/retry_telemetry_test.go` |
| `openspec/specs/lotan/observability/spec.md#Fleet audit record redaction and bounds` | `internal/audit/audit_test.go`, `internal/worker/retry_telemetry_test.go` |
