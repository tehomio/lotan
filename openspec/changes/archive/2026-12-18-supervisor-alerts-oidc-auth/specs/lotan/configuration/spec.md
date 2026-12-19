# lotan/configuration Specification Delta

## ADDED Requirements

### Requirement: Local-only `[supervisor.alerts.sources.<name>.oidc]` OIDC client-credentials configuration
An alert source under `[supervisor.alerts.sources.<name>]` MAY configure a nested `[supervisor.alerts.sources.<name>.oidc]` table strictly in local configuration layers (`~/.lotan/config.toml` and per-repository local config) and SHALL be refused before decode in committed `.agents/lotan.toml` with exit `2`. The table SHALL be valid only when `transport = "http"` and SHALL be mutually exclusive with `credential_env`.

When `[supervisor.alerts.sources.<name>.oidc]` is present, it SHALL require:
- **exactly one** of `token_url` or `issuer` (refusing both or neither), validated against the safe endpoint URL rule (`https://` or loopback `http://`, host required, no user info, no display-unsafe characters; `issuer` additionally forbids query and fragment);
- both `client_id_env` and `client_secret_env` matching the environment variable name pattern (`^[A-Za-z_][A-Za-z0-9_]*$`);
- optional `token_auth_method` defaulting to `"client_secret_basic"` and admitting only `"client_secret_basic"` or `"client_secret_post"`;
- optional `scopes` (list of non-empty strings without whitespace or control characters) and optional `audience` (string without leading/trailing whitespace or control characters).

Local layers SHALL merge `[supervisor.alerts.sources.<name>.oidc]` field by field; unknown keys under the table SHALL be refused; and no validation refusal SHALL echo a URL, env var name, scope, or audience value.

#### Scenario: Committed `[supervisor.alerts.sources.<name>.oidc]` is refused
- **WHEN** committed `.agents/lotan.toml` declares `[supervisor.alerts.sources.zaphon.oidc]` or any key beneath it
- **THEN** config loading fails before decode with exit `2`, naming the key and local layer without echoing values

#### Scenario: OIDC is refused with non-HTTP transport or alongside `credential_env`
- **WHEN** a local config sets `[supervisor.alerts.sources.zaphon.oidc]` on a source with `transport = "mcp"` or alongside `credential_env = "TOKEN"`
- **THEN** config validation fails naming `supervisor.alerts.sources.zaphon.oidc` (and `credential_env` when mutually exclusive)

#### Scenario: Token endpoint exclusivity and URL safety are enforced
- **WHEN** `[supervisor.alerts.sources.zaphon.oidc]` sets both `issuer` and `token_url`, sets neither, or sets a non-loopback `http://` URL or a URL with userinfo
- **THEN** config validation fails naming the offending dotted key without echoing the URL

#### Scenario: Local layers merge OIDC fields by key
- **WHEN** `~/.lotan/config.toml` defines `issuer`, `client_id_env`, and `client_secret_env` under `[supervisor.alerts.sources.zaphon.oidc]` and the per-repository local config sets only `audience` and `scopes`
- **THEN** the resolved source retains the user-global `issuer`, `client_id_env`, `client_secret_env`, and default `token_auth_method = "client_secret_basic"` alongside the repository-local `audience` and `scopes`

### Requirement: OIDC token discovery, caching, proactive refresh, and HTTP 401 retry
When polling an HTTP alerts feed source configured with `[supervisor.alerts.sources.<name>.oidc]`, Lotan SHALL:
- resolve `token_endpoint` via `<issuer>/.well-known/openid-configuration` (cached in memory) when `issuer` is set, validating the discovered `token_endpoint` against the same safe endpoint URL rule and sending all discovery and token requests via `netutil.NewHTTPClient` with redirects disabled;
- mint access tokens using OAuth 2.0 `grant_type=client_credentials` with the configured `token_auth_method`, omitting `scope` and `audience` when empty;
- persist cached access tokens in a single `0600` JSON file at `config.SupervisorOIDCTokensPath(home)` (`~/.lotan/supervisor/oidc-tokens.json`) inside a `0700` directory via atomic temp-file + rename, keyed by the SHA-256 digest of `(source_name, endpoint_or_issuer, client_id, scopes, audience)`;
- refresh proactively under a single-flight mutex with `min(60s, ttl/2)` skew, and perform at most one forced refresh and retry when the alerts feed returns HTTP `401`;
- fail open to a fresh token (and safely replace the cache file atomically) when `oidc-tokens.json` is corrupt, unreadable, symlinked, or has insecure permissions; and
- never write client secrets or access tokens to logs, errors, `alerts-state.json`, or `runtime-state.json`.

#### Scenario: Unsafe discovered `token_endpoint` is refused
- **WHEN** `<issuer>/.well-known/openid-configuration` returns a non-loopback `http://` `token_endpoint` or a URL containing userinfo
- **THEN** token minting fails closed without contacting that endpoint

#### Scenario: Proactive refresh and single HTTP 401 retry
- **WHEN** a cached token is within `min(60s, ttl/2)` of expiry, or the alerts feed responds `401 Unauthorized` to a cached token
- **THEN** the provider mints one fresh token under its single-flight mutex, persists it atomically to `oidc-tokens.json`, and (on `401`) retries the alerts feed request at most once

#### Scenario: Corrupt, symlinked, or insecure-mode cache file fails open safely
- **WHEN** `~/.lotan/supervisor/oidc-tokens.json` (`config.SupervisorOIDCTokensPath(home)`) is corrupt JSON, mode `0644`, or a symlink
- **THEN** the provider ignores the cached file, mints a fresh token, and atomically replaces `oidc-tokens.json` with a `0600` regular file without following the symlink
