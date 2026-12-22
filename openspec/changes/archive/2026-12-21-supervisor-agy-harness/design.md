# Design: Supervisor `agy` Harness (`supervisor-agy-harness`)

## Architecture Overview

`internal/supervisorrun` already isolates LLM process transport behind `HarnessDriver` (`internal/supervisorrun/driver.go:53-73`). This change adds a second implementation, `AgyACPDriver` (`agy acp` over stdio JSON-RPC 2.0), switches the `[supervisor.runtime]` defaults to `agy`, wires harness-aware interactive prompt panes (`agy --model gemini-4-hydrogen-low --mode auto -i` + `ask_question`), and closes the `cwd = ~` skill-discovery gap via both `lotan install --user` and ACP `systemPrompt.append`.

```
lotan supervisor run
  ├── config.SupervisorRuntime (harness="agy" default | "pi" opt-in)
  │     └── reconcileSupervisorRuntime(seen) derives harness-matched defaults
  ├── supervisorHarness(rt, home, skillPath)
  │     ├── "agy" -> AgyACPDriver (`agy acp --dangerously-skip-permissions`)
  │     │              - JSON-RPC 2.0: initialize, session/new (_meta.antigravity.systemPrompt.append),
  │     │                session/set_model, session/prompt, session/cancel, session/close
  │     │              - session/request_permission -> fail-closed cancel
  │     │              - session/update -> DriverEvent (text_delta, tool_start/end,
  │     │                subagent_state for invoke_subagent, context_stats from usage_update)
  │     └── "pi"  -> PiRPCDriver (`pi --mode rpc`) [unchanged opt-in]
  ├── Runner (orchestrator)
  │     └── on EventContextStats (harness="agy"): if EstimatedTokens > TrimHighTokens
  │           -> requestRecycle(...) -> deferred clean NewSession once CanRecycle()
  └── PromptPanes
        ├── PromptCommand(): ["agy", "--model", <interactive_prompt_model>, "--mode", "auto", "-i"]
        │                    (or ["pi", "--model", <model>] for harness="pi")
        └── BuildPromptText(): emits `ask_question` (agy) or `ask_user_question` (pi)

lotan install --user
  └── ExpectedEntries(ScopeUser)
        └── RenderUserGeminiSupervisorSkills -> .lotan/harness/gemini/plugins/lotan/skills/<name>/SKILL.md
              -> placed at ~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md
```

### Protocol Trade-off (`agy acp` vs `agy -p --input-format stream-json`)
- **Chosen — `agy acp` (ACP JSON-RPC 2.0 over stdio):** Live probes against `agy` v1.6.1 confirm `initialize` (`protocolVersion: 1`, `_meta.antigravity: {tier, systemPrompt.append, autoReview, turnUsage}`), `session/new`, `session/set_model`, `session/close`, `session/cancel`, `usage_update` (`{used, size}`), and streaming `session/update` notifications. Supports in-process `NewSession` recycling and clean `Abort` without killing/respawning `agy`.
- **Rejected — `agy -p --input-format stream-json --output-format stream-json`:** Live probes show `agy` ignores `"cancel"`, `"abort"`, `"interrupt"`, `"new_session"`, `"steer"`, and `"control"` input events with stderr warnings; every abort or recycle would require killing and cold-starting the subprocess.

---

## Component Contracts

### 1. Local-Only Configuration & Per-Harness Default Resolution (`internal/config/supervisor.go`, `internal/config/load.go`)

#### Constants & Fields
Add harness constants and `InteractivePromptModel` to `SupervisorRuntime` (`internal/config/supervisor.go:96-135`):
```go
const (
    SupervisorHarnessAgy            = "agy"
    SupervisorHarnessPi             = "pi"
    DefaultSupervisorAgyModel       = "gemini-4-neon-high"
    DefaultSupervisorAgyPromptModel = "gemini-4-hydrogen-low"
    DefaultSupervisorPiModel        = "anthropic/claude-opus-5-5"
    DefaultSupervisorModel          = DefaultSupervisorAgyModel
)
```
Add field to `SupervisorRuntime`:
```go
// InteractivePromptModel overrides the model passed to interactive prompt
// panes without rewriting InteractivePromptCommand. Under harness "agy" it
// defaults to DefaultSupervisorAgyPromptModel ("gemini-4-hydrogen-low");
// setting it to "" passes no --model. Under harness "pi" an unset or empty
// value falls back to Model, then DefaultSupervisorPiModel.
InteractivePromptModel string `toml:"interactive_prompt_model"`
```
`SupervisorRuntime` remains strictly local-only (absent from `committableKeys`, refused before decode in `.agents/lotan.toml`).

#### Harness-Derived Defaults & Layered Override Semantics
A subtle hazard with layered TOML decoding is a user setting `harness = "pi"` (or overriding `harness` in a per-repo local config) without setting `command`, `model`, or `interactive_prompt_model`. Pre-filling `agy` values in `DefaultSupervisorRuntime()` alone would leave `Command = ["agy", "acp", ...]` and `Model = "gemini-4-neon-high"` under `harness = "pi"`.

Extend `supervisorDefinedKeys` (`internal/config/supervisor.go:1233`) with:
```go
runtimeCommand     bool // md.IsDefined("supervisor", "runtime", "command")
runtimeModel       bool // md.IsDefined("supervisor", "runtime", "model")
runtimePromptModel bool // md.IsDefined("supervisor", "runtime", "interactive_prompt_model")
```
Add helper functions and call `reconcileSupervisorRuntime(&sup.Runtime, seen)` after all layers have decoded in `LoadSupervisor`, `LoadSupervisorRuntime` (hoisting `var seen supervisorDefinedKeys` outside `if p, ok := top["supervisor"]` at `internal/config/supervisor.go:524-531`, matching `LoadSupervisor` at line 420), and `load.go` (right beside `reconcileSupervisorPlugins`):
- `DefaultSupervisorCommandFor(harness string) StringList`:
  - `"pi"` -> `StringList{"pi", "--mode", "rpc"}`
  - `"agy"` (default) -> `StringList{"agy", "acp", "--dangerously-skip-permissions"}`
- `DefaultSupervisorModelFor(harness string) string`:
  - `"pi"` -> `DefaultSupervisorPiModel` (`"anthropic/claude-opus-5-5"`)
  - `"agy"` (default) -> `DefaultSupervisorAgyModel` (`"gemini-4-neon-high"`)
- `reconcileSupervisorRuntime(r *SupervisorRuntime, seen supervisorDefinedKeys)`:
  - If `!seen.runtimeCommand`: `r.Command = DefaultSupervisorCommandFor(r.Harness)`
  - If `!seen.runtimeModel`: `r.Model = DefaultSupervisorModelFor(r.Harness)`
  - If `!seen.runtimePromptModel`:
    - If `r.Harness == SupervisorHarnessPi`: `r.InteractivePromptModel = ""` (inherits `r.Model` in `PromptCommand()`)
    - Else (`"agy"`): `r.InteractivePromptModel = DefaultSupervisorAgyPromptModel` (`"gemini-4-hydrogen-low"`)

Once the default flip lands (T6), `DefaultSupervisorRuntime()` returns the `"agy"` defaults (`Harness: "agy"`, `Command: ["agy", "acp", "--dangerously-skip-permissions"]`, `Model: "gemini-4-neon-high"`, `InteractivePromptModel: "gemini-4-hydrogen-low"`, `InteractivePromptEnabled: true`, `TrimHighTokens: 70000`, `TrimTargetTokens: 48000`, `IdleRecycleMinutes: 45`, `StatusIntervalSec: 600`). During T1–T5, `DefaultSupervisorRuntime()` stays on `"pi"` (with `DefaultSupervisorModel = DefaultSupervisorPiModel`) while all `"agy"` constants, `InteractivePromptModel`, `reconcileSupervisorRuntime`, `PromptCommand()` branching, and `"agy"` `/` validation land, so every intermediate PR passes `mise run go:test` and `mise run go:test:it` standalone until T6 flips the default atomically with docs and Tier-1 integration journeys.

#### `PromptCommand()` Contract (`internal/config/supervisor.go:272`)
```go
func (r SupervisorRuntime) PromptCommand() []string {
    if len(r.InteractivePromptCommand) > 0 {
        return slices.Clone([]string(r.InteractivePromptCommand))
    }
    if r.Harness == SupervisorHarnessPi {
        m := r.InteractivePromptModel
        if m == "" {
            m = r.Model
        }
        if m == "" {
            m = DefaultSupervisorPiModel
        }
        return []string{"pi", "--model", m}
    }
    if r.InteractivePromptModel != "" {
        return []string{"agy", "--model", r.InteractivePromptModel, "--mode", "auto", "-i"}
    }
    return []string{"agy", "--mode", "auto", "-i"}
}
```
Notice how `BuildPromptLaunch` (`internal/supervisorrun/prompt_text.go:220`) appends the instruction string as the final argv element: when `PromptCommand()` ends with `"-i"`, `agy` receives `["agy", "--model", "gemini-4-hydrogen-low", "--mode", "auto", "-i", "You are a lotan supervisor prompt. ..."]` — matching `agy`'s Go `flag.StringVar` requirement that `-i`/`--prompt-interactive` takes the next argv element as its argument.

#### Validation (`validateSupervisorRuntime`, `internal/config/supervisor.go:792`)
- `oneOf("supervisor.runtime.harness", r.Harness, SupervisorHarnessAgy, SupervisorHarnessPi)`
- Control-character check covers `r.Model`, `r.InteractivePromptModel`, and `r.VaultAddress`.
- Under `r.Harness == SupervisorHarnessAgy`:
  - If `strings.Contains(r.Model, "/")`: return error naming `supervisor.runtime.model` (never echoing the value): `"supervisor.runtime.model uses Pi-style provider/model syntax, which is invalid for harness \"agy\"; run 'agy models' for valid IDs or set harness = \"pi\""`.
  - If `strings.Contains(r.InteractivePromptModel, "/")`: return the matching error naming `supervisor.runtime.interactive_prompt_model` (never echoing the value).

---

### 2. Shared Process Env / Redaction & `AgyACPDriver` (`internal/supervisorrun/harness_env.go`, `agy_acp.go`)

#### Shared Helpers (`harness_env.go`)
Move `piEnv` (renamed `harnessEnv`), `isCredentialEnv`, `stderrRing`, and the runtime env constants (`EnvSupervisorRuntime`, `EnvSupervisorStateFile`, `EnvSupervisorTrimHigh`, `EnvSupervisorTrimTarget`) out of `pi_rpc.go` into `harness_env.go`. Both `PiRPCDriver` and `AgyACPDriver` use identical credential stripping (removing every `VAULT_*` or `LOTAN_*` variable containing `TOKEN` or `SECRET`, keeping model-provider/forge credentials) and identical 64 KiB secret-scrubbed stderr ring buffering.

#### `AgyACPDriver` (`agy_acp.go`)
```go
type AgyACPConfig struct {
    Command            []string // default ["agy", "acp", "--dangerously-skip-permissions"]
    Model              string   // applied via session/set_model when non-empty
    Dir                string   // working dir for subprocess & session/new cwd (default os.Getwd / home)
    SystemPromptAppend string   // passed as _meta.antigravity.systemPrompt.append on session/new
    StateFile          string   // exported as LOTAN_SUPERVISOR_STATE_FILE
    TrimHighTokens     int      // exported & attached to EventContextStats
    TrimTargetTokens   int      // exported & attached to EventContextStats
    EventBuffer        int      // default 256
}
```
`AgyACPConfigFromRuntime(rt config.SupervisorRuntime, home, dir, systemPromptAppend string) AgyACPConfig` constructs the production config.

**Wire protocol & concurrency model:**
- Stdio NDJSON (LF-delimited JSON-RPC 2.0, 64 KiB `bufio.Reader` matching `PiRPCDriver.readLoop` so U+2028/U+2029 inside JSON strings never split frames).
- Event pump goroutine (same bounded `maxQueuedEvents` queue dropping `EventTextDelta` under backpressure so stdout reading never stalls RPC responses).
- `Start(ctx, env)`:
  1. Launches `Command` with `Setpgid: true`, `WaitDelay: 2s`, `harnessEnv`, `stderrRing`.
  2. Sends `initialize`:
     ```json
     {"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":1,"clientCapabilities":{},"clientInfo":{"name":"lotan-supervisor","version":"1"}}}
     ```
  3. Calls `openSession(ctx)`:
     - Sends `session/new` with `{"cwd": dir, "mcpServers": []}` and, when `SystemPromptAppend != ""`, `"_meta": {"antigravity": {"systemPrompt": {"append": cfg.SystemPromptAppend}}}`. Stores `sessionId`.
     - When `cfg.Model != ""`: sends `session/set_model` with `{"sessionId": sid, "modelId": cfg.Model}`.
  4. If any handshake RPC fails, closes stdin, kills the process group if needed, reaps the child without emitting `EventProcessExit`, resets `d.proc = nil`, and returns the error.
- `Prompt(ctx, text)` and `Steer(ctx, text)`:
  - Both share the non-blocking turn queue (`turnQueue []string`, `turnActive bool`):
    - If `!turnActive`: sets `turnActive = true`, clears `aborting = false` and `turnText` builder, emits `EventAgentStart`, writes `session/prompt` (`{"sessionId": sid, "prompt": [{"type": "text", "text": text}]}`) asynchronously, and returns `nil` once written.
    - If `turnActive`: appends `text` to `turnQueue` and returns `nil` (settled decision #6: `Steer` queues as an immediate follow-up without disrupting in-flight tool calls or subagents).
  - When a `session/prompt` response arrives:
    - Emits `EventMessageEnd` with the accumulated `turnText` (plus `Err` if JSON-RPC returned an `error` object or non-normal error stopReason).
    - Under `d.mu`: if `len(turnQueue) > 0` and the session is still open and not aborting, dequeues the next prompt, resets `turnText`, and dispatches the next `session/prompt` immediately (keeping `turnActive = true` so `Runner` does not see a spurious idle gap).
    - Otherwise sets `turnActive = false` and `aborting = false`, closes any abort waiter, and emits `EventAgentEnd`.
- `Abort(ctx)`:
  - Clears `turnQueue`, marks `aborting = true`; if `turnActive`, sends JSON-RPC notification `{"jsonrpc":"2.0","method":"session/cancel","params":{"sessionId": sid}}` and waits for `turnActive` to become `false` (which also resets `aborting = false`), or `ctx.Done()`. If `!turnActive`, leaves `aborting = false` and returns immediately.
- `NewSession(ctx, bootstrapPrompt)`:
  - Clears `turnQueue`, `aborting = false`, and tracked subagents, calls `session/close` on the old `sessionId` (best-effort if the server already closed it), calls `openSession(ctx)` (getting a fresh `sessionId` + `session/set_model`), and if `bootstrapPrompt != ""` calls `Prompt(ctx, bootstrapPrompt)`.
- `TrimContext(ctx)`:
  - Returns `ErrTrimUnsupported` (settled decision #4).
- `Close(ctx)`:
  - Same orderly shutdown as `PiRPCDriver.Close`: closes stdin, waits for exit until `ctx.Done()`, then `SIGKILL`s `-pgid`, waits for goroutines, closes `Events()`.
- **Notification & server-request dispatch (`readLoop`):**
  - Server-initiated `session/request_permission` (has both `id` and `method`): immediately replies on stdin asynchronously with `{"jsonrpc":"2.0","id": <id>,"result":{"outcome":{"outcome":"cancelled"}}}` (settled decision #5: fail-closed).
  - `session/update` (`params.update.sessionUpdate`):
    - `"agent_message_chunk"`: if `content.type == "text"` and `content.text != ""`, appends to `turnText` and emits `EventTextDelta`.
    - `"tool_call"`: records tool name (`toolName` from `title`/`kind`/`_meta`, falling back to `kind` or `"tool"`) keyed by `toolCallId`, emits `EventToolStart`; if the tool is `invoke_subagent` (exact name or `kind == "subagent"`), marks `subagentCalls[toolCallId] = true` and emits `EventSubagentState` (`Status: "running"`).
    - `"tool_call_update"`: on terminal `status` (`"completed"`, `"failed"`, `"cancelled"`), emits `EventToolEnd` (with `Err` on `"failed"`/`"cancelled"`); if `subagentCalls[toolCallId]`, deletes it and emits `EventSubagentState` (`Status: "completed"` or `"failed"`).
    - `"usage_update"`: reads `used` (int); when `used >= 0`, emits `EventContextStats` with `&ContextMeter{EstimatedTokens: used, TrimHighTokens: d.cfg.TrimHighTokens, TrimTargetTokens: d.cfg.TrimTargetTokens}`.
  - Unexpected process exit (without `Close`): fails pending RPCs with `ErrNotRunning`, resets `turnActive`, emits `EventProcessExit` with scrubbed stderr tail so `Runner` restarts with backoff.

---

### 3. Context-Watermark Deferred Recycle (`internal/supervisorrun/runner.go`)

In `Runner.onEvent` (`internal/supervisorrun/runner.go:536-565`):
- On `EventContextStats`: persist `s.Context = *ev.Context` as today.
- Additionally, when `r.cfg.Runtime.Harness == config.SupervisorHarnessAgy` and `c.TrimHighTokens > 0 && c.EstimatedTokens > c.TrimHighTokens`:
  - Call `r.requestRecycle(ctx, fmt.Sprintf("context tokens %d exceeded high watermark %d", c.EstimatedTokens, c.TrimHighTokens))`.
- Because `requestRecycle` sets `RecyclePending = true` (preserving any earlier reason) and delegates to `maybeRecycle` -> `st.CanRecycle(r.active)`, the recycle is **deferred** while the active turn, any `InFlightSubagents`, or any `PendingApprovals` exist, and executes immediately once all three clear — calling `Driver.NewSession` and re-hydrating from `runtime-state.json`.
- Under `harness = "pi"`, this branch does not fire (Pi's `supervisor-context.ts` extension continues handling `TrimHighTokens` via in-place turn windowing).

---

### 4. Interactive Prompt Panes (`internal/supervisorrun/prompt_panes.go`, `prompt_text.go`)

- Add `Harness string` to `PromptConfig` (`prompt_panes.go:69-88`), set by `buildSupervisorRunnerConfig` (`internal/cli/supervisor_run_cmd.go:117-123`) from `sup.Runtime.Harness`.
- Add `promptQuestionTool(pc PromptConfig) string` in `prompt_text.go`:
  1. If `len(pc.Command) > 0`: switch `filepath.Base(pc.Command[0])`: `"pi"` -> `"ask_user_question"`, `"agy"` -> `"ask_question"`.
  2. Otherwise switch `pc.Harness`: `config.SupervisorHarnessPi` -> `"ask_user_question"`, default (`""` or `"agy"`) -> `"ask_question"`.
- Update all three templates in `BuildPromptText` (`prompt_text.go:80, 115, 118`) to interpolate `promptQuestionTool(pc)` instead of hardcoded `"ask_user_question"`.

---

### 5. User-Scope Supervisor Skill Discovery for `agy` (`internal/adapters`, `internal/install`, `internal/cli`)

1. **`lotan install --user` wrappers (`internal/adapters/skill.go`, `internal/install/scope.go`):**
   - Add `UserGeminiSkillWrapperPath(name string) string`: `".lotan/harness/gemini/plugins/lotan/skills/" + name + "/SKILL.md"`.
   - Add `RenderUserGeminiSupervisorSkills(entries []archive.Entry) ([]archive.Entry, error)`: discovers every `.lotan/skills/lotan-supervisor*.md` entry in `entries` (sorted), parses its `skillmeta` frontmatter (`name`, `description`, optional `disable-model-invocation: true`), and renders a `GeneratedMarker`-tagged `SKILL.md` with an explicit `` `~/.lotan/skills/<name>.md` `` pointer (NOT the repo-relative `.lotan/skills/<name>.md` pointer token, so `agy` resolves the user-scope file from `cwd = ~`).
   - In `internal/install/scope.go` `expectedEntries` (`ScopeUser`): append `adapters.RenderUserGeminiSupervisorSkills(es)` alongside `adapters.RenderUserSkills(es)`. Because `.lotan/harness/gemini/` is already a harness prefix in `internal/install/harness.go:81`, `Target.place` automatically installs these to `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md` with `0700` directory safety and symlink refusal.
   - **Verification & stray-wrapper detection:** `.lotan/harness/gemini/plugins/lotan` is already a payload root in `archive.Roots`, so `verifyWith` (`internal/install/verify.go:154-162`) already runs `unexpectedUnder` across `~/.gemini/config/plugins/lotan/` and reports any removed or stray file under `~/.gemini/config/plugins/lotan/skills/` as `Unexpected` in `lotan verify --user` (matching `.lotan/harness/pi/extensions/lotan/`). Do **not** register it in `obsoleteAdapters` (`internal/install/verify_adapters.go`), which skips harness paths (`isAdapterPath` returns `false` for `IsHarnessPath`) and would conflict with `unexpectedUnder`. As with all `Unexpected` assets, `Reconcile` (`internal/install/reconcile.go:88`) reports rather than deletes them.
2. **Immediate runtime fallback (`internal/cli/supervisor_run_cmd.go`):**
   - Resolve the supervisor skill file path in precedence order:
     1. `<repoRoot>/.lotan/skills/lotan-supervisor.md` (in repo scope, when present),
     2. `<home>/.lotan/skills/lotan-supervisor.md` (standard user install, when present),
     3. `<home>/.lotan/user-assets/.lotan/skills/lotan-supervisor.md` (stealth user init, when present),
     falling back to `~/.lotan/skills/lotan-supervisor.md` if none exists on disk yet.
   - Pass a concise `SystemPromptAppend` to `AgyACPConfig` instructing the supervisor to read and follow that `lotan-supervisor.md` file and run `lotan supervisor plugins --json` to gate plugin skills. This ensures `cwd = ~` works immediately even before `lotan install --user` is re-run.

---

### 6. CLI Wiring & Legacy Start Hint (`internal/cli/supervisor_run_cmd.go`, `internal/supervisor/lifecycle.go`)

- Update `supervisorHarness` signature in `internal/cli/supervisor_run_cmd.go:26` (or pass `repoRoot` alongside `rt, home`) to switch on `rt.Harness`:
  - `config.SupervisorHarnessPi` -> `supervisorrun.NewPiRPCDriver(supervisorrun.PiRPCConfigFromRuntime(rt, home))`
  - `config.SupervisorHarnessAgy` (default) -> `supervisorrun.NewAgyACPDriver(supervisorrun.AgyACPConfigFromRuntime(rt, home, cwd, skillAppend))`
- Update `internal/supervisor/lifecycle.go:379` unset-command error hint to:
  `[supervisor] command is not set: add it to ~/.lotan/config.toml (for example command = ["lotan", "supervisor", "run"])`

---

## Security & Failure Modes

- **Credential isolation:** `AgyACPDriver` reuses `harnessEnv` (`VAULT_*`/`LOTAN_*` `*TOKEN*`/`*SECRET*` stripped; removed values and secret regexes redacted from stderr tail). `PromptLaunch` strips the exact same env names for `agy -i` prompt panes.
- **Fail-closed permission callbacks:** Although default `agy acp` passes `--dangerously-skip-permissions`, any unexpected `session/request_permission` JSON-RPC request from `agy` is answered `cancelled` immediately so a headless supervisor can never hang waiting for terminal approval.
- **Handshake / startup failure:** If `agy` is missing from `PATH` or `initialize`/`session/new`/`session/set_model` fails, `AgyACPDriver.Start` kills any child process cleanly and returns an error; `Runner.startDriver` logs it and retries with exponential backoff (1s → 30s), matching `PiRPCDriver`.
- **Subprocess crash:** `EventProcessExit` triggers `Runner`'s backoff restart and `DefaultBootstrapPrompt` re-hydration from `runtime-state.json`.
- **Config safety:** Never echo invalid model strings in config refusal messages; `interactive_prompt_model` is strictly local-only and refuses control characters and (under `agy`) Pi `/` syntax.

---

## Behavioral Testing Strategy (`docs/testing.md`)

- **Config unit tests (`internal/config/supervisor_test.go`, `enterprise_test.go`):**
  - Default `Harness == "agy"`, `Command == ["agy", "acp", "--dangerously-skip-permissions"]`, `Model == "gemini-4-neon-high"`, `InteractivePromptModel == "gemini-4-hydrogen-low"`, `PromptCommand() == ["agy", "--model", "gemini-4-hydrogen-low", "--mode", "auto", "-i"]`.
  - Opt-in `harness = "pi"` without overriding `command`/`model`/`interactive_prompt_model` resolves Pi defaults (`pi --mode rpc`, `anthropic/claude-opus-5-5`, `pi --model anthropic/claude-opus-5-5`).
  - Explicit `interactive_prompt_model = ""` under `agy` omits `--model` (`["agy", "--mode", "auto", "-i"]`); custom `interactive_prompt_model` overrides only prompt panes; custom `interactive_prompt_command` overrides verbatim.
  - Committed-layer refusal of `supervisor.runtime.interactive_prompt_model`; fail-fast refusal of Pi-style `provider/model` in `model` and `interactive_prompt_model` under `harness = "agy"` (without echoing values).
- **ACP driver unit tests (`internal/supervisorrun/agy_acp_test.go`):**
  - Against a scripted fake ACP child process (self-re-exec helper in `_test.go`): verifies `initialize` -> `session/new` (with `_meta.antigravity.systemPrompt.append`) -> `session/set_model`, `Prompt` streaming (`agent_start`, `text_delta`, `tool_start`/`tool_end`, `subagent_state` on `invoke_subagent`, `context_stats` on `usage_update`, `message_end`, `agent_end`), `Steer` queued as immediate follow-up during an active turn, `Abort` sending `session/cancel`, `NewSession` sending `session/close` + `session/new` + bootstrap prompt, `TrimContext` returning `ErrTrimUnsupported`, fail-closed cancellation of `session/request_permission`, credential stripping + stderr redaction, and `EventProcessExit` on crash.
- **Runner & prompt pane unit tests (`runner_test.go`, `prompt_text_test.go`):**
  - `EventContextStats` exceeding `TrimHighTokens` under `harness = "agy"` triggers deferred `NewSession` recycle once `CanRecycle` clears (and does not trigger under `harness = "pi"`).
  - `BuildPromptText` emits `ask_question` for `agy` and `ask_user_question` for `pi`, with `Command[0]` basename override for explicit `pi` or `agy` custom commands.
- **Install & adapter unit tests (`internal/adapters/skill_test.go`, `internal/install/expected_test.go`, `internal/install/verify_test.go`):**
  - User-scope expected entries include `.lotan/harness/gemini/plugins/lotan/skills/lotan-supervisor*/SKILL.md` with `GeneratedMarker` and explicit `` `~/.lotan/skills/<name>.md` `` pointer, placed under `<home>/.gemini/config/plugins/lotan/skills/`, and stray/removed wrappers under `~/.gemini/config/plugins/lotan/skills/` are reported as `Unexpected` by `Verify` via `unexpectedUnder`.

---

## IT Impact

- **Update** `internal/itest/shims_test.go`: extend `agyShim` (`AgyState`) with an ACP JSON-RPC 2.0 mode when invoked with `"acp"` (supporting `initialize`, `session/new`, `session/set_model`, `session/prompt`, `session/cancel`, `session/close`, `agent_message_chunk`, `usage_update`, and `EscalateTriage`, recording received prompts, models, and `systemPrompt.append`), while preserving one-shot stdout mode for `agy usage --json` and delegation scenarios.
- **Update** `internal/itest/seam_supervisor_test.go` (`IT-SUP-01`, `IT-SUP-02`, `IT-SUP-03`, `IT-SUP-04`, `IT-SUP-05`, `IT-SUP-06`, `IT-SUP-07`): switch `newSupWorld` to install the `agy` ACP shim so all seven Tier-1 supervisor journeys exercise the new default `agy` ACP runtime and `agy --model gemini-4-hydrogen-low --mode auto -i` prompt panes end-to-end; add an opt-in `harness = "pi"` leg in `IT-SUP-01` (reusing the existing `piShim`) to protect Pi backward compatibility without adding a new Tier-1 scenario slot.
- **Update** `internal/itest/seam_isolation_test.go` (`IT-ISO-02`, `IT-ISO-04`, `IT-ISO-05`) and `internal/itest/testdata/isolation/IT-ISO-04.{user,repo}.config.toml`: switch `IT-ISO-04` fixtures from Pi-style `anthropic/itest-*` to valid `agy` model IDs (`itest-global` / `itest-repo`) verified via `AgyState` `session/set_model` calls, and install the `agy` ACP shim in `IT-ISO-02` (prompt terminal isolation) and `IT-ISO-05` (outside-repo scope + question triage escalation).
- **Update** `internal/itest/seam_trust_test.go` (`IT-TRUST-05` / `TestITTrust05PATForge`, lines `920-1026`, `renovate` sub-leg at lines `984-1002`): install the `agy` ACP shim so `lotan supervisor run` starts under the default `agy` harness.
- **Add:** none (updating the existing 11 supervisor-exercising journeys covers all modified seam contracts without inflating the Tier-1 scenario count).
- **Retire:** none.
