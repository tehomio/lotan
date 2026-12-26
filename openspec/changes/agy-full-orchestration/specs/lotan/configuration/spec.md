## ADDED Requirements

### Requirement: First-class [worker] harness = "agy" configuration and fail-closed API budget guard
`[worker] harness` SHALL accept `"agy"` as a first-class local-only value without warning or Pi rewrite, requiring `agy acp` commands and refusing `--server`. `[antigravity] pi_failover` SHALL be local-only (bool, default `true`, refused in committed `.agents/lotan.toml` exit `2`). Configuring any positive `[usage.api_budget]` USD or token cap alongside `[worker] harness = "agy"` SHALL fail config load closed with exit `2`, naming `usage.api_budget` and `worker.harness`.

#### Scenario: First-class `[worker] harness = "agy"` validates `agy acp` and refuses `--server`
- **WHEN** a local layer sets `[worker] harness = "agy"` and `command = ["agy", "acp", "--dangerously-skip-permissions", "--model", "{model}", "{grants}"]`
- **THEN** `config.Load` succeeds with `cfg.Worker.Harness == "agy"` and zero deprecation warnings, and `RequireWorkerCommand` succeeds
- **AND** setting `command = ["agy", "acp", "--server", "{grants}"]` or `command = ["agy", "-p", "{grants}"]` fails with a configuration error naming `[worker] command`

#### Scenario: Hard `[usage.api_budget]` cap with `[worker] harness = "agy"` fails closed
- **WHEN** a local layer sets `[worker] harness = "agy"` and `[usage.api_budget] max_usd_per_day = 25.0` (or any positive USD/token cap)
- **THEN** `config.Load` fails closed with exit code `2`, naming `usage.api_budget` and `worker.harness`

#### Scenario: Committed `[antigravity] pi_failover` is refused before decode
- **WHEN** committed `.agents/lotan.toml` sets `[antigravity] pi_failover = false`
- **THEN** `config.Load` refuses the committed layer before decode with exit code `2` naming `antigravity.pi_failover` and the local layer

## MODIFIED Requirements

### Requirement: Fleet providers are bound by the tier ladder
When the tier ladder defines tiers, config load SHALL refuse any `[usage] auth_keys` provider unbound by the ladder (naming the layer, provider, and ladder). `"agy-gemini"` and `"agy-claude"` SHALL validate against the 4-layer `agy-tiers.toml` families (`"gemini"`, `"claude"`), and unset `auth_keys` under `[worker] harness = "agy"` SHALL default to `["agy-gemini", "agy-claude"]`. Retired `"antigravity-gemini"` SHALL be refused with migration guidance to `"google-ai-ultra"`.

#### Scenario: Unbound fleet provider refused
- **WHEN** `auth_keys = ["anthropic", "google"]` and no tier binds `google`
- **THEN** loading fails with an error naming `auth_keys` and `google`

#### Scenario: Retired antigravity-gemini in auth_keys is refused
- **WHEN** `[usage] auth_keys` contains `"antigravity-gemini"`
- **THEN** configuration loading fails with a `KindConfig` error naming `"antigravity-gemini"` and `"google-ai-ultra"`

#### Scenario: Native google-ai-ultra validates directly against the tier ladder
- **WHEN** `[usage] auth_keys` contains `"google-ai-ultra"` and the tier ladder defines `google-ai-ultra` bindings
- **THEN** configuration validation succeeds without rewriting the provider to `"anthropic"`

#### Scenario: Agy worker defaults and validates `agy-gemini` and `agy-claude` against `agy-tiers.toml`
- **WHEN** `[worker] harness = "agy"` loads without an explicit `[usage] auth_keys`
- **THEN** `cfg.Usage.AuthKeys` defaults to `["agy-gemini", "agy-claude"]` and validates both families against the layered `agy-tiers.toml` ladder
