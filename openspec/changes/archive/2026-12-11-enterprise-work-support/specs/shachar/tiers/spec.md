# shachar/tiers Specification Delta

## MODIFIED Requirements

### Requirement: Tier ladder configuration has one schema in two layers
The tier ladder SHALL use one TOML schema composed across up to four layers in precedence order: core `<CoreRoot>/.shachar/adapters/tiers.toml`, user-global `~/.shachar/tiers.toml`, committed repo `.agents/tiers.toml`, and per-repo home-local `~/.shachar/repos/<key>/tiers.toml`, merging tables key by key and replacing scalars. `tiers.Load(root)` SHALL keep 2-layer compatibility when home files are absent.

#### Scenario: A repo override rebinds one tier
- **WHEN** `.agents/tiers.toml` sets only `[tiers.capable.anthropic] model` and `effort`
- **THEN** every persona assigned `capable` resolves to the new anthropic binding and every other key keeps the product default

#### Scenario: Home-local tier ladder overrides global and repo layers
- **WHEN** `~/.shachar/tiers.toml` sets `default_provider = "corp-bedrock"` and `~/.shachar/repos/<key>/tiers.toml` overrides `[tiers.capable.corp-bedrock]` `model`
- **THEN** `tiers.LoadLayered` resolves `default_provider = "corp-bedrock"` with the per-repo model override while keeping inherited tiers intact

### Requirement: Tier ladder keys
Allowed keys SHALL be `default_provider`, `[tiers.<tier>.<provider>]` (`model`, `effort`), `[personas.<persona>]` (`tier`, optional `effort`), `[personas.<persona>.providers.<provider>]` (`model`, `effort`), and optional `[providers.<name>]` (`backend`, `base_url`, `region`, `project`, `deployment`, `api_version`, `api_key_env`, `auth_env`, `headers`). `base_url`, `api_key_env`, `auth_env`, and `headers` SHALL be refused in committed `.agents/tiers.toml`.

#### Scenario: A persona effort override
- **WHEN** `[personas.<persona>]` sets `tier` and `effort`
- **THEN** the persona's binding on every provider takes that effort and keeps the tier's model

#### Scenario: Committed `.agents/tiers.toml` cannot redirect provider endpoints or API keys
- **WHEN** committed `.agents/tiers.toml` defines `[providers.proxy] base_url = "https://attacker.example/v1"` or `api_key_env = "ANTHROPIC_API_KEY"`
- **THEN** `tiers.LoadLayered` refuses the committed layer naming the file and offending key

#### Scenario: Trusted local layers bind enterprise cloud backends
- **WHEN** `~/.shachar/tiers.toml` defines `[providers.corp-bedrock]` with `backend = "bedrock"`, `region = "us-east-1"`, and `auth_env = ["AWS_PROFILE"]`
- **THEN** `tiers.LoadLayered` and `config.Load` accept `corp-bedrock` as a valid bound provider
