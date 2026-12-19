# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: Non-secret OIDC projections in `lotan supervisor alerts --json` and `lotan config --json`
When an alert source configures `[supervisor.alerts.sources.<name>.oidc]`, `lotan supervisor alerts --json` (as well as `lotan supervisor plugins --json`) and `lotan config --json` SHALL project an `oidc` object on that source containing `issuer` (when set), `token_url` (when set), `client_id_env`, `client_secret_env`, `token_auth_method`, `scopes` (as a JSON array, never `null`), and `audience` (when set). Both `client_id_env` and `client_secret_env` SHALL be projected strictly as environment variable names — read-only CLI commands SHALL never resolve their values or emit access tokens. Sources without `[...oidc]` SHALL omit the `oidc` key.

#### Scenario: `lotan supervisor alerts --json` and `lotan config --json` project env var names only
- **WHEN** an operator configures `[supervisor.alerts.sources.zaphon.oidc]` with `client_id_env = "ZAPHON_OIDC_CLIENT_ID"` and `client_secret_env = "ZAPHON_OIDC_CLIENT_SECRET"` while those env vars are set in the process environment
- **THEN** both `lotan supervisor alerts --json` and `lotan config --json` exit `0`, emit `oidc.client_id_env` and `oidc.client_secret_env` as the variable names, and never include the environment variable values or any access token in stdout or stderr

#### Scenario: Sources without OIDC omit the `oidc` field
- **WHEN** an alert source uses `credential_env` or `transport = "mcp"` without `[...oidc]`
- **THEN** `lotan supervisor alerts --json` and `lotan config --json` omit the `oidc` field on that source
