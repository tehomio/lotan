# lotan/configuration Specification Delta

## MODIFIED Requirements

### Requirement: `[supervisor.runtime]` is strictly local-only configuration
The `[supervisor.runtime]` table (including `harness`, `command`, `model`, `interactive_prompt_enabled`, `interactive_prompt_model`, `interactive_prompt_command`, trim/recycle/status bounds, and deprecated Vault/tmp keys) SHALL load only from local config layers and be refused before decode in committed `.agents/lotan.toml`. `harness` SHALL accept `"agy"` (default) or `"pi"`, `trim_target_tokens` SHALL be below `trim_high_tokens`, and the table SHALL hold no secrets.

#### Scenario: Committed `[supervisor.runtime]` is refused
- **WHEN** `.agents/lotan.toml` declares `[supervisor.runtime]` (including `interactive_prompt_model`)
- **THEN** config loading fails naming `supervisor.runtime` and the local layer

#### Scenario: Invalid trim bounds are refused
- **WHEN** `~/.lotan/config.toml` sets `trim_target_tokens >= trim_high_tokens`
- **THEN** `LoadSupervisorRuntime` fails naming `trim_target_tokens`

## ADDED Requirements

### Requirement: Per-harness `[supervisor.runtime]` defaults and model validation
Default `command`, `model`, `interactive_prompt_model`, and `PromptCommand()` SHALL derive from the resolved `[supervisor.runtime] harness` across local layers: `"agy"` defaults to `agy acp --dangerously-skip-permissions`, `gemini-4-neon-high`, `gemini-4-hydrogen-low`, and `agy --model <prompt-model> --mode auto -i`; `"pi"` preserves its `pi --mode rpc` and `anthropic/claude-opus-5-5` defaults. Under `"agy"`, `/` slash syntax in model keys SHALL fail validation without echoing values.

#### Scenario: Built-in `[supervisor.runtime]` defaults select `agy` and Hydrogen prompt panes
- **WHEN** no local layer defines `[supervisor.runtime]`
- **THEN** `LoadSupervisorRuntime` returns `harness = "agy"`, `command = ["agy", "acp", "--dangerously-skip-permissions"]`, `model = "gemini-4-neon-high"`, `interactive_prompt_model = "gemini-4-hydrogen-low"`, and `PromptCommand() = ["agy", "--model", "gemini-4-hydrogen-low", "--mode", "auto", "-i"]`

#### Scenario: Explicit empty `interactive_prompt_model` omits `--model` under `agy`
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.runtime] interactive_prompt_model = ""` under default `harness = "agy"`
- **THEN** `PromptCommand()` returns `["agy", "--mode", "auto", "-i"]`

#### Scenario: Opt-in `harness = "pi"` resolves Pi defaults without overriding `command` or `model`
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.runtime] harness = "pi"` without setting `command`, `model`, or `interactive_prompt_model`
- **THEN** `LoadSupervisorRuntime` resolves `command = ["pi", "--mode", "rpc"]`, `model = "anthropic/claude-opus-5-5"`, and `PromptCommand() = ["pi", "--model", "anthropic/claude-opus-5-5"]`

#### Scenario: Pi-style slash model syntax is refused under `harness = "agy"`
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.runtime] model = "anthropic/claude-opus-5-5"` (or `interactive_prompt_model = "google-ai-ultra/gemini-4-neon"`) with `harness` unset or `"agy"`
- **THEN** config validation fails naming `supervisor.runtime.model` (or `supervisor.runtime.interactive_prompt_model`), without echoing the value, and points the operator to `agy models` or `harness = "pi"`
