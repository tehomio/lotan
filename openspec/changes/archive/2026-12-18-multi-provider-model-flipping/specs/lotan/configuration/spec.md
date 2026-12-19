# shachar/configuration Specification Delta

## ADDED Requirements

### Requirement: Worker research persona key
The `[worker]` configuration table SHALL support a `research_persona` string key naming the persona used to resolve `{model}` and `{effort}` for scheduler-dispatched Research panes, defaulting to `"architect"`. It SHALL be validated with the same persona-name rules as `orchestrator_persona` and surfaced by `shachar config`.

#### Scenario: Default research_persona when unset
- **WHEN** configuration is loaded without setting `[worker] research_persona`
- **THEN** `Worker.ResearchPersona` defaults to `"architect"`

#### Scenario: Invalid research_persona is refused
- **WHEN** `[worker] research_persona` is set to an invalid persona name or a model ID
- **THEN** configuration loading fails with a configuration error naming `worker.research_persona`

## MODIFIED Requirements

### Requirement: Research command key
`[worker]` SHALL accept `research_command`, an argv list, default empty. Like `command`, it is a harness binding set in the local layer and not in the committed one, and SHALL accept `{model}` and `{effort}` placeholders resolved from `[worker] research_persona` for the Research pane's chosen provider. `shachar config` SHALL print it, and the worker prompt fingerprint SHALL cover it.

#### Scenario: Round trip
- **WHEN** the local layer sets `research_command`
- **THEN** `shachar config` prints it, and changing it changes the worker prompt fingerprint

#### Scenario: Research command with model and effort placeholders
- **WHEN** `[worker] research_command` includes `{model}` and `{effort}`
- **THEN** configuration validation accepts the command and the scheduler expands both placeholders from the resolved Research persona binding

### Requirement: Fleet providers are bound by the tier ladder
When the tier ladder defines at least one tier, scheduler config load SHALL refuse a `[usage] auth_keys` provider that no tier binds, naming the layer that set `auth_keys` (or the built-in default), the provider, and the tier ladder. The retired synthetic provider `"antigravity-gemini"` SHALL be refused in `[usage] auth_keys` with a configuration error instructing the operator to replace it with `"google-ai-ultra"`. When the ladder defines no tier, `auth_keys` is not checked against it.

#### Scenario: Unbound fleet provider refused
- **WHEN** `auth_keys = ["anthropic", "google"]` and no tier binds `google`
- **THEN** loading fails with an error naming `auth_keys` and `google`

#### Scenario: Retired antigravity-gemini in auth_keys is refused
- **WHEN** `[usage] auth_keys` contains `"antigravity-gemini"`
- **THEN** configuration loading fails with a `KindConfig` error naming `"antigravity-gemini"` and `"google-ai-ultra"`

#### Scenario: Native google-ai-ultra validates directly against the tier ladder
- **WHEN** `[usage] auth_keys` contains `"google-ai-ultra"` and the tier ladder defines `google-ai-ultra` bindings
- **THEN** configuration validation succeeds without rewriting the provider to `"anthropic"`
