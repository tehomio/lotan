# Proposal: Supervisor `agy` Harness (`supervisor-agy-harness`)

## Problem

`lotan supervisor run` currently hardcodes `pi --mode rpc` as the only supported `[supervisor.runtime]` harness (`internal/config/supervisor.go:793`, `internal/cli/supervisor_run_cmd.go:26`), defaults `[supervisor.runtime] model` to Pi's `anthropic/claude-opus-5-5`, and spawns interactive question/approval prompt panes via `pi --model <model>` instructing the agent to call Pi's `ask_user_question` tool (`internal/supervisorrun/prompt_text.go:80,115,118`). Operators standardizing on Antigravity (`agy`) cannot run the managed supervisor or its interactive prompt panes on `agy`, cannot pick a fast/low-cost model for interactive prompt panes independently of the supervisor runtime model, and have no user-scope `lotan-supervisor` skill discovery when `agy` runs outside a git repository (`cwd = ~`).

## Scope

### In scope
- **Default `agy` harness with opt-in `pi` support (`internal/config`):** Switch `[supervisor.runtime] harness` default from `"pi"` to `"agy"` while keeping `"pi"` fully supported as an opt-in value. Derive default `command`, `model`, `interactive_prompt_model`, and `PromptCommand()` from the resolved `harness` (including partial/layered TOML overrides). Add local-only `[supervisor.runtime] interactive_prompt_model` and fail-fast validation rejecting Pi-style `<provider>/<model>` slash syntax when `harness = "agy"`.
- **ACP harness driver (`internal/supervisorrun/agy_acp.go`):** Implement `AgyACPDriver` behind the existing `HarnessDriver` interface over `agy acp` stdio JSON-RPC 2.0 (`initialize`, `session/new`, `session/set_model`, `session/prompt`, `session/cancel`, `session/close`, fail-closed `session/request_permission` cancellation, `session/update` event streaming, `usage_update` context telemetry, `invoke_subagent` tracking, and shared credential stripping / stderr secret redaction).
- **Context-watermark deferred recycle (`internal/supervisorrun/runner.go`):** Under `harness = "agy"`, trigger a deferred clean `NewSession` recycle (honoring `RuntimeState.CanRecycle`) whenever `EventContextStats.EstimatedTokens > TrimHighTokens`; keep `TrimContext` returning `ErrTrimUnsupported`.
- **Interactive prompt panes on `agy` (`internal/supervisorrun/prompt_text.go`, `prompt_panes.go`):** Default `PromptCommand()` under `harness = "agy"` to `["agy", "--model", "gemini-4-hydrogen-low", "--mode", "auto", "-i"]` and emit `ask_question` in `BuildPromptText` (preserving `pi --model <model>` and `ask_user_question` for `pi`).
- **User-scope supervisor skill discovery for `agy` (`internal/adapters`, `internal/install`, `internal/cli`):** Render user-scope `lotan-supervisor*` skill wrappers under `.lotan/harness/gemini/plugins/lotan/skills/<name>/SKILL.md` (installed to `~/.gemini/config/plugins/lotan/skills/` by `lotan install --user`) and pass concise supervisor skill guidance via `agy acp` `session/new` `_meta.antigravity.systemPrompt.append`.
- **Legacy start hint & docs (`internal/supervisor/lifecycle.go`, `docs/scheduler-enterprise.md`):** Update the unset `[supervisor] command` hint to suggest `["lotan", "supervisor", "run"]`, and document the `agy` defaults and `pi` opt-in.
- **Tier-1 integration shims & journeys (`internal/itest`):** Add ACP JSON-RPC server mode to `agyShim` and update supervisor/isolation/trust integration journeys to exercise default `agy` alongside opt-in `pi`.

### Out of scope
- Removing `PiRPCDriver` or `.lotan/harness/lotan/src/supervisor-context.ts` (Pi remains a supported opt-in supervisor harness).
- Changing worker-pane harness execution (`[worker] harness`, `internal/harness/`, `internal/scheduler/`) or `.lotan/adapters/agy-tiers.toml`.
- Changing `lotan supervisor start` execution semantics (it already runs whatever `[supervisor] command` the operator configures).
- Adding a new `agy` compaction hook or rewriting `agy` message history in-place (ACP does not expose a message-array rewrite hook; clean deferred session recycle replaces lossy compaction).
- Modifying Hub protobuf schemas, `lotan-server`, or `hubui` (all consume harness-neutral `DriverEvent` / `ContextMeter` / `RuntimeState` already).

## Settled decisions

1. **Default harness & Pi support:** Default `[supervisor.runtime] harness` to `"agy"` (`agy acp` + `agy -i` prompt panes) while keeping `"pi"` supported as an opt-in value. Default `command`, `model`, `interactive_prompt_model`, and `PromptCommand()` derive from the resolved `harness`.
2. **Models & new config key:** Under `harness = "agy"`, runtime `model` defaults to `"gemini-4-neon-high"` and spawned interactive prompt panes default to `"gemini-4-hydrogen-low"` (matching `efficient.gemini` in `.lotan/adapters/agy-tiers.toml`). Add optional local-only `[supervisor.runtime] interactive_prompt_model` to override the prompt pane model independently without rewriting `interactive_prompt_command`. Under `harness = "pi"`, defaults remain `model = "anthropic/claude-opus-5-5"` and `interactive_prompt_model` falls back to `model`. Mechanical subagents delegated by the supervisor continue to inherit `efficient` / Hydrogen via `.lotan/adapters/agy-tiers.toml`.
3. **Legacy Pi model validation:** Under `harness = "agy"`, fail fast in config validation if `model` or `interactive_prompt_model` contains Pi-style `<provider>/<model>` slash syntax, with an actionable error pointing to `agy models` or `harness = "pi"`.
4. **Context windowing under `agy`:** Translate `agy acp` `usage_update` into `EventContextStats`; when `used > trim_high_tokens`, request a deferred clean `NewSession` recycle (re-hydrating from `runtime-state.json` once safe to recycle — no lossy summarization). `/trim` returns `ErrTrimUnsupported`.
5. **Permission posture:** Managed runtime defaults to `["agy", "acp", "--dangerously-skip-permissions"]` with any unexpected `session/request_permission` callback cancelled fail-closed. Interactive prompt panes default to `["agy", "--model", <prompt-model>, "--mode", "auto", "-i"]` so only `ask_question` prompts the operator.
6. **Mid-turn `Steer()` in `agy acp`:** Queue as a follow-up prompt delivered immediately when the active turn ends (preserving in-flight tool calls and subagent state).
7. **Supervisor skill discovery in `cwd = ~`:** Both install user-scope supervisor skills into `~/.gemini/config/plugins/lotan/skills/` via `lotan install` AND pass concise supervisor skill guidance via `agy acp` `session/new` `_meta.antigravity.systemPrompt.append` so `cwd = ~` works even before re-running `lotan install`.
8. **Prompt tool name & legacy start hint:** `BuildPromptText` emits `ask_question` for `agy` and `ask_user_question` for `pi` (derived from `harness`, overridden if `interactive_prompt_command[0]` basename is explicitly `pi` or `agy`). Update legacy `lotan supervisor start` unset-command hint in `internal/supervisor/lifecycle.go` to suggest `["lotan", "supervisor", "run"]`.

## Migration & Compatibility Notes

- **Existing `~/.lotan/config.toml` with Pi-style `model` (e.g. `model = "google-ai-ultra/gemini-4-neon"` or `model = "anthropic/claude-opus-5-5"`):** Because `harness` now defaults to `"agy"`, `lotan supervisor run` will fail fast with exit `2` naming `supervisor.runtime.model` and instructing the operator either to pick an `agy models` ID (such as `"gemini-4-neon-high"`, or remove `model` to accept the default) or to opt back into Pi with `harness = "pi"`.
- **Opting back into Pi (rollback):** Set `harness = "pi"` under `[supervisor.runtime]` in `~/.lotan/config.toml`. All Pi defaults (`command = ["pi", "--mode", "rpc"]`, `model = "anthropic/claude-opus-5-5"`, `PromptCommand() = ["pi", "--model", <model>]`, `ask_user_question`) apply automatically unless overridden.
- **No wire or state schema breaks:** `runtime-state.json`, local attach NDJSON framing, and `HubService.SupervisorConnect` protobufs are completely unchanged.
