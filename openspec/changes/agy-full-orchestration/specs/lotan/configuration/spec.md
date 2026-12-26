## ADDED Requirements

### Requirement: Multi-harness [worker] harnesses list, first-class agy, and fail-closed API budget guard
`[worker] harnesses` SHALL accept an ordered local-only list from `{pi, claude, codex, agy, generic}` with per-harness `[worker.profiles.<name>]` commands (preserving scalar `harness` as a 1-element alias); `"agy"` SHALL require `agy acp` and refuse `--server`. Local-only `[antigravity] claude_review_order` (default `["agy", "pi"]`) SHALL validate as a non-empty unique subset of `{"agy", "pi"}`. Any positive `[usage.api_budget]` cap with `"agy"` in `harnesses` SHALL fail closed (exit `2`).

#### Scenario: Multi-harness `[worker] harnesses` validates per-harness profiles and refuses `--server`
- **WHEN** a local layer sets `[worker] harnesses = ["agy", "pi"]` with `[worker.profiles.agy] command = ["agy", "acp", "--dangerously-skip-permissions", "--model", "{model}", "{grants}"]` and `[worker.profiles.pi] command = ["pi", "--model", "{model}", "{grants}"]`
- **THEN** `config.Load` succeeds with `cfg.Worker.Harnesses == ["agy", "pi"]`, `cfg.Worker.Harness == "agy"`, and zero deprecation warnings
- **AND** setting an `agy` command with `--server` or non-`acp` subcommand fails with a configuration error naming `[worker]`

#### Scenario: Hard `[usage.api_budget]` cap with `"agy"` in `[worker] harnesses` fails closed
- **WHEN** a local layer includes `"agy"` in `[worker] harnesses` (or `[worker] harness = "agy"`) and sets `[usage.api_budget] max_usd_per_day = 25.0` (or any positive USD/token cap)
- **THEN** `config.Load` fails closed with exit code `2`, naming `usage.api_budget` and `worker.harnesses`

#### Scenario: Committed `[antigravity] claude_review_order` or `[worker.profiles.*]` is refused before decode
- **WHEN** committed `.agents/lotan.toml` sets `[antigravity] claude_review_order = ["pi", "agy"]` or `[worker.profiles.agy]`
- **THEN** `config.Load` refuses the committed layer before decode with exit code `2` naming the refused key and the local layer

#### Scenario: Invalid `[antigravity] claude_review_order` fails closed
- **WHEN** a local layer sets `[antigravity] claude_review_order = []` or includes an unknown/duplicate backend
- **THEN** `config.Load` fails closed with exit code `2` naming `antigravity.claude_review_order`

## MODIFIED Requirements

### Requirement: Fleet providers are bound by the tier ladder
When the tier ladder defines tiers, config load SHALL refuse any `[usage] auth_keys` provider unbound by the ladder or incompatible with `[worker] harnesses`. `"agy-gemini"` and `"agy-claude"` SHALL validate against 4-layer `agy-tiers.toml`, with unset `auth_keys` defaulting to `["agy-gemini", "agy-claude"]` for `["agy"]` (or `["agy-gemini", "anthropic"]` when `["agy", "pi"]` leads with `agy`). Retired `"antigravity-gemini"` SHALL be refused with migration guidance to `"google-ai-ultra"`.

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
