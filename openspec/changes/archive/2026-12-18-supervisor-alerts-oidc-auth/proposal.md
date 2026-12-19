# Proposal: OIDC Client-Credentials Auth for Supervisor Alerts Feed (`supervisor-alerts-oidc-auth`)

## Problem

`lotan supervisor run` Flow #5 (`deterministic-supervisor-flows`) polls `transport = "http"` alerts feed sources speaking `lotan.supervisor.alerts.feed/v1`, but `[supervisor.alerts.sources.<name>]` currently supports only a static bearer token via `credential_env`. Services protected by OIDC/OAuth 2.0 client credentials — such as `zaphon`'s `GET /api/v1/alerts/feed` — issue short-lived Bearer JWTs that expire and must be minted and refreshed automatically. Without native OIDC client-credentials support in Go, operators must maintain external token-refresh cron scripts or fall back to high-token LLM MCP polling.

## Scope

### In scope
- **Local-only `[supervisor.alerts.sources.<name>.oidc]` config schema (`internal/config`):** Additive nested table under `AlertSource` for `transport = "http"` sources (mutually exclusive with `credential_env`), with field-by-field local-layer merge, strict validation, committed-layer refusal (exit `2`), `config.IsSafeEndpointURL`, and `config.SupervisorOIDCTokensPath`.
- **Non-secret CLI JSON projections (`internal/cli`):** Additive `oidc` projection on `lotan supervisor alerts --json` (and `lotan supervisor plugins --json`) and `lotan config --json`, exposing only non-secret config fields and environment variable names (`client_id_env`, `client_secret_env`), never resolved values or tokens.
- **Standalone stdlib OIDC client-credentials token provider (`internal/oidcclient`):** Zero-new-dependency Go package implementing OIDC discovery (`<issuer>/.well-known/openid-configuration`, in-memory cached), `client_credentials` token minting (`client_secret_basic` and `client_secret_post`), optional `scopes` and `audience`, single-flight proactive refresh (`min(60s, ttl/2)` skew), forced refresh on HTTP `401`, and a `0600` atomic JSON token cache at `config.SupervisorOIDCTokensPath(home)` (`~/.lotan/supervisor/oidc-tokens.json`, matching `alerts-state.json` and `registry.json`).
- **Flow #5 `alerts_feed.go` integration (`internal/supervisorflows`, sequenced with `deterministic-supervisor-flows` T4):** Wire `oidcclient.TokenProvider` into `transport = "http"` feed polling with at most 1 forced token refresh + retry on HTTP `401`.

### Out of scope
- Adding any new external Go module dependency (`go.mod` stays untouched; stdlib + existing `golang.org/x/sys/unix` only).
- Interactive OAuth flows (authorization code, PKCE, device flow), `private_key_jwt` client assertions, or mTLS client certificates.
- OIDC support for `transport = "mcp"` or `transport = "command"` alert sources, or for `[telemetry]` / `[server]` / Hub endpoints.
- Server-side `zaphon` OIDC validation or `/api/v1/alerts/feed` implementation.

## Settled decisions

1. **Config shape & coexistence:** Nested `[supervisor.alerts.sources.<name>.oidc]` table, valid only when `transport = "http"` and mutually exclusive with `credential_env`. Remains strictly local-only under `[supervisor]`.
2. **Token endpoint resolution:** Require **exactly one** of `token_url` or `issuer` when `[...oidc]` is configured (validation error if both or neither are set). When `issuer` is set, discover `token_endpoint` via `<issuer>/.well-known/openid-configuration` (cached in memory). Both configured URLs and any discovered `token_endpoint` must pass `isOTLPEndpointURL` (`https://` or loopback `http://`, no userinfo, no unsafe chars) and use `netutil.NewHTTPClient(timeout, noRedirect=true)`.
3. **Client credentials sourcing:** Require both `client_id_env` and `client_secret_env` (validated against `envNamePattern`). Both are projected only as env var names (never resolved values) in `lotan supervisor alerts --json` and `lotan config --json`.
4. **Token request & client auth method:** Support optional `token_auth_method` defaulting to `"client_secret_basic"` (allowing `"client_secret_basic"` | `"client_secret_post"`), plus optional `scopes` (`[]string`) and `audience` (`string`, omitted when empty).
5. **Token cache lifecycle & 401 handling:** Persist cached access tokens in a single `0600` JSON file at `<state_dir>/supervisor/oidc-tokens.json` (inside a `0700` directory, atomic temp+rename write), keyed by SHA-256 of `(source_name, endpoint_or_issuer, client_id, scopes, audience)`. Refresh proactively with `min(60s, ttl/2)` skew under a single-flight mutex, and perform at most 1 forced refresh + retry on HTTP `401` from the alerts feed. On corrupt, unreadable, symlinked, or insecure-mode cache file, ignore the cached entry and re-mint (fail-open to fresh token, replacing the file safely). Never expose tokens in `lotan supervisor alerts --json`, `lotan config --json`, `alerts-state.json`, logs, or errors.
6. **Implementation sequencing:** Land config schema, CLI JSON projections, and a standalone stdlib OIDC client-credentials token provider on `main` now (zero new external Go dependencies); wire it into Flow #5 `alerts_feed.go` alongside/after `deterministic-supervisor-flows` T4.

## Blast-radius & rollback analysis

- **Expand-then-contract / backwards compatibility:** Strictly additive. Existing `[supervisor.alerts.sources.<name>]` configs without `[...oidc]` behave identically; `oidc` is omitted from JSON (`omitempty`) when unset, so existing `TestConfigGolden` fixtures and `lotan supervisor alerts --json` consumers are unaffected.
- **No external dependency or wire-protocol impact:** Zero changes to `go.mod`, protobufs, Hub gRPC, or `alerts-state.json`.
- **Reversibility & rollback:** Removing `[supervisor.alerts.sources.<name>.oidc]` (and optionally switching back to `credential_env` or `transport = "mcp"`) immediately reverts behavior. `~/.lotan/supervisor/oidc-tokens.json` (`config.SupervisorOIDCTokensPath(home)`) is a disposable cache file that can be deleted at any time with zero state loss.

## Sequencing with `deterministic-supervisor-flows`

- **Immediate (no blockers):** `T1` (config schema & validation), `T2` (CLI JSON projections), and `T3` (`internal/oidcclient` standalone provider + cache) land on `main` immediately (`T2` and `T3` run in parallel after `T1`).
- **Alongside/after `deterministic-supervisor-flows` T4:** `T4` wires `oidcclient.TokenProvider` and single-retry `401` refresh into `internal/supervisorflows/alerts_feed.go`.
