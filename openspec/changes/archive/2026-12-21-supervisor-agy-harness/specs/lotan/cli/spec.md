# lotan/cli Specification Delta

## MODIFIED Requirements

### Requirement: `lotan supervisor run` runs the managed supervisor runtime
`lotan supervisor run [--id ID]` SHALL start the Lotan-managed supervisor runner using local `[supervisor.runtime]` configuration, maintain `~/.lotan/supervisor/runtime-state.json` and the local supervisor registry, execute deterministic maintenance loops without invoking the LLM on quiet cycles, drive the configured harness subprocess (`agy acp` by default, or `pi --mode rpc` when `harness = "pi"`), connect outbound to `lotan-server` when `[server] enabled` is `true`, and deregister cleanly on `SIGINT`/`SIGTERM`. Invalid config SHALL exit `2`.

#### Scenario: Opt-in `harness = "pi"` continues driving `pi --mode rpc`
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.runtime] harness = "pi"` and `lotan supervisor run --id sup-pi` runs
- **THEN** the runner launches `pi --mode rpc --model anthropic/claude-opus-5-5` with the Pi RPC driver

#### Scenario: Clean shutdown deregisters supervisor and removes attach socket
- **WHEN** `lotan supervisor run --id sup-1` receives `SIGTERM`
- **THEN** it stops the harness subprocess, removes `sup-1` from the local supervisor registry, closes its local attach socket, and exits `0`

#### Scenario: Unreachable or older hub does not prevent local operation
- **WHEN** `[server] enabled = true` and the hub is unreachable or returns gRPC `Unimplemented` for `SupervisorConnect`
- **THEN** `lotan supervisor run` remains running, continues deterministic loops, and accepts local `lotan supervisor attach` connections

## ADDED Requirements

### Requirement: `agy` ACP driver semantics in `lotan supervisor run`
Under `harness = "agy"`, `lotan supervisor run` SHALL drive `agy acp` over stdio JSON-RPC 2.0, inject supervisor skill guidance via `session/new` `_meta.antigravity.systemPrompt.append`, cancel unexpected `session/request_permission` callbacks fail-closed, queue mid-turn `Steer` as an immediate follow-up, map `usage_update` to `EventContextStats`, return `ErrTrimUnsupported` on `/trim`, and defer-recycle (`NewSession`) whenever `used > trim_high_tokens`.

#### Scenario: Default `lotan supervisor run` drives `agy acp` and recycles cleanly above `trim_high_tokens`
- **WHEN** `lotan supervisor run --id sup-1` starts with default `[supervisor.runtime]` config and `agy acp` emits `usage_update` with `used > trim_high_tokens`
- **THEN** the runner launches `agy acp --dangerously-skip-permissions`, initializes a session with `model = "gemini-4-neon-high"` and supervisor skill guidance in `_meta.antigravity.systemPrompt.append`, records the context meter, and performs a clean `session/close` + `session/new` recycle once no turn, subagent, or approval is active

#### Scenario: Mid-turn `Steer` queues as follow-up and unexpected permission callbacks fail closed
- **WHEN** an operator sends a chat message while an `agy acp` turn is active and the server emits a `session/request_permission` request
- **THEN** the driver immediately replies with a cancelled permission outcome and delivers the operator's message as the next `session/prompt` once the active turn settles

### Requirement: Harness-aware interactive prompt panes and legacy start hint
Interactive prompt panes spawned by `lotan supervisor run` SHALL launch `PromptCommand()` with the prompt-file instruction appended as the final argument and SHALL instruct the agent to call `ask_question` for `agy` or `ask_user_question` for `pi` (derived from `harness`, overridden when `interactive_prompt_command[0]` basename is explicitly `pi` or `agy`). When `[supervisor] command` is unset, `lotan supervisor start` SHALL exit `2` suggesting `["lotan", "supervisor", "run"]`.

#### Scenario: Default `agy` prompt pane invokes `agy -i` and instructs `ask_question`
- **WHEN** `lotan supervisor run` opens an interactive prompt pane under default `harness = "agy"` for a pending worker question or deploy approval card
- **THEN** the pane argv runs `agy --model gemini-4-hydrogen-low --mode auto -i "<instruction naming private prompt file>"` with Hub/Vault credentials unset, and the private prompt file instructs the agent to use `ask_question`

#### Scenario: Explicit `pi` override keeps `ask_user_question`
- **WHEN** `[supervisor.runtime] interactive_prompt_command = ["pi", "--model", "anthropic/claude-opus-5-5"]` is configured under `harness = "agy"`
- **THEN** the private prompt file instructs the agent to use `ask_user_question`

### Requirement: User-scope `lotan install` publishes supervisor skills for `agy`
User-scope `lotan install` and `lotan update` SHALL render generated `SKILL.md` wrappers for `lotan-supervisor` and all `lotan-supervisor-*` plugin skills into `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md` with an explicit `` `~/.lotan/skills/<name>.md` `` pointer, and `lotan verify --user` SHALL report stray or removed files under `~/.gemini/config/plugins/lotan/skills/` as `Unexpected`.

#### Scenario: User-scope install places supervisor skill wrappers in the `agy` Lotan plugin
- **WHEN** `lotan install --user` (or `lotan update --user`) installs the user-scope payload
- **THEN** generated `SKILL.md` wrappers for `lotan-supervisor` and `lotan-supervisor-*` exist under `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md` pointing to `~/.lotan/skills/<name>.md`
