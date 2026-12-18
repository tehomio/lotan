# Design: Complete Supervisor Runtime & Plugin Production Backings

## 1. Architectural Context & Route Trade-Offs

The managed supervisor (`lotan supervisor run`) is split cleanly across four existing Go packages:

- `internal/config` — local-only `[supervisor]` schema, layering, validation, and built-in plugin registry (`config.BuiltinSupervisorPlugins()`).
- `internal/supervisorrun` — operational state (`runtime-state.json`), harness driver (`PiRPCDriver`), orchestrator (`Runner`), deterministic host loops (`VaultRenewer`, `TmpCleaner`, `StatusCollector`), `LivePluginRegistry`, `AttachServer`, and `HubBridge`.
- `internal/supervisorflows` — six deterministic workflow state machines (`CloseoutFlow`, `RenovateFlow`, `UnblockFlow`, `SelfReleaseFlow`, `AlertsFlow`, `DeployFlow`) plus `ActionRelay`.
- `internal/cli` — CLI subcommands (`supervisor_run_cmd.go`, `supervisor_flows.go`, `supervisor_selfrelease.go`, `supervisor_cmd.go`, `supervisor_attach_cmd.go`, `hub_client.go`) that compose production adapters into the runtime.

### Route comparisons

1. **Where should remote pane stall digests travel?**
   - *Route A (Recommended):* Additive unary gRPC RPC `HubService.PaneDigest(PaneDigestRequest) returns (PaneDigestResponse)` backed by `Request.pane_digest` (tag 16) / `Reply.pane_digest` (tag 17) over the existing outbound `Connect` stream, plus an authenticated HTTP mirror `GET /api/v1/clients/{clientId}/pane-digests`. The conductor hashes screen output locally to 64-hex SHA-256 and discards raw bytes immediately.
   - *Route B (Rejected):* Piggyback pane hashes inside periodic `RepoState` pushes (`ConnectRequest.state`). Rejected because `RepoState` runs every 10s regardless of whether `unblock` is enabled, invoking `hc read` / `tmux capture-pane` / `zellij dump-screen` continuously on every conductor and increasing Hub SSE churn.
   - *Route C (Rejected):* Stream raw terminal bytes via `TerminalAttach` and hash on the supervisor. Rejected because it transmits untrusted/secret-bearing pane text over the wire and requires interactive PTY attach lifecycles.
   - *When Route B would be preferred:* If conductors ran on ultra-constrained networks where Hub-to-client request/reply latency exceeded `UnblockFlow`'s poll interval and every conductor always ran `unblock`.

2. **Where should durable approval decisions live?**
   - *Route A (Recommended):* Additive `resolved_approvals` map inside `~/.lotan/supervisor/runtime-state.json` (protected by existing `runtime-state.lock` flock and atomic `0600` temp-file rename), exposed through `supervisorrun.ApprovalStore` implementing both `supervisorflows.DeployApprovals` and `supervisorflows.SelfReleaseApprovals`.
   - *Route B (Rejected):* Separate `~/.lotan/supervisor/approvals.json` store. Rejected because `PendingApprovals` already lives in `runtime-state.json`, and moving a card from pending to resolved across two files breaks single-lock atomicity and risks split-brain state on crash.
   - *Route C (Rejected):* Store approvals in `lotan-server`'s SQLite DB. Rejected because `lotan supervisor run` and `lotan supervisor self-release run` must work fully locally when `[server] enabled = false` or when the Hub is offline.
   - *When Route C would be preferred:* If multiple supervisors on different hosts coordinated shared approval state for the same deploy bead.

3. **How should multi-repo flows execute outside a repository?**
   - *Route A (Recommended):* Dynamic target discovery (`supervisorTargetResolver`) resolving either the single repository (in repo scope) or the union of `~/.lotan/repos.json` local repos (each with its own layered `config.Load(root, "")`) and Hub `GET /api/v1/clients` entries (outside repo scope). Each flow iterates targets using per-repo layered plugin settings and routes loop actions through a `compositeRelay` (local `hubclient.Actions` for local-only repos; `HubRelay` for Hub-connected repos).
   - *Route B (Rejected):* Spawn one `Runner` / `PiRPCDriver` per repository. Rejected because it multiplies LLM sessions, attach sockets, and Hub `SupervisorConnect` streams.

### Load-bearing assumptions

1. `runtime-state.json` stays under `maxStateBytes` (1 MiB): capping `ResolvedApprovals` at 256 most-recent entries guarantees bounded file size.
2. `lotan-server`'s existing `auth.unary` gRPC interceptor authenticates every unary RPC on `HubService`, so adding `rpc PaneDigest` automatically inherits bearer-token enforcement without bespoke auth code.
3. Local multiplexers (`herdrcore.CLI`, `tmux.CLI`, `zellij.Client`) already implement `multiplexer.Client.DumpScreen(paneID) (string, error)` returning `("", nil)` for gone panes; `headless.Client` has no screen to capture and returns `("", nil)`.
4. Existing `lotan supervisor plugins --json` and `internal/config` unit tests test config syntax/layering without creating custom skill `.md` files on disk; therefore skill-file existence/readability is enforced at `lotan supervisor run` startup (exit `2`), while `config.Load` / `config.LoadSupervisor` continues to enforce pure schema/path/trust-boundary validation.
5. `vault` CLI writes `~/.vault-token` inside `$HOME` (which may be `0755`), so Vault token reading must refuse symlinks and cap size (4 KiB) without requiring `0700` on `$HOME`.

---

## 2. Config Reconciliation, Layering & Custom Plugin Schema

### 2.1 `[supervisor.vault]` (`internal/config/supervisor_plugins.go`)

Extend `SupervisorVault`:
```go
type SupervisorVault struct {
    Enabled                 bool   `toml:"enabled"`
    Address                 string `toml:"address"`
    TokenFile               string `toml:"token_file"`
    RenewIntervalMinutes    int    `toml:"renew_interval_minutes"`
    EscalateInteractiveAuth bool   `toml:"escalate_interactive_auth"`
}
```
Validation (`validateSupervisorVault` in `internal/config/supervisor.go`):
- `renew_interval_minutes`: `1..1440` (default `10`).
- `address`: when non-empty, MUST satisfy `IsSafeEndpointURL(v.Address)` (`https://` or loopback `http://`, host required, no userinfo, no control characters). Error names `supervisor.vault.address`, never echoes the URL.
- `token_file`: when non-empty, MUST satisfy `validateAlertPath("supervisor.vault.token_file", v.TokenFile)` (non-empty trimmed, no control characters, no `~user`). Error names `supervisor.vault.token_file`, never echoes the path.
- Projection: `supervisorVaultSettings` (`internal/cli/supervisor_cmd.go`) and `configSupervisorVaultDocument` (`internal/cli/config_cmd.go`) add `address` and `token_file` (expanded with `expandSupervisorPath` in `supervisor vault --json`). Neither ever reads or prints token contents.

### 2.2 `[supervisor.host_hygiene]` as single source of truth

`SupervisorHostHygiene` (`enabled`, `tmp_dir`, `prune_percent`, `alert_percent`, `min_age_minutes`) directly drives `/tmp` pruning in `supervisorrun.Runner`.

### 2.3 Deprecation & reconciliation of `[supervisor.runtime]` keys

The three duplicate `[supervisor.runtime]` keys (`vault_renew_enabled`, `vault_address`, `tmp_cleanup_enabled`) remain in `SupervisorRuntime` for backwards compatibility and remain strictly local-only (NOT in `committableKeys`, NOT added to `retired` in `refuseCommittedNonAllowlisted`, so committed `.agents/lotan.toml` continues to refuse them before decode with exit `2`).

Track explicit key presence across local layers (`supervisorDefinedKeys`):
```go
type supervisorDefinedKeys struct {
    vaultEnabled       bool
    vaultAddress       bool
    hostHygieneEnabled bool
    runtimeVaultRenew  bool
    runtimeVaultAddr   bool
    runtimeTmpCleanup  bool
}
```
- On each local layer that defines any of the three deprecated keys, write one warning line per file per key to exported `config.RetiredKeyWarnings` (`internal/config/usage.go`, used by `internal/cli/config_cmd_test.go`) across `Load`, `LoadSupervisor`, and `LoadSupervisorRuntime`, naming the file, deprecated key, and replacement key (`[supervisor.vault] enabled`, `[supervisor.vault] address`, `[supervisor.host_hygiene] enabled`) without echoing values.
- Update `DefaultSupervisorRuntime().TmpCleanupEnabled` to `false` so `[supervisor.host_hygiene] enabled = false` is the single consistent default when neither table is set.
- After all layers decode (in both `Load()` and `LoadSupervisor()`), call `reconcileSupervisorPlugins(&sup, seen)`:
  - If `seen.runtimeVaultRenew && !seen.vaultEnabled`: `sup.Vault.Enabled = sup.Runtime.VaultRenewEnabled`.
  - If `seen.runtimeVaultAddr && !seen.vaultAddress`: `sup.Vault.Address = sup.Runtime.VaultAddress` (then validated by `validateSupervisorVault`).
  - If `seen.runtimeTmpCleanup && !seen.hostHygieneEnabled`: `sup.HostHygiene.Enabled = sup.Runtime.TmpCleanupEnabled`.
- Whenever the authoritative plugin table sets a key in any local layer, it wins over the deprecated `[supervisor.runtime]` key.

### 2.4 Per-repository `[supervisor.runtime]` layering fix

In `internal/cli/supervisor_run_cmd.go`: remove the standalone `config.LoadSupervisorRuntime(home)` call (which ignored `~/.lotan/repos/<key>/config.toml`, `$LOTAN_CONFIG`, and `--config`). Instead, call `supervisorFlowConfig(opts, home)` first (which uses `resolveConfig(opts)` inside repo scope and `config.LoadSupervisor(home)` outside repo scope) and extract `runtimeCfg = flowCfg.Supervisor.Runtime` alongside `flowCfg.Supervisor.Vault`, `flowCfg.Supervisor.HostHygiene`, and the rest of `flowCfg.Supervisor`.

### 2.5 Custom plugins (`[supervisor.plugins.<name>]`)

Extend `SupervisorCustomPlugin` (`internal/config/supervisor_plugins.go`):
```go
type SupervisorCustomPlugin struct {
    Enabled         bool           `toml:"enabled"`
    Skill           string         `toml:"skill"`
    When            string         `toml:"when"`
    Notes           string         `toml:"notes"`
    Command         StringList     `toml:"command"`
    IntervalSeconds int            `toml:"interval_seconds"`
    Config          map[string]any `toml:"config"`
}
```
- Validation (`validateSupervisorPlugins`):
  - `command`: every word MUST be non-empty without control characters.
  - `interval_seconds`: `0` (uses default `300`s when `command` is set) or `60..86400`; any other integer is refused naming `supervisor.plugins.<name>.interval_seconds`.
  - Trust boundary: `[supervisor]` is excluded from `committableKeys`, so `[supervisor.plugins.<name>]` including `command` and `interval_seconds` is refused before decode in committed `.agents/lotan.toml` with exit `2`.
  - Layer merge (`decodeCustomPlugins`): scalar fields and `command`/`interval_seconds` follow normal field-by-field merge across local layers; `config` merges key by key.
- Startup skill readability validation (`ValidateCustomPluginSkills(sup, repoRoot)`):
  - Called by `lotan supervisor run` before starting the harness.
  - For every enabled custom plugin (`p.Enabled`): expand `~` via `fspath.ExpandUser`; if relative and `repoRoot == ""`, refuse naming `supervisor.plugins.<name>.skill` (relative skill paths require a repo root); if relative and `repoRoot != ""`, join with `repoRoot`; stat & open the file to verify it exists, is a regular file, and is readable by this user. Any failure exits `2`.

---

## 3. Pure-Go Vault HTTP Renewer (`internal/supervisorrun/vault.go`)

### 3.1 Security, TLS, CA & Proxy Boundary

```go
type HTTPVaultConfig struct {
    Address   string // resolved from [supervisor.vault] address -> VAULT_ADDR -> deprecated vault_address
    TokenFile string // optional explicit [supervisor.vault] token_file (already ~-expanded)
    Home      string // fallback ~/.vault-token when TokenFile == "" and VAULT_TOKEN == ""
    Namespace string // VAULT_NAMESPACE env
    CACert    string // VAULT_CACERT env
    CAPath    string // VAULT_CAPATH env
    Timeout   time.Duration // default 15s
    Env       func(string) string // default os.Getenv (test seam)
    HTTP      *http.Client        // optional override for tests
}

type HTTPVaultRenewer struct { ... }
func NewHTTPVaultRenewer(cfg HTTPVaultConfig) (*HTTPVaultRenewer, error)
func (r *HTTPVaultRenewer) Renew(ctx context.Context) error
```

- **Address precedence (resolved at construction):**
  1. `[supervisor.vault] address` (which already contains deprecated `[supervisor.runtime] vault_address` via config reconciliation if `[supervisor.vault] address` was unset)
  2. `VAULT_ADDR` environment variable
  - Validate with `config.IsSafeEndpointURL(addr)` (`https://` or loopback `http://`, host required, no userinfo). If `[supervisor.vault] enabled = true` and address is empty or unsafe, `NewHTTPVaultRenewer` returns a static config error causing `supervisor run` to fail fast with exit `2`.
- **CA & Proxy (`internal/netutil`):**
  - Add `netutil.CAPathFiles(dir string) ([]string, error)` in `internal/netutil/http.go`: reads regular files in `dir` (sorted, non-recursive, skipping directories and dotfiles; error if `dir` does not exist or cannot be read).
  - Build HTTP client via `netutil.NewHTTPClient(timeout, true, extraCAFiles...)` where `extraCAFiles` appends `VAULT_CACERT` (when non-empty) and `netutil.CAPathFiles(VAULT_CAPATH)` (when non-empty).
  - `noRedirect = true` ensures `X-Vault-Token` is NEVER forwarded across HTTP 3xx redirects.
  - `VAULT_SKIP_VERIFY` is deliberately ignored; certificate verification is never disabled.
- **Token resolution (read fresh on every `Renew(ctx)` call so `vault login` takes effect immediately):**
  1. If `cfg.TokenFile != ""`: read `cfg.TokenFile` safely (refuse symlinks via `os.Lstat`, cap at 4 KiB, trim whitespace). Missing/empty/unreadable -> return `ErrVaultReauth` (do not silently fall through to another token when an explicit `token_file` was configured).
  2. Else if `env("VAULT_TOKEN") != ""`: use trimmed `VAULT_TOKEN`.
  3. Else read `filepath.Join(cfg.Home, ".vault-token")` safely (refuse symlinks, cap at 4 KiB, trim whitespace). Missing/empty -> return `ErrVaultReauth`.
- **Request flow:**
  1. `GET <base>/v1/auth/token/lookup-self` with `X-Vault-Token: <token>` (and `X-Vault-Namespace: <ns>` when set).
     - `403 Forbidden` -> return `ErrVaultReauth`.
     - `200 OK` -> decode `{"data": {"renewable": bool}}`. If `!data.Renewable` -> return `ErrVaultReauth`.
     - Any other status or transport error -> return sanitized transient error (stripped of `*url.Error` URL/headers/body; never contains token).
  2. `POST <base>/v1/auth/token/renew-self` with `X-Vault-Token: <token>`, `Content-Type: application/json`, body `{}`.
     - `200 OK` -> return `nil` (quiet pass, 0 wakes).
     - `403 Forbidden` -> return `ErrVaultReauth`.
     - `400 Bad Request` -> decode `{"errors": [...]}`; if any message indicates non-renewable or max-TTL exhausted (e.g. `"lease is not renewable"`, `"not renewable"`), return `ErrVaultReauth`; otherwise return sanitized transient error.
     - Any other status or transport error -> return sanitized transient error.
- **Runner integration (`internal/supervisorrun/loops.go`, `runner.go`):**
  - `RunnerConfig` carries `VaultConfig config.SupervisorVault` and `HostHygiene config.SupervisorHostHygiene`.
  - Vault ticker runs when `r.cfg.VaultConfig.Enabled && r.cfg.Vault != nil` every `time.Duration(r.cfg.VaultConfig.RenewIntervalMinutes) * time.Minute` (fallback `VaultRenewInterval`).
  - `vaultPass(ctx, r.cfg.Vault, r.cfg.VaultConfig.EscalateInteractiveAuth, r.cfg.Logf)`:
    - On `errors.Is(err, ErrVaultReauth)`: if `escalateInteractiveAuth` is `true`, emit `Anomaly{Key: "vault:reauth", Summary: "Vault token cannot be renewed; interactive re-authentication is needed"}`; if `false`, log once and return `nil` (no LLM wake).
    - On transient error: emit `Anomaly{Key: "vault:renew", Summary: "Vault token renewal failed"}` (deduped by key; never crashes `supervisor run`).
  - Harness isolation: `PiRPCDriver` already scrubs `VAULT_*TOKEN*` / `VAULT_*SECRET*` from child env (`internal/supervisorrun/pi_rpc.go`).

---

## 4. Host Hygiene Wiring (`internal/supervisorrun/loops.go`, `runner.go`)

- Add `NewTmpFSAt(root string) TmpFS { return TmpFS{Root: root} }` alongside `NewTmpFS()`.
- In `NewRunner`: if `cfg.HostHygiene.Enabled && cfg.Tmp == nil`, default to `NewTmpFSAt(dir)` where `dir` is `cfg.HostHygiene.TmpDir` (default `os.TempDir()`).
- Update `tmpPass(ctx, t, now, cfg config.SupervisorHostHygiene)`:
  - `prunePct := float64(cfg.PrunePercent)` (default `TmpPruneAbovePercent` if <= 0)
  - `alertPct := float64(cfg.AlertPercent)` (default `TmpWakeAbovePercent` if <= 0)
  - `minAge := time.Duration(cfg.MinAgeMinutes) * time.Minute` (default `TmpPruneAge` if <= 0)
  - Gate pruning on `used > prunePct` with cutoff `now.Add(-minAge)`, and wake `"tmp:full"` when post-prune `used > alertPct`.
- Ticker runs when `r.cfg.HostHygiene.Enabled && r.cfg.Tmp != nil` every `TmpCleanupInterval` (10m).

---

## 5. Durable Approval Persistence & Attach / Hub / UI Wiring

### 5.1 `RuntimeState` extension (`internal/supervisorrun/state.go`)

Keep `runtimeSchemaVersion = 1`. Add:
```go
const maxResolvedApprovals = 256

type ApprovalDecisionRecord struct {
    ID         string    `json:"id"`
    Kind       string    `json:"kind"`
    Repo       string    `json:"repo"`
    Summary    string    `json:"summary"`
    Details    string    `json:"details,omitempty"`
    Decision   string    `json:"decision"`   // "approved" or "rejected"
    Note       string    `json:"note,omitempty"`
    DecidedBy  string    `json:"decided_by"` // "operator", "ask", "auto"
    CreatedAt  time.Time `json:"created_at,omitempty"`
    ResolvedAt time.Time `json:"resolved_at"`
}
```
Add `ResolvedApprovals map[string]ApprovalDecisionRecord` (`json:"resolved_approvals,omitempty"`) to `RuntimeState`. Helper `pruneResolvedApprovals(m)` evicts oldest entries by `ResolvedAt` whenever `len(m) > maxResolvedApprovals`.

### 5.2 `ApprovalStore` (`internal/supervisorrun/approvals.go`)

```go
type ApprovalStore struct {
    Store *Store
    Clock Clock
}
var (
    _ supervisorflows.DeployApprovals      = (*ApprovalStore)(nil)
    _ supervisorflows.SelfReleaseApprovals = (*ApprovalStore)(nil)
)
```
- `Get(ctx, id)` / `Status(ctx, id)`: load `RuntimeState` under `Store.Load()`; check `ResolvedApprovals[id]` first (`approved` / `rejected`), then `PendingApprovals` (`pending`), else `none`.
- `Publish(ctx, card)` / `Request(ctx, req)`: under `Store.Update`: idempotent—if `id` exists in `ResolvedApprovals` or `PendingApprovals`, do nothing; else append `ApprovalRecord` to `PendingApprovals`.
- `Resolve(ctx, id, decision, note)`: under `Store.Update`: remove matching record from `PendingApprovals` (preserving `Kind`, `Repo`, `Summary`, `Details`, `CreatedAt`), write `ApprovalDecisionRecord` into `ResolvedApprovals[id]` with `ResolvedAt: now`, prune if over cap.

### 5.3 Runner, Attach & Hub UI wiring

- In `Runner.onInput` (`InputApproval`, `internal/supervisorrun/runner.go:529`):
  - Normalize `"approve"` -> `"approved"`, `"reject"` -> `"rejected"`.
  - Under `r.update`: capture the pending `ApprovalRecord` (to know `Kind`), delete it from `s.PendingApprovals`, and persist `ApprovalDecisionRecord{..., Decision: norm, Note: Scrub(in.Text, 512), DecidedBy: "operator", ResolvedAt: r.clock.Now().UTC()}` into `s.ResolvedApprovals[in.ApprovalID]` (pruning over cap).
  - Deliver the existing human message to the LLM preserving raw `in.Decision` (`"Approval <id>: <in.Decision> ..."`, keeping `TestSupervisorRunAttachRoundTrip` intact) while `ResolvedApprovals` stores normalized `"approved"`/`"rejected"`.
  - Immediately resume the owning flow if approved:
    - If `rec.Kind == "self_release"` and `norm == "approved"`: call `r.controlFlow("self_release")`.
    - If `rec.Kind == "deploy"` and `norm == "approved"` and `r.cfg.Flows != nil`: trigger `r.startFlow(supervisorflows.DeployFlowName, supervisorflows.TriggerPeriodic)` (non-blocking single-flight) so approved deploys dispatch immediately rather than waiting up to 60s.
- `Feed.Watch` observes `Store` changes and publishes `FeedApprovalCreated` / `FeedApprovalResolved` to both `AttachServer` and `HubBridge` -> `lotan-server` SSE -> `hubui`'s `Supervisors.tsx` (which already renders `ApprovalCard` with blast-radius callouts and Approve/Reject actions!).
- In `internal/cli/supervisor_attach_cmd.go`: add `/self-release` command mapping to `ClientFrame{Type: "control", Action: "self_release"}` alongside `/trim`, `/recycle`, `/wake`.

---

## 6. Hub `PaneDigest` Protobuf, gRPC & Conductor Contract

### 6.1 Protobuf (`proto/lotan/hub/v1/hub.proto`)

Additive changes only (no renumbering, no 64-bit ints):
- On `service HubService`:
  ```protobuf
  rpc PaneDigest(PaneDigestRequest) returns (PaneDigestResponse);
  ```
- On `message Request` (`oneof kind`):
  ```protobuf
  PaneDigestRequest pane_digest = 16;
  ```
- On `message Reply` (`oneof result`):
  ```protobuf
  PaneDigestResponse pane_digest = 17;
  ```
- New messages:
  ```protobuf
  message PaneDigestRequest {
    string client_id = 1;
    repeated string run_ids = 2;
  }

  message PaneScreenDigest {
    string run_id = 1;
    string pane_id = 2;
    string sha256 = 3;
    bool pending_question = 4;
  }

  message PaneDigestResponse {
    repeated PaneScreenDigest panes = 1;
  }
  ```

### 6.2 Hub server (`internal/hubserver/`)

- `Service.PaneDigest(ctx, req)` in `internal/hubserver/service.go`:
  - Authenticated by existing `auth.unary` interceptor.
  - Rejects empty `client_id` (`codes.InvalidArgument`).
  - Relays `&hubpb.Request{Kind: &hubpb.Request_PaneDigest{PaneDigest: req}}` via `s.Call(ctx, req.GetClientId(), ...)`.
  - Maps `ErrClientNotFound` -> `codes.NotFound`, `ErrClientOffline` -> `codes.Unavailable`, `ErrClientTimeout` -> `codes.DeadlineExceeded`, `*ReplyErr{ERROR_CODE_UNSUPPORTED}` -> `codes.Unimplemented`, `*ReplyErr{ERROR_CODE_UNAVAILABLE}` -> `codes.Unavailable`, `*ReplyErr{ERROR_CODE_INVALID}` -> `codes.InvalidArgument`.
- HTTP mirror in `internal/hubserver/http.go` + `api.go`:
  - `GET /api/v1/clients/{clientId}/pane-digests` (behind `requireAuth`, optional `?run_id=...` repeated query params), relays `Request_PaneDigest` and writes `PaneDigestResponse` as protojson.

### 6.3 Conductor (`internal/hubclient/` & `internal/cli/hub_client.go`)

- Add `ScreenReader func(ctx context.Context, paneID string) (string, error)` to `hubclient.Actions`.
- In `internal/cli/hub_client.go`: wire `ScreenReader` using `buildMultiplexer(cfg, "", "", nil)` (supporting `herdr-core` via `hc read`, `tmux` via `capture-pane -p`, and `zellij` via `dump-screen -p`; `headless` returns `("", nil)`).
- `Actions.PaneDigest(ctx, runIDs)` in `internal/hubclient/actions.go`:
  - Loads `board` via `a.Store.LoadBoard()`.
  - Builds pending-question set from `board.PendingQuestions()`.
  - Iterates `board.Active()` sorted by `RunID` (filtered by `runIDs` if non-empty).
  - For each active run with a non-empty `*state.PaneID`: reads screen text via `a.ScreenReader` (bounded per-pane at 2s), computes lowercase 64-hex `sha256.Sum256([]byte(screen))`, and immediately discards raw text. Empty screen (gone pane or headless) leaves `sha256: ""`.
  - Returns `&hubpb.PaneDigestResponse{Panes: ...}`—raw screen text never crosses process or network boundaries.
- Dispatch in `internal/hubclient/dispatch.go`: handles `*hubpb.Request_PaneDigest`.

### 6.4 Backwards Compatibility

- **New Hub + Older Conductor:** Older conductor hits the `default` branch in `dispatch.go:126` -> `ERROR_CODE_UNSUPPORTED` -> Hub returns `codes.Unimplemented` (gRPC) / `501 unsupported` (HTTP). Supervisor logs once per client and skips stall reaping for that client without failing `UnblockFlow` or waking spuriously.
- **New Supervisor + Older Hub:** `HubService.PaneDigest` returns `codes.Unimplemented`. Supervisor logs once and skips remote pane digests while keeping local pane reads and all other unblock actions functional.

---

## 7. Multi-Repo Auto-Scope & Plugin Fingerprinting Outside Repo Scope

### 7.1 Target Resolution (`internal/cli/supervisor_scope.go`)

```go
type supervisorTarget struct {
    RepoRoot string
    RepoKey  string
    ClientID string
    Host     string
    Local    bool
    Config   config.Config
}
```
- **Inside a repo (`supervisorInRepoScope(opts) == true`):** single local target from `resolveConfig(opts)`, enriched with `ClientID` from Hub `GET /api/v1/clients` when `[server] enabled = true` and reachable.
- **Outside a repo (`supervisorInRepoScope(opts) == false`):**
  1. Read `repos.List(home)` (`~/.lotan/repos.json`). For each entry whose `Root` exists on disk, load its per-repo layered config via `config.Load(entry.Root, "")` (if a single repo's config is broken, log a warning and skip that repo rather than crashing the global supervisor; user-global config errors still fail fast at startup).
  2. When `[server] enabled = true`, query `GET /api/v1/clients` (best-effort, bounded timeout):
     - Join live/known Hub clients to local targets by `(c.Host == localHost && c.RepoKey == target.RepoKey)` to populate `ClientID`.
     - Add remote-only Hub clients (`Local: false`, `ClientID: c.ClientId`, `RepoRoot: c.RepoRoot`, `Host: c.Host`, `Config: config.Config{Supervisor: globalSup}`).

### 7.2 Plugin Fingerprinting Outside Repo Scope (`internal/prompts/prompts.go`, `internal/supervisorrun/plugins.go`, `internal/cli/supervisor_run_cmd.go`)

- Fix `prompts.CoreRoot(cfg)`: when `cfg.RepoRoot == ""`, return `filepath.Join(private, config.UserAssetsDirName)` (`~/.lotan/user-assets`) instead of evaluating `IsStealth("", "")` against CWD.
- Fix `prompts.supervisorOverlayDirs(cfg)`: when `cfg.RepoRoot == ""`, return `(private, "", "")` directly without calling `config.ResolveLayout("")`.
- Fix `prompts.resolveSupervisorSkill(cfg, coreRoot)`: when `cfg.RepoRoot == ""` and a custom plugin's `Skill` is relative (after `~` expansion), skip it rather than resolving against CWD.
- In `internal/cli/supervisor_run_cmd.go`: ALWAYS wire `rc.Plugins = supervisorrun.NewLivePluginRegistry(...)`—in repo scope via `resolveConfig(opts)`, and outside repo scope via `config.LoadSupervisor(home)` wrapped in `config.Config{Supervisor: sup}`.
- In `internal/supervisorrun/plugins.go`: include `c.Command` and `c.IntervalSeconds` in `pluginDigest` extra JSON so editing a custom plugin's hook triggers a deferred clean recycle.

---

## 8. `StatusCollector` Design (`internal/cli/supervisor_status.go`)

Implements `supervisorrun.StatusCollector`:
```go
type prodStatusCollector struct {
    targets targetResolver
    hub     *hubAPIClient // nil when [server] enabled == false
    logf    func(string, ...any)
}
```
On each `Collect(ctx)` tick (bounded by `PassTimeout = 30s`, scheduled every `status_interval_sec`):
1. Resolve current targets (`targets.Resolve(ctx)`).
2. For each target:
   - If Hub-connected (`hub != nil && target.ClientID != ""`), fetch `GET /api/v1/clients/{clientId}/state` (`hubpb.RepoState`); fall back to local board if Hub is unreachable and `target.Local`.
   - If local-only (`target.Local`), compose `BoardView` from `store.New(target.Config, nil).LoadBoard()` + `drainstatus.Measure(...)`.
3. Collect:
   - `Instances`: marshal each `hubpb.DrainView` to `json.RawMessage` via `protojson` (matching `snapshotProto` in `internal/supervisorrun/hub_bridge.go:368-377`).
   - `SummaryText`: deterministic compact text summary (`<repo>: <drains> drains, <in_progress> running, <attention> attention, <questions> questions`).
   - `Anomalies`: emit stable-keyed anomalies for:
     - scheduler failing streak (`status:sched:<repo>`),
     - human-gated parked runs (`status:parked:<repo>:<run>`),
     - unanswered questions (`status:question:<repo>:<run>:<qid>`),
     - closeouts in `release-failed` (`status:closeout:<repo>:<epic>`).
4. A healthy fleet produces `Anomalies: nil` (persists `LastStatusSnapshot` to `runtime-state.json`, pushes to `attach` and Hub UI `Status snapshot` panel, and spends 0 LLM tokens).

---

## 9. Production Adapter Wiring for All 8 Built-In Plugins + Custom `command` Hooks

| Plugin | Flow / Loop | Production Adapter(s) Wired | Multi-Repo & Relay Notes |
|---|---|---|---|
| `vault` | `Runner.cfg.Vault` | `supervisorrun.NewHTTPVaultRenewer` over `internal/netutil` | Host-local; respects `address` -> `VAULT_ADDR` -> deprecated `vault_address`, `token_file` -> `VAULT_TOKEN` -> `~/.vault-token`, `VAULT_NAMESPACE`, `VAULT_CACERT`/`VAULT_CAPATH`, `renew_interval_minutes`, `escalate_interactive_auth` |
| `host_hygiene` | `Runner.cfg.Tmp` | `supervisorrun.NewTmpFSAt(expandedTmpDir)` | Host-local; drives `tmpPass` with `prune_percent`, `alert_percent`, `min_age_minutes` |
| `alerts` | `AlertsFlow` | `FeedClient: &supervisorflows.AlertsFeedClient{Home: home}` (OIDC + `netutil.NewHTTPClient` with `noRedirect=true`) + `Beads: bdAlertBeads` (`beads.CLI.Unfinished` filtered by `source:<name>`, `beads.CLI.Comment`) | Per-source `target_repo` / `channel_repos` routed to each repo's tracker dir |
| `renovate` | `RenovateFlow` | `Beads: bdFixBeads` (`beads.CLI.Unfinished` filtered by `renovate-fix`, `bd create --json`) + `Targets` resolver + `Env.Forge` + `Env.Relay` | Iterates all local managed repos with layered `renovate.enabled`; passes per-repo `ClientID`, `Guardrails`, `Forge` |
| `closeout` | `CloseoutFlow` | `Source: prodCloseoutSource` (reads `store` + `drains` + `beads` + `lifecycleconfig` + `closeout.OpenSpecChangeOf`; closes via `beads.CLI.Close`), `Git: gitCloseout` (`git worktree add --detach`, `openspec_archive.py` with `*ArchiveRefusal` parsing, `git rebase` + abort on conflict, `--force-with-lease`, `gh pr create`), `GH: ghCloseout` (`forge.NewGitHub` `CIState` & `MarkReady`) | Iterates all local managed repos with layered `closeout.enabled` |
| `unblock` | `UnblockFlow` | `Source: prodUnblockSource` (local `store`+`drains`+`beads`+local multiplexer `DumpScreen` hashed to `ScreenSHA256`; remote Hub `GET /state` + gRPC `HubService.PaneDigest`; local-only `ResetBranch` rejecting `main`/base refs) + `compositeRelay` | Covers both local repos and remote Hub clients (no SSH) |
| `deploy` | `DeployFlow` | `Source: prodDeploySource` (`beads` deploy beads + blocking edges + `board` `lotan ask` answers + `RuntimeState.InFlightSubagents` + `blast_radius.py` JSON runner), `Approvals: supervisorrun.NewApprovalStore(store, clock)` | Iterates all local managed repos with layered `deploy.enabled`; approval cards flow to `attach` and Hub UI |
| `self_release` | `SelfReleaseFlow` | `Git: gitSelfRelease`, `CI: ghReleaseCI`, `Host: localReleaseHost` (with `Conductors()` probing `repos.List(home)` + current repo via `election.Probe(stateDir)` + `board.ExhaustedRuns()`), `Approvals: supervisorrun.NewApprovalStore(store, clock)` | Wired identically in `lotan supervisor run` and `lotan supervisor self-release run` |
| `plugins.<name>` (custom) | `CustomPluginFlow` | Deterministic `exec.CommandContext` (no shell, 30s timeout, 64 KiB output cap, scrubbed env without Vault/Hub secrets) | Registered for every custom plugin with `len(Command) > 0`; exit 0 quiet, non-zero emits `WakeException` |

### Composite Relay (`internal/cli/supervisor_scope.go`)
`compositeRelay` implements `supervisorflows.ActionRelay`:
- When `[server] enabled = true` and `clientID != ""`: calls `supervisorflows.HubRelay` (backed by `netutil.NewHTTPClient(30*time.Second, true)`).
- Otherwise (local-only repo, `[server] enabled = false`, or Hub disabled): resolves local target by `clientID` or repo, executes directly through `hubclient.Actions` (`ClearExhausted`, `DrainAdd`, and `KillPane` via local `hcrpc`/multiplexer).

---

## 10. Startup Invariant Enforcement & Go Contract Test

### 10.1 Startup Invariant (`supervisorrun.ValidateRunnerWiring` + `validateSupervisorStartup`)

Executed in `runSupervisorRun` before `runner.Run(ctx)`, attach socket bind, or registry upsert. Any failure prints a scrubbed error to `stderr` and exits `2`:
1. Config load / validation errors (`config.Load` / `config.LoadSupervisor`, `config.LoadServer`).
2. `supervisorrun.ValidateRunnerWiring(rc, sup)`:
   - Checks `rc.Driver != nil`, `rc.Store != nil`, `rc.Plugins != nil`, `rc.Status != nil` (when `rc.Runtime.StatusIntervalSec > 0`).
   - Iterates every `d` in `config.BuiltinSupervisorPlugins()` where `d.Enabled(sup)` is true and verifies its production adapter is wired:
     - `vault`: `rc.Vault != nil` (and address resolved & valid).
     - `host_hygiene`: `rc.Tmp != nil`.
     - `closeout`: registered `*CloseoutFlow` has non-nil `Source`, `Git`, `GH`, plus `rc.FlowEnv.Forge != nil`.
     - `unblock`: registered `*UnblockFlow` has non-nil `Source`, plus `rc.FlowEnv.Relay != nil`.
     - `deploy`: registered `*DeployFlow` has non-nil `Source`, `Approvals`.
     - `self_release`: registered `*SelfReleaseFlow` has non-nil `Git`, `CI`, `Host`, `Approvals`, plus `rc.FlowEnv.Forge != nil`, `rc.FlowEnv.Relay != nil`.
     - `alerts`: registered `*AlertsFlow` has non-nil `Beads`, `FeedClient`.
     - `renovate`: registered `*RenovateFlow` has non-nil `Beads`, plus `rc.FlowEnv.Forge != nil`, `rc.FlowEnv.Relay != nil`.
   - Any unknown built-in plugin name added in future without a wiring case fails closed with `"unwired built-in plugin %q"`.
3. `ValidateCustomPluginSkills(sup, repoRoot)`: every enabled custom plugin's `skill` path exists and is a regular readable file.

### 10.2 Transient Runtime Outages (Non-Fatal)

Startup NEVER dials Vault, Hub, GitHub, or Dolt synchronously as a fatal gate. If Vault is unreachable or its token is expired/missing, if `lotan-server` is down or refuses credentials, or if `gh`/`bd` fails transiently, `supervisor run` stays up, logs/records `last_error` in `runtime-state.json`, emits deduplicated wakes where appropriate, and retries on the next cadence.

### 10.3 Go Contract Test (`internal/cli/supervisor_contract_test.go`)

`TestAllBuiltinSupervisorPluginsHaveProductionBackings`:
- Constructs a config with ALL 8 built-in plugins enabled (`self_release.require_approval = true`, `alerts` with an OIDC source, `vault` with a loopback address, `host_hygiene`, `closeout`, `unblock`, `deploy`, `renovate`) plus a custom plugin with a `command` hook and a real temp `.md` skill file.
- Invokes the exact production runner builder (`buildSupervisorRunnerConfig`) in BOTH repo scope and user scope.
- Asserts `ValidateRunnerWiring(rc, sup) == nil` and explicitly verifies every descriptor from `config.BuiltinSupervisorPlugins()` has non-nil production backings.
- Negatively verifies that clearing any required adapter causes `ValidateRunnerWiring` to return an error.

---

## 11. Failure Modes & Rollback Plan

| Failure Mode | Behavior |
|---|---|
| Vault server down / 5xx | `Renew` returns sanitized transient error -> `"vault:renew"` wake once, `supervisor run` stays alive, retries next `renew_interval_minutes`. |
| Vault token missing / 403 / non-renewable | `Renew` returns `ErrVaultReauth` -> wakes once if `escalate_interactive_auth = true`, logs quietly if `false`. Picking up a fresh `vault login` clears anomaly on next pass. |
| Older Hub or older conductor lacks `PaneDigest` | `codes.Unimplemented` / `ERROR_CODE_UNSUPPORTED` -> logged once, remote stall reaping skipped for that client, other unblock actions continue normally. |
| Custom plugin `command` hangs or floods stdout | Killed at 30s timeout; stdout+stderr capped at 64 KiB; scrubbed and framed in `<untrusted-flow-data>`. |
| Per-repo config broken in multi-repo mode | That repo is logged and skipped; other repos and global loops continue. |
| Corrupt `runtime-state.json` | Existing `Store.Load()` falls back to empty state and rewrites cleanly on next update; `ResolvedApprovals` starts empty without crashing. |
| Rollback | Downgrade `lotan` / `lotan-server` binaries. `resolved_approvals` in `runtime-state.json` is ignored by older binaries; deprecated `[supervisor.runtime]` keys continue working on both old and new versions. |

---

## 12. Behavior-Driven Testing Strategy (`docs/testing.md`)

All new tests protect observable behavioral contracts through public APIs and fakes/test servers (zero prose, config-inventory, or private-detail assertions):

1. **Config & Reconciliation (`internal/config`):** Table-driven behavioral tests for `[supervisor.vault]` (`address`, `token_file`), `[supervisor.plugins.<name>]` (`command`, `interval_seconds`), committed-layer refusals before decode, deprecated `[supervisor.runtime]` fallback + warning emission, authoritative plugin table precedence, and per-repo layering.
2. **Vault HTTP Renewer (`internal/supervisorrun`):** Real `httptest.NewTLSServer` with custom CA PEM (`VAULT_CACERT` and `VAULT_CAPATH` directory), verifying `lookup-self` + `renew-self` happy path, `X-Vault-Namespace`, token precedence (`token_file` -> `VAULT_TOKEN` -> `~/.vault-token`), no-redirect enforcement (302 does not leak `X-Vault-Token`), `ErrVaultReauth` on 403/missing/non-renewable, `escalate_interactive_auth = false` suppressing wake, and error/log redaction asserting token never appears in any error or log string.
3. **Durable Approvals (`internal/supervisorrun`):** Round-trip persistence across `Store` reload (`Publish` -> `InputApproval` -> `ResolvedApprovals` survives restart -> `DeployFlow` / `SelfReleaseFlow` observes `Approved`/`Rejected`), bounded eviction at 256 entries, and immediate resume trigger on approval.
4. **Hub `PaneDigest` (`internal/hubserver`, `internal/hubclient`):** End-to-end gRPC + HTTP test with real in-process `hubserver.Server` and `hubclient.Run` verifying SHA-256 screen hash fidelity, wire-payload assertion that raw screen text never appears in serialized protobuf/HTTP responses, auth enforcement, and `Unimplemented`/`ERROR_CODE_UNSUPPORTED` downgrade with a fake older client.
5. **Multi-Repo Scope, Fingerprinting & `StatusCollector` (`internal/prompts`, `internal/cli`):** Verify `prompts.Resolve` with `RepoRoot == ""` fingerprints user-assets + user overlay + `~` custom skill and ignores CWD; verify `StatusCollector` produces `DrainView` JSON instances and deduplicated anomalies; verify `supervisor run` outside repo scope discovers `~/.lotan/repos.json` repos and Hub clients with per-repo layered configs.
6. **Production Flow Adapters & Custom Command Hook (`internal/supervisorflows`, `internal/cli`):** Behavioral tests with fake `process.Runner` / `httptest.Server` / temp git repos verifying `CloseoutFlow`, `UnblockFlow` (local mux + remote `PaneDigest`), `DeployFlow` (`blast_radius.py` + `ApprovalStore`), `AlertsFlow` (OIDC + `AlertBeads`), `RenovateFlow` (`FixBeads` + multi-repo), `SelfReleaseFlow` (`election.Probe` conductors + `ApprovalStore`), and `CustomPluginFlow` (exit 0 quiet vs non-zero wake + secret scrubbing).
7. **Startup Invariant & Contract Test (`internal/supervisorrun`, `internal/cli`):** `TestAllBuiltinSupervisorPluginsHaveProductionBackings`, fail-fast exit `2` on missing custom skill file / missing Vault address / unwired adapter, and non-fatal startup when Vault/Hub are unreachable.
