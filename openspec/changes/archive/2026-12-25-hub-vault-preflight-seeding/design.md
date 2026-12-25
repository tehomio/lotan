# Design: Hub-Mediated Vault Pre-Flight Diagnostics & Mechanical Secret Seeding (`hub-vault-preflight-seeding`)

## 1. Context, Codebase Anchors & Goals

Today `lotan-server` owns Vault token renewal and per-lease worker token brokering via `internal/hubvault/vault.go:1-464`, wired through `internal/hubcmd/supervisor_config.go:380-465` (`[vault]`) and `internal/hubcmd/supervisor_wire.go:35-133` (`vaultBroker`, `vaultMinter`). Deploy adapters run server-side through `internal/hubdeploy/executor.go:199-284` (`Executor.Execute`) invoked by `POST /api/v1/repos/{repoId}/deploy` (`internal/hubserver/supervisor_actions.go:1407-1491`) and `DeployRunner.run` (`internal/hubsupervisor/adapters.go:924-1001`). Sandboxed worker panes (`internal/sandbox/sandbox.go:346-455`) are confined away from `lotan-server`'s loopback port and server token files while retaining read-write access to their own `StateRunDir` (`filepath.Dir($LOTAN_JOURNAL)`) and receiving `LOTAN_HUB_LEASE` (`internal/worker/worker.go:167-172`, `internal/cli/worker_cmd.go:252`).

This change adds server-mediated Vault diagnostics, pure-Go ACL/auth-role verification, mechanical secret seeding with zero LLM exposure, fail-closed `hubdeploy` Vault pre-flight, and lease-bound probe-only access for sandboxed workers — with **zero `hubstore` migrations** and **zero `internal/hubui/` changes**.

## 2. Route Trade-Offs

| Route | Shape | Verdict & Trade-offs |
| --- | --- | --- |
| **Route A (Recommended)** | Server-mediated pure-Go Vault ops (`internal/hubvault`) with ephemeral `probe_policy`/`seed_policy` tokens, trusted `--supervisor-config` registry + prefix allowlists, `hubdeploy` pre-flight, supervisor HTTP routes, and sandboxed worker `lotan vault probe` over atomic run-dir IPC -> host `lotan loop` -> `Connect` stream (`VaultProbeRequest`/`VaultProbeResponse`). | **Chosen.** Preserves sandbox network & token confinement (`internal/sandbox/sandbox.go`), keeps zero Vault CLI or shell dependencies on `lotan-server`, guarantees zero secret echo at every boundary, and reuses existing `Connect` stream auth + `hub_action_audit`. |
| **Route B (Rejected)** | Expose an HTTP/gRPC probe endpoint directly to sandboxed workers (via `pasta` port forwarding) or mint worker Vault tokens with `sys/policies/acl/*` + `auth/*/role/*` read capabilities. | **Rejected.** Violates `sandbox.go`'s core invariant that `lotan-server`'s port and tokens are never reachable from a sandbox, and broadens worker Vault tokens to introspect cluster-wide ACL policies/roles if prompt-injected. *When preferable:* Only if workers run in separate clusters with a dedicated workload-identity mTLS proxy and no host `lotan loop` daemon. |
| **Route C (Rejected)** | Shell out to `vault` CLI or delegate pre-flight/seeding to per-repo scripts inside deploy adapters. | **Rejected.** Reintroduces binary dependencies, leaks secret values via subprocess stdout/stderr, and duplicates fragile bash logic per repo (the failure mode behind `tevel-notkkf.14`). *When preferable:* Only for exotic custom secret engines outside KV-v2/ACL/auth-role HTTP APIs. |

## 3. Core Architecture & Interfaces

### 3.1 Pure-Go Vault Operations (`internal/hubvault/`)

New files are strictly disjoint from `internal/hubvault/rotate.go` (owned by `appsec-review-and-cve-triage`):

- `internal/hubvault/generate.go` (Task 1, dedicated `golang.org/x/crypto` PR)
- `internal/hubvault/acl.go` (pure-Go Vault HCL & JSON ACL parser and path/capability evaluator)
- `internal/hubvault/policy.go` (trusted secret registry, prefix allowlist, and fail-closed authorization resolver)
- `internal/hubvault/probe.go` (path validators, `Status`, `Probe`, auth-role + ACL policy resolution)
- `internal/hubvault/seed.go` (`Seed` with KV-v2 CAS `create-only` and `add-missing-keys`)
- `internal/hubvault/vault.go` (small helper `withOpToken`, generic `op` naming in `Client.do`, and explicit `limit+1` truncation detection with a `256 KiB` body cap for KV-v2/ACL responses)

#### Ephemeral Child Token Minting (D2)
`(c *Client) withOpToken(ctx context.Context, policy, op string, ttl time.Duration, fn func(token string) error) (revokeWarn string, err error)`:
1. **When `strings.TrimSpace(policy) == ""`:** Resolves the server's broker token via `c.serverToken()` and calls `fn(tok)`. Does NOT revoke the server's own token.
2. **When `strings.TrimSpace(policy) != ""`:**
   - Calls `POST /v1/auth/token/create` with:
     ```json
     {
       "policies": ["<policy>"],
       "ttl": "<seconds>s",
       "renewable": false,
       "display_name": "lotan-op-<op>",
       "meta": {"source": "lotan-server", "op": "<op>"}
     }
     ```
     Default `ttl` is `60s` (configurable `5s..10m`).
   - **Fail-closed:** If minting returns any error (HTTP `400`, `403`, network error, malformed body), return the error immediately — NEVER silently fall back to the server broker token.
   - Runs `fn(minted.Token)` and unconditionally revokes in `defer` via `c.RevokeAccessor(rctx, minted.Accessor)` with a detached 5-second timeout (`context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)`).
   - If revocation fails, sets `revokeWarn = "failed to revoke ephemeral token accessor"` (never echoing token or full accessor) and does not mask a primary error.

#### Path & Name Validation (`internal/hubvault/probe.go`)
- `ValidateVaultMount(mount string) error`: non-empty, `<= 128` bytes, no leading/trailing `/`, no `..`, no `//`, segments matching `^[A-Za-z0-9][A-Za-z0-9._-]*$`.
- `ValidateVaultPath(p string) error`: non-empty, `<= 512` bytes, no leading/trailing `/`, no `.` or `..` segments, no empty segments (`//`), no `?`, `#`, `%`, whitespace, or control chars (`< 0x20` or `0x7f`). URL builders escape every path segment individually (`url.PathEscape(seg)`) joined with `/`.
- `ValidateVaultKeyName(k string) error`: non-empty, `<= 128` bytes, printable non-control characters (generator keys: `^[A-Za-z0-9._-]+$`).
- `ValidateVaultPrefix(prefix string) error`: must have form `<mount>/<subpath>/` (at least one `/` separating mount and prefix, ending in `/`, valid mount + valid path segments without wildcards) so `"kv/app/"` can never prefix-match `"kv/app-prod/x"`.

#### Vault Status (`Client.Status(ctx)`)
Reads `GET /v1/sys/health?standbyok=true&perfstandbyok=true` (accepting `200`, `429`, `472`, `473`, `501`, `503` JSON bodies per Vault's `/sys/health` contract) and `GET /v1/auth/token/lookup-self` using the server broker token. Returns:
```go
type StatusResult struct {
    Reachable      bool     `json:"reachable"`
    Initialized    bool     `json:"initialized"`
    Sealed         bool     `json:"sealed"`
    Version        string   `json:"version,omitempty"`
    TokenValid     bool     `json:"tokenValid"`
    TokenRenewable bool     `json:"tokenRenewable"`
    TokenTTLSecs   int      `json:"tokenTtlSeconds"`
    TokenPolicies  []string `json:"tokenPolicies,omitempty"`
    TokenExpireAt  string   `json:"tokenExpireTime,omitempty"`
}
```
Never returns raw token (`id`), accessor, or raw Vault error bodies.

#### Vault Probe Semantics & ACL Evaluation (`internal/hubvault/probe.go`, `acl.go` — D1)

Endpoints called using the ephemeral `probe_policy` token (or server token when `probe_policy` is unset):
1. **KV-v2 Metadata (always):** `GET /v1/<mount>/metadata/<path>`
   - `200`: inspect `data.current_version` and `data.versions[strconv.Itoa(current_version)]`. Secret exists iff `current_version > 0` AND `!destroyed` AND `deletion_time == ""`.
   - `404`: `secret_exists = false`.
   - `403`: fail closed -> `verdict = "policy-denied"`, `denied_actor = "probe-token"`, `detail = "probe token denied metadata read"`.
2. **Optional Server-Side Key-Name Projection:** runs ONLY when `secret_exists == true` AND (`req.CheckKeys` OR `len(req.RequiredKeys) > 0`):
   - `GET /v1/<mount>/data/<path>`
   - `403`: fail closed -> `verdict = "policy-denied"`, `denied_actor = "probe-token"`, `detail = "probe token denied data read for key-name projection"`.
   - `200`: inspects `data.data` (`map[string]any`) strictly in memory:
     - `keys`: sorted slice of all key names in `data.data`.
     - For each `k` in `req.RequiredKeys`: key is present iff `v, ok := data.data[k]` with `ok && v != nil` and (if string) `v != ""`. Missing entries collected into sorted `missing_keys`.
     - `data.data` map is immediately discarded without ever leaving `Probe`.
3. **Optional Reader Policy & Auth-Role Evaluation:** runs when `req.ReaderPolicy != ""` OR `req.ReaderAuthRole != ""`:
   - If `req.ReaderAuthRole != ""`:
     - `GET /v1/auth/<auth_mount>/role/<reader_auth_role>` (`auth_mount` defaults to configured `default_auth_mount`, default `"kubernetes"`).
     - `404`: `reader_exists = false` (`reader-missing`).
     - `403`: fail closed -> `verdict = "policy-denied"`, `denied_actor = "probe-token"`.
     - `200`: reads `data.token_policies` (`[]string`) and legacy `data.policies` (`[]string`), deduplicating into `rolePolicies`. If neither key exists in `data` (unrecognized auth-method schema), fail closed with `eval_error = "unsupported_auth_method"` (`verdict = "policy-denied"`).
     - If `req.ReaderPolicy != ""` was also specified and is not in `rolePolicies`, record `reader_allowed = false`, `detail = "auth role does not bind expected reader_policy"` (`policy-denied`).
   - Otherwise (`req.ReaderPolicy != ""` alone): policy set is `[req.ReaderPolicy]`.
   - For each policy `p` in policy set:
     - `"root"` grants `["root"]` (allows `read`).
     - Otherwise `GET /v1/sys/policies/acl/<p>`:
       - `403` -> fail closed (`policy-denied`, `denied_actor: "probe-token"`).
       - `404` -> record `p` in `missing_policies`. If `p == req.ReaderPolicy` (explicit policy check) OR every policy bound to `reader_auth_role` returned `404`, set `reader_exists = false` (`reader-missing`).
       - `200` -> parse `data.policy` via `ParseACLPolicy(raw)` supporting BOTH JSON (`{"path": {...}}`) and HCL (`path "..." { capabilities = [...] }` / legacy `policy = "read"|"write"|"sudo"|"deny"`, `#`/`//`/`/* */` comments, ignoring `allowed_parameters`/`denied_parameters` blocks safely). Any syntax error returns `ErrPolicyParse` -> fail closed with `eval_error = "policy_parse_error"` (`verdict = "policy-denied"`).
   - **Exact Vault ACL Path Matching Rules** evaluated against target `<mount>/data/<path>` (leading `/` stripped on both rule and target):
     - Exact match (no `+` segment, no trailing `*`) matches iff `rule == target`.
     - `+` single-segment wildcard matches any single non-empty path segment (no `/`); multiple `+` segments are supported (e.g. `kv/data/+/rffmpeg-ssh`, `kv/data/+/*`).
     - Trailing `*` glob matches zero or more trailing characters including `/` (`kv/data/jellyfin/*` matches `kv/data/jellyfin/rffmpeg-ssh` and `kv/data/jellyfin/a/b`; `kv/data/jellyfin*` matches `kv/data/jellyfin` and `kv/data/jellyfin/x`). Non-trailing `*` is literal.
     - **Multi-policy union & `deny` override (per Vault `NewACL`):**
       - Merge rules from all policies into a single set keyed by exact normalized rule path string (leading `/` stripped).
       - Capabilities for rules sharing the exact same path pattern across policies (or within one policy) are unioned, and `"deny"` (or legacy `policy = "deny"`) on that same path pattern overrides all other capabilities for that pattern.
       - Legacy mappings: `policy = "read"` -> `["read","list"]`, `policy = "write"` -> `["create","read","update","delete","list"]`, `policy = "sudo"` -> `["create","read","update","delete","list","sudo"]`, `policy = "deny"` -> `["deny"]`.
     - **Most-specific-path-wins precedence (per Vault `pathRules`):**
       - Select ONE winning rule from the merged rule set for the target path (no capability union across distinct matching path patterns):
         1. Exact match beats all non-exact wildcard rules.
         2. Among non-exact matching rules, Vault's priority order applies: (a) first wildcard (`+` or `*`) occurs later; (b) not ending in `*` beats ending in `*`; (c) fewer `+` segments; (d) longer path; (e) lexicographically greater.
       - `"read"` is allowed iff the winning rule's effective capabilities do NOT contain `"deny"` AND contain `"read"` or `"root"` (note `"sudo"` alone does NOT imply `"read"`).

#### Exact Probe Verdict Precedence
Every `ProbeResult` sets one canonical `verdict` from `{"present", "missing", "policy-denied", "reader-missing"}` while always populating `secret_exists`, `current_version`, `keys_checked`, `keys`, `missing_keys`, `reader_checked`, `reader_exists`, `reader_allowed`, `evaluated_policies`, `missing_policies`, `denied_actor`, `eval_error`, and `detail`:
1. Probe token received `403` on any Vault endpoint -> **`policy-denied`** (`denied_actor: "probe-token"`).
2. Reader check requested and auth role or explicit `reader_policy` (or all bound role policies) returned `404` -> **`reader-missing`** (`reader_exists: false`).
3. Reader check requested and ACL evaluation returned `eval_error != ""` (parse error / unsupported auth method) OR `reader_allowed == false` -> **`policy-denied`** (`denied_actor: "reader"`).
4. `!secret_exists` -> **`missing`**.
5. Key projection requested and `len(missing_keys) > 0` -> **`missing`** (`secret_exists: true`, `keys_ok: false`).
6. Otherwise -> **`present`**.

#### Mechanical Secret Generators (`internal/hubvault/generate.go` — D6)
Backed by Go stdlib `crypto/rand`, `crypto/ed25519`, `crypto/sha256`, `encoding/pem`, plus `golang.org/x/crypto/ssh` and `golang.org/x/crypto/bcrypt` (added in Task 1):

| Generator | Params & Validation | Written KV-v2 Fields | Safe Projection Returned (Zero Secret Echo) |
| --- | --- | --- | --- |
| `ssh-ed25519` | `comment` (optional, printable ASCII `<=128`, default `"lotan-generated"`), `private_key_field` (default `"private_key"`), `public_key_field` (default `"public_key"`) | `{private_key_field: OpenSSH PEM, public_key_field: authorized_keys line}` | `publicKey` (OpenSSH authorized_keys line), `fingerprint` (`SHA256:...` via `ssh.FingerprintSHA256`), key lengths only (private key never returned or hashed) |
| `random` | `encoding`: `"hex"` \| `"base64"` \| `"base64url"` (default) \| `"alphanumeric"`; `length`: `16..128` (default `32`); `value_field` (default `"value"`) | `{value_field: generated}` | `key`, `length`, `sha256` (lowercase hex SHA-256 fingerprint) |
| `uuid` | `value_field` (default `"value"`) | `{value_field: lowercase RFC 4122 UUIDv4}` | `key`, `length` (`36`), `sha256` fingerprint |
| `password-hash` | `encoding`: `"base64url"` (default) \| `"alphanumeric"` \| `"hex"` \| `"base64"`; `length`: `16..72` (default `32`; capped at 72 bytes to prevent silent bcrypt truncation); `bcrypt_cost`: `10..14` (default `12`); `password_field` (default `"password"`); `hash_field` (default `"password_hash"`) | `{password_field: pw, hash_field: bcryptHash}` | `password_field` + `hash_field`: `length`, `sha256` fingerprint, `bcryptCost` (neither plaintext password nor bcrypt hash string is ever returned) |

Multi-key entries (`keys` map on a `[vault.secrets."<id>"]` entry or ad-hoc `--key-spec` under `seed_prefixes`) compose multiple independent `random`/`uuid` keys in a single atomic KV-v2 write.

#### KV-v2 CAS Seeding (`internal/hubvault/seed.go` — D5)
- Strictly server-generated values only — no struct field or JSON key exists for caller literal values (and HTTP decoders use `DisallowUnknownFields()`).
- **`mode = "create-only"` (default):**
  - Generates all keys in memory, writes `POST /v1/<mount>/data/<path>` with `{"options": {"cas": 0}, "data": generated}`.
  - Vault `400` mentioning `"check-and-set"` / `"did not match"` -> `ErrAlreadyExists` (HTTP `409 already-exists`).
- **`mode = "add-missing-keys"` (opt-in):**
  - Reads `GET /v1/<mount>/data/<path>` under the `seed_policy` token.
  - If `404` or metadata indicates deleted/destroyed current version -> falls through to create using `cas = data.metadata.version` when the response carries a prior version (soft-deleted/destroyed), otherwise `cas = 0`.
  - If `200`: extracts `currentVersion = data.metadata.version` and `existing = data.data`.
  - Never overwrites any existing non-empty key (`existing[k] != nil && existing[k] != ""`).
  - If all requested keys exist and are non-empty -> returns `SeedResult{Noop: true, Version: currentVersion, ExistingKeys: sorted}` without writing Vault.
  - **Paired-key safety:** For `ssh-ed25519` or `password-hash`, if exactly ONE field of the pair already exists and the other is missing, fails closed with `ErrPartialPairExists` (HTTP `409 partial-pair-exists`) so seeding never creates a mismatched keypair or password/hash pair.
  - Merges existing map + newly generated missing keys and writes `POST /v1/<mount>/data/<path>` with `{"options": {"cas": currentVersion}, "data": merged}`.
  - Vault `400` CAS mismatch -> `ErrCASConflict` (HTTP `409 cas-conflict`).
- Drops in-memory secret slices/maps immediately after HTTP write; returns only `SeedResult` metadata (key names, lengths, SHA-256 fingerprints, `publicKey`/`fingerprint` for `ssh-ed25519`, `bcryptCost`).

### 3.2 Trusted `--supervisor-config` Schema & Policy Gating (D3, D7)

All configuration lives exclusively in the operator's server-side `--supervisor-config` (unknown keys refused with exit `2`; repository `.agents/lotan.toml` files are never read):

```toml
[vault]
address = "https://vault.example.internal"
token_file = "/run/secrets/vault-token"
probe_policy = "lotan-vault-probe"         # optional; single-op child token policy
seed_policy = "lotan-vault-seed"           # optional; single-op child token policy
probe_ttl = "60s"                          # optional; 5s..10m, default 60s
seed_ttl = "60s"                           # optional; 5s..10m, default 60s
default_mount = "kv"                       # optional; default "kv"
default_auth_mount = "kubernetes"          # optional; default "kubernetes"

[vault.secrets."jellyfin-rffmpeg-ssh"]
repos = ["tehomio/tevel"]                  # required non-empty repo ids/names (or ["*"])
source = "mechanical"                      # required: "mechanical" | "human"
mount = "kv"                               # optional; defaults strictly to [vault] default_mount (default "kv")
path = "jellyfin/rffmpeg-ssh"              # required
reader_policy = "vso-jellyfin"             # optional
reader_auth_role = "jellyfin"              # optional
reader_auth_mount = "kubernetes"           # optional
generator = "ssh-ed25519"                  # required for mechanical (unless .keys set); forbidden for human
comment = "lotan-jellyfin-rffmpeg"
required_keys = ["private_key", "public_key"]

[vault.secrets."cloudflare-api-token"]
repos = ["tehomio/tevel"]
source = "human"
mount = "kv"
path = "dns/cloudflare"
reader_policy = "vso-external-dns"
required_keys = ["api_token"]

[repos."tehomio/tevel".vault]
default_mount = "kv"
default_auth_mount = "kubernetes"
probe_prefixes = ["kv/jellyfin/", "kv/dns/"]
seed_prefixes = ["kv/jellyfin/"]

[[deploy.adapters.helm-jellyfin.preflight_vault]]
secret_id = "jellyfin-rffmpeg-ssh"
auto_seed_mechanical = false               # default false (opt-in)
seed_mode = "create-only"                  # "create-only" (default) | "add-missing-keys"

[[repos."tehomio/tevel".deploy.preflight_vault]]
secret_id = "cloudflare-api-token"
```

#### Policy Resolution Rules (`internal/hubvault/policy.go`, fail-closed)
- **Registry uniqueness:** Omitted `mount` on `[vault.secrets.*]` defaults strictly to `[vault] default_mount` (default `"kv"`), while `[repos.<id>.vault] default_mount` applies only to ad-hoc path requests without `secret_id`. Two `[vault.secrets.*]` entries naming the same `(mount, path)` fail startup with exit `2`.
- **`source = "human"` invariants:** Startup fails (`exit 2`) if a `source = "human"` entry sets `generator` or `keys`. At runtime, **explicit `source = "human"` ALWAYS wins over `seed_prefixes`**: seeding any `(mount, path)` registered as `source = "human"` is refused `403 human-secret-denied` even if it falls under a repo's `seed_prefixes`.
- **Probe authorization for `(repo, mount, path)`:**
  1. Matching registry entry allowing `repo` -> allowed (registry's `required_keys`, `reader_policy`, `reader_auth_role`, `reader_auth_mount` fill omitted request fields).
  2. Matching registry entry scoped exclusively to other repos -> denied (`403 path-not-allowed`).
  3. `"<mount>/<path>"` starts with an entry in `repo.probe_prefixes` or `repo.seed_prefixes` -> allowed.
  4. Otherwise -> denied (`403 path-not-allowed`, fail-closed).
- **Seed authorization for `(repo, mount, path)`:**
  1. Any registry entry at `(mount, path)` with `source = "human"` -> denied (`403 human-secret-denied`).
  2. Matching registry entry at `(mount, path)` with `source = "mechanical"` allowing `repo` -> allowed; **uses the registry's generator spec** (callers cannot downgrade length/cost or swap generator type on a registered secret).
  3. Matching registry entry scoped exclusively to other repos -> denied (`403 path-not-allowed`).
  4. `"<mount>/<path>"` starts with an entry in `repo.seed_prefixes` -> allowed with caller's validated V1 generator spec.
  5. Otherwise -> denied (`403 path-not-allowed`, fail-closed).

### 3.3 HTTP API & Auth (`internal/hubserver/vault_api.go`, `auth.go`, `http.go`)

Three new routes registered in `internal/hubserver/http.go` and admitted to `supervisorRoute` (`case "vault":`) in `internal/hubserver/auth.go`:
- `GET /api/v1/repos/{repoId}/vault/status` -> `200` with Vault health/token status + repo-scoped non-secret registry/prefix summary (`503 unavailable` when `[vault]` is unconfigured).
- `POST /api/v1/repos/{repoId}/vault/probe` -> body:
  ```json
  {
    "secretId": "",
    "mount": "kv",
    "path": "jellyfin/rffmpeg-ssh",
    "checkKeys": true,
    "requiredKeys": ["private_key", "public_key"],
    "readerPolicy": "vso-jellyfin",
    "readerAuthRole": "jellyfin",
    "readerAuthMount": "kubernetes"
  }
  ```
  - Returns `200` with `ProbeResult` (zero secret values). Records `vault.probe` audit row (`ok` on completed probe, `denied` on `403`, `failed` on Vault `502`/`503`).
- `POST /api/v1/repos/{repoId}/vault/seed` -> body:
  ```json
  {
    "secretId": "jellyfin-rffmpeg-ssh",
    "mount": "",
    "path": "",
    "mode": "create-only",
    "generator": "",
    "encoding": "",
    "length": 0,
    "bcryptCost": 0,
    "comment": "",
    "keys": {}
  }
  ```
  - `DisallowUnknownFields()` rejects any unrecognized field (including any attempted literal value field).
  - Returns `201 Created` (or `200 OK` on `add-missing-keys` no-op) with `SeedResult` (safe projection only). Refusals: `403 human-secret-denied` / `403 path-not-allowed`, `409 already-exists` / `409 cas-conflict` / `409 partial-pair-exists`, `503 unavailable`. Records `vault.seed` audit row.
- Auth matrix: `RoleAdmin` and repo-scoped `RoleSupervisor` allowed (re-checked by `s.actionRepo`); `RoleWorker` refused `403`; out-of-scope `RoleSupervisor` refused `403` + `denied` audit.

### 3.4 `hubdeploy` Vault Pre-Flight (`internal/hubdeploy/preflight.go`, `executor.go` — D7)

- Add `PreflightVault []VaultPreflightSpec` to `DeployAdapterConfig` and `Request` (plus repo-level `[repos.<id>.deploy.preflight_vault]` merged by `hubcmd`/`hubserver`).
- Add optional `VaultPreflight VaultPreflighter` interface on `hubdeploy.Executor`:
  ```go
  type VaultPreflighter interface {
      Check(ctx context.Context, hubRepoID string, specs []VaultPreflightSpec) ([]VaultPreflightResult, error)
  }
  ```
- Execution order in `Executor.Execute`:
  1. Adapter lookup, `Validate()`, `ctx.Err()`
  2. `DeployHold` check (`409 deploy-hold`)
  3. `RequireApproval || blast.Dangerous` check (`409 approval-required`) — **unapproved/held deploys never trigger Vault probes or auto-seeding**
  4. **Vault Pre-flight:** merge adapter + repo + per-request `PreflightVault` specs **additively** (per-request entries can never remove or weaken declarative checks). For each spec:
     - Probe (checking required keys when configured).
     - If `verdict == "missing"` AND `spec.AutoSeedMechanical == true` AND target is authorized mechanical secret -> seed via configured `seed_mode` (default `create-only`, never `source = "human"`), audit `vault.seed`, then re-probe.
     - If any check's final `verdict != "present"` -> abort BEFORE minting the adapter's deploy token or spawning `cfg.Command`, returning `*VaultPreflightError` wrapping `ErrVaultPreflightFailed` with structured `[]VaultPreflightResult`.
  5. Mint adapter `VaultPolicy` token (if set) and run `cfg.Command`.
- `POST /api/v1/repos/{repoId}/deploy` maps `ErrVaultPreflightFailed` to **HTTP `409 Conflict` (`error: "vault-preflight-failed"`)** with `preflight: [...]` in the JSON body and a `denied` `deploy.exec` audit row.
- `DeployRunner.run` (`internal/hubsupervisor/adapters.go`) maps `ErrVaultPreflightFailed` to `AuditDenied` and attaches the non-secret `preflight` summary into `WakeDeployFailed.Facts["preflight"]` so supervisor triage handles `reader-missing`/`policy-denied`/`missing` directly (D8).

### 3.5 Worker Sandbox IPC & Lease-Bound gRPC Probe (D4)

#### Protobuf Wire Contract (`proto/lotan/hub/v1/hub.proto`)
Strictly additive, backwards-compatible, zero 64-bit integer types (respecting `lotan-q1xvd`'s reservation of `ConnectResponse = 8`):

```protobuf
// In ConnectRequest.body oneof:
VaultProbeRequest vault_probe = 12;

// In ConnectResponse.body oneof (field 8 reserved by lotan-q1xvd deploy_auth_state):
VaultProbeResponse vault_probe_result = 9;

message VaultProbeRequest {
  string request_id = 1;
  string lease_id = 2;
  uint32 fencing_token = 3;
  string secret_id = 4;
  string mount = 5;
  string path = 6;
  bool check_keys = 7;
  repeated string required_keys = 8;
  string reader_policy = 9;
  string reader_auth_role = 10;
  string reader_auth_mount = 11;
}

message VaultProbeResponse {
  string request_id = 1;
  ErrorCode error_code = 2;
  string error_message = 3;
  string verdict = 4;
  string mount = 5;
  string path = 6;
  bool secret_exists = 7;
  int32 current_version = 8;
  bool keys_checked = 9;
  repeated string keys = 10;
  repeated string missing_keys = 11;
  bool reader_checked = 12;
  bool reader_exists = 13;
  bool reader_allowed = 14;
  repeated string evaluated_policies = 15;
  repeated string missing_policies = 16;
  string eval_error = 17;
  string detail = 18;
  string source = 19;
}
```

#### Sandboxed Worker Run-Directory IPC (`internal/worker/vault_probe.go`)
Sandboxed workers (`bwrap`/`pasta`/`sandbox-exec`) cannot reach `lotan-server` over TCP and cannot read `~/.lotan/server.token`. They DO have read-write access to `StateRunDir` (`filepath.Dir($LOTAN_JOURNAL)`) and carry `$LOTAN_HUB_LEASE`:
1. **`lotan vault probe` (inside sandbox):**
   - Refuses execution (`exit 1`) if `$LOTAN_HUB_LEASE` is empty or run directory cannot be resolved.
   - Generates random 16-hex `request_id`, writes `.vault-probe-req-<id>.tmp` (`0600`) in `<runDir>`, fsyncs/closes, and atomically renames to `vault-probe-req-<id>.json` (`schema: "lotan.worker.vault-probe-req/v1"`).
   - Polls `<runDir>/vault-probe-resp-<id>.json` via `time.NewTicker(50 * time.Millisecond)` up to `--timeout` (default `20s`), reads and deletes both files on completion/timeout (`defer`).
   - Prints compact summary or `--json`; exits `0` on completed probe (`1` if `--require-present` is set and `verdict != "present"`, or on IPC/hub refusal/timeout).
2. **Host `lotan loop --hub-mode` relay (`internal/scheduler/hub_worker.go` + `internal/hubclient/worker.go`):**
   - `internal/worker/vault_probe.go` defines the shared `type HeldLeaseDir struct { LeaseID string; FencingToken uint32; RunID string; RunDir string }` so both `scheduler.HubWorker.HeldLeaseDirs() []worker.HeldLeaseDir` and `hubclient.Worker.HeldLeaseDirs() []worker.HeldLeaseDir` share one type with zero import cycles.
   - A lightweight host goroutine inside `hubclient`'s worker loop scans active held leases' `runDir`s every `100ms` (using `time.NewTicker`) for `vault-probe-req-*.json`, dispatching each claimed request onto a semaphore-bounded goroutine so one slow 15s probe never stalls concurrent panes.
   - Each handler claims the request atomically via `os.Rename(reqPath, inflightPath)`, enforces `<= 16 KiB`, verifies `req.LeaseID == heldLease.LeaseID`, stamps the host's authoritative `heldLease.FencingToken`, and sends `ConnectRequest_VaultProbe` over the persistent `RoleWorker` `Connect` stream.
   - On receiving `ConnectResponse_VaultProbeResult` (or 15s timeout / stream disconnect), atomically writes `.vault-probe-resp-<id>.tmp` (`0600`) -> `vault-probe-resp-<id>.json` and deletes `inflightPath`.
   - `scheduler.RemoveRunVaultFiles(runDir)` removes any leftover `vault-probe-*` / `.vault-probe-*` files on archival/cleanup.
3. **Server-side verification (`internal/hubserver/service.go` + `vault_api.go`):**
   - Dispatches `ConnectRequest_VaultProbe` on a bounded goroutine (never stalling `Connect` heartbeats).
   - Looks up `lease, err := store.GetLease(ctx, req.LeaseId)` and verifies: `err == nil`, `lease.WorkerClientID == conn.clientID`, `lease.FencingToken == req.FencingToken`, `lease.State` is live (`pending_ack`/`active`/`completing`), and `!now.After(lease.ExpiresAt)`.
   - Scopes the probe strictly to `lease.HubRepoID`, enforces the repo's Vault registry + `probe_prefixes` allowlist, runs `Vault.Probe`, records a `vault.probe` audit row (`actor_role: "worker"`, `actor_name: conn.clientID`, `detail: {leaseId, beadId, verdict, ...}`), and sends `ConnectResponse_VaultProbeResult`.
   - Workers have NO `VaultSeed` message and NO HTTP API access.

### 3.6 Zero-LLM-Exposure & Secret Hygiene Invariants

- Generated secret bytes exist solely inside `hubvault.Generate` -> `hubvault.Seed` -> Vault HTTP request body.
- HTTP JSON responses, gRPC `VaultProbeResponse`, worker IPC files, `hub_action_audit.detail_json`, error strings, and `slog` logs NEVER contain:
  - Vault server token, ephemeral child token, or raw Vault response bodies;
  - KV-v2 secret values read during key-name projection or `add-missing-keys` merge;
  - Generated private keys, plaintext passwords, bcrypt hashes, random secret values, or UUID values.
- Safe output is strictly limited to: `public_key` + `SSH SHA256` fingerprint (`ssh-ed25519`), key names + lengths + SHA-256 fingerprints (`random`/`uuid`/`password-hash`), `bcrypt_cost`, version numbers, booleans, and policy/role names.

## 4. Failure Modes & Edge Cases

| Failure / Edge Case | Handling (Fail-Closed) |
| --- | --- |
| `probe_policy` / `seed_policy` configured, child token mint fails (`403`/network) | Return error immediately; NEVER fall back to server broker token. |
| Ephemeral child token revocation fails in `defer` | Log warning without token bytes; rely on short TTL (`60s` default) as backstop; never leak token. |
| Unparseable HCL/JSON ACL policy or unrecognized auth-role schema | `verdict = "policy-denied"` with `eval_error = "policy_parse_error"` or `"unsupported_auth_method"`. |
| `source = "human"` secret matches a repo's `seed_prefixes` | Explicit `source = "human"` ALWAYS wins -> `403 human-secret-denied`. |
| `add-missing-keys` on `ssh-ed25519` or `password-hash` where one half of pair exists | Refuse `409 partial-pair-exists`; never write a mismatched pair. |
| Concurrent KV-v2 write during `add-missing-keys` | Vault rejects stale `cas = current_version` -> `409 cas-conflict`; never blind-overwrite. |
| Sandboxed worker calls `lotan vault probe` after lease expires or with forged `lease_id` | Host rejects mismatched `lease_id`; server fences `(lease_id, fencing_token, WorkerClientID, live, !expired)` -> `ERROR_CODE_REFUSED` + `denied` audit. |
| Standalone / non-hub-leased run invokes `lotan vault probe` | Fails fast (`exit 1`) noting `$LOTAN_HUB_LEASE` is required. |
| `[vault]` absent on `lotan-server` | Vault HTTP routes return `503 unavailable`; worker gRPC returns `ERROR_CODE_UNAVAILABLE`; adapters declaring `preflight_vault` fail startup with `exit 2`. |

## 5. Blast Radius, Rollout & Rollback

- **Blast radius:** Zero `hubstore` schema changes; zero `internal/hubui/` changes; additive-only `hub.proto` fields (`ConnectRequest = 12`, `ConnectResponse = 9`); bare `lotan supervisor vault [--json]` retains exact `lotan.supervisor.vault/v1` output; all pre-flight, registry, prefix allowlist, and `auto_seed_mechanical` features are opt-in and default off/empty.
- **Safe rollout (expand-then-contract):**
  1. Deploy updated `lotan-server` with `[vault]` `probe_policy` + `[vault.secrets.*]` + `[repos.*.vault] probe_prefixes` and `preflight_vault` (`auto_seed_mechanical = false`).
  2. Upgrade worker `lotan` binaries and verify `lotan supervisor vault status|probe` and `lotan vault probe` in read-only mode.
  3. Grant `seed_policy` in Vault (narrowed to mechanical prefixes) and enable `seed_prefixes` / opt-in `auto_seed_mechanical = true` only for vetted mechanical secrets.
- **Rollback:**
  - Reversible: removing `preflight_vault`, `seed_prefixes`, or `probe_policy`/`seed_policy` from `--supervisor-config` immediately disables pre-flight/seeding with zero database migration rollback.
  - Irreversible side effect (mitigated): secrets already created in Vault KV-v2 remain versioned in Vault (`create-only` and `add-missing-keys` never overwrite existing values, so rollback never destroys pre-existing secrets; newly created mechanical secrets can be deleted via Vault metadata/version controls if unused).

## 6. Load-Bearing Assumptions

1. Target Vault secrets use the **KV-v2** secrets engine (`/v1/<mount>/metadata/<path>` and `/v1/<mount>/data/<path>`).
2. Reader identities use standard Vault ACL policies (`/v1/sys/policies/acl/<name>`) and auth roles returning `token_policies` or `policies` (`/v1/auth/<auth_mount>/role/<role>`, e.g. `kubernetes`, `approle`, `jwt`).
3. `lotan-server`'s Vault token has permission to mint non-renewable child tokens for `probe_policy`/`seed_policy` (when configured) and revoke them by accessor.
4. `lotan-q1xvd` (`drain-deploy-authorization`) and `lotan-rmmq` merge before Wave 9 begins; `ConnectResponse = 8` stays reserved for `lotan-q1xvd`.

## 7. Testing Strategy & IT Impact

Per `docs/testing.md`:
- **Unit tests (`mise run go:test:race`):**
  - `internal/hubvault/`: generator bounds/crypto validity/zero-echo (`generate_test.go`), ACL HCL & JSON parser + `+`/`*`/exact/deny/root/legacy/parse-error matrix (`acl_test.go`), probe verdict precedence & ephemeral token mint/revoke/fail-closed (`probe_test.go`), CAS `create-only` / `add-missing-keys` / `partial-pair-exists` / `cas-conflict` (`seed_test.go`), registry vs prefix allowlist & `human`-always-wins (`policy_test.go`).
  - `internal/worker/`: atomic IPC request/response, timeout cleanup, missing `$LOTAN_HUB_LEASE` refusal (`vault_probe_test.go`).
  - `internal/hubdeploy/` & `internal/hubsupervisor/`: fail-closed pre-flight ordering (after hold/approval, before command), opt-in `auto_seed_mechanical`, `WakeDeployFailed` facts (`preflight_test.go`, `executor_test.go`, `adapters_flow_test.go`).
  - `internal/hubserver/` & `internal/hubcmd/`: auth matrix (`RoleAdmin`/`RoleSupervisor`/`RoleWorker`), audit detail zero-echo, lease fencing on `ConnectRequest_VaultProbe`, startup config validation (`vault_api_test.go`, `auth_test.go`, `supervisor_config_test.go`).
  - `internal/cli/`: `lotan supervisor vault status|probe|seed`, bare `lotan supervisor vault` regression check, `lotan vault probe` (`vault_cmd_test.go`, `supervisor_server_actions_test.go`).
- **Skill evaluations (mandatory per `AGENTS.md`):** `lotan skill eval prepare --affected origin/main`, `run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 10`, `score --plan <dir> --json`, plus `mise run go:skills:lint` and `mise run go:adapters:check`.

## IT Impact

- **add** `IT-HUB-19` in `internal/itest/seam_hub_test.go` (`Boundary: "hub"`, +1 Tier-1 scenario bringing fleet total from `58/60` to `59/60`, strictly within the 60-scenario hard ceiling and disjoint from `IT-HUB-12..18` and `IT-SUP-08..12`): compiles and runs real `lotan-server` + real `lotan` CLI over a loopback fake Vault HTTP server and SQLite `hubstore` verifying:
  1. `lotan supervisor vault status|probe|seed` (KV-v2 metadata, key-name projection, HCL ACL + auth-role `present`/`missing`/`policy-denied`/`reader-missing`, ephemeral `probe_policy`/`seed_policy` token mint + revoke, CAS `create-only` -> `409 already-exists`, opt-in `add-missing-keys`, `source = "human"` refusal `403` even under `seed_prefixes`, zero-echo across stdout/HTTP/audit).
  2. `lotan supervisor deploy run` (`POST /api/v1/repos/{repoId}/deploy`) fail-closed `409 vault-preflight-failed` on `policy-denied` / `reader-missing` / `missing` (zero adapter execution), followed by opt-in `auto_seed_mechanical = true` seeding a mechanical secret and succeeding `200`.
  3. Lease-bound `lotan vault probe` via run-dir IPC -> host worker `Connect` stream (`VaultProbeRequest`/`VaultProbeResponse`) -> `lotan-server` succeeding for a live lease with zero secret values and refusing stale/wrong leases.
- **update** `internal/itaudit/manifests.go`: register and bind `GET /api/v1/repos/{repoId}/vault/status`, `POST /api/v1/repos/{repoId}/vault/probe`, `POST /api/v1/repos/{repoId}/vault/seed` (`Auth: AuthAdmin`, admitted to `RoleSupervisor` in `auth.go`) and top-level CLI command `"vault"` to `it:IT-HUB-19`. (`Plugins["vault"]` already carries `it:IT-SUP-01,IT-SUP-05`.)
