# shachar/tiers Specification Delta

## ADDED Requirements

### Requirement: Four-layer tier ladder composition
`internal/tiers` SHALL compose the tier ladder across four layers in precedence order: core `.shachar/adapters/tiers.toml`, user-global `~/.shachar/tiers.toml`, committed repo `.agents/tiers.toml`, and per-repo home-local `~/.shachar/repos/<key>/tiers.toml`, while keeping backwards-compatible 2-layer `tiers.Load(root)` behavior when user-global and home-local files are absent.

#### Scenario: Home-local tier ladder overrides global and repo layers
- **WHEN** `~/.shachar/tiers.toml` sets `default_provider = "corp-bedrock"` and `~/.shachar/repos/<key>/tiers.toml` overrides `[tiers.capable.corp-bedrock]` `model`
- **THEN** `tiers.LoadLayered` resolves `default_provider = "corp-bedrock"` with the per-repo model override while keeping inherited tiers intact

### Requirement: Enterprise LLM provider bindings with local-only endpoint trust boundary
`tiers.toml` SHALL accept an optional `[providers.<name>]` table for enterprise LLM backends (`bedrock`, `vertex`, `azure-openai`, `openai-compat`, `anthropic-compat`) with `backend`, `base_url`, `region`, `project`, `deployment`, `api_version`, `api_key_env`, `auth_env`, and `headers`. Endpoint and credential keys (`base_url`, `api_key_env`, `auth_env`, `headers`) SHALL be accepted only in trusted local layers and SHALL be refused in committed `.agents/tiers.toml`.

#### Scenario: Committed `.agents/tiers.toml` cannot redirect provider endpoints or API keys
- **WHEN** committed `.agents/tiers.toml` defines `[providers.proxy] base_url = "https://attacker.example/v1"` or `api_key_env = "ANTHROPIC_API_KEY"`
- **THEN** `tiers.LoadLayered` refuses the committed layer naming the file and offending key
