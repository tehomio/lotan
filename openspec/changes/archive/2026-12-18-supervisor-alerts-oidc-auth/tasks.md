# Tasks: `supervisor-alerts-oidc-auth`

> Dependency legend: `T1` -> (`T2` || `T3`) land immediately on `main` with zero cross-epic blockers. `T4` sequences alongside/after `deterministic-supervisor-flows` T4 (`internal/supervisorflows/alerts_feed.go`).

### Wave 1 — Config Schema & Validation (immediate)

- [ ] **T1: Local-only `[supervisor.alerts.sources.<name>.oidc]` config schema, merge & validation**
  - **Owner:** `junior-engineer`
  - **Depends on:** none
  - **Files:** `internal/config/supervisor.go`, `internal/config/decode.go`, `internal/config/enterprise.go`, `internal/config/telemetry.go`, `internal/config/supervisor_test.go`
  - **Acceptance:**
    - Adds `AlertSourceOIDC` (`issuer`, `token_url`, `client_id_env`, `client_secret_env`, `token_auth_method` default `"client_secret_basic"`, `scopes`, `audience`), `AlertSource.OIDC *AlertSourceOIDC`, `DefaultAlertSourceOIDC()`, `SupervisorOIDCTokensPath(home)`, and exported `config.IsSafeEndpointURL(raw)`.
    - Unwraps `reflect.Pointer` in `knownBelow` (`decode.go`) and `typeBelow` (`enterprise.go`) so unknown keys under `[...oidc]` are rejected and committed-layer `[...oidc]` declarations fail before decode with exit `2`.
    - Implements field-by-field local-layer merge for `AlertSource.OIDC` in `decodeSupervisor`.
    - Validates `transport == "http"`, mutual exclusion with `credential_env`, XOR(`token_url`, `issuer`), `isOTLPEndpointURL` (plus no query/fragment on `issuer`), `envNamePattern` on both env vars, `token_auth_method` enum, and control/whitespace rules on `scopes`/`audience` — never echoing values in errors.
    - Passes `mise run go:test` for `./internal/config/...`.

### Wave 2 — CLI Projections & Standalone OIDC Provider (parallel after T1, immediate)

- [ ] **T2: Non-secret OIDC projections in `lotan supervisor alerts --json` and `lotan config --json`**
  - **Owner:** `junior-engineer`
  - **Depends on:** T1
  - **Files:** `internal/cli/supervisor_cmd.go`, `internal/cli/config_cmd.go`, `internal/cli/supervisor_cmd_test.go`, `internal/cli/config_cmd_test.go`
  - **Acceptance:**
    - Adds `alertSourceOIDCDocument` (`oidc,omitempty`) to `supervisorAlertSourceDocument` and `configAlertSourceDocument`, projecting `issuer`, `token_url`, `client_id_env`, `client_secret_env`, `token_auth_method`, `scopes` (always `[]`, never `null`), and `audience`.
    - Verifies read-only commands never resolve env values or emit secrets/tokens, `oidc` is omitted for non-OIDC sources, and `TestConfigGolden` passes unchanged.
    - Passes `mise run go:test` for `./internal/cli/...`.

- [ ] **T3: Standalone stdlib OIDC client-credentials provider & `0600` atomic token cache (`internal/oidcclient`)**
  - **Owner:** `mid-engineer`
  - **Depends on:** T1
  - **Files:** `internal/oidcclient/provider.go`, `internal/oidcclient/cache.go`, `internal/oidcclient/fake.go`, `internal/oidcclient/provider_test.go`, `internal/oidcclient/cache_test.go`
  - **Acceptance:**
    - Implements `TokenProvider` (`Token(ctx)`, `ForceRefresh(ctx, rejectedToken)`) and `NewProvider(cfg, opts)` with zero new external dependencies (`go.mod` unchanged).
    - Supports direct `token_url` and `<issuer>/.well-known/openid-configuration` discovery (in-memory cached, issuer match check, `config.IsSafeEndpointURL` validation on discovered `token_endpoint`), `netutil.NewHTTPClient(timeout, true)` (`noRedirect=true`), `64 KiB` response caps, `client_secret_basic` (RFC 6749 §2.3.1 encoding) and `client_secret_post`, optional `scopes` and `audience`, and header-safe `access_token` validation.
    - Implements single-flight refresh with `min(60s, ttl/2)` skew, `0600` atomic JSON cache at `Options.CachePath` (production callers pass `config.SupervisorOIDCTokensPath(home)` -> `~/.lotan/supervisor/oidc-tokens.json`, in `0700` dir, `flock` on `oidc-tokens.lock`, `fspath.WriteFileAt`, SHA-256 length-prefixed key over `(source_name, endpoint_or_issuer, client_id, scopes, audience)`), fail-open + atomic replacement on corrupt/symlinked/insecure cache file, memory-only fallback on untrusted parent dir or lock file, `darwin/arm64 go vet`-safe `Stat_t` casts, and full secret/token redaction in all errors.
    - Ships `FakeTokenProvider` in `internal/oidcclient/fake.go` and passes `mise run go:test:race` for `./internal/oidcclient/...`.

### Wave 3 — Flow #5 Alerts Feed Wiring **[after `deterministic-supervisor-flows` T4]**

- [ ] **T4: Wire `oidcclient.TokenProvider` and HTTP `401` single-retry into Flow #5 `alerts_feed.go` [after `deterministic-supervisor-flows` T4]**
  - **Owner:** `mid-engineer`
  - **Depends on:** T3, `deterministic-supervisor-flows` T4
  - **Files:** `internal/supervisorflows/alerts_feed.go`, `internal/supervisorflows/alerts_feed_test.go`
  - **Acceptance:**
    - Uses `oidcclient.TokenProvider` for `transport = "http"` sources with `src.OIDC != nil`, persisting cache at `config.SupervisorOIDCTokensPath(home)` (`~/.lotan/supervisor/oidc-tokens.json`) and reusing the provider across polls.
    - Injects `Authorization: Bearer <token>` and performs at most 1 `ForceRefresh(ctx, usedToken)` + retry on HTTP `401` from the alerts feed; returns a sanitized error if the retry still fails.
    - Never writes tokens to logs, errors, `alerts-state.json`, or `runtime-state.json`; tested against `httptest.Server` with `FakeTokenProvider` and real `oidcclient.Provider`.
