# Design: Server Forge Access (`server-forge-access`)

## 1. Architectural Route Comparison & Load-Bearing Assumptions

### Route trade-offs
- **Route A (Chosen — Dedicated `internal/hubforge` pure-Go REST client + digest-pinned `cgr.dev/chainguard/git` image):**
  - Introduces `internal/hubforge` using only Go stdlib (`crypto/rsa`, `crypto/x509`, `crypto/sha256`, `encoding/base64`, `net/http`) and `internal/netutil` (zero new `go.mod` dependencies).
  - Bypasses bare git clones on pure API routes (`GET /prs`, `POST /prs/{n}/merge`, `GET /release-train`) and backs `hubcloseout.Runner`'s `forge.Forge` + `hubsupervisor.Host`'s `ServerForge` directly over HTTPS REST, so `lotan-server` never executes `gh`.
  - Uses `cgr.dev/chainguard/git` (distroless, non-root `65532:65532`, `git` + `ca-certificates`, no shell, no `gh`) for mirror operations (`Mirrors.WithWorktree`, `hubcloseout.Runner`, `mirrorReleaseTags`) with shell-free `GIT_CONFIG_*` ephemeral Basic auth.
- **Route B (Rejected — Ship `gh` CLI in an Alpine/Debian image and keep shelling out):**
  - Preserves `supervisorforge.NewGH` (`internal/hubcmd/supervisor_wire.go:141`) and `forge.NewGitHub` (`internal/hubcmd/hubcmd.go:303`), but introduces a shell, package manager, and `gh` binary into the server container (expanding attack surface and CVE churn), keeps cloning bare mirrors on every `GET /prs` and `GET /release-train`, and cannot natively mint short-lived GitHub App installation tokens without an external token-minting sidecar.
  - *Would only be preferable if `lotan-server` had to wrap heterogeneous non-GitHub CLI tools on non-distroless hosts.*
- **Route C (Rejected — Add `google/go-github` and `bradleyfalzon/ghinstallation` to `go.mod`):**
  - Saves ~150 lines of RS256 JWT + REST JSON struct code, but violates the zero-new-dependency decision, adds large generated SDK + JWT transitive trees to `go.mod` (see `go.mod` dependency register policy), increases binary size, and risks pulling in unneeded GraphQL/check-run surfaces.
  - *Would only be preferable if `lotan-server` needed broad GitHub organization/team/webhook/GraphQL administration APIs.*

### Load-bearing assumptions
1. `lotan-server` has outbound TCP `443` reachability to `api.github.com` and `github.com` (or the configured GHES `[forge] host` / `api_url`), honoring `HTTP_PROXY` / `HTTPS_PROXY` / `NO_PROXY` and configured private CAs.
2. `cgr.dev/chainguard/git` ships Git >= 2.31 (supports `GIT_CONFIG_COUNT`/`GIT_CONFIG_KEY_0`/`GIT_CONFIG_VALUE_0`), `ca-certificates`, and non-root UID/GID `65532:65532` with no `/bin/sh`.
3. Every managed repository's `hub_repos` row carries either a valid `owner/repo` `repo_name`, an HTTPS/SSH `git_remote_url` pointing to a GitHub `owner/repo`, or an `owner/repo` `hub_repo_id`.
4. GitHub's REST API continues accepting HTTP Basic auth (`x-access-token:<token>`) for Git-over-HTTPS with both GitHub App installation tokens (`ghs_*`) and fine-grained/classic PATs, and continues serving Actions runs (`GET /repos/{owner}/{repo}/actions/runs?head_sha=...`) and combined commit statuses (`GET /repos/{owner}/{repo}/commits/{sha}/status`) without requiring `checks:read`.

---

## 2. Package Architecture & Boundary Invariants

### Dependency & isolation boundaries
- **New package:** `internal/hubforge`
  - Imports: stdlib, `internal/config`, `internal/netutil`, `internal/term`, `internal/hubstore`, `internal/model`, `internal/github`, `internal/forge`, `internal/supervisorforge`, `internal/hubcloseout`.
  - **NEVER imported by** `internal/scheduler`, `internal/forge`, `internal/github`, or `internal/hubcloseout` (acyclic).
- **Preserved invariants:**
  1. `internal/supervisorforge/boundary_test.go`: `internal/scheduler` never imports `internal/supervisorforge` or `internal/hubdeploy`. Add `internal/hubforge/boundary_test.go` asserting `internal/scheduler` also never imports `internal/hubforge`.
  2. `internal/supervisorforge/pat_guard_test.go`: Zero non-test `.go` files across the entire module may mention `statusCheckRollup` (case-folded) in string literals or identifiers. `internal/hubforge` reads CI exclusively via REST Actions runs + combined commit status.
  3. `internal/forge/forge.go`: `forge.Forge` retains `NO MERGE BY DESIGN` (zero merge methods added).

```mermaid
flowchart LR
  hubcmd["internal/hubcmd (serve, flags, supervisor_config)"]
  hubforge["internal/hubforge (TokenSource + REST Client)"]
  hubserver["internal/hubserver (HTTP/gRPC action routes)"]
  hubcloseout["internal/hubcloseout (Mirrors, Runner, PRCloseoutWorker)"]
  hubsupervisor["internal/hubsupervisor (Host, DirectForges, ReleaseTrainWatcher)"]

  hubcmd --> hubforge
  hubcmd --> hubserver
  hubcmd --> hubcloseout
  hubcmd --> hubsupervisor
  hubforge -->|PullRequestsAdapter| hubserver
  hubforge -->|ForgeAdapter| hubcloseout
  hubforge -->|SupervisorClient| hubsupervisor
  hubforge -->|TokenFunc| hubcloseout
  hubcloseout -->|PRCloseoutWorker implements CloseoutTrigger| hubserver
```

---

## 3. Credentials, Configuration & Activation Contract

### `[forge]` table in `--supervisor-config` (`internal/hubcmd/supervisor_config.go`)

Add `Forge *forgeTable` (`toml:"forge"`) to `supervisorConfigFile` (`internal/hubcmd/supervisor_config.go:57-62`), decoded with strict `md.Undecoded()` refusal on unknown keys:

```toml
[forge]
# Mode 1: GitHub App (mutually exclusive with token_file and token_env)
app_id = 123456
installation_id = 78901234
private_key_file = "/etc/lotan/forge/private-key.pem"
repositories = ["lotan", "tevel", "zaphon"]   # optional allowlist ("repo" or "owner/repo")

# Mode 2: Token file (mutually exclusive with App and token_env)
# token_file = "/etc/lotan/forge/token"

# Mode 3: Token env (mutually exclusive with App and token_file)
# token_env = "GH_TOKEN"

# Optional common transport settings (all modes)
host = "github.com"            # default "github.com"; GHES hostname
api_url = ""                   # default: https://api.github.com (or https://<host>/api/v3 for GHES)
ca_cert = ""                   # optional PEM file merged into netutil.RootCAs and GIT_SSL_CAINFO
ca_path = ""                   # optional PEM directory loaded via netutil.CAPathFiles and GIT_SSL_CAPATH
timeout = "30s"                # positive Go duration; default 30s
```

### Standalone CLI flags & environment variables (`internal/hubcmd/flags.go`)

All follow `ServeFlags`'s existing precedence (explicit CLI flag overrides `LOTAN_SERVER_*` env var):

| CLI flag | Environment variable | Type / Meaning |
|---|---|---|
| `--forge-app-id` | `LOTAN_SERVER_FORGE_APP_ID` | `int64`, GitHub App ID |
| `--forge-installation-id` | `LOTAN_SERVER_FORGE_INSTALLATION_ID` | `int64`, GitHub App installation ID |
| `--forge-private-key-file` | `LOTAN_SERVER_FORGE_PRIVATE_KEY_FILE` | `string`, PEM private key file path |
| `--forge-repositories` | `LOTAN_SERVER_FORGE_REPOSITORIES` | comma-separated `[]string`, optional App allowlist |
| `--forge-token-file` | `LOTAN_SERVER_FORGE_TOKEN_FILE` | `string`, bearer token file path |
| `--forge-token-env` | `LOTAN_SERVER_FORGE_TOKEN_ENV` | `string`, env var name holding bearer token |
| `--forge-host` | `LOTAN_SERVER_FORGE_HOST` | `string`, GitHub/GHES hostname (default `github.com`) |
| `--forge-api-url` | `LOTAN_SERVER_FORGE_API_URL` | `string`, explicit REST API base URL |
| `--forge-ca-cert` | `LOTAN_SERVER_FORGE_CA_CERT` | `string`, extra PEM CA file |
| `--forge-ca-path` | `LOTAN_SERVER_FORGE_CA_PATH` | `string`, extra PEM CA directory |
| `--forge-timeout` | `LOTAN_SERVER_FORGE_TIMEOUT` | positive duration (default `30s`) |

### Validation, conflict & activation rules (fail closed, exit 2)
1. **Single configuration source:** If `--supervisor-config` contains a `[forge]` table AND any `--forge-*` CLI flag or `LOTAN_SERVER_FORGE_*` environment variable is set, `serve()` MUST fail startup with exit `2` naming the conflict (never silently merge two credential configurations).
2. **Mutual exclusivity:** Exactly one credential mode must be selected when forge is configured:
   - App fields (`app_id`, `installation_id`, `private_key_file`, `repositories`) are mutually exclusive with `token_file` and `token_env`.
   - `token_file` is mutually exclusive with `token_env`.
   - If any App field is set, all three of `app_id > 0`, `installation_id > 0`, and non-empty `private_key_file` are required.
   - An empty `[forge]` table (or only setting `--forge-host` / `--forge-timeout` without a credential mode) fails startup with exit `2`.
3. **Field validation:**
   - `token_env`: must match `^[A-Za-z_][A-Za-z0-9_]*$`.
   - `host`: non-empty hostname without scheme, `/`, `@`, whitespace, or control chars (default `"github.com"`).
   - `api_url`: when non-empty, must satisfy `config.IsSafeEndpointURL` (`https://`, or loopback `http://` for tests, no userinfo, no display-unsafe characters).
   - `ca_cert` / `ca_path`: expanded via `expandHome` (only if leading `~`; absolute paths work when `HOME` is unset) and validated at startup via `netutil.RootCAs` / `netutil.CAPathFiles` (matching `hubvault.New` at `internal/hubvault/vault.go:92-104`).
   - `timeout`: positive Go duration (default `30s`).
   - `private_key_file` and `token_file`: expanded via `expandHome` when leading `~`, validated non-empty and free of control characters; NOT opened during `ParseSupervisorConfig`/`hubforge.New` (matching `hubvault.New`), read lazily on every mint/call via symlink-friendly `os.Open`.
4. **`repositories` allowlist normalization:**
   - Accepts bare repository names (`"lotan"`) or `"owner/repo"` slugs (`"tehomio/lotan"`). Refuses empty strings, whitespace, control chars, leading `-`, or more than one `/`; each segment must match `^[A-Za-z0-9._-]+$`.
   - **GitHub API payload:** `POST /app/installations/{installation_id}/access_tokens` accepts bare repository names in `{"repositories": ["lotan", "tevel", "zaphon"]}` (GitHub rejects `"owner/repo"` in that field). `AppTokenSource` deduplicates and sends the normalized bare names in the mint request.
   - **Client-side defense-in-depth:** When `repositories` is non-empty, `Client` also checks every repo call against the configured allowlist before making any HTTP call (matching exact case-insensitive `owner/repo` for `"owner/repo"` entries, or case-insensitive `repo` for bare entries) and returns `ErrRepoNotAllowed` when outside scope.
5. **Explicit opt-in activation:**
   - When NO forge config is present (neither `[forge]` nor `--forge-*`/`LOTAN_SERVER_FORGE_*`), `forgeClient == nil`:
     - `srvOpts.PullRequests = nil` → `GET /api/v1/repos/{repoId}/prs` and `POST /api/v1/repos/{repoId}/prs/{number}/merge` return `503 unavailable`.
     - `srvOpts.Closeout = nil` → `POST /api/v1/repos/{repoId}/prs/{number}/closeout` returns `503 unavailable`.
     - `GET /api/v1/repos/{repoId}/release-train` still returns `200` with `heldPrs` omitted.
     - `closeoutRunner`'s `Forge` callback returns `errors.New("hubcmd: no server forge is configured")` without ever executing `gh` (removing `forge.NewGitHub` at `internal/hubcmd/hubcmd.go:303`).
     - Note: passing `--supervisor-config` with only `[vault]` / `[deploy]` no longer implicitly activates `PullRequests` (fixes `internal/hubcmd/hubcmd.go:270`).
   - When forge config IS present (via `[forge]` OR standalone `--forge-*`), `forgeClient != nil` activates `srvOpts.PullRequests`, `srvOpts.Closeout`, `closeoutRunner`'s `Forge`, `hubsupervisor.Host`'s `ServerForge` (when `supCfg != nil`), and `Mirrors` HTTPS auth.

---

## 4. `internal/hubforge` Interfaces & GitHub REST Protocol

### Token sources (`internal/hubforge/auth.go`)
```go
type TokenSource interface {
    Token(ctx context.Context) (string, error)
}
```
- **`AppTokenSource`:**
  - `mint(ctx)`: opens `privateKeyFile` via `os.Open` (follows Kubernetes Secret `..data` symlinks; capped at `64 KiB`), decodes PEM block, parses RSA private key via `x509.ParsePKCS1PrivateKey` (`"RSA PRIVATE KEY"`) or `x509.ParsePKCS8PrivateKey` (`"PRIVATE KEY"`, asserting `*rsa.PrivateKey`), refuses keys `< 2048` bits.
  - Signs RS256 JWT using stdlib `crypto/rsa.SignPKCS1v15` + `crypto/sha256` + `base64.RawURLEncoding`:
    - Header: `{"alg":"RS256","typ":"JWT"}`
    - Claims: `{"iat": now.Unix() - 60, "exp": now.Unix() + 540, "iss": strconv.FormatInt(appID, 10)}` (60s clock-skew margin, 9m lifetime < GitHub's 10m hard cap).
  - Calls `POST {apiURL}/app/installations/{installationID}/access_tokens` with `Authorization: Bearer <jwt>`, `Accept: application/vnd.github+json`, `X-GitHub-Api-Version: 2022-11-28`, and body `{"repositories": [...]}` (or `{}` when allowlist empty).
  - Caches `(token, expiresAt)` under `sync.Mutex`; serves cached token while `now.Add(5 * time.Minute).Before(expiresAt)`.
  - Exposes `Invalidate(staleToken string)`: clears cache only if the cached token still equals `staleToken`, so `Client.do` can perform at most one automatic cache-invalidate + retry on HTTP `401 Unauthorized` without a retry storm.
- **`FileTokenSource`:** `os.Open(path)` + `io.LimitReader(f, 4096+1)` on every `Token(ctx)` call; trims whitespace; refuses empty/oversized/unreadable files without echoing contents.
- **`EnvTokenSource`:** `os.LookupEnv(varName)` on every `Token(ctx)` call; refuses unset/empty without echoing contents.

### HTTP transport & REST operations (`internal/hubforge/client.go`)
- Uses `netutil.NewHTTPClient(timeout, true, extraCAFiles...)` (`noRedirect=true` so bearer/JWT credentials never cross redirects; `MinVersion: tls.VersionTLS12`; honors `HTTP_PROXY`/`HTTPS_PROXY`/`NO_PROXY` and `LOTAN_CA_BUNDLE`/`SSL_CERT_FILE`/`REQUESTS_CA_BUNDLE` + `ca_cert`/`ca_path`).
- Sends `Accept: application/vnd.github+json`, `X-GitHub-Api-Version: 2022-11-28`, `User-Agent: lotan-server`, `Authorization: Bearer <token>`.
- `ResolveOwnerRepo(repo hubstore.Repo) (owner, name string, err error)`:
  1. Checks `repo.RepoName` (`owner/repo`).
  2. Else parses `owner/repo` from `repo.GitRemoteURL` (HTTPS/SSH/`ssh://`).
  3. Else checks `repo.HubRepoID` (`owner/repo`).
  4. Validates both segments against `^[A-Za-z0-9._-]+$` (prevents URL path injection).
- **Direct REST mapping (zero `gh`, zero `statusCheckRollup`, zero mirror clones on API routes):**

| Caller surface | Method | GitHub REST endpoint(s) & semantics |
|---|---|---|
| `hubserver.PullRequests` & `supervisorforge.Client` | `ListOpenPRs` | `GET /repos/{o}/{r}/pulls?state=open&per_page=100` (up to 2 pages = 200 PRs, following `Link: rel="next"`), author/label filter matching `supervisorforge.loginKey`/case-insensitive labels; for each matched PR: `GET /repos/{o}/{r}/pulls/{n}` (`mergeable` → `MERGEABLE`/`CONFLICTING`/`UNKNOWN`, `mergeable_state` uppercased), `GET /repos/{o}/{r}/actions/runs?head_sha={sha}&per_page=100` (newest `id` per `workflow_id`), `GET /repos/{o}/{r}/commits/{sha}/status` (when `len(statuses)>0`), pessimistically folded into `ChecksState` (`FAILURE` > `PENDING` > `SUCCESS` > `""`). |
| `hubserver.PullRequests` | `MergePR(ctx, repo, req)` | Runs `hubcloseout.CheckMerge(req)` BEFORE any network call; validates `number > 0`, 7..64 hex `HeadSHA`, `Method` ∈ `{squash, merge, rebase}` (default `squash`); `PUT /repos/{o}/{r}/pulls/{n}/merge` with `{"sha": req.HeadSHA, "merge_method": method}`. Never deletes branch. |
| `supervisorforge.Client` | `PRFiles` | `GET /repos/{o}/{r}/pulls/{n}/files?per_page=100` (paginated). |
| `supervisorforge.Client` | `EditPRTitle` / `EditPRBody` | `PATCH /repos/{o}/{r}/pulls/{n}` (`{"title": ...}` / `{"body": ...}`). |
| `supervisorforge.Client` | `MergePR` | Same validation + `PUT /repos/{o}/{r}/pulls/{n}/merge` (`sha`, `merge_method`). |
| `supervisorforge.Client` | `ClosePR` / `ReopenPR` | Optional `POST /repos/{o}/{r}/issues/{n}/comments` + `PATCH /repos/{o}/{r}/pulls/{n}` (`{"state":"closed"|"open"}`). |
| `supervisorforge.Client` | `ViewRelease` / `DownloadReleaseAsset` | `GET /repos/{o}/{r}/releases/tags/{tag}`; asset download uses `Accept: application/octet-stream` on a dedicated client that allows `302` redirect to signed object storage while explicitly stripping `Authorization` on any host/scheme change, validating clean basename (no path traversal) and refusing overwrite (`O_CREATE|O_EXCL`). |
| `forge.Forge` (for `hubcloseout.Runner`) | `PullRequestForBranch` | `GET /repos/{o}/{r}/pulls?state=all&head={o}:{branch}&sort=updated&direction=desc&per_page=10`; maps `open`/`merged_at!=nil`/`closed` and `merge_commit_sha`; degrades to `nil` on error. |
| `forge.Forge` | `CIState` | Same REST Actions runs + combined commit status pessimistic merge; degrades to `model.CiUnknown` on error or empty reporters. |
| `forge.Forge` | `CreatePullRequest` / `ApplyReviewMetadata` | `POST /repos/{o}/{r}/pulls`, then best-effort `POST /repos/{o}/{r}/pulls/{n}/requested_reviewers` + `POST /repos/{o}/{r}/issues/{n}/labels` (wrapping metadata failure in `*forge.MetadataError`). |
| `forge.Forge` | `WorkflowRunsForSHA` | `GET /repos/{o}/{r}/actions/runs?head_sha={sha}&per_page=100`; returns `(runs, true)` on 200, `(nil, false)` on any error or non-hex SHA (fail-closed). |
| `forge.Forge` | `PullRequestsForBase` | `GET /repos/{o}/{r}/pulls?base={base}&state={apiState}&sort=updated&direction=desc&per_page={n}` (`state=="merged"` queries `closed` and filters `merged_at != nil`); returns `(prs, true)` or `(nil, false)`. |

- **Adapters exported by `internal/hubforge`:**
  - `func (c *Client) Token(ctx context.Context) (string, error)` (for `hubcloseout.Mirrors.TokenFunc`)
  - `func (c *Client) Host() string`
  - `func (c *Client) PullRequests() *PullRequestsAdapter` (structurally satisfies `hubserver.PullRequests` without importing `hubserver`)
  - `func (c *Client) SupervisorClient(repo hubstore.Repo) (supervisorforge.Client, error)` (for `hubsupervisor.DirectForges`)
  - `func (c *Client) ForgeFor(repo hubstore.Repo) (forge.Forge, error)` (for `hubcloseout.Runner`)

---

## 5. Mirror HTTPS Normalization & Shell-Free Per-Command Git Auth

### URL normalization (`internal/hubcloseout/mirror.go`)
Add `NormalizeMirrorRemoteURL(repo hubstore.Repo, defaultHost string) (string, error)`:
1. Local paths (`/path`, `./path`, `../path`) and `file://` URLs pass through unchanged (preserves local test upstreams and hermetic Tier-1 integration tests).
2. Refuse any URL containing control characters, whitespace, or leading `-` (prevents git option injection), and refuse `http(s)://` URLs with embedded userinfo (`u.User != nil`).
3. Already `https://<host>/...` (or loopback `http://127.0.0.1:...` / `http://localhost:...` for tests): keep unchanged.
4. SCP-style SSH (`[user@]<host>:<owner>/<repo>[.git]`): rewrite to `https://<host>/<owner>/<repo>.git`.
5. Explicit SSH (`ssh://[user@]<host>[:port]/<owner>/<repo>[.git]`): rewrite to `https://<host>/<owner>/<repo>.git`.
6. Empty `GitRemoteURL`: resolve `owner/repo` from `repo.RepoName` (else `repo.HubRepoID` if `owner/repo`-shaped) and synthesize `https://<defaultHost>/<owner>/<repo>.git` (`defaultHost` defaults to `"github.com"`). If neither yields `owner/repo`, return a clear error.

### Ephemeral shell-free git auth (`internal/hubcloseout/mirror.go`)
Extend `hubcloseout.Mirrors`:
```go
type Mirrors struct {
    Dir              string
    Runner           process.Runner
    CredentialHelper string
    ForgeHost        string                                 // default "github.com" for URL normalization
    TokenFunc        func(ctx context.Context) (string, error) // optional; injects GIT_CONFIG_* Basic auth
    CACert           string                                 // optional; sets GIT_SSL_CAINFO
    CAPath           string                                 // optional; sets GIT_SSL_CAPATH
    // ... mutex & lock map
}
```
- Add `Mirrors.WithContext(ctx context.Context, repo hubstore.Repo, fn func(path string, runner process.Runner) error) error` (existing `With` delegates with `context.Background()`). `Mirrors.WithWorktree` calls `WithContext`.
- Inside `WithContext`:
  1. Normalize remote URL via `NormalizeMirrorRemoteURL(repo, m.ForgeHost)`.
  2. When `m.TokenFunc != nil` and the normalized URL is `https://` (or loopback `http://`), call `tok, err := m.TokenFunc(ctx)` once per locked session and compute origin `<scheme>://<host>[:port]` and `b64 := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + tok))`.
  3. `gitRunner.Run` starts from `config.GitEnv()` (`GIT_TERMINAL_PROMPT=0`, `GIT_OPTIONAL_LOCKS=0`), sets `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, and falls back `HOME` to `m.Dir` when `HOME` is unset or `"/"` (distroless read-only rootfs compatibility).
  4. When `m.CACert != ""` sets `GIT_SSL_CAINFO`; when `m.CAPath != ""` sets `GIT_SSL_CAPATH`.
  5. When `tok != ""` and `origin != ""`, sets ONLY environment variables (never argv, never `.git/config`, never a shell):
     - `GIT_CONFIG_COUNT=1`
     - `GIT_CONFIG_KEY_0=http.<origin>.extraHeader`
     - `GIT_CONFIG_VALUE_0=Authorization: Basic <b64>`
     - Does NOT forward ambient `GH_TOKEN`/`GITHUB_TOKEN` when `TokenFunc != nil`.
  6. Scrubs `tok`, `b64`, `Authorization: (Basic|Bearer) ...`, GitHub token regexes, and terminal control characters (`term.ScrubTerminalText`) from every error returned by `gitRunner.Run`.
- Update `mirrorReleaseTags.LatestReleaseTag` (`internal/hubcmd/supervisor_wire.go:75-91`) to call `Mirrors.WithContext` using normalized URLs so empty `git_remote_url` repos also work when `[forge]` is configured.

---

## 6. Async PR Closeout Worker (`POST /api/v1/repos/{repoId}/prs/{number}/closeout`)

### Architecture (`internal/hubcloseout/pr_closeout.go`)
`PRCloseoutWorker` structurally satisfies `hubserver.CloseoutTrigger` (`TriggerCloseout(ctx context.Context, repo hubstore.Repo, pr supervisorforge.PRSummary) error`) without `hubcloseout` importing `hubserver`:

```go
type PRCloseoutOptions struct {
    BaseCtx  context.Context // server loops context; cancelled on shutdown
    Mirrors  *Mirrors
    Beads    func(repo hubstore.Repo) (beads.Client, error) // optional; enriches epic change discovery
    Audit    interface {
        AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error)
    }
    EmitWake func(ctx context.Context, e supervisorflows.WakeException)
    Timeout  time.Duration // default 5m
    Now      func() time.Time
    Log      *slog.Logger
}
```

### Wake delivery & persistence
- `hubstore` has no `hub_wakes` table; durable operational records live in `hub_action_audit` and live supervisor wakes route over `HubService.SupervisorConnect` with in-memory reconnect replay in `hubsupervisor.Host` (`internal/hubsupervisor/host.go:330-389`).
- Expose `Host.EmitWake(ctx context.Context, e supervisorflows.WakeException)` on `hubsupervisor.Host` (normalizes `e`, sends via `SendSupervisorWake`, and buffers undelivered wakes in `h.pending` deduped by `DedupKey`).
- Add `OnSupervisorConnect func(ctx context.Context)` to `hubserver.Options` and `hubserver.ServiceOptions`, called asynchronously after `attachSupervisor` in `SupervisorConnect` (`internal/hubserver/supervisor_relay.go:118`), wired in `hubcmd.go` to `host.Replay`.
- When `host == nil` (standalone `--forge-*` without `--supervisor-config`), `PRCloseoutWorker.EmitWake` falls back directly to `srv.SendSupervisorWake(ctx, hubsupervisor.WakeOf(e))`.
- Every `PRCloseoutWorker` execution ALSO appends a durable `hub_action_audit` row (`action: "pr.closeout.run"`, `actor_role: "system"`, `actor_name: "hubcloseout"`, `target: "#<number>"`, `outcome: "ok"|"failed"`, structured `detail_json`).

### Execution flow & deterministic OpenSpec change discovery
1. **`TriggerCloseout(ctx, repo, pr)` (request path):**
   - Rejects if `w.baseCtx.Err() != nil` (shutting down).
   - Acquires per-`(repo.HubRepoID, pr.Number)` lock in `inflight` map. If already in-flight, logs debug and returns `nil` immediately (idempotent `202 Accepted`, zero duplicate goroutines).
   - Spawns goroutine tracked in `w.wg` (waited on clean shutdown via `w.Wait()` after `stopLoops()`) with `runCtx, cancel := context.WithTimeout(w.baseCtx, w.timeout)` (decoupled from the HTTP request context).
2. **Background run inside `Mirrors.WithWorktree(runCtx, repo, "origin/"+pr.HeadRef, ...)`:**
   - **Default-branch guard:** If `pr.HeadRef == defaultBranch(repo)`, refuse immediately (audit `failed` + actionable wake; never mutate or push the default branch).
   - **Head-SHA TOCTOU guard:** Verify `wt.Head() == pr.HeadSHA`. If the remote branch moved since the HTTP request, audit `failed` (`head-moved`) + emit wake and abort without mutating.
   - **Deterministic OpenSpec change discovery (zero LLM, fail-closed on ambiguity):**
     1. Derive `epicID`: if `strings.HasPrefix(pr.HeadRef, "epic/")`, `epicID = strings.TrimPrefix(pr.HeadRef, "epic/")`.
     2. If `epicID != ""` and `Beads != nil`: fetch `rec, err := bc.Show(epicID)` and extract `change, ok := closeout.OpenSpecChangeOf(rec)` (`internal/closeout/openspec.go:35`). If `ok` and `openspec/changes/<change>/` exists in `wt.Dir()`, select `<change>` (if absent, already archived — skip archive step).
     3. Otherwise, run `git diff --name-only origin/<defaultBranch>..HEAD -- openspec/changes/` inside `wt.Dir()` and collect unique top-level `<name>` directories (excluding `"archive"` and dotfiles) that currently exist as directories under `openspec/changes/` in `wt.Dir()`:
        - `0` active changes → skip archive step.
        - `1` active change → select `<name>`.
        - `> 1` active changes → refuse with `archive-ambiguous` actionable wake + `failed` audit (never guess).
   - **Archive step (when change selected):**
     - Call `wt.Archive(runCtx, change, epicID)` (Go-native `openspecarchive.Archive` with `core.hooksPath=/dev/null` and fixed `lotan-server` identity; never runs repo scripts or hooks).
     - On `*supervisorflows.ArchiveRefusal`: emit `WakeDeltaSpecUnsynced` (when `Reason == "delta-spec-unsynced"`) or `archive-refused` actionable wake + `failed` audit; abort without push.
   - **Merge-sync step (merge-only, never rebase):**
     - Check `git merge-base --is-ancestor origin/<defaultBranch> HEAD`.
     - If not already an ancestor, call `wt.Merge(runCtx, "origin/"+defaultBranch)` (`git merge --no-edit`, cleanly aborts on conflict).
     - On `res.Conflict`: emit `supervisorflows.WakeMergeConflict` (`files: res.Files`) + `failed` audit; abort without push.
   - **Fast-forward push step:**
     - Compare `newHead, _ := wt.Head()` against `initialHead`.
     - Only if `newHead != initialHead`, call `wt.Push(runCtx, pr.HeadRef)` (`git push origin HEAD:refs/heads/<headRef>`, never force).
     - On push failure: emit `closeout-push-failed` wake (scrubbed) + `failed` audit.
   - **Completion:**
     - Append `pr.closeout.run` `ok` audit row with `{archivedChange, mergedBase, pushed, oldHead, newHead}`.
     - **Leave final PR merge to `supervisor pr merge`** once CI passes on `newHead`.

---

## 7. Container Image, Read-Only Rootfs, Renovate & CI

### `cmd/lotan-server/Dockerfile`
- Replace `FROM scratch` with digest-pinned `FROM cgr.dev/chainguard/git:latest@sha256:<pinned-digest>` (implementer resolves current multi-arch/linux-amd64 digest at build time via `docker buildx imagetools inspect` or `crane digest`).
- Keep `COPY --chmod=0755 lotan-server /lotan-server`, `USER 65532:65532`, `EXPOSE 7420`, `ENTRYPOINT ["/lotan-server"]`, `CMD ["serve"]` (overriding upstream's `/usr/bin/git` entrypoint).
- No shell, no `gh`, non-root `65532:65532`, read-only rootfs.

### `HOME` & read-only rootfs handling
- `internal/fspath/fspath.go:19-33`: `ExpandUser` already returns paths without a leading `~` untouched even when `HOME` is unset.
- Verify and test in `internal/hubcmd/flags_test.go` and `hubcmd_test.go` that `ServeFlags.Resolve()` and `serve()` succeed with `HOME=""` and `HOME="/"` whenever `--workspace-dir`, `--db-dsn`, and `--token-file` (or `--insecure-no-auth`) are explicit absolute paths, and that `Mirrors` sets `GIT_CONFIG_NOSYSTEM=1`, `GIT_CONFIG_GLOBAL=/dev/null`, and `HOME=<workspace-dir>` when `HOME` is unset or `"/"`.

### Renovate (`renovate.json`) & CI (`.github/workflows/ci.yml`)
- Add `"dockerfile"` to `enabledManagers` in `renovate.json` with a `packageRules` entry (`matchManagers: ["dockerfile"]`, `matchFileNames: ["cmd/lotan-server/Dockerfile"]`, `pinDigests: true`, `groupName: "container-base-images"`).
- Add `server-image` job to `.github/workflows/ci.yml` (and wire it into the `ci` aggregator job's `needs:` and status loop):
  1. `mise run go:generate` + `CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o <ctx>/lotan-server ./cmd/lotan-server`.
  2. `docker build --file cmd/lotan-server/Dockerfile -t lotan-server:ci-smoke <ctx>`.
  3. Assert `docker inspect --format '{{.Config.User}}' lotan-server:ci-smoke` equals `65532:65532`.
  4. Run `docker run --rm --read-only --cap-drop=ALL --tmpfs /tmp --tmpfs /var/lib/lotan/workspaces -e HOME= lotan-server:ci-smoke --version`.
  5. Run `docker run --rm --read-only --entrypoint /usr/bin/git lotan-server:ci-smoke --version`, and assert `/bin/sh` and `gh` are absent (exit non-zero).
  6. Start `lotan-server:ci-smoke serve --listen 0.0.0.0:17420 --insecure-no-auth --db-dsn /var/lib/lotan/workspaces/hub.sqlite --workspace-dir /var/lib/lotan/workspaces` with `--read-only --cap-drop=ALL --tmpfs /tmp --tmpfs /var/lib/lotan/workspaces -e HOME= -p 127.0.0.1:17420:17420`, poll `curl -sf http://127.0.0.1:17420/healthz` == `ok`, then stop and remove container.

---

## 8. Threat / Security Analysis & Blast-Radius / Rollback

| Threat / Vector | Mitigation |
|---|---|
| **GitHub App private key / token leakage in logs, errors, audit, or wakes** | PEM key and raw tokens are never logged, persisted, or included in error strings; `hubforge` and `hubcloseout.gitRunner` scrub exact token, base64 Basic credential, `Authorization:` headers, GitHub token regexes, `*url.Error` URLs, and terminal control characters before returning any error. |
| **Credential leakage via HTTP redirects or foreign git remotes** | `hubforge` uses `netutil.NewHTTPClient(..., noRedirect=true)` for all API calls; release asset download uses a separate redirect client that strips `Authorization` on any host/scheme change. Git auth is scoped strictly to `http.<origin>.extraHeader` (never global `http.extraHeader`) so submodules or redirects to foreign hosts never receive credentials. |
| **Credential exposure on disk or `/proc/<pid>/cmdline`** | Tokens are never written to `.git/config` and never passed in git `argv`; injected solely via ephemeral `GIT_CONFIG_COUNT`/`KEY_0`/`VALUE_0` process env. |
| **Secret rotation stall in Kubernetes** | `AppTokenSource` re-reads `private_key_file` on every mint (~55m cadence or on 401 invalidation) and `FileTokenSource` re-reads `token_file` on every call using symlink-friendly `os.Open`, compatible with Kubernetes Secret `..data` atomic symlink swaps with zero pod restart. |
| **Over-broad App installation scope** | `repositories` allowlist scopes both the GitHub installation token mint request (`{"repositories": [...]}`) AND client-side pre-flight checks (`ErrRepoNotAllowed`). |
| **Untrusted repository code execution on hub** | `Mirrors.WithWorktree` forces `core.hooksPath=/dev/null`, fixed commit identity, and Go-native `openspecarchive.Archive`; container has no `/bin/sh`, runs non-root `65532:65532` with `readOnlyRootFilesystem: true` and `cap-drop=ALL`. |
| **TOCTOU / default-branch mutation during async closeout** | `PRCloseoutWorker` refuses `pr.HeadRef == defaultBranch`, checks `wt.Head() == pr.HeadSHA` after fetch, never rebases or force-pushes, and leaves final merge to `POST /prs/{n}/merge` (which re-checks release-train gate and `--match-head-commit` / `sha`). |

### Failure Modes

| Failure mode | Behavior |
|---|---|
| Invalid `[forge]` config, unknown key, mixed modes, or conflict between `[forge]` and `--forge-*` | Fail closed at startup with exit `2` before opening store or listener. |
| Unreadable / invalid PEM key or token file at call time | Return scrubbed error (`502 forge-error` on HTTP route, or logged/waked error on background flow); never fall back to ambient env or unauthenticated requests. |
| Cached App installation token revoked early (`401`) | Invalidate cache once and re-mint with fresh PEM read; if second attempt fails, return scrubbed error. |
| GitHub API rate-limited / 5xx / timeout | Bounded by `[forge] timeout` (default `30s`); returns `502 forge-error` on HTTP routes; `forge.Forge` read methods degrade pessimistically (`nil` / `CiUnknown` / `ok=false`), never green. |
| `PRCloseoutWorker` hits unsynced delta specs, ambiguous changes, merge conflict, moved head, or non-FF push rejection | Aborts worktree cleanly (worktree removed by `defer`), appends `pr.closeout.run` `failed` audit row, emits structured `SupervisorWake` (delivered or buffered in `Host` for reconnect replay), and does not push or merge. |
| `lotan-server` shuts down while closeout goroutine is running | `loops` context cancels `runCtx`, `prCloseoutWorker.Wait()` drains active worktrees cleanly before process exit. |

---

## 9. Testing Strategy & `## IT Impact`

### Behavior-driven unit tests (per `docs/testing.md`)
- `internal/hubforge/auth_test.go`: RS256 JWT claims/signature verification (PKCS#1 + PKCS#8 + <2048-bit refusal), symlink rotation pick-up on `private_key_file` and `token_file`, installation token caching + 5m proactive refresh + single 401 invalidate-and-retry, `repositories` normalization & client-side allowlist refusal, `token_env` lookup.
- `internal/hubforge/client_test.go`: `httptest.Server` contract tests for `ListOpenPRs` (pagination, mergeable/mergeable_state, Actions runs + combined status fold without `statusCheckRollup`), `MergePR` (release-train gate refusal before HTTP, `sha` + `merge_method`, 409 head mismatch), `PRFiles`, `EditPRTitle`/`Body`, `ClosePR`/`ReopenPR`, `ViewRelease`/`DownloadReleaseAsset` (cross-host redirect strips `Authorization`), `ForgeFor` (`PullRequestForBranch`, `CIState`, `CreatePullRequest`, `WorkflowRunsForSHA`, `PullRequestsForBase`), error scrubbing (zero token/PEM leaks).
- `internal/hubforge/boundary_test.go`: `internal/scheduler` never imports `internal/hubforge`.
- `internal/hubcloseout/mirror_test.go`: SSH (`git@...`, `ssh://...`), empty `git_remote_url`, local path, and HTTPS normalization; refusal of embedded userinfo / control chars; `GIT_CONFIG_*` origin-scoped Basic auth env injection without writing `.git/config` or leaking tokens/base64 into errors; `HOME=""` and `HOME="/"` tolerance.
- `internal/hubcloseout/pr_closeout_test.go`: Real temp bare upstream git repo testing async closeout (active OpenSpec archive + merge-sync + FF push, already-archived merge-sync only, unsynced delta refusal wake + audit, ambiguous multiple changes refusal, merge conflict abort + wake + audit, head-moved abort, default-branch refusal, per-`(repo, PR)` dedup, clean shutdown `Wait()`).
- `internal/hubcmd/supervisor_config_test.go`, `flags_test.go`, `hubcmd_test.go`: `[forge]` validation (3 modes, mutual exclusion, unknown keys), `--forge-*` / `LOTAN_SERVER_FORGE_*` conflict with `[forge]` (exit 2), explicit opt-in (`503` without forge even when `--supervisor-config` has `[vault]`), activation with `[forge]` or standalone `--forge-*`, `HOME=""` / `HOME="/"` with explicit `--workspace-dir`.
- `internal/hubsupervisor/host_test.go` & `internal/hubserver/supervisor_relay_test.go`: `DirectForges`, `Host.EmitWake`, and `OnSupervisorConnect` triggering `Host.Replay`.

## IT Impact

- **Action:** `add` **`IT-HUB-07`** in `internal/itest/seam_hub_test.go` and update `internal/itaudit/manifests.go`.
- **Seam protected:** Real compiled `lotan-server` binary configured with `[forge]` (generated RSA test key + loopback fake GitHub REST API), real SQLite `hubstore`, real local bare upstream git repo, and a poisoned `gh` shim on `PATH` (fails the test if ever invoked). Verifies:
  1. `GET /api/v1/repos/{repoId}/prs` mints an App installation token via RS256 JWT and returns PRs without creating any mirror clone in `--workspace-dir` and without calling `gh`.
  2. `POST /api/v1/repos/{repoId}/prs/{number}/closeout` returns `202` and (via `WaitFor` on `GET /api/v1/audit?action=pr.closeout.run`) archives an active OpenSpec change, merges `origin/main`, and fast-forward pushes to the bare upstream without running repository git hooks.
  3. `POST /api/v1/repos/{repoId}/prs/{number}/merge` enforces `patch-only` (`409` without hitting GitHub merge API), then merges via REST `PUT .../pulls/{n}/merge` with `sha` after admin opens the capability window.
  4. A second `lotan-server` process without `[forge]` returns `503` on `/prs`, `/merge`, and `/closeout`.
- **Bindings & manifest:**
  - `IT-HUB-07` binds existing canonical `SpecRefs` (`openspec/specs/lotan/supervisor-server-actions/spec.md#Server-enforced approvals, holds, and untrusted-repo isolation` and `openspec/specs/lotan/supervisor-server-actions/spec.md#Release-train capability gate and PR classification`) plus `Invariant: "wiring:server-forge-pure-go-http"` so `mise run go:it:audit` resolves cleanly on PR branches before OpenSpec archival.
  - `internal/itaudit/manifests.go` upgrades `"GET /api/v1/repos/{repoId}/prs"`, `"POST /api/v1/repos/{repoId}/prs/{number}/merge"`, and `"POST /api/v1/repos/{repoId}/prs/{number}/closeout"` from `unitSupActions` to `"it:IT-HUB-07"`.
- **Budget:** Total Tier-1 scenarios move from 32 to 33 (target 25–45, warn >50); `IT-HUB-07` uses `WaitFor` (zero `time.Sleep`) and completes in <2s against the 15s scenario / 60s suite ceiling.
- **No spec-drift on existing scenarios:** All delta specs use `## ADDED Requirements` only; existing `SpecRefs` (including `IT-TRUST-05`) are unmodified.

---

## 10. `tevel` Coordination Contract

Downstream infrastructure deployment in `tevel` (`infra/instances/prod/lotan-server`) MUST satisfy the following contract:

1. **GitHub App (minimum privilege):**
   - Installed only on the managed repositories (e.g. `lotan`, `tevel`, `zaphon`).
   - Repository permissions: `Contents: Read and write`, `Pull requests: Read and write`, `Actions: Read-only`, `Commit statuses: Read-only` (`Metadata: Read-only` implicit). **Do NOT grant** `Checks`, `Administration`, `Workflows`, or `Secrets`.
2. **Vault & Kubernetes Secret mount:**
   - Store the App's RSA private key PEM in Vault and project it via ExternalSecret into a Kubernetes Secret mounted read-only at e.g. `/etc/lotan/forge/private-key.pem` (readable by UID/GID `65532:65532`). Native Secret volume mounts (with `..data` symlinks) are supported and rotate live without pod restarts.
   - Add `[forge]` to the mounted `--supervisor-config` file:
     ```toml
     [forge]
     app_id = <app-id>
     installation_id = <installation-id>
     private_key_file = "/etc/lotan/forge/private-key.pem"
     repositories = ["lotan", "tevel", "zaphon"]
     ```
3. **PodSecurity & writable `emptyDir` mounts (`cgr.dev/chainguard/git`):**
   - `runAsNonRoot: true`, `runAsUser: 65532`, `runAsGroup: 65532`, `fsGroup: 65532`, `readOnlyRootFilesystem: true`, `allowPrivilegeEscalation: false`, `capabilities.drop: ["ALL"]`.
   - Writable `emptyDir` volumes:
     - `/var/lib/lotan/workspaces` (passed as `--workspace-dir=/var/lib/lotan/workspaces`, e.g. `sizeLimit: 2Gi`)
     - `/tmp` (e.g. `sizeLimit: 256Mi`)
4. **NetworkPolicy egress:**
   - Allow TCP `443` egress from the `lotan-server` pod to `api.github.com` and `github.com` (plus DNS `53/UDP,TCP` to `kube-dns`).
5. **Rollout & rollback:**
   - First roll out the new `lotan-server` image tag with the `emptyDir` mounts and egress policy (without `[forge]`; `/prs` stays `503`).
   - Second add the Secret mount and `[forge]` config block; smoke-test `lotan supervisor pr list --hub-repo tehomio/lotan`.
   - Rollback: remove `[forge]` from `--supervisor-config` (or pin previous image tag); zero DB changes.
