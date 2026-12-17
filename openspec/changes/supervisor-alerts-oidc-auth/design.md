# Design: OIDC Client-Credentials Auth for Supervisor Alerts Feed (`supervisor-alerts-oidc-auth`)

## Architecture & Component Diagram

```
~/.lotan/config.toml (and repo local layer)
  [supervisor.alerts.sources.<name>.oidc]
         |
         v
  internal/config (supervisor.go, decode.go, enterprise.go, telemetry.go)
    - AlertSource.OIDC *AlertSourceOIDC (local-only, field-by-field merge)
    - config.IsSafeEndpointURL(raw) -> isOTLPEndpointURL
    - config.SupervisorOIDCTokensPath(home) -> ~/.lotan/supervisor/oidc-tokens.json
         |
         +---> internal/cli (supervisor_cmd.go, config_cmd.go)
         |       Non-secret JSON projection (client_id_env, client_secret_env only)
         |
         +---> internal/oidcclient (stdlib-only, zero new deps)
                 - TokenProvider { Token(ctx), ForceRefresh(ctx, rejectedToken) }
                 - Provider:
                     * Single-flight mutex
                     * In-memory discovery cache (<issuer>/.well-known/openid-configuration)
                     * netutil.NewHTTPClient(timeout, noRedirect=true)
                     * config.IsSafeEndpointURL check on configured & discovered URLs
                     * TokenCache (config.SupervisorOIDCTokensPath(home) -> ~/.lotan/supervisor/oidc-tokens.json, 0600 atomic)
                 |
                 v  (wired in T4 after deterministic-supervisor-flows T4)
               internal/supervisorflows/alerts_feed.go
                 - GET <endpoint>?since=<cursor> with Authorization: Bearer <jwt>
                 - On HTTP 401: at most 1 ForceRefresh(ctx, usedToken) + retry
```

### Route Trade-offs Considered

1. **Recommended — Dedicated `internal/oidcclient` stdlib package + `*AlertSourceOIDC` config table:**
   - Zero new external dependencies (`go.mod` stays lean; avoids pulling `golang.org/x/oauth2` or `coreos/go-oidc` for a ~250 LOC RFC 6749 §4.4 + RFC 8414 subset).
   - Cleanly decoupled from `internal/supervisorflows`, so config, CLI, and token-minting/caching ship and are tested on `main` immediately before Flow #5 lands.
   - Reuses `netutil.NewHTTPClient(timeout, true)`, `config.IsSafeEndpointURL`, and `fspath.WriteFileAt`, inheriting corporate proxy/CA and private-file security posture automatically.
2. **Rejected — Adding `golang.org/x/oauth2`:** Adds an external dependency and custom transport plumbing while still requiring hand-written OIDC discovery, `audience` parameter injection, `0600` atomic file caching, and `401` single-retry logic.
3. **Rejected — Embedding OIDC logic directly inside `internal/supervisorflows/alerts_feed.go`:** Blocks shipping and testing OIDC auth until `deterministic-supervisor-flows` lands and couples HTTP feed parsing with token lifecycle/locking. *(Would only be preferable if OIDC were a trivial single-call helper with no caching or discovery.)*

---

## 1. Configuration Schema, Layering & Validation (`internal/config`)

### Go Types (`internal/config/supervisor.go`)

```go
// AlertSourceOIDC is [supervisor.alerts.sources.<name>.oidc] (local-only):
// OIDC client-credentials configuration for transport = "http" alert sources.
// Holds no secrets: ClientIDEnv and ClientSecretEnv name environment variables.
type AlertSourceOIDC struct {
	Issuer          string     `toml:"issuer"`
	TokenURL        string     `toml:"token_url"`
	ClientIDEnv     string     `toml:"client_id_env"`
	ClientSecretEnv string     `toml:"client_secret_env"`
	TokenAuthMethod string     `toml:"token_auth_method"`
	Scopes          StringList `toml:"scopes"`
	Audience        string     `toml:"audience"`
}

const (
	OIDCAuthClientSecretBasic = "client_secret_basic"
	OIDCAuthClientSecretPost  = "client_secret_post"
)

// DefaultAlertSourceOIDC returns the built-in defaults applied when a layer
// first declares [supervisor.alerts.sources.<name>.oidc].
func DefaultAlertSourceOIDC() AlertSourceOIDC {
	return AlertSourceOIDC{
		TokenAuthMethod: OIDCAuthClientSecretBasic,
		Scopes:          []string{},
	}
}
```

Added to `AlertSource` (`internal/config/supervisor.go:82`):
```go
	OIDC *AlertSourceOIDC `toml:"oidc"`
```

Added path helper (`internal/config/supervisor.go`):
```go
// SupervisorOIDCTokensPath is the OIDC access-token cache file under home:
// <home>/.lotan/supervisor/oidc-tokens.json. Pure path computation.
func SupervisorOIDCTokensPath(home string) string {
	return filepath.Join(SupervisorDir(home), "oidc-tokens.json")
}
```

Exported URL validator (`internal/config/telemetry.go`):
```go
// IsSafeEndpointURL reports whether raw is an absolute https URL, or an http
// URL to localhost, a canonical 127.x.x.x literal, or [::1], with a host, no
// user info, and no display-unsafe characters.
func IsSafeEndpointURL(raw string) bool { return isOTLPEndpointURL(raw) }
```

### Layering, Pointer Reflection & Merge Semantics
- **Committed-layer trust boundary:** `[supervisor]` is absent from `committableKeys` (`internal/config/enterprise.go:169`), so `[supervisor.alerts.sources.<name>.oidc]` and all keys beneath it are refused before decode in committed `.agents/lotan.toml` with exit `2`.
- **Pointer unwrapping in `knownBelow` (`internal/config/decode.go:253`) and `typeBelow` (`internal/config/enterprise.go:248`):** Both functions must unwrap `if t.Kind() == reflect.Pointer { t = t.Elem() }` before checking `t.Kind() != reflect.Struct`. Without this, unknown keys under `[...oidc]` would bypass `unknownKeys`, and empty `[...oidc]` table headers in committed config would be misclassified.
- **Field-by-field local-layer merge in `decodeSupervisor` (`internal/config/supervisor.go:346`):**
  - Before calling `decodeFields` on `fields` of a source, extract `fields["oidc"]` if present and `delete(fields, "oidc")`.
  - If `src.OIDC == nil`, initialize `oidc := DefaultAlertSourceOIDC()`; otherwise copy `oidc := *src.OIDC` (cloning `Scopes`).
  - Decode the layer's `oidc` subtable into `oidc` via `decodeFields` (so omitted keys in a higher local layer preserve the lower layer's values), then assign `src.OIDC = &oidc`.
  - If an empty `[supervisor.alerts.sources.<name>.oidc]` table is declared, `src.OIDC` becomes non-nil and fails validation (requiring `issuer` or `token_url` plus `client_id_env` and `client_secret_env`).

### Validation Rules (`validateAlertSource` / `validateAlertSourceOIDC`)
Every refusal names the dotted key (`supervisor.alerts.sources.<name>.oidc[.<field>]`) and **never** echoes URLs, env var names, scopes, or audience values:
1. If `s.OIDC == nil`: no OIDC checks.
2. **Transport restriction:** `s.Transport` MUST be `"http"` (otherwise refuse naming `<prefix>.oidc`).
3. **Mutual exclusion:** `s.CredentialEnv` MUST be `""` (otherwise refuse naming `<prefix>.credential_env` and `<prefix>.oidc`).
4. **Endpoint exclusivity:** `(o.TokenURL != "") == (o.Issuer != "")` is a refusal naming `<prefix>.oidc.token_url` and `<prefix>.oidc.issuer` (exactly one required).
5. **URL safety:**
   - When `o.TokenURL != ""`: must pass `isOTLPEndpointURL(o.TokenURL)`.
   - When `o.Issuer != ""`: must pass `isOTLPEndpointURL(o.Issuer)` and carry no query (`RawQuery == "" && !ForceQuery`) or fragment (`Fragment == ""`), matching RFC 8414 §2.
6. **Env var names:** Both `o.ClientIDEnv` and `o.ClientSecretEnv` are required and must match `envNamePattern` (`^[A-Za-z_][A-Za-z0-9_]*$`).
7. **Auth method:** `o.TokenAuthMethod` (empty treated as `client_secret_basic` if constructed directly) must be `"client_secret_basic"` or `"client_secret_post"`.
8. **Scopes:** Each entry in `o.Scopes` must be non-empty with no whitespace (`unicode.IsSpace`) and no control/display-unsafe characters (`hasControl`).
9. **Audience:** When non-empty, `o.Audience` must have no leading/trailing whitespace and no `hasControl` characters.

---

## 2. CLI JSON Projections (`internal/cli`)

Shared non-secret projection struct (in `internal/cli/supervisor_cmd.go`, reused by `internal/cli/config_cmd.go`):

```go
type alertSourceOIDCDocument struct {
	Issuer          string   `json:"issuer,omitempty"`
	TokenURL        string   `json:"token_url,omitempty"`
	ClientIDEnv     string   `json:"client_id_env"`
	ClientSecretEnv string   `json:"client_secret_env"`
	TokenAuthMethod string   `json:"token_auth_method"`
	Scopes          []string `json:"scopes"`
	Audience        string   `json:"audience,omitempty"`
}
```

- Added as `OIDC *alertSourceOIDCDocument` (`json:"oidc,omitempty"`) on both `supervisorAlertSourceDocument` (`supervisor_cmd.go:692`, directly after `CredentialEnv`) and `configAlertSourceDocument` (`config_cmd.go:336`, directly after `CredentialEnv`).
- `Scopes` is always materialized via `nonNilStrings` (`[]`, never `null`).
- `ClientIDEnv` and `ClientSecretEnv` project ONLY the configured env var names; env values are never read by read-only CLI commands.
- Existing `TestConfigGolden` fixtures have `"sources": {}` and require zero changes.

---

## 3. Standalone OIDC Provider & Token Cache (`internal/oidcclient`)

### Public Interface & Constructors (`internal/oidcclient/provider.go`)

```go
package oidcclient

// TokenProvider supplies Bearer access tokens for one HTTP alert source.
type TokenProvider interface {
	// Token returns a valid access token, using the cache when fresh or minting
	// a new one under a single-flight mutex when absent or within refresh skew.
	Token(ctx context.Context) (string, error)
	// ForceRefresh mints a fresh token after an upstream HTTP 401. If
	// rejectedToken is non-empty and another goroutine already refreshed past
	// it, the newer token is returned without a redundant mint.
	ForceRefresh(ctx context.Context, rejectedToken string) (string, error)
}

type Config struct {
	SourceName      string
	Issuer          string
	TokenURL        string
	ClientIDEnv     string
	ClientSecretEnv string
	TokenAuthMethod string   // "client_secret_basic" (default) | "client_secret_post"
	Scopes          []string
	Audience        string
}

type Options struct {
	CachePath  string                      // default caller passes config.SupervisorOIDCTokensPath(home); empty disables disk cache
	HTTPClient *http.Client                // default: netutil.NewHTTPClient(15*time.Second, true)
	Clock      func() time.Time            // default: time.Now
	LookupEnv  func(string) (string, bool) // default: os.LookupEnv
}

func NewProvider(cfg Config, opts Options) (*Provider, error)
```

### Discovery, Token Minting & Refresh Lifecycle
1. **Endpoint resolution:**
   - If `TokenURL != ""`, use it directly (validated with `config.IsSafeEndpointURL` in `NewProvider`).
   - If `Issuer != ""`, `resolveTokenEndpoint(ctx)` returns the in-memory cached `token_endpoint` if already discovered; otherwise issues `GET <strings.TrimRight(Issuer, "/")>/.well-known/openid-configuration` via `HTTPClient` (`noRedirect = true`), caps response body at `64 KiB`, requires HTTP `200`, decodes `issuer` and `token_endpoint`, requires non-empty `issuer` matching `cfg.Issuer` (ignoring trailing `/`, per RFC 8414 §3.3), validates `config.IsSafeEndpointURL(token_endpoint)`, and caches `token_endpoint` in memory.
2. **Credential lookup:** Reads `ClientIDEnv` and `ClientSecretEnv` via `LookupEnv` at mint time (never stored in cache files or error strings). Missing or empty env var fails closed naming only the env var name.
3. **Cache key:** `SHA-256` hex digest over length-prefixed canonical tuple:
   `source_name`, `endpoint_or_issuer` (`TokenURL` if set else `Issuer`), resolved `client_id`, each entry of `scopes`, and `audience`. Hashing the resolved `client_id` invalidates cached tokens on client rotation while never exposing raw `client_id` in the cache file's keys.
4. **Proactive refresh skew:**
   - For a cached entry with `expires_at` and `ttl_seconds > 0`:
     `skew := min(60*time.Second, time.Duration(ttlSeconds)*time.Second/2)`.
   - Fresh iff `now.Add(skew).Before(expiresAt)`.
5. **Single-flight mutex:**
   - `Provider.mu` serializes refreshes for that source.
   - `Token(ctx)` checks memory cache -> disk cache -> mints -> updates memory + disk cache while holding `mu` (re-checking freshness after acquiring `mu`).
   - `ForceRefresh(ctx, rejectedToken)` acquires `mu`; if `inMemoryToken != "" && rejectedToken != "" && inMemoryToken != rejectedToken` and still fresh, returns `inMemoryToken`; otherwise clears in-memory entry, mints a fresh token, updates memory + disk cache, and returns it.
6. **Token HTTP request (`POST <token_endpoint>`):**
   - `Content-Type: application/x-www-form-urlencoded`, `Accept: application/json`.
   - Form fields: `grant_type=client_credentials`, plus `scope` (space-joined, omitted when empty) and `audience` (omitted when empty).
   - Auth method:
     - `client_secret_basic`: `Authorization: Basic <base64(url.QueryEscape(clientID) + ":" + url.QueryEscape(clientSecret))>` (RFC 6749 §2.3.1).
     - `client_secret_post`: `client_id` and `client_secret` in form body.
   - Response: capped at `64 KiB`; requires HTTP `200`; `access_token` non-empty, `<= 16 KiB`, strictly printable non-space ASCII (`0x21..0x7e`, preventing CRLF/header injection); `token_type` when non-empty must equal `"Bearer"` (ASCII case-insensitive); `expires_in < 0` is an error; `expires_in == 0` (or omitted) returns the token for single use without caching.

### On-Disk Cache (`internal/oidcclient/cache.go`)
- Path: `config.SupervisorOIDCTokensPath(home)` (`~/.lotan/supervisor/oidc-tokens.json`, parent dir `0700`, file `0600`, alongside `alerts-state.json` and `registry.json` in `config.SupervisorDir(home)`). `Options.CachePath` remains injectable for tests.
- Schema:
  ```json
  {
    "schema_version": 1,
    "entries": {
      "<sha256-hex>": {
        "access_token": "...",
        "expires_at": "2026-12-16T23:45:00Z",
        "ttl_seconds": 300
      }
    }
  }
  ```
- **Safe read (fail-open to fresh token):**
  1. Open parent dir with `unix.Open(dir, O_RDONLY|O_DIRECTORY|O_NOFOLLOW|O_CLOEXEC, 0)` and `fstat`: verify `S_IFDIR`, `st.Uid == uint32(os.Geteuid())`, `uint32(st.Mode)&0o077 == 0` (using explicit `uint32`/`uint64` casts for `darwin/arm64 go vet` compatibility). On any failure or `ENOENT`, treat as cache miss.
  2. Open file via `unix.Openat(dirFd, base, O_RDONLY|O_NOFOLLOW|O_NONBLOCK|O_CLOEXEC, 0)` and `fstat`: verify `S_IFREG`, `uint64(st.Nlink) == 1`, `st.Uid == uint32(os.Geteuid())`, `uint32(st.Mode)&0o777 == 0o600`, `st.Size <= 1 MiB`. On `ENOENT`, `ELOOP` (symlink), insecure mode, foreign owner, hardlink, oversized, or corrupt JSON / wrong `schema_version`, treat as cache miss (fail-open to fresh token).
- **Safe atomic write (under sibling `flock` `oidc-tokens.lock`):**
  1. Ensure parent dir exists (`0700`) and passes `openDirNoFollow` + `fstat` (`S_IFDIR`, `Uid == uint32(os.Geteuid())`, `uint32(st.Mode)&0o077 == 0`). If the parent directory itself is a symlink, foreign-owned, or broader than `0700`, do **not** write secrets into an untrusted directory — keep the token in memory only and return success (fail-open in memory, never weakening directory security).
  2. Acquire exclusive `flock` on sibling `oidc-tokens.lock` (`0600`, `O_NOFOLLOW`) inside `dirFd` (bounded timeout). If opening `oidc-tokens.lock` fails (e.g., symlinked lock file), treat it like an untrusted parent directory (skip disk write and keep token in memory).
  3. Read existing valid entries (if unreadable/corrupt/symlinked/insecure-mode, start from an empty map), prune expired entries, upsert the new entry, marshal JSON, and atomically replace `base` via `fspath.WriteFileAt(dirFd, base, payload, fspath.WriteOptions{Perm: 0o600, Temp: fspath.TempName{Infix: ".tmp-", Suffix: ""}})`. Because `renameat` atomically replaces the directory entry without following symlinks, any prior corrupt, `0644`, or symlinked `oidc-tokens.json` is safely replaced by a fresh `0600` regular file.

---

## 4. Flow #5 `alerts_feed.go` Integration (`internal/supervisorflows`)

When `deterministic-supervisor-flows` T4 is present:
- `HTTPFeedClient` accepts an optional `TokenProvider` (or resolves `oidcclient.NewProvider` for `src.OIDC != nil` with `CachePath: config.SupervisorOIDCTokensPath(home)`, caching one `*oidcclient.Provider` per source name across polls).
- On `Fetch(ctx, src, since)`:
  1. If `src.OIDC != nil`: acquire `tok, err := provider.Token(ctx)` and send `Authorization: Bearer <tok>`.
  2. If the alerts feed responds with HTTP `401 Unauthorized` (and `src.OIDC != nil`): drain/close the first response body, call `fresh, err := provider.ForceRefresh(ctx, tok)`, and retry the `GET` request **at most once** with `Authorization: Bearer <fresh>`. If the retry also returns `401`, return a sanitized error (status code + source name only, never tokens or headers).
  3. If `src.CredentialEnv != ""` (static bearer): existing behavior unchanged (no retry).

---

## 5. Security Invariants, Failure Modes & Load-Bearing Assumptions

| Failure mode / Threat | Mitigation |
|---|---|
| Committed repo `.agents/lotan.toml` redirects OIDC issuer/token URL to attacker host | `[supervisor]` is strictly local-only; refused before decode with exit `2`. |
| Discovery `token_endpoint` redirects credentials to plaintext HTTP, internal non-loopback HTTP, or URL with userinfo | `config.IsSafeEndpointURL` runs on both configured `issuer`/`token_url` and discovered `token_endpoint`; `netutil.NewHTTPClient(timeout, true)` disables redirects (`http.ErrUseLastResponse`). |
| Malicious IdP returns oversized discovery/token body or CRLF in `access_token` | `io.LimitReader` caps bodies at `64 KiB`; `access_token` is capped at `16 KiB` and validated to printable non-space ASCII (`0x21..0x7e`). |
| Symlinked, `0644`, foreign-owned, or corrupt `oidc-tokens.json` | Read uses `O_NOFOLLOW` + `fstat` (`S_IFREG`, `Nlink==1`, `0600`, `Uid==geteuid()`); invalid files are ignored (fail-open to fresh mint) and safely atomically replaced via `fspath.WriteFileAt` (`renameat`). Untrusted parent dir skips disk write and keeps token in memory only. |
| Secret/token leakage in errors, logs, `alerts-state.json`, or CLI JSON | Env values and tokens never enter `config.*`, CLI docs, `alerts-state.json`, or error strings; non-200 token responses report only HTTP status + sanitized OAuth2 `error` token (`<= 64` ASCII bytes), never raw body or `error_description`. |
| Concurrent 401 or expiry stampede | Per-provider `sync.Mutex` single-flight + `ForceRefresh(ctx, rejectedToken)` deduplication; cross-process `flock` on `oidc-tokens.lock`. |

**Load-bearing assumptions:**
1. `fspath.WriteFileAt` (`internal/fspath/dirwalk.go`) remains exported and uses `O_CREAT|O_EXCL|O_NOFOLLOW` + `Fchmod(0o600)` + `renameat` + `fsync`.
2. Target OIDC providers support standard RFC 6749 §4.4 `grant_type=client_credentials` and RFC 8414 / OIDC Discovery (`/.well-known/openid-configuration`) when `issuer` is configured.
3. `deterministic-supervisor-flows` T4 implements `internal/supervisorflows/alerts_feed.go` using `netutil.NewHTTPClient` for `transport = "http"` sources.

---

## 6. Behavior-Driven Testing Strategy

Strictly behavioral through public interfaces (`AGENTS.md` testing policy):
- **`internal/config`:** Valid `issuer` and `token_url` configs, default `token_auth_method`, local-layer field-by-field merge, unknown-key refusal under `[...oidc]`, committed-layer refusal (exit `2`), mutual exclusion with `credential_env`, non-`http` transport refusal, both/neither `issuer` & `token_url` refusal, unsafe URL / userinfo / non-loopback HTTP refusal, invalid env var / auth method / scope / audience refusal — verifying no refusal echoes values.
- **`internal/cli`:** `lotan supervisor alerts --json`, `lotan supervisor plugins --json`, and `lotan config --json` project non-secret OIDC fields (`client_id_env`, `client_secret_env`, never env values) and omit `oidc` when unset; `TestConfigGolden` passes unchanged.
- **`internal/oidcclient`:** End-to-end `httptest.Server` tests for direct `token_url` and `issuer` discovery (with in-memory caching and unsafe discovered `token_endpoint` refusal), `client_secret_basic` vs `client_secret_post`, `scopes` & `audience` forwarding/omission, proactive refresh at `min(60s, ttl/2)` skew via fake clock, concurrent single-flight deduplication (`-race`), `ForceRefresh` deduplication, redirect refusal (`302`), `0600`/`0700` persistence, fail-open + atomic replacement on corrupt JSON / `0644` / symlinked cache file, untrusted parent dir memory-only fallback, and assertion that neither `client_secret` nor `access_token` appears in any error string.
- **`internal/supervisorflows` (T4):** `httptest.Server` tests verifying `Authorization: Bearer <jwt>` injection, exactly 1 forced refresh + retry on HTTP `401`, failure on second `401`, and zero token leakage in errors.
