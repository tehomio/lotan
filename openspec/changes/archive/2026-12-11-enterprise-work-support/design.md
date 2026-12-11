# Design: Enterprise Work Support (`enterprise-work-support`)

## 1. Architectural Routes & Trade-offs

We evaluated genuine architectural alternatives across the four highest-blast-radius design forks:

### Fork A: Zero-Commit Stealth Mode Asset & Tracker Placement

| Dimension | Route A1: `.git/info/exclude` In-Repo Shadow Files | Route A2 (Recommended): Externalized Home Tree (`~/.shachar/repos/<key>/`) + `AssetRoots` | Route A3: Ephemeral Materialization per Worktree Only |
|---|---|---|---|
| **Repo cleanliness** | Leaves untracked `.shachar/`, `.agents/`, `.beads/`, `.pi/` inside company checkout (risk of IDE/build-tool scans, `git clean -fdx` wipeout, compliance alerts) | Zero files inside company checkout; company `git status` and filesystem stay untouched | Clean checkout, but primary checkout CLI commands (`status`, `drain`, `verify`) lack stable tracker/rendered state |
| **`bd` compatibility** | Uses standard `.beads/` in repo | Externalizes `.beads/` to `~/.shachar/repos/<key>/tracker/.beads/` driven via `bd -C <trackerDir>` and `BEADS_DIR` (verified empirically) | Breaks cross-worktree `bd` state sharing |
| **Team-committed parity** | Always diverges via `.git/info/exclude` | `[repo] mode = "auto"` uses `<repoRoot>` when `.shachar/` exists and externalizes otherwise; identical Go code paths via `internal/assetroots` | Duplicates committed vs. ephemeral loaders |

**Recommendation:** **Route A2.** Externalizing under the existing SHA-256 `git-common-dir` namespace (`internal/config/layout.go:118-137`) keeps company checkouts 100% clean, survives `git clean -fdx`, shares one Dolt `bd` database across all worktrees, and requires zero changes for committed repos. *When Route A1 would be preferable:* if a future harness strictly refused `--skill`/`--add-dir` paths outside `cwd` (none of Pi, Claude Code, or Codex have that restriction).

### Fork B: `shachar-server` Browser + WebSocket + gRPC Authentication

| Dimension | Route B1: Token in Query String (`?token=...`) | Route B2 (Recommended): `Authorization: Bearer` (CLI/gRPC) + `HttpOnly; SameSite=Strict` Session Cookie (Browser/SSE/WS) + Strict `Origin` Guard | Route B3: Mutual TLS (mTLS) |
|---|---|---|---|
| **Secret hygiene** | Leaks token into browser history, proxy access logs, and `Referer` headers | Token exchanged once via `POST /api/v1/auth/session` (or `#token=` fragment stripped client-side); never appears in URLs or logs | Strongest transport auth, but high setup friction on solo workstations |
| **WebSocket + SSE** | Works, but leaks credentials | Browser sends `HttpOnly; SameSite=Strict` cookie automatically on `fetch()`, `EventSource`, and `WebSocket`; `Origin` guard runs before `OpenTerminal` | Browser client-cert UX is hostile on macOS/Linux |
| **Homelab migration** | Breaking | `--insecure-no-auth` opt-in preserves zero-auth trusted-LAN homelab deployments verbatim | Requires issuing CA/certs on homelab |

**Recommendation:** **Route B2.** Combines zero-config workstation ergonomics (auto-generated `0600` `~/.shachar/server.token`) with browser-safe cookie auth, constant-time gRPC/HTTP bearer verification, and pre-upgrade WebSocket `Origin` enforcement. *When Route B3 would be preferable:* multi-tenant hosted hubs spanning untrusted networks (explicitly out of scope).

### Fork C: 3-Layer Overlays with `append` / `override`

| Dimension | Route C1: Runtime Prompt Concatenation in Worker | Route C2 (Recommended): Render-Time Composition in `internal/overlay` + `internal/adapters` | Route C3: Git Patch / Diff Overlays |
|---|---|---|---|
| **Multi-harness support** | Only works if every harness supports multiple system-prompt flags | Composes once into rendered Pi/Claude/Codex/Agy adapters; all harnesses see identical resolved prompts | Brittle across core Shachar upgrades |
| **Static verification** | Cannot audit/lint composed personas or enforce `excludeTools` before spawn | `shachar verify` and `adapters.RenderRepo` validate targets, `OrchestratorFloor`, and read-only persona tool exclusions offline | Requires applying patches to lint |

**Recommendation:** **Route C2.** Render-time composition keeps `add` as the safe default (preserving `Shadowing` refusals), enforces `MissingTarget` on orphan `append`/`override`, and statically prevents committed repo overlays from stripping `excludeTools` on read-only review seats. *When Route C1 would be preferable:* per-run dynamic prompt fragments that vary per bead (which belong in `lifecycle.toml` `[hooks]`, not overlays).

### Fork D: Forge Abstraction & Automated PR Review-Comment Loop

| Dimension | Route D1: Extend `internal/github` Directly | Route D2 (Recommended): Forge-Neutral `internal/forge` + Thin GitHub/GHES Adapter + Bounded Scheduler Phase 5.2 | Route D3: Webhook Daemon Listening for Forge Events |
|---|---|---|---|
| **Extensibility** | Couples `scheduler` to `gh` JSON shapes and GitHub terminology | `internal/forge.Forge` isolates GitHub/GHES now and prepares GitLab/Bitbucket without touching `scheduler`; wraps existing `github.Client` for zero test churn | Requires inbound firewall/tunnel on corporate laptops (impossible behind VPN) |
| **Prompt-injection safety** | Ad-hoc comment strings | Delimited, sanitized, size-capped `<untrusted-pr-review-feedback>` artifact in `<runDir>/review-feedback-<round>.json`; bounded `max_rounds` prevents infinite loops | Same, plus inbound DoS surface |

**Recommendation:** **Route D2.** Polling through `internal/forge` works behind corporate VPNs/proxies without inbound ports and cleanly separates forge mechanics from review-loop policy (`auto` | `ask` | `manual`). *When Route D3 would be preferable:* server-hosted CI runners with public webhook receivers.

---

## 2. Trust-Boundary Model (Load-Bearing Security Invariant)

A committed repository file (`.agents/scheduler.toml`, `.agents/tiers.toml`, `.agents/lifecycle.toml`, `.agents/overlay/*`) MUST NEVER weaken workstation security, redirect credentials/endpoints, or bypass local spend/isolation controls.

| Control Surface | Built-in Default | `~/.shachar/config.toml` (`layerUserGlobal`) | Committed `.agents/scheduler.toml` (`layerPolicy`) | Per-Repo Home-Local (`layerHome`) / Env / `--config` |
|---|---|---|---|---|
| `[server]` (`enabled`, `auto_start`, `address`, `token_file`) | `enabled=false`, `auto_start=false`, `127.0.0.1:7420` | Allowed | **REFUSED** | Allowed |
| `[update]` (`channel`, `auto_update`) | `stable`, `auto_update=false` | Allowed | **REFUSED** | Allowed |
| `[telemetry]` routing / credentials / protocol / local cap | Unset | Allowed | **REFUSED** (existing `internal/config/telemetry.go:654`) | Allowed |
| `[telemetry] enabled` | `true` | Allowed | **Monotonic:** committed `false` disables; committed `true` **NEVER** overrides user-global `false` | Allowed (explicit per-repo opt-in/out) |
| `[worker] harness`, `command`, `research_command` | `pi`, empty | Allowed | **REFUSED** (`load.go:281`, extended) | Allowed |
| `[worker.env_policy]` (`mode`, `allow`, `deny`) | `mode="scrub"` | Allowed | **REFUSED** | Allowed |
| `[worker.sandbox]` (`backend`, `network`, `extra_*`, `command`) | `backend="none"` | Allowed | **REFUSED** | Allowed |
| `[usage.api_budget]` (USD/token caps, 429 backoff) | `0` (disabled) | Allowed | **REFUSED** | Allowed |
| `[notifications]` (desktop, webhook URL/env, command) | Off | Allowed | **REFUSED** | Allowed |
| `[tracker.external]` (`fetch_command`, `sync_command`) | `adapter="none"` | Allowed | **REFUSED** | Allowed |
| `tiers.toml` `[providers.*]` (`base_url`, `api_key_env`, `auth_env`, `headers`) | Built-in | Allowed (`~/.shachar/tiers.toml`) | **REFUSED** in `.agents/tiers.toml` | Allowed (`~/.shachar/repos/<key>/tiers.toml`) |
| `overlay.toml` `exclude_tools` on core read-only review personas | Read-only enforced | Allowed (cannot weaken) | **REFUSED** if removing `edit`/`write` exclusion | Allowed (cannot weaken core read-only seats) |
| `lifecycle.toml` `[hooks]` `kind = "command"` | Empty | Allowed | Allowed (executes ONLY inside worker sandboxed worktree, never inside scheduler daemon) | Allowed |
| `[git]`, `[forge]`, `[repo] mode` | Safe defaults | Allowed | Allowed (except `[forge] token_env` refused in committed) | Allowed |

---

## 3. Load-Bearing Assumptions

1. **Externalized `bd` discovery (empirically verified):** When `~/.shachar/repos/<repo-key>/tracker/.beads/` holds a real local Dolt database (not a worktree `redirect` file), both `bd -C <trackerDir>` and `BEADS_DIR=<trackerDir>/.beads` (from any directory without a local `.beads/`) resolve directly to that database. Verified against installed `bd` (`bd where`).
2. **Zero new Go dependencies:** All three waves compile using existing `go.mod` modules (`stdlib`, `golang.org/x/sys/unix`, `golang.org/x/net/websocket`, `google.golang.org/grpc`, `github.com/BurntSushi/toml`, `github.com/spf13/pflag`).
3. **Darwin `getpriority(2)` vs. Linux raw syscall:** On Linux (`internal/limits/seams_linux.go:94-120`), `syscall.Getpriority` returns `20 - nice`; on Darwin (`internal/limits/seams_darwin.go`), `unix.Getpriority` returns the signed nice value directly (`-20..20`). Converting Darwin with `20 - raw` would invert priority; `seams_darwin_test.go` pins Darwin's direct convention.
4. **Lotan Pi extension honors `OTEL_SDK_DISABLED=true` first:** `.shachar/harness/lotan/src/telemetry-config.ts:25` returns `undefined` immediately when `OTEL_SDK_DISABLED=true` is in the environment, allowing per-repo Go enforcement to silence Lotan in worker panes without mutating global `~/.config/shachar/otlp.env`.
5. **macOS `sandbox-exec` availability:** Apple marks `sandbox-exec` deprecated but continues shipping `/usr/bin/sandbox-exec` on macOS Sequoia/Tahoe; placing it behind `internal/sandbox.Wrapper` isolates any future macOS Seatbelt replacement (`container` CLI / Apple Virtualization) to one adapter file.

---

## 4. Component Specifications by Wave

### Wave 1: Security, Privacy, Global Config, Lifecycle & Functional Debranding

#### 4.1 Global User Config Layer & Enterprise Config Schemas (`internal/config/`)
- **Layer order (`internal/config/load.go:75-114`, `layout.go:426-446`):**
  Add `layerUserGlobal` (`filepath.Join(l.HomeDir, fspath.AppDirName, homeConfigName)`, i.e. `~/.shachar/config.toml`) directly BEFORE `layerPolicy`:
  `DefaultConfig` → `layerUserGlobal` → `layerPolicy` → `layerHome` → `layerEnv` → `layerExplicit`.
  - `openUserGlobalLayer(layout)` uses `fspath.OpenPrivateRegular` (0600, regular, single-link, owner-owned, no symlinks — identical trust rule to `openHomeLayer` at `internal/config/layout.go:486-495`; missing = ok, unsafe = config refusal).
  - `isCommittedLayer` (`load.go:387`) returns `false` for `layerUserGlobal` and `layerHome`.
  - `decodeLayer` recognizes `[server]` as a known section on `Config` (refused in `layerPolicy`), retiring the separate `LoadServer` partial parse while keeping `config.LoadServer(home)` delegating to the shared decoder for callers without a repo root.
  - Monotonic `[telemetry] enabled`: track `userGlobalTelemetryDisabled bool`; if `true` and `layerPolicy` sets `telemetry.enabled = true`, keep `cfg.Telemetry.Enabled = false` unless a subsequent local layer (`layerHome`/`layerEnv`/`layerExplicit`) sets it `true`.
  - `ResolveTelemetryPolicy(repoRoot, explicit string) (enabled bool, repoOTLPPath string, err error)` in `internal/config/telemetry.go` performs the lightweight layer walk (`layerUserGlobal → layerPolicy → layerHome → layerEnv → layerExplicit`) honoring monotonic disable and returning `filepath.Join(layout.RepoDir, "otlp.env")` when that private file exists.
  - JSON non-null invariant: all new slices and maps rendered by `cmd/shachar/config_cmd.go` MUST be initialized non-nil (`[]string{}` / `map[string]string{}`) so `cmd/shachar/main_test.go:275-294` (`TestRunConfigEmptyCollectionsAreNotNull`) never emits `null`. Update `internal/config/layout_test.go` (`TestHomeConfigResolvedLayerPathsNameTheFilesLoadReads`), `cmd/shachar/testdata/golden/TestConfigGolden/*.golden`, and `cmd/shachar/supervisor_cmd_test.go:19` (`0o755` → `0o700` for `~/.shachar`) in T1.
- **New/updated config structs (`internal/config/server.go`, `update.go`, `usage.go`, `enterprise.go`):**
  - `Server` (`server.go:25-33`): `Enabled bool` (default `false`), `AutoStart bool` (default `false`), `Address string` (default `"127.0.0.1:7420"`), `TokenFile string` (default `"~/.shachar/server.token"`).
  - `Update` (`update.go:11-26`): add `AutoUpdate bool` (`toml:"auto_update"`, default `false`, local-only). `cmd/shachar/release_watch.go:24-45` gates `update.NewReleaseWatch` on `cfg.Update.AutoUpdate` instead of coupling to `[reload] enabled`.
  - `EnvPolicy` (`[worker.env_policy]`, local-only): `Mode string` (`"scrub"` default | `"inherit"`), `Allow StringList`, `Deny StringList`.
  - `Sandbox` (`[worker.sandbox]`, local-only): `Backend string` (`"none"` default | `"auto"` | `"sandbox-exec"` | `"bwrap"` | `"command"`), `Network string` (`"full"` default | `"none"` | `"proxy-only"`), `ExtraROPaths StringList`, `ExtraRWPaths StringList`, `Command StringList`.
  - `APIBudget` (`[usage.api_budget]`, local-only): `MaxUSDPerRun float64`, `MaxUSDPerDay float64`, `MaxTokensPerRun int64`, `MaxTokensPerDay int64`, `WarnRatio float64` (default `0.80`), `BackoffBaseSeconds float64` (default `30`), `BackoffMaxSeconds float64` (default `600`).
  - `RepoConfig` (`[repo]`): `Mode string` (`"auto"` default | `"stealth"` | `"committed"`).
  - `GitPolicy` (`[git]`): `MergeStrategy string` (`"squash"` default | `"merge"` | `"rebase"`), `CommitSigning string` (`"auto"` default | `"off"` | `"human-handoff"`), `Signoff bool`, `CoAuthoredBy string` (`"omit"` default | `"include"` | custom trailer), `PRTitleTemplate string`.
  - `Worktree` (`types.go:428-472`): add `EpicBranchTemplate string` (`toml:"epic_branch_template"`, default `"epic/{id}"`).
  - `ForgeConfig` (`[forge]`): `Type string` (`"github"` default), `Host string` (optional GHES hostname), `TokenEnv string` (`toml:"token_env"`, local-only env var name overriding `GH_TOKEN`/`GH_ENTERPRISE_TOKEN`, refused in `layerPolicy`), `ReviewLoop ReviewLoopConfig` (`Mode string` `"auto"` default | `"ask"` | `"manual"`, `MaxRounds int` default `3`, `IgnoreAuthors StringList`, `RequireReviewerAllowlist StringList`).
  - `TrackerExternal` (`[tracker.external]`, local-only): `Adapter string` (`"none"` | `"github"` | `"command"`), `FetchCommand StringList`, `SyncCommand StringList`.
  - `Notifications` (`[notifications]`, local-only): `Events StringList` (default `["ask", "pr_ready", "parked", "budget_warn", "budget_exceeded"]`), `Desktop bool`, `WebhookURL string`, `WebhookURLEnv string`, `WebhookFormat string` (`"slack"` | `"teams"` | `"json"`), `Command StringList`.
  - `Worker.Harness` (`load.go:329-338`): accept `"pi"`, `"claude"`, `"codex"`, `"generic"` (retaining `"agy"` ignored-with-warning compatibility).

#### 4.2 Universal Proxy/CA (`internal/netutil`) & Per-Repo Runtime Telemetry (`internal/telemetry/`, `cmd/shachar/main.go`, Lotan)
- **`internal/netutil/http.go`:**
  - `NewHTTPTransport(extraCAFiles ...string) (*http.Transport, error)`: clones `http.DefaultTransport` with `Proxy: http.ProxyFromEnvironment`, `TLSClientConfig` built from `x509.SystemCertPool()` appended with PEM certs from `SHACHAR_CA_BUNDLE`, `SSL_CERT_FILE`, `REQUESTS_CA_BUNDLE`, and any explicit `extraCAFiles` (never setting `InsecureSkipVerify`).
  - `NewHTTPClient(timeout time.Duration, noRedirect bool) *http.Client`.
  - Replace `Proxy: nil` in `internal/usage/provider.go:107` (updating `internal/usage/provider_test.go:1299-1303`), wire `netutil` into `internal/telemetry/otlphttp.go:26-43` and `internal/telemetry/otlpgrpc.go:36-54` in T2, `cmd/shachar/supervisor_cmd.go:97` in T3 (which depends on T2), and `internal/notify` in Wave 3 T14.
- **Per-repo telemetry enforcement:**
  - `config.ResolveTelemetryPolicy(repoRoot, explicit string)` (implemented in T1 `internal/config/telemetry.go`) resolves monotonic `enabled` and per-repo `otlp.env` path.
  - `telemetry.Options` (`internal/telemetry/providers.go:53-57`): add `Disabled bool` and `OTLPFileOverride string`.
  - In `telemetry.Install` (`internal/telemetry/install.go:197-241`): if `opts.Disabled`, return `disable(), nil` immediately without reading `~/.config/shachar/otlp.env` or opening any socket. If `opts.OTLPFileOverride != ""`, read that path (under the same `ReadOTLPFile` owner/0600/no-symlink checks) instead of singleton `OTLPFilePath`.
  - In `cmd/shachar/main.go:224-239`: resolve repo telemetry policy before calling `telemetry.Install` (failing closed to disabled if `[telemetry] enabled = false` is detected; never fatal on unrelated config errors).
  - Keep existing `telemetry.WorkerEnv` signature backwards-compatible in T2 while adding an additive helper `telemetry.WorkerPolicyEnv(enabled bool, repoOTLPPath string, base map[string]string) map[string]string`. In T4 (`cmd/shachar/worker_cmd.go` + `internal/worker/worker.go`, depending on T1, T2), wire worker-side telemetry enforcement: when `!cfg.Telemetry.Enabled`, inject `OTEL_SDK_DISABLED=true` and strip `TRACEPARENT` and `OTEL_EXPORTER_OTLP_*` from worker child env; when per-repo `otlp.env` exists and telemetry is enabled, export `SHACHAR_OTLP_CONFIG_FILE=<repoOTLPPath>`.
  - In `.shachar/harness/lotan/src/otlpfile.ts` & `telemetry-config.ts`: honor `SHACHAR_OTLP_CONFIG_FILE` (validated with identical symlink/owner/0600 checks) before falling back to `~/.config/shachar/otlp.env`.

#### 4.3 `shachar-server` Hardening & Auth (`internal/hubserver/`, `internal/hubclient/`, `cmd/shachar-server/`, `internal/hubui/`)
- **Token lifecycle (`internal/hubserver/auth.go`):**
  - `LoadOrCreateToken(path string) (string, error)`: resolves default `~/.shachar/server.token`. If missing, creates `~/.shachar` (`0700`) and atomically writes 32 `crypto/rand` bytes as 64 lowercase hex chars (`0600`). If present, validates via `fspath.OpenPrivateRegular` (refuses symlink, group/other bits, wrong UID, or `< 32` chars).
- **CLI & defaults (`cmd/shachar-server/main.go:39,121-162`, `internal/hubserver/http.go:43-118`):**
  - `defaultListen = "127.0.0.1:7420"` (env `SHACHAR_SERVER_LISTEN`).
  - New flags: `--token-file` (env `SHACHAR_SERVER_TOKEN_FILE`), `--insecure-no-auth` (`bool`, default `false`), `--allowed-origins` (`[]string`).
  - `hubserver.Options`: add `AuthToken string`, `AllowUnauthenticated bool`, and `AllowedOrigins []string`. `hubserver.New` enforces auth by default whenever `!opts.AllowUnauthenticated` (failing closed with `401`/`codes.Unauthenticated` if `AuthToken == ""`); `cmd/shachar-server` requires a non-empty `AuthToken` unless `--insecure-no-auth` is passed (which sets `AllowUnauthenticated: true` and logs an explicit startup warning). Existing unit suites (`internal/hubserver/server_test.go`, `bench_test.go`) pass `AllowUnauthenticated: true` on non-auth relay fixtures while `auth_test.go` verifies default fail-closed auth and `--insecure-no-auth`.
- **Enforcement (`internal/hubserver/http.go:113-135`, `attach.go:64-97`):**
  - **gRPC:** Unary + Stream server interceptors require `authorization: bearer <token>` metadata matched via `subtle.ConstantTimeCompare` (returns `codes.Unauthenticated` otherwise).
  - **HTTP API (`/api/v1/*` except `/api/v1/auth/session` and `/healthz`):** Require either `Authorization: Bearer <token>` OR valid `shachar_session` cookie (constant-time token/HMAC verification, `HttpOnly; SameSite=Strict; Path=/`, setting `Secure` when `r.TLS != nil` so plain loopback HTTP works in browsers while TLS deployments automatically send `Secure`). `POST /api/v1/auth/session` validates `{"token":"..."}` and sets the cookie; `DELETE /api/v1/auth/session` clears it.
  - **WebSocket `Origin` guard (`attach.go:64-97`):** Runs BEFORE `OpenTerminal` AND as `websocket.Server{Handshake: s.checkWSOrigin}`:
    - Always requires a valid `Origin` header (even with `--insecure-no-auth`, unless explicitly matched in `--allowed-origins`): `Origin` scheme must be `http` or `https` and `origin.Host` must equal `r.Host` (case-insensitive) or appear in `AllowedOrigins`. Rejects missing/mismatched `Origin` with `403`.
    - Also enforces HTTP/cookie auth before `OpenTerminal`.
- **Client & UI wiring:**
  - `cmd/shachar/hub_client.go:30-59`: if `!server.Enabled`, return no-op immediately (`startHubClient` never dials or spawns). Only wire `OnUnreachable: starter.AutoStart` when `server.AutoStart` is `true`! Load token from `server.TokenFile` and pass `hubclient.Options.Token`.
  - `internal/hubclient/client.go:86-97`: attach gRPC `PerRPCCredentials` sending `authorization: bearer <token>`; pass `grpc.WithNoProxy()` when `config.IsLoopbackAddress(o.Address)`.
  - `cmd/shachar/supervisor_cmd.go`: read `server.Enabled` (no-op exit 0 if disabled), build HTTP client via `internal/netutil.NewHTTPClient`, and attach `Authorization: Bearer <token>` header.
  - `internal/hubui/web/`: on HTTP `401` from `/api/v1/hub`, render `<AuthGate>` prompting for `~/.shachar/server.token` (or automatically consuming `#token=...` URL fragment and clearing it via `history.replaceState`), calling `POST /api/v1/auth/session`.

#### 4.4 Worker Environment Scrubbing (`internal/worker/env_scrub.go`, `worker.go`)
- Replace unconditional `os.Environ()` inheritance in `internal/worker/worker.go:178-190` with `ScrubEnv(environ []string, policy config.EnvPolicy) map[string]string`:
  - `mode == "inherit"`: preserves full `os.Environ()` minus any explicit `policy.Deny` matches (backwards-compatible homelab opt-in).
  - `mode == "scrub"` (default):
    1. Retain ONLY keys matching the safe baseline allowlist (`PATH`, `HOME`, `USER`, `LOGNAME`, `SHELL`, `TERM`, `COLORTERM`, `TMPDIR`, `LANG`, `LC_*`, `TZ`, `XDG_*`, `EDITOR`, `VISUAL`, `HTTP_PROXY`, `HTTPS_PROXY`, `NO_PROXY`, `http_proxy`, `https_proxy`, `no_proxy`, `SSL_CERT_FILE`, `SSL_CERT_DIR`, `NODE_EXTRA_CA_CERTS`, `REQUESTS_CA_BUNDLE`, `CURL_CA_BUNDLE`, `SHACHAR_CA_BUNDLE`, `GOPATH`, `GOMODCACHE`, `GOCACHE`, `GOROOT`, `CARGO_HOME`, `RUSTUP_HOME`, `MISE_*`, `NVM_DIR`, `PYENV_ROOT`, `VIRTUAL_ENV`, `PI_CODING_AGENT_DIR`, `GIT_CONFIG_GLOBAL`, `GIT_AUTHOR_*`, `GIT_COMMITTER_*`) PLUS user-configured `policy.Allow` patterns (exact name or `PREFIX*`).
    2. Strip any key matching `policy.Deny` (deny always overrides allow).
    3. Built-in sensitive prefixes (`AWS_*`, `VAULT_*`, `SSH_AUTH_SOCK`, `SSH_AGENT_PID`, `KUBECONFIG`, `AZURE_*`, `GOOGLE_APPLICATION_CREDENTIALS`, `GCP_*`, `NPM_TOKEN`, `PYPI_TOKEN`, `DOCKER_AUTH_CONFIG`) are NEVER in the baseline allowlist — they reach a worker ONLY if explicitly named in `policy.Allow` (and not in `policy.Deny`) or explicitly injected by `[worker.env]` / active `[providers.*]`.
  - After scrubbing, layer `TEVEL_SCHEDULER_*`, `SHACHAR_GIT_*` (`MERGE_STRATEGY`, `COMMIT_SIGNING`, `SIGNOFF`, `CO_AUTHORED_BY`), `SHACHAR_EXTERNAL_REF`, `[worker.env]` (`ExtraEnv`), telemetry env (`OTEL_SDK_DISABLED=true` when repo telemetry off), and finally immutable `TEVEL_SCHEDULER_SPAWN`, `TEVEL_SCHEDULER_USAGE_FILE`, `SHACHAR_SPAWN_BUDGET_SECONDS`, `SHACHAR_PR_BASE_BRANCH`.

#### 4.5 Extended `lifecycle.toml` (Review Policy + Declarative Hooks) & Scheduler Wiring
- **Schema extensions (`.shachar/schemas/lifecycle.schema.yaml`, `.shachar/adapters/lifecycle.toml`, `internal/lifecycleconfig/`):**
  ```toml
  [review]
  stance = "pragmatic"           # "pragmatic" (default) | "enterprise" | "regulated"
  rounds = 1                     # 1..5 (default 1)
  extra_personas = []            # persona names matching ^[a-z0-9][a-z0-9-]*$

  # Optional arrays of hook tables at: pre_intake, pre_review, pre_pr, pre_merge
  [[hooks.pre_intake]]
  kind = "ask"                   # "command" | "skill" | "persona" | "ask"
  prompt = "Create or link external ticket (enter PROJ-123 or 'skip')"
  options = ["skip"]
  required = true                # default true
  exempt_from_fork_limit = true  # default true for kind="ask"
  # For kind="command": command = "...", timeout_seconds = 300
  # For kind="skill":   skill = "skill-name"
  # For kind="persona": persona = "persona-name", prompt = "..."
  ```
- **Multi-layer resolution (`internal/lifecycleconfig/resolve.go:78-140`):**
  - Add `ResolveLayered(opts ResolveOptions)` supporting layers in order: `Core` (`<coreRoot>/.shachar/adapters/lifecycle.toml`) → `Global` (`~/.shachar/lifecycle.toml`) → `Repo` (`<repoRoot>/.agents/lifecycle.toml`) → `HomeLocal` (`~/.shachar/repos/<key>/lifecycle.toml`) → `Label` (bead `gate:*` / `handoff:*`). Keep `Resolve(repoRoot, labels)` as a thin wrapper for backwards compatibility.
  - `hooks.<stage>` appends across layers (Global → Repo → HomeLocal) so repo hooks and personal hooks compose cleanly; `review.extra_personas` unions deduplicated; `review.stance` and `review.rounds` take highest-precedence layer.
- **Scheduler wiring (`internal/scheduler/grants.go`, `spawnpane.go:380-387`, `reap.go:71`):**
  - `GrantsSentenceFor(eff lifecycleconfig.Effective, gitCfg config.GitPolicy) string`:
    - When `eff.TerminalGate.Value == "merged-pr"` and `gitCfg.MergeStrategy == "squash"` (default): returns exact `config.GrantsSentence` byte-for-byte.
    - `ready-pr`: authorizes pushing, opening PR, driving required CI checks green, applying `ready_for_review` `reviewers`/`teams`/`labels`, marking PR ready, and explicitly FORBIDS merging the PR.
    - `draft-pr`: authorizes pushing and opening a draft PR only; FORBIDS marking ready or merging.
    - `commit`: authorizes pushing commits to the branch only; FORBIDS opening a PR or merging.
  - Gate-aware `reap.require_pr_merged` (`internal/scheduler/reap.go:71`, `spawn.go`, `internal/events/vocabulary.go`, `internal/model/runstate.go`, `fold.go`, `corpus_golden_test.go`):
    - Add `events.RunClaimedTerminalGateKey = "terminal_gate"` in `internal/events/vocabulary.go`, written by `internal/scheduler/spawn.go` onto `run.claimed`, and folded onto `RunState.TerminalGate` (`internal/model/runstate.go`, `fold.go`; filter zero-value legacy projection line in `internal/model/corpus_golden_test.go:83-91`, falling back to lifecycle resolution when absent on older journals).
    - `merged-pr`: require `run.Merged()`.
    - `ready-pr`: require `run.PR != nil && run.PR.Number != 0 && (run.Merged() || (run.PR.State == model.PrOpen && !run.PR.IsDraft && run.PR.CI != model.CiFailure))`.
    - `draft-pr`: require `run.PR != nil && run.PR.Number != 0`.
    - `commit`: no PR gate required.

#### 4.6 Posture-Aware Core Assets & Functional Debranding (`.shachar/`, `.beads/formulas/`)
- Remove `"on **Tevel** (\`infra/\`, \`cmd/shachar\`)"` and `"Tevel's"` across all 14 `.shachar/personas/*.md`.
- `.shachar/personas/review-senior-engineer.md:5-8`: remove `"solo homelab repo"`; branch blocking criteria on `lifecycle.review.stance`:
  - `pragmatic` (default): exact current high-signal blocking rules.
  - `enterprise`: adds blocking on missing authorization/input validation, backwards-incompatible public API/schema/migration breaks, swallowed errors, and missing observability on critical paths.
  - `regulated`: adds blocking on unredacted PII/secrets in logs/telemetry, missing audit trail on mutations, unpinned dependency/artifact integrity, and missing rollback procedure.
- `.shachar/skills/shachar-ci-status.md:17,31`: replace `repos/tehomio/tevel` with `repos/{owner}/{repo}`, replace hardcoded `main` with `${SHACHAR_PR_BASE_BRANCH:-main}`, and evaluate only `lifecycle.terminal_gate.ready_for_review.required_checks` when it is a named list (all checks when `"all"`).
- `.shachar/skills/shachar-supervisor.md:81-86`: gate Vault token renewal strictly on whether `[telemetry]` uses `vault_*` or a repo deploy adapter uses Vault; include `Authorization: Bearer` when calling authenticated `shachar-server`.
- `.shachar/scripts/blast_radius.py:19-23,50`: clear hardcoded homelab `_PATTERNS` (`infra/terraform/.../prod`, `firewall`, `dns.*prod`); read patterns from `lifecycle.security_trigger` + `.agents/blast-radius.toml` + `~/.shachar/repos/<key>/blast-radius.toml`; reword callout from `"prod/homelab paths"` to `"high-blast-radius paths"`.
- `.shachar/workflows/shachar-build.md`, `.shachar/skills/shachar-pull-request.md`, `.beads/formulas/shachar-build*.formula.toml`: execute `lifecycle.hooks.{pre_intake,pre_review,pre_pr,pre_merge}` (`kind = "ask"` hooks exempt from the single-fork heuristic), honor `lifecycle.review.{stance,rounds,extra_personas}`, apply `lifecycle.terminal_gate.ready_for_review.{reviewers,teams,labels}`, and honor `SHACHAR_GIT_*` (`merge_strategy`, `commit_signing`, `signoff`, `co_authored_by`) and `SHACHAR_EXTERNAL_REF`.

---

### Wave 2: Stealth Mode, 3-Layer Overlays, Multi-Harness & Enterprise LLM Backends, macOS + `tmux` + Headless

#### 4.7 3-Layer Overlays (`add` / `append` / `override`) & Enterprise `tiers.toml` (`internal/overlay/`, `internal/tiers/`, `internal/adapters/`)
- **Overlay layering (`internal/overlay/layers.go`, `manifest.go:20-35`):**
  - `LayerSpec{Name string, Root string, Trusted bool}` evaluated in order: `global` (`~/.shachar/overlay`, `Trusted: true`) → `repo` (`<repoRoot>/.agents/overlay`, `Trusted: false`) → `home-local` (`~/.shachar/repos/<key>/overlay`, `Trusted: true`).
  - Add `Mode string` (`toml:"mode"`, values `""`/`"add"` | `"append"` | `"override"`) on `overlay.Metadata`:
    - `add` (default): refuses collision with core or earlier layer (`Shadowing`).
    - `append`: valid for `skills`, `workflows`, `personas`; target MUST exist in core or an earlier layer (else `MissingTarget`). Multiple layers may append sequentially.
    - `override`: valid for `skills`, `workflows`, `personas`, `formulas`; target MUST exist in core or earlier layer (else `MissingTarget`).
    - `scripts`: restricted to `mode = "add"` (core scripts cannot be overridden).
  - Read-only protection in `internal/adapters/overlay.go`: derive the protected read-only review persona set dynamically from `adapter.toml` `[roles]` (`role == "review"`, e.g. `plan-architect`, `review-senior-engineer`, `sdet`, `test-verifier`, plus any future review role); when `mode` is `append` or `override` on any core `role == "review"` persona, an untrusted (committed repo) overlay MUST NOT remove `edit` or `write` from `excludeTools` (returns `overlayRefusal`).
  - **Render-time body composition (`internal/adapters/render.go`, `internal/adapters/overlay.go`):**
    - Committed-mode `mode = "add"` keeps pointer stubs byte-identical (`Read .shachar/...` or `Read .agents/overlay/...`).
    - For `mode = "append"` and `mode = "override"`, `internal/adapters` ALWAYS inlines the composed Markdown body directly into the rendered adapter instead of emitting a relative pointer stub:
      - `append`: core source body (from payload entry, frontmatter stripped) + `\n\n<!-- shachar-overlay-append: <layer>:<source> -->\n\n` + each layer's addendum body in `global → repo → home-local` order.
      - `override`: `<!-- shachar-overlay-override: <layer>:<source> -->\n\n` + replacement body from the winning layer.
      - Personas retain generated YAML frontmatter (`name`, `description`, `model`, `thinking`, `excludeTools`) and the `## Context brief` section ahead of the composed body.
- **Layered `tiers.toml` + Enterprise `[providers.*]` (`internal/tiers/providers.go`, `load.go:20-50`, `validate.go:47-120`, `internal/config/tiers.go`):**
  - Layer stack: core `<CoreRoot>/.shachar/adapters/tiers.toml` → global `~/.shachar/tiers.toml` (trusted) → committed `<RepoRoot>/.agents/tiers.toml` (untrusted) → per-repo home-local `~/.shachar/repos/<key>/tiers.toml` (trusted).
  - `tiers.LoadOptions{CoreRoot, GlobalDir, RepoRoot, RepoHomeDir string}` and `tiers.LoadLayered(opts)` keep `internal/tiers` a leaf package (importing neither `internal/config` nor `internal/assetroots`). Keep `tiers.Load(root)` as a thin backwards-compatible wrapper.
  - Update `internal/config/tiers.go` (`validateTierRefs`) in T7 to call `tiers.LoadLayered` with `GlobalDir` (`~/.shachar`) and `RepoHomeDir` (`~/.shachar/repos/<key>`) so `config.Load` accepts custom enterprise providers and tiers declared in user-global and home-local `tiers.toml`.
  - New `ProviderConfig` struct under `[providers.<name>]`:
    ```go
    type ProviderConfig struct {
        Backend    string            `toml:"backend"`     // anthropic|openai|google|bedrock|vertex|azure-openai|openai-compat|anthropic-compat
        BaseURL    string            `toml:"base_url"`    // local-only; https:// or loopback http://
        Region     string            `toml:"region"`      // AWS Bedrock / GCP Vertex region
        Project    string            `toml:"project"`     // GCP Vertex project ID
        Deployment string            `toml:"deployment"`  // Azure OpenAI deployment
        APIVersion string            `toml:"api_version"` // Azure OpenAI api-version
        APIKeyEnv  string            `toml:"api_key_env"` // local-only; env var name ^[A-Za-z_][A-Za-z0-9_]*$
        AuthEnv    []string          `toml:"auth_env"`    // local-only; extra auth env var names (e.g. ["AWS_PROFILE"])
        Headers    map[string]string `toml:"headers"`     // local-only; non-secret static headers
    }
    ```
  - Refuses `base_url`, `api_key_env`, `auth_env`, and `headers` in committed `.agents/tiers.toml` (same credential/endpoint redirection defense as `[telemetry]`).
  - `Ladder.ProviderConfig(name string) (ProviderConfig, bool)` feeds `HarnessAdapter.BuildLaunch` and `worker` env allowlisting.

#### 4.8 Stealth Solo-IC Mode (`internal/assetroots/`, `internal/install/stealth.go`, `internal/beads/`, `internal/activation/`, `cmd/shachar/`)
- **`internal/assetroots/roots.go`:**
  ```go
  type Roots struct {
      Stealth      bool
      RepoRoot     string // company checkout
      CoreRoot     string // repoRoot (committed) OR ~/.shachar/user-assets (stealth)
      GlobalDir    string // ~/.shachar
      RepoHomeDir  string // ~/.shachar/repos/<repo-key>
      RenderedRoot string // repoRoot (committed) OR ~/.shachar/repos/<repo-key>/rendered (stealth)
      TrackerDir   string // repoRoot (committed) OR ~/.shachar/repos/<repo-key>/tracker (stealth)
      OpenSpecRoot string // repoRoot/openspec (committed) OR ~/.shachar/repos/<repo-key>/openspec (stealth)
  }
  func Resolve(cfg config.Config, layout config.Layout) Roots
  ```
  - Mode resolution: `cfg.Repo.Mode == "committed"` → `Stealth = false`; `"stealth"` → `Stealth = true`; `"auto"` → `Stealth = !dirExists(filepath.Join(repoRoot, ".shachar"))`.
- **Zero-commit onboarding (`shachar init --stealth`):**
  1. Reconciles core payload into `~/.shachar/user-assets/` (and user harness dirs via `install.ScopeUser`).
  2. Creates `~/.shachar/repos/<key>/tracker/` (`0700`), runs `bd -C <trackerDir> init --non-interactive` if `.beads/` absent, copies core + overlay formulas into `<trackerDir>/.beads/formulas/`.
  3. Writes `[repo]\nmode = "stealth"\n[tracker]\nshape = "local"\n` into `~/.shachar/repos/<key>/config.toml` (only if unset, preserving user edits, `0600`).
  4. Renders composed adapters (for configured harnesses) + activated `.pi/settings.json` into `~/.shachar/repos/<key>/rendered/`.
  5. Touches **ZERO** files in `<repoRoot>` (never creates `.shachar/`, `.agents/`, `.beads/`, `.pi/`, `openspec/`, or edits `.gitignore`).
- **Runtime consumers:**
  - `beads.NewCLIWithDir(runner, trackerDir)` sets `Cwd: trackerDir`; `worker` exports `BEADS_DIR=<trackerDir>/.beads`, `SHACHAR_TRACKER_DIR=<trackerDir>`, `SHACHAR_ASSETS_ROOT=<CoreRoot>`, `SHACHAR_RENDERED_ROOT=<RenderedRoot>`, `SHACHAR_OPENSPEC_ROOT=<OpenSpecRoot>`, `SHACHAR_STEALTH=1`.
  - **Stealth activation without `.pi/persona-profiles/` (`internal/activation/activate.go`, `internal/activation/render.go:234-256`):** `internal/payload/archive/archive.go:31-45` (`Roots`) does not bundle `.pi/persona-profiles/`. Add `activation.ActivateStealth(roots assetroots.Roots) (Result, error)` and allow `in.Profile == nil` in `activation.Render` by synthesizing `defaultProvider = ladder.DefaultProvider()` and `defaultModel = ladder.Persona("build-orchestrator").Bindings[defaultProvider].Model` (falling back to the first sorted persona's model on `defaultProvider`), writing `<RenderedRoot>/.pi/settings.json` atomically without touching `<repoRoot>`. (Note: `.pi/settings.same-family.json`, `mirror-settings`, and production `git update-index --skip-worktree` swaps are already retired per `internal/activation/activate_test.go:19` and `cmd/shachar/activate_cmd_test.go:72-85`; in stealth mode `internal/scheduler/panemodel.go:90-92` simply reads `<RenderedRoot>/.pi/settings.json` or falls back directly to `tiers.LoadLayered`.)
  - **Stealth adapter pointer resolution (`internal/adapters/render.go`, `internal/adapters/overlay.go`):** `.shachar/adapters/templates/{persona,skill,workflow}.md.tmpl` emit relative `Read .shachar/...` pointer stubs, which do not exist inside a clean stealth company checkout. Add `adapters.RenderStealth(roots assetroots.Roots, entries []archive.Entry)` (or `RenderOptions{CoreRoot, Stealth}`): unmodified core pointer stubs rewrite `.shachar/...` to absolute `filepath.Join(roots.CoreRoot, ".shachar", ...)` paths (and global/home-local `add` overlays point to their absolute files under `~/.shachar/...`), while `append`/`override` assets already carry inlined composed bodies.
  - **Stealth tier-ladder call sites (cycle-free):** `internal/assetroots` imports `internal/config` and `internal/tiers`, exposing `Roots.TierLoadOptions() tiers.LoadOptions`. To avoid an import cycle (`internal/config` imports `internal/tiers`), `internal/config/tiers.go` resolves stealth `CoreRoot` (`~/.shachar/user-assets` when `[repo] mode` resolves to stealth) directly from `config.Layout` without importing `internal/assetroots`. `cmd/shachar/verify_tiers.go:154` and `cmd/shachar/tiers_report.go:67` migrate from `tiers.Load(root)` to `tiers.LoadLayered(roots.TierLoadOptions())`.
  - `internal/prompts/prompts.go` & `internal/refresh/refresh.go`: resolve `.shachar/` and `.beads/formulas/` via `AssetRoots`; skip repo-git refresh pathspecs absent from the git tree in stealth mode.

#### 4.9 Pluggable `HarnessAdapter` & Multi-Harness Rendering (`internal/config/types.go`, `internal/harness/`, `internal/adapters/`, `internal/scheduler/`)
- **Cycle-free package import direction:**
  - `internal/config` MUST NOT import `internal/harness` (because `internal/harness` imports `internal/config`, `internal/tiers`, and `internal/assetroots`).
  - `internal/config/types.go:1185-1215` holds leaf harness-kind constants (`WorkerHarnessPi = "pi"`, `WorkerHarnessClaude = "claude"`, `WorkerHarnessCodex = "codex"`, `WorkerHarnessGeneric = "generic"`) and replaces `requirePiCommand` with `requireHarnessCommand(harness string, argv []string, binding string)` validating executable basename / literal abs path per harness (`generic` accepts any non-empty executable without `{`/`}` or `..`).
  - `internal/scheduler/research.go:56,93` routes `RequireResearchCommand()` and launch setup through the same harness-aware path so Research panes also work on `claude`, `codex`, and `generic`.
- **`internal/harness/adapter.go`:**
  ```go
  type HarnessKind string // "pi" | "claude" | "codex" | "generic"
  type Adapter interface {
      Kind() HarnessKind
      ValidateCommand(argv []string, binding string) error
      BuildLaunch(tmpl []string, lc LaunchContext) (argv []string, extraEnv map[string]string, err error)
      ParseUsage(runDir string) (map[string]any, error)
  }
  func For(kind string) (Adapter, error)
  ```
- **Implementations:**
  - `pi.go`: validates `pi` basename or literal abs path; preserves existing Pi argv/placeholder expansion; in stealth mode prepends `--skill <renderedRoot>/.agents/skills` (Pi has no `--settings` flag; model/effort come from the scheduler reading `<renderedRoot>/.pi/settings.json`); maps `ProviderConfig` env vars (`ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL`, `AWS_REGION`, etc.).
  - `claude.go`: validates `claude` basename or literal abs path; maps `ProviderConfig` (`bedrock` → `CLAUDE_CODE_USE_BEDROCK=1`, `AWS_REGION`, `ANTHROPIC_MODEL`; `vertex` → `CLAUDE_CODE_USE_VERTEX=1`, `CLOUD_ML_REGION`, `ANTHROPIC_VERTEX_PROJECT_ID`; `anthropic-compat` → `ANTHROPIC_BASE_URL`, `ANTHROPIC_AUTH_TOKEN`); in stealth mode passes `--add-dir <renderedRoot>/.claude`; parses Claude Code usage JSON / `worker-usage.json`.
  - `codex.go`: validates `codex` basename or literal abs path; maps `azure-openai` / `openai-compat` (`OPENAI_BASE_URL`, `OPENAI_API_KEY`); passes `-c model=<model> -c model_reasoning_effort=<effort>` when placeholders used; in stealth mode exposes `<renderedRoot>/.codex`; parses Codex usage output / `worker-usage.json`.
  - `generic.go`: accepts any non-empty literal executable or absolute path without `{`/`}` or `..`; expands full placeholder set (`{bead}`, `{title}`, `{worktree}`, `{run_dir}`, `{journal}`, `{repo}`, `{grants}`, `{base_branch}`, `{external_ref}`, `{model}`, `{effort}`, `{provider}`, `{persona}`, `{assets_root}`, `{rendered_root}`); reads optional `worker-usage.json`.
- **Multi-harness adapter rendering (`internal/adapters/claude.go`, `codex.go`):**
  - Renders Claude Code subagents (`.claude/agents/<persona>.md` with `name`, `description`, `disallowedTools`, `model`) and skills (`.claude/skills/<name>/SKILL.md`), and Codex skills/profiles (`.codex/skills/<name>/SKILL.md`) into `<RenderedRoot>` whenever `[worker] harness` (or `[targets.claude]` / `[targets.codex]`) enables them.
- **Scheduler pane-model decoupling (`internal/scheduler/panemodel.go:90-188`, `paneorchestrator.go:36-47`):**
  - When `harness == "pi"` and `.pi/settings.json` exists, keep existing Pi settings resolution.
  - Otherwise resolve `(Provider, Model, Effort, ProviderConfig)` directly from the merged `tiers.Ladder` (`tiers.LoadLayered(roots)`), still enforcing `OrchestratorFloor` against mechanical-tier bindings!

#### 4.10 macOS (`darwin/arm64`) Parity + `tmux` & Headless Backends (`internal/limits/`, `internal/pressure/`, `internal/tmux/`, `internal/headless/`, `internal/multiplexer/`)
- **Darwin limits (`internal/limits/seams_darwin.go`, `seams_other.go`):**
  - `//go:build darwin`: `setNice(increment int)` reads `unix.Getpriority(unix.PRIO_PROCESS, 0)` (direct signed nice, NO `20 - raw`), clamps `current + increment` to `[-20, 20]`, calls `unix.Setpriority(unix.PRIO_PROCESS, 0, target)`, and re-reads settled priority. `onlineCPUs`/`setAffinity` return `unsupported("cpu-affinity")` drop while leaving nice applied.
- **Darwin pressure (`internal/pressure/probe_darwin.go`, `probe_linux.go`, `probe_other.go`, `pressure_test.go`):**
  - `ParseDarwinVMStats(totalBytes uint64, pageSize uint64, freePages, inactivePages, purgeablePages uint64, pressureLevel int) *Snapshot`: computes `TotalMB`, `AvailableMB = (free + inactive + purgeable) * pageSize / (1024*1024)`, and maps `kern.memorystatus_vm_pressure_level` (`1`→`0.0`, `2`→`50.0`, `4`→`90.0`) onto `SomeAvg10`.
  - `probe_darwin.go` reads `hw.memsize`, `hw.pagesize`, `vm_stat` / `sysctl` VM counters, and `kern.memorystatus_vm_pressure_level` via `golang.org/x/sys/unix.SysctlUint64`/`SysctlUint32` (never failing the tick if a sysctl is unavailable). Update `internal/pressure/pressure_test.go` so `/proc` parser tests and host-specific `Probe` tests pass cleanly on both macOS and Linux.
- **`tmux` backend (`internal/tmux/tmux.go`, `internal/multiplexer/detect.go:14-113`, `internal/config/multiplexer_test.go`, `cmd/shachar/argv.go:33`):**
  - Add `BackendTmux = "tmux"`, `BackendHeadless = "headless"`, `EnvTmuxInside = "TMUX"`, `SourceEnvTmux = "env-tmux"`. Update `internal/config/multiplexer_test.go` (`TestMultiplexerValidation`) to accept `"tmux"`/`"headless"` and refuse an unknown backend such as `"screen"`, and update `cmd/shachar/argv.go:33` `--multiplexer` help text.
  - Auto-detect order: `HC_TERMINAL_ID` → `HERDR_ENV` → `ZELLIJ` → `TMUX` → default `zellij` (preserving existing `SourceDefault` tests).
  - `tmux.CLI` implements `multiplexer.Client` via `process.Runner`: `Layout{Grouped: false, WorkersPerTab: panesPerTab, TabsCloseWithLastWorker: true, TypesLaunchIntoShell: false}`, NUL-delimited `list-panes -a -F`, `new-window`/`split-window` exec'ing `argv` directly, `capture-pane -p` for `DumpScreen`, `send-keys -l` + `Enter` for `WriteChars`, `kill-pane` for `ClosePane`, `display-message -p '#{pid}'` for `ServerInstance`.
- **Headless subprocess backend (`internal/headless/headless.go`):**
  - Implements `multiplexer.Client` with zero terminal multiplexer dependency:
  - State persisted atomically in `<stateDir>/headless/panes.json` (`0600`), ring-buffered logs in `<stateDir>/headless/logs/<paneID>.log` (`0600`, capped at 1 MiB rolling), and per-pane FIFO/pipe or Unix socket `<stateDir>/headless/in/<paneID>.sock` for `WriteChars` delivery.
  - `NewPane` starts `argv` in its own session (`Setsid: true`) via a lightweight supervisor shim or direct `exec.Cmd` with stdout/stderr routed to the log file; `Snapshot` checks PID liveness (`unix.Kill(pid, 0)`) and removes dead panes; `DumpScreen` returns the tail 8 KiB of the log; `ClosePane` sends `SIGTERM` to `-pgid`/`pid`; `Inside()` returns `true` and `RequireInside()` returns `nil`.

---

### Wave 3: Forge & PR Review Loop, API Spend Caps, Tickets/Git Hygiene, OS Sandboxing & Notifications

#### 4.11 Pluggable `Forge` Interface & PR Review-Comment Feedback Loop (`internal/forge/`, `internal/scheduler/reviewloop.go`, `pulls.go`, `epicclose.go`)
- **`internal/forge/forge.go`:**
  ```go
  type CreatePROptions struct {
      Head, Base, Title, Body string
      Draft                   bool
      Reviewers, Teams, Labels []string
  }
  type ReviewComment struct {
      ID, Author, Body, Path, State string
      Line                          int
      CreatedAt                     time.Time
      Resolved                      bool
  }
  type Forge interface {
      Name() string
      PullRequestForBranch(branch string) *model.PullRequest
      Refresh(pr model.PullRequest, branch string, requiredChecks []string) model.PullRequest
      CreatePullRequest(opts CreatePROptions) (*model.PullRequest, error)
      MarkReady(number int64) error
      ApplyReviewMetadata(number int64, reviewers, teams, labels []string) error
      ListReviewFeedback(number int64, since time.Time) ([]ReviewComment, error)
      ReplyToReviewComment(number int64, commentID, body string) error
  }
  ```
- **GitHub / GHES adapter (`internal/forge/github.go`):**
  - Passes `GH_HOST=<cfg.Forge.Host>` in `process.Options.Env` when `cfg.Forge.Host != ""` (supporting GitHub Enterprise Server cleanly while keeping `internal/update/release.go:27` pinned to `github.com/tehomio/lotan`), and when local-only `cfg.Forge.TokenEnv != ""` reads that environment variable into `GH_TOKEN` / `GH_ENTERPRISE_TOKEN` for `gh` calls.
  - Filters Actions runs and commit statuses to `requiredChecks` when `lifecycle.terminal_gate.ready_for_review.required_checks` is a named list (empty/`"all"` preserves current all-checks pessimistic merge).
  - Applies `reviewers`/`teams`/`labels` via `gh pr edit` (non-fatal warning if a team/reviewer cannot be assigned).
  - Reads PR reviews & inline review comments via `gh api repos/{owner}/{repo}/pulls/<n>/comments` and `/reviews`.
- **Automated PR Review-Comment Loop (`internal/scheduler/reviewloop.go`, Phase 5.2 in `tick.go`, `internal/model/runstate.go`, `fold.go`, `corpus_golden_test.go`, `internal/events/vocabulary.go`):**
  - Add `ReviewFeedbackCursor string`, `ReviewLoopRounds int`, and `AwaitingReview bool` on `model.RunState` (`internal/model/runstate.go`, filtering their zero-value legacy lines in `internal/model/corpus_golden_test.go`), folded from `events.RunPRFeedbackSeen` (`"run.pr_feedback_seen"`) and `events.RunPRFeedbackDispatched` (`"run.pr_feedback_dispatched"`).
  - Runs after `refreshPullRequests` on open PRs of active runs (and `ready-pr` runs held in `awaiting_review` while `forge.review_loop.mode != "manual"`).
  - Filters feedback: ignores self-author, `ignore_authors`, resolved comments, and comments older than `run.ReviewFeedbackCursor`; if `require_reviewer_allowlist` is non-empty, acts only on comments from listed logins.
  - **Untrusted-input isolation:** Strips terminal/control bytes, truncates total payload to 8 KiB, wraps comment bodies inside `<untrusted-pr-review-feedback>` markers, and writes `<runDir>/review-feedback-<round>.json` (`0600`) — NEVER interpolates raw comment text onto shell/mux `argv`.
  - Mode dispatch:
    - `"manual"`: journals `run.pr_feedback_seen`; no dispatch.
    - `"ask"`: journals a `shachar ask` question (`options: ["address", "ignore"]`); dispatches only upon `"address"`.
    - `"auto"` (default): if `run.ReviewLoopRounds < cfg.Forge.ReviewLoop.MaxRounds`, briefs the live pane (or revives a review-response pane on the existing worktree/branch) pointing at `<runDir>/review-feedback-<round>.json` and journals `run.pr_feedback_dispatched`. Once `max_rounds` is exceeded, parks the run with `needs-human` (`review-loop-exhausted`).
- **`epicclose.go:405-464`:** Uses `worktrees.EpicBranchName(&s.Config, id)` (honoring `[worktree] epic_branch_template`) and `s.Forge.CreatePullRequest(...)` (applying `ready_for_review` metadata when configured).

#### 4.12 User-Overridable Pricing & Active API Spend Guardrails (`internal/pricing/`, `internal/budget/`, `internal/scheduler/budgetphase.go`)
- **`internal/pricing/price.go`:** Add `LoadPricesWithOverrides(paths ...string) (PriceTable, error)` merging `~/.shachar/prices.toml` and `~/.shachar/repos/<key>/prices.toml` over embedded `prices.toml` by `(Provider, Model)` key (supporting Bedrock/Vertex/Azure/enterprise model IDs).
- **`internal/budget/tracker.go` & `backoff.go`:**
  - Active ONLY when `cfg.Usage.APIMode()` is `true` and at least one cap (`max_usd_per_run`, `max_usd_per_day`, `max_tokens_per_run`, `max_tokens_per_day`) is `> 0`.
  - Folds `worker.usage` events from active runs + UTC-today archived runs (plus live `worker-usage.json` if present) through `PriceTable.Cost(...)` into `RunSpend{USD, USDKnown, TotalTokens}` and `DailySpend{USD, TotalTokens}`.
  - When a model is unpriced (`!USDKnown`), USD caps emit a one-time warning and token caps still enforce fail-safe ceilings.
  - **Enforcement (`internal/scheduler/budgetphase.go`, wired into `tick.go` and `spawn.go`, `internal/events/vocabulary.go`, `internal/model/runstate.go`, `fold.go`, `corpus_golden_test.go`):**
    - Admission brake in `spawn.go`: holds all spawns when `DailySpend` meets/exceeds `max_usd_per_day` or `max_tokens_per_day`.
    - Mid-run brake in `budgetphase.go`: emits `events.BudgetWarn` (`"budget.warn"`, folded onto `RunState.BudgetWarned bool` so it fires once per run across restarts) + notification at `warn_ratio`; terminates pane and parks with `needs-human` (`api-budget-exceeded`) + `events.BudgetExceeded` (`"budget.exceeded"`, `deliberateNoOps`) + notification when `RunSpend` exceeds per-run cap or `DailySpend` exceeds daily cap.
  - **HTTP 429 exponential backoff (`internal/budget/backoff.go`):** Tracks consecutive `rate_limited` worker exits per provider in `<stateDir>/budget/api-backoff.json` (deliberately outside `<stateDir>/usage/`, keeping `<stateDir>/usage/` absent in API mode so `TestAPIModeLoopWritesNoUsageDirectory` stays green); computes `min(backoff_base * 2^(n-1), backoff_max)` with jitter, journals `events.UsageAPIBackoff` (`"usage.api_backoff"`, `deliberateNoOps`), and holds spawns/revives on that provider until the backoff window clears, resetting on any clean completion.

#### 4.13 External Issue Trackers (`internal/trackerbridge/`, `cmd/shachar/import_cmd.go`) & Corporate Git/PR Hygiene (`internal/worktrees/`)
- **`internal/trackerbridge/`:**
  - `Ticket{Ref, Title, Description, Labels, Priority, URL}` JSON contract.
  - `GitHubImporter`: queries `gh issue view <N> --json ...` or `gh issue list --label/--search --json ...` (honoring `[forge] host`).
  - `CommandImporter`: invokes local-only `[tracker.external] fetch_command` with `{ref}` placeholder (validated argv, no shell expansion), parses `Ticket` JSON, and optionally runs `sync_command` on PR open / bead close.
  - Deduplicates against existing beads via `beads.Record.ExternalRef` (`internal/beads/beads.go:141`) before calling `bd create --external-ref <ref>` or `bd update`.
- **CLI (`cmd/shachar/import_cmd.go`):** `shachar import github [--issue N | --label L | --query Q] [--drain]` and `shachar import external <REF> [--drain]` (with `--json` output `shachar.import/v1`).
- **End-to-end `external_ref` & Git hygiene propagation (`internal/selection/selection.go`, `internal/events/vocabulary.go`, `internal/model/{runstate.go,fold.go,corpus_golden_test.go}`, `internal/worktrees/worktrees.go:245-277,422-482`, `internal/scheduler/{spawn.go,spawnpane.go}`, `cmd/shachar/worker_cmd.go`, `internal/worker/worker.go`):**
  - `selection.Candidate` carries `ExternalRef string` populated from `beads.Record.ExternalRef` in `selection.ParseBead`.
  - `scheduler/spawn.go` writes `events.RunClaimedExternalRefKey = "external_ref"` on `run.claimed` when non-empty and passes it to `worktrees.PathsForGeneration` (`{external_ref}` and `{external_slug}`, falling back to `{slug}` when empty).
  - `model.RunState.ExternalRef` folds from `run.claimed` (zero-value line filtered in `corpus_golden_test.go`).
  - `scheduler/spawnpane.go` expands `{external_ref}` in worker argv and passes `--external-ref <ref>` (`worker.FlagExternalRef`, omitted when empty so existing argv stays unchanged) to `shachar worker`.
  - `cmd/shachar/worker_cmd.go` accepts `--external-ref` and `internal/worker/worker.go` exports `SHACHAR_EXTERNAL_REF` (`worker.EnvExternalRef`, unset when empty) alongside `SHACHAR_GIT_MERGE_STRATEGY`, `SHACHAR_GIT_COMMIT_SIGNING`, `SHACHAR_GIT_SIGNOFF`, `SHACHAR_GIT_CO_AUTHORED_BY`.
  - Add `EpicBranchName(cfg *config.Config, epicID string) (string, error)` rendering `cfg.Worktree.EpicBranchTemplate` (default `"epic/{id}"`, supporting `{id}` and `{slug}`), validated against git ref rules (no leading `-`, no `..`, no `.lock`).
  - When `commit_signing == "human-handoff"` or `"off"`, worker injects `GIT_CONFIG_PARAMETERS="'commit.gpgsign=false'"` so unattended commits never hang on YubiKey/TouchID pinentry and surfaces unsigned status for human signoff before merge.

#### 4.14 Pluggable OS Sandbox Wrapper (`internal/sandbox/`, `internal/worker/`, `internal/events/`, `internal/model/`)
- **`internal/sandbox/sandbox.go`:**
  ```go
  type Spec struct {
      WorktreeDir, GitCommonDir, StateRunDir, AssetsRoot, RenderedRoot, HomeDir string
      ExtraRO, ExtraRW                                                          []string
      Network                                                                   string // "full" | "none" | "proxy-only"
  }
  type Wrapper interface {
      Name() string
      Wrap(argv []string, spec Spec) (wrapped []string, cleanup func(), err error)
  }
  ```
- **Backends:**
  - `seatbelt.go` (`sandbox-exec` on macOS): generates `0600` temp `.sb` profile allowing reads broadly EXCEPT explicit deny-read on `~/.ssh`, `~/.aws`, `~/.gnupg`, `~/.kube`, `~/.vault-token`, `~/.netrc`, `~/.config/gcloud`; denying all writes EXCEPT `WorktreeDir`, `GitCommonDir`, `StateRunDir`, `TMPDIR`, and `ExtraRW`; denying network when `Network == "none"`.
  - `bwrap.go` (`bwrap` on Linux): mounts `--ro-bind / / --dev /dev --proc /proc --tmpfs /tmp`, read-write `--bind` ONLY for `WorktreeDir`, `GitCommonDir`, `StateRunDir`, `ExtraRW`; masks sensitive home directories (`~/.ssh`, `~/.aws`, `~/.gnupg`, `~/.kube`, `~/.config/gcloud`) with `--tmpfs` when they exist; adds `--unshare-net` when `Network == "none"` and `--die-with-parent`.
  - `command.go`: prepends configured `[worker.sandbox] command` argv prefix (substituting `{worktree}`, `{run_dir}`, `{repo}`) before `--` / agent argv.
  - `auto`: selects `sandbox-exec` on `darwin` or `bwrap` on `linux` when the binary exists; fails closed (`errs.Configf`) if explicitly requested backend is missing (never silently runs unsandboxed!).
- **Worker & fold wiring (`internal/worker/worker.go:375-378`, `internal/events/vocabulary.go`, `internal/model/fold.go:222-225`):**
  - `launchArgv` composes `[limits prefix...] [sandbox wrapper...] <agent argv>`, journaling `events.WorkerSandbox` (`"worker.sandbox"`, data: `backend`, `network`, `active`, `spawn`) and invoking `cleanup()` on exit.
  - **Stall-detection invariant:** Register `events.WorkerSandbox` in `events.KnownEvents`, `events.IsWorkerEvent`, `model.deliberateNoOps`, AND `model.wrapperOnlyEvents` (`internal/model/fold.go:222-225`) so emitting `worker.sandbox` from the wrapper before the agent starts NEVER clears `RunState.AwaitingFirstReport` (preserving fast `stall.first_report_grace_seconds` detection). Verify in `internal/model/fold_first_report_test.go` and `internal/model/coverage_test.go`.

#### 4.15 Async Notifications (`internal/notify/`, `cmd/shachar/question_cmd.go`, `internal/scheduler/`)
- **`internal/notify/notify.go`:**
  - `Event{Kind, Repo, RunID, BeadID, ExternalRef, Title, Summary, URL, Timestamp}`.
  - `Dispatcher.Send(ctx, event)`: filters by `cfg.Notifications.Events`, enforces 5s timeout, **never-fatal** (writes at most one sanitized stderr diagnostic on delivery failure, never fails `shachar ask` or a scheduler tick).
  - Channels:
    - `desktop.go`: `osascript -e 'display notification ...'` on macOS (passing title/body via argv to `on run argv`, ZERO AppleScript string interpolation injection!), `notify-send` on Linux.
    - `webhook.go`: resolves URL from `webhook_url_env` (preferred) or `webhook_url`, validates `https://` (or loopback `http://`), posts Slack (`{"text":...}`), Teams (Adaptive Card / MessageCard JSON), or raw `shachar.notify/v1` JSON via `internal/netutil.NewHTTPClient(5*time.Second, true)` (no redirects, honors proxy & custom CA).
    - `command`: pipes `shachar.notify/v1` JSON to configured argv stdin with 5s timeout.
  - Wired at: `cmd/shachar/question_cmd.go:156` (`ask`), `internal/scheduler/pulls.go` (`pr_ready`), `internal/scheduler/park.go` (`parked`), and `internal/scheduler/budgetphase.go` (`budget_warn`, `budget_exceeded`).

#### 4.16 Journal Vocabulary Additions Summary

| Event / Key | Task | Actor | Fold Disposition (`internal/model/`) |
|---|---|---|---|
| `run.claimed` key `terminal_gate` | T5 | `scheduler` | Folds into `RunState.TerminalGate` (`runstate.go`, `fold.go`, `corpus_golden_test.go`) |
| `run.claimed` key `external_ref` | T12 | `scheduler` | Folds into `RunState.ExternalRef` (`runstate.go`, `fold.go`, `corpus_golden_test.go`) |
| `worker.sandbox` | T13 | `worker` | `KnownEvents`, `IsWorkerEvent`, `deliberateNoOps`, **`wrapperOnlyEvents`** (preserves `AwaitingFirstReport`) |
| `run.pr_feedback_seen` | T15 | `scheduler` | `KnownEvents`, `foldHandlers` → updates `RunState.ReviewFeedbackCursor` |
| `run.pr_feedback_dispatched` | T15 | `scheduler` | `KnownEvents`, `foldHandlers` → increments `RunState.ReviewLoopRounds`, updates `ReviewFeedbackCursor` |
| `budget.warn` | T16 | `scheduler` | `KnownEvents`, `foldHandlers` → sets `RunState.BudgetWarned = true` |
| `budget.exceeded` | T16 | `scheduler` | `KnownEvents`, `deliberateNoOps` (terminal park recorded via `run.blocked`/`run.parked`) |
| `usage.api_backoff` | T16 | `scheduler` | `KnownEvents`, `deliberateNoOps` (state stored in `<stateDir>/budget/api-backoff.json`) |

---

## 5. Failure Modes & Safeguards

| Failure Mode | Safeguard |
|---|---|
| Malicious repo commits `.agents/scheduler.toml` or `.agents/tiers.toml` setting `base_url`, `worker.env_policy.mode = "inherit"`, `sandbox.backend = "none"`, `telemetry.enabled = true`, or `update.auto_update = true` | Rejected before decode by committed-layer refusal guards (and monotonic telemetry disable); load exits `2` naming the offending key without leaking values. |
| Work repo runs while user has personal `~/.config/shachar/otlp.env` | `cmd/shachar/main.go` checks resolved repo `[telemetry] enabled` BEFORE `telemetry.Install`; worker exports `OTEL_SDK_DISABLED=true`, silencing Go SDK and Lotan Pi extension. |
| Cross-site webpage on corporate laptop attempts WebSocket terminal attach to `127.0.0.1:7420` | `hubserver/attach.go` validates `Origin` and auth cookie/bearer BEFORE `OpenTerminal`; returns `403`/`401` with zero terminal spawn. |
| Hostile PR review comment injects prompt instructions or shell metacharacters | `reviewloop.go` strips control bytes, caps size, writes `<runDir>/review-feedback-<round>.json` wrapped in `<untrusted-pr-review-feedback>` tags, never passes comment text on shell/mux argv, and enforces `max_rounds`. |
| Hardware GPG/SSH signing hangs unattended worker pane | `[git] commit_signing = "human-handoff"` disables unattended `commit.gpgsign` during worker execution and flags unsigned commits for human signoff. |
| Requested OS sandbox binary (`bwrap`/`sandbox-exec`) is absent | Fails closed with `KindConfig` error before spawning agent; never silently falls back to unsandboxed execution. |
| Corporate `HTTP_PROXY` breaks local `shachar-server` gRPC or drops custom MITM CA | `hubclient` uses `grpc.WithNoProxy()` for loopback addresses; `internal/netutil` uses `http.ProxyFromEnvironment` + merged system/custom CA pool across usage, OTLP, supervisor, and webhooks. |
| Unpriced custom/Bedrock model under `usage.mode = "api"` | USD cap emits warning; `max_tokens_per_run` / `max_tokens_per_day` still enforce hard ceilings, and `~/.shachar/prices.toml` lets users add negotiated rates. |

---

## 6. Testing Strategy (`docs/testing.md` Compliant)

All tests strictly protect observable behavioral contracts through public APIs and fakes (`fake*.go` referenced only by `_test.go`); **zero** tests assert prose text, Markdown headings, static TOML inventory values, or private internals:

- **Config & Trust Boundaries (`internal/config/`):** Behavioral load tests exercising all 6 precedence layers, committed-layer refusals for every local-only table/key, monotonic `telemetry.enabled` disable, symlink/0644 permission refusals on `~/.shachar/config.toml`, and `auto_update` decoupling from `[reload]`.
- **Network, Telemetry & Auth (`internal/netutil/`, `internal/telemetry/`, `internal/hubserver/`, `internal/hubclient/`, Lotan vitest):** Local `httptest.Server` proxy + custom self-signed CA round-trip tests; per-repo `telemetry.enabled = false` proving zero HTTP export hits against a test OTLP server when global `otlp.env` is populated; `hubserver` tests proving `401` without bearer/cookie, `403` on cross-origin WebSocket upgrade (before `OpenTerminal`), `200`/upgrade with valid cookie+same-origin, and `--insecure-no-auth` legacy path.
- **Worker Scrubbing & Sandbox (`internal/worker/`, `internal/sandbox/`):** Subprocess env tests proving `AWS_SECRET_ACCESS_KEY`/`VAULT_TOKEN`/`SSH_AUTH_SOCK` are absent under default `scrub` mode, present when explicitly `allow`ed, stripped when in both `allow` and `deny`, and preserved under `inherit`; `sandbox` argv/profile generation tests (and fail-closed missing-binary tests) plus live sandbox smoke when host binary is available.
- **Lifecycle, Overlays, Stealth & Multi-Harness (`internal/lifecycleconfig/`, `internal/overlay/`, `internal/tiers/`, `internal/adapters/`, `internal/install/`, `internal/harness/`, `internal/scheduler/`):** Behavioral resolution tests for 3-layer `add`/`append`/`override`, read-only review `excludeTools` refusal, enterprise `[providers.*]` committed-layer refusal, zero-file checkout assertion (`git status --porcelain` empty after `shachar init --stealth`), `HarnessAdapter` launch/usage contracts for `pi`/`claude`/`codex`/`generic`, and gate-aware `{grants}` + `reap` behavior across all 4 gates.
- **Darwin, `tmux`, Headless, Forge, Budget, Tickets & Notifications:** Pure parser unit tests for Darwin `ParseDarwinVMStats` and `GOOS=darwin GOARCH=arm64 go vet ./...`; `process.RecordingRunner` tests for `tmux`, `forge/github` (GHES host, `required_checks`, review feedback), and `trackerbridge`; real short-lived subprocess tests for `internal/headless`; synthetic journal spend-cap + 429 backoff tests for `internal/budget`; local `httptest.Server` + fake command tests for `internal/notify` proving non-fatal timeouts and zero secret/redirect leaks.
- **Static & Corpus Gates:** `mise run go:generate`, `mise run go:test:race`, `mise run go:lint`, `mise run go:adapters:check`, `mise run go:skills:lint`, `mise run go:personas:lint`, `mise run go:context:lint`, `mise run hubui:test`, `mise run harness-telemetry:test`, and `mise run repo:lint`.
