# Architecture

This file is the bird's-eye map of `tehomio/lotan`. It names the binaries, the
boundaries between them, and the packages that own each invariant. For
operator behavior, read [`docs/scheduler.md`](./docs/scheduler.md). For package
reasoning, read each package's `// Package` doc comment.

## 1. Purpose and system context

Lotan keeps a pool of AI agent workers busy on a backlog of work items. The
work items are beads, tracked by the `bd` tracker. The scheduler claims a bead,
creates an isolated Git worktree, starts an agent in a terminal pane, and
watches the result until the agent lands its own pull request.

Two binaries ship from one Go module (`github.com/tehomio/lotan`):

- `lotan` (`cmd/lotan`): the CLI and the dispatch scheduler.
- `lotan-server` (`cmd/lotan-server`): the optional hub. Schedulers report to
  it, and it serves a web dashboard.

The operator uses both. The system depends on these external systems:

| System | Role | Reached through |
|---|---|---|
| `bd` and Dolt | Bead tracker and work queue | `internal/beads` (the `bd` CLI), `internal/doltbeads` (SQL) |
| Git and GitHub | Worktrees, branches, pull requests, CI state, releases | `internal/worktrees`, `internal/forge`, `internal/github`, `internal/update`; on the hub, `internal/hubforge` (REST) and git over HTTPS |
| Pi, Claude, Codex, Agy | Agent harnesses that run inside worker panes, and the LLM harness `lotan supervisor run` drives (Agy by default, or Pi) | `internal/harness`; for the supervisor, `internal/supervisorrun` |
| zellij, herdr, herdr-core, tmux | Terminal multiplexers that host panes | `internal/multiplexer` and its adapters |
| OpenTelemetry (OTLP) collector | Optional trace, metric, and log sink | `internal/telemetry`, `internal/journalotel` |
| HashiCorp Vault | Optional per-lease worker tokens brokered by the hub, and credential rotation primitives | `internal/hubvault`, `internal/hubrotate` |

```mermaid
flowchart LR
  op[Operator] --> cli[lotan CLI and scheduler]
  op -->|HTTP, browser| hub[lotan-server hub]
  cli -->|gRPC Connect stream| hub
  cli -->|bd CLI| bd[(bd tracker)]
  cli -->|git, gh| gh[Git and GitHub]
  cli -->|multiplexer CLI| mux[Terminal multiplexer]
  mux --> worker[Worker pane: lotan worker and agent harness]
  cli -->|OTLP| otel[OTLP collector]
  hub -->|SQL| dolt[(Dolt tracker)]
  hub -->|HTTPS REST and git, never gh| gh
  hub -.->|HTTPS, optional| vault[HashiCorp Vault]
```

## 2. Containers and boundaries

### Processes

| Container | Entry point | Owns |
|---|---|---|
| `lotan` conductor | `cmd/lotan` calling `internal/cli` | Reconcile loop for one repository's fleet |
| `lotan worker` wrapper | `internal/worker`, started by the conductor in each pane | One agent process, its signals, and its resource limits |
| Agent harness | Command from `[worker]` config | The agent's own session |
| `lotan-server` hub | `cmd/lotan-server` calling `internal/hubcmd` | Client registry, bead dispatch, leases, dashboard, epic closeout, the pure-Go GitHub client when a `[forge]` table or `--forge-*` flags configure one, and, with `--supervisor-config`, hosted supervisor flows |

The conductor never starts the agent directly. It starts the worker wrapper,
which journals the agent's lifetime and forwards signals.

### State

- **Journals.** Each run has an append-only JSONL journal. The scheduler and
  the worker both write it. The journal is the only scheduler state.
  `internal/store` replays journals to rebuild the board on every call.
- **Home layout.** Per-repository state lives under `~/.lotan/repos/<repo key>/`.
  Registries and user-wide configuration live under `~/.lotan/`.
- **Tracker.** `bd` owns bead state. The scheduler keeps no second queue.
- **Hub store.** `internal/hubstore` persists repositories, drains, leases,
  token hashes, and supervisor state in SQLite (default) or Postgres.
  Supervisor state covers approvals (`hub_approvals`), an action audit log
  (`hub_action_audit`), per-repository release-train holds
  (`hub_release_train`, patch-only unless set otherwise), per-pull-request
  branch-sync outcomes (`hub_pr_sync_state`), reset counters
  (`hub_reset_counters`), Vault token accessors per lease (`hub_vault_leases`),
  and versioned JSON state documents for hosted supervisor flows keyed by flow
  name and state key (`hub_flow_state`). The `SecurityStore` interface,
  embedded in `hubstore.Store`, persists security findings
  (`hub_security_findings`, unique per repository and fingerprint),
  containment and rotation attempts (`hub_security_rotations`), and periodic
  audit runs (`hub_security_audits`). These tables have no foreign key to
  `hub_repos`, so `OpenSecuritySQLite` can open the same migrations and
  queries as a standalone SQLite security store. `DeleteRepo` deletes a
  repository's security rows in the same transaction. The hub keeps registered
  clients and their last pushed state in memory only.
- **Standalone security store.** With `[supervisor.security] enabled = true`,
  the local supervisor opens one `OpenSecuritySQLite` store per repository at
  `~/.lotan/repos/<repo key>/security.sqlite` (`internal/cli/supervisor_flows.go`),
  with the repository key as its `hub_repo_id`. A repository whose store
  cannot open is skipped for that tick with a log line.

### Protocols

- **Conductor to hub.** One gRPC `HubService` (`proto/lotan/hub/v1/hub.proto`).
  The conductor dials the hub, registers, and holds a bidirectional `Connect`
  stream. The hub never dials the conductor.
- **Browser to hub.** HTTP JSON, a server-sent event stream, and a WebSocket
  for terminal attach. The hub relays each browser action over the client's
  `Connect` stream.
- **Supervisor to hub.** A supervisor holds a gRPC `SupervisorConnect`
  stream and calls the HTTP supervisor action API
  (`internal/hubserver/supervisor_actions.go`). That API covers bead create
  (optionally targeted by `host:` and worker-tag labels and drained), bead
  update and close, pull-request list, merge, closeout, and update-branch,
  release-train read, open, and holds, deploy, approvals list and decide
  (approving a `renovate-merge` card makes the hub merge that PR itself), the
  audit log, and a `ResetBranch` relay to a client. The hub pushes a `SupervisorWake` down
  each stream whose token scope allows the wake's repository, and it does not
  wait for a reply.
- **Alert source to hub.** Grafana Unified Alerting and Alertmanager push
  JSON to `POST /api/v1/alerts/webhook/{source}`
  (`internal/hubserver/alerts_webhook.go`). The hub registers that route only
  when `Options.AlertWebhooks` supplies an `AlertWebhookHandler`. It caps the
  body at 1 MiB and a delivery at 200 alerts, normalizes each alert to a
  `supervisorflows.AlertsFeedMessage`, and passes the batch to the handler's
  `Ingest`. `internal/hubcmd` supplies that handler only when the `alerts` flow
  is enabled and `[alerts.webhooks.*]` declares a webhook. Its `Ingest` feeds
  the hosted `alerts` flow through `hubsupervisor.Host.IngestAlertWebhook`.
- **Security scanner to hub.** A scanner or CI job pushes a report to
  `POST /api/v1/security/ingest/{source}` (`internal/hubserver/security.go`).
  The route is always registered. It parses the body with `internal/security`
  (`generic`, `govulncheck`, `trivy`, `gitleaks` or `sarif`, defaulting to the
  source's configured format) and resolves the repository from `hub_repo_id`
  or the findings. With `Options.SecurityWebhooks`, which `internal/hubcmd`
  supplies only when `[security.ingest.webhooks.*]` declares a webhook,
  `hubsupervisor.Host.IngestSecurityFindings` stores the batch and runs one
  `security` flow triage pass at once. Without it, the hub stores the scrubbed
  findings directly and triage waits for a tick. The same file serves the
  repository security summary, findings, finding, and rotations reads, a
  manual rotation (`POST .../security/rotate`) and an on-demand AppSec audit
  (`POST .../security/audit`). A change to a repository's findings,
  rotations or audits publishes a `security` event on the SSE stream.
- **Hub listener.** One port carries gRPC (HTTP/2 without TLS) and the HTTP mux.
  `internal/hubserver` routes by content type.
- **Hub to Dolt.** `internal/doltbeads` speaks the MySQL wire protocol.
  Worker-mode hubs select and claim beads there without the `bd` binary.
- **Hub to Vault.** `internal/hubvault` calls Vault's HTTP API (token, KV v2,
  AppRole secret id and lease revocation endpoints) through `internal/netutil`,
  with no `vault` binary. It never follows redirects and never disables TLS
  verification. `ValidateVaultPath` refuses any mount, path, role or lease id
  that could change the addressed URL before one is built.
- **Conductor to herdr-core.** `internal/hcrpc` speaks JSON-RPC 2.0 over a
  unix socket for terminal list, start, attach, and kill.
- **Supervisor to its LLM harness.** `lotan supervisor run` spawns the
  harness that `[supervisor.runtime] harness` names and drives it over stdio
  (`internal/supervisorrun`). `agy`, the default, runs `agy acp` and speaks
  ACP (JSON-RPC 2.0). Its `session/new` call appends a system prompt that
  names the `lotan-supervisor.md` skill file to follow. `pi` is opt-in and
  runs `pi --mode rpc`.

### Trust boundaries

- **Hub credentials.** `internal/hubserver` authenticates gRPC and HTTP
  callers with a bearer token from a private token file or with per-worker
  tokens. `internal/hubstore` stores token hashes only, each with a `worker`,
  `admin`, or `supervisor` role. For Vault it stores token accessors, never
  token values. A minted lease token travels once, inside the worker's
  `DispatchLease`, and the hub never logs or persists it. The worker's
  `internal/scheduler` stages it as a mode-0600 `vault-token-*` file, unique
  per lease, in the run's state directory. It passes only that path to
  `internal/worker`. `internal/worker` exports `VAULT_TOKEN_FILE`,
  `VAULT_ADDR`, and `VAULT_NAMESPACE` to the leased agent alone and drops any
  inherited `VAULT_TOKEN`. The token never enters argv, the journal, a report,
  or the run directory's archive. `internal/worker` removes the file when the
  agent exits. `internal/scheduler` removes it when the lease ends or aborts or
  the start fails. Workers use only gRPC
  `Register` and `Connect`. Supervisors
  use only gRPC `SupervisorConnect` and an allowlist of HTTP routes, limited
  to the token's repositories. Token administration, client forget, approval
  decisions, release-train open and holds, and manual security rotation are
  human-only (admin). Each
  supervisor action re-checks the repository scope in its handler, and a
  supervisor may reset a branch only `MaxBranchResets` times (default 1)
  before an admin must override. The
  `--insecure-no-auth` flag disables authentication, and the hub serves no TLS.
  Run it on a trusted network.
- **Alert webhook credential.** A per-source webhook Bearer secret
  (`RoleWebhook`) is checked by `AlertWebhookHandler.Authenticate` in constant
  time. It is valid only on `POST /api/v1/alerts/webhook/{source}` for its own
  source. `httpPrincipal` and `grpcPrincipal` never consult it, so it opens no
  other route or stream. That route also admits an admin token, and a
  supervisor token whose repository scope `AllowsSupervisor` accepts for the
  source. A worker token gets `403`.
- **Security webhook credential.** A per-source Bearer secret from
  `[security.ingest.webhooks.<source>]` (`RoleWebhook`) is checked by
  `hubsupervisor.SecurityWebhookRegistry.Authenticate` in constant time. The
  registry re-reads `secret_file` or `secret_env` on every call, so a rotated
  mounted secret applies without a restart. The credential is valid only on
  `POST /api/v1/security/ingest/{source}` for its own source and, when `repos`
  is set, only for those repositories. `httpPrincipal` and `grpcPrincipal`
  never consult it. That route also admits an admin token, and a supervisor
  token scoped to the source's repositories and the target repository. A
  worker token gets `403`.
- **Server supervisor config.** Vault access, deploy adapters, hosted flows,
  guardrails, alert sources and webhook secrets, the `[security]` flow settings,
  security ingest webhooks and rotation adapters and rules, per-repository flow
  and security overrides, the release-train watcher, branch sync, and the
  dependency-update matcher
  come only from the operator's own `--supervisor-config` TOML
  (`internal/hubcmd`), never from a repository. `[release_train]` sets
  `watch`, `watch_interval`, `sync_held_prs` (default on), and
  `sync_interval`. `[dependencies]` sets the `authors` and `labels` that mark a
  dependency-update pull request (default `renovate[bot]` and
  `dependabot[bot]`). Without the file the hub mints no Vault tokens, runs no
  deploys, and hosts no flows. With a configured server forge it still runs
  the branch syncer on these defaults.
- **Agent sandbox.** `internal/sandbox` optionally wraps the agent in macOS
  Seatbelt, Linux bubblewrap, or an operator command prefix. It denies the
  private `~/.lotan` roots and masks credential locations. On Linux, network
  `isolated` runs bubblewrap inside rootless `pasta` (passt), which gives each
  agent its own network namespace. Only the `allow_host_ports` loopback ports
  and a loopback `[tracker] server_port` are bridged in, never the local
  `lotan-server` port, and a loopback host resolver is reached through a
  forwarded DNS address. `lotan init --stealth` sets `isolated` by default
  when both bubblewrap and `pasta` are present. `lotan worker` starts
  that wrapper in its own process group and signals the whole group, so no
  agent outlives its pane.
- **Eval credentials.** `skill`, `persona`, and `context eval run` without
  `--key-env` seed each trial with an access-only copy of the operator's Pi
  login (`internal/evalcore`). Refresh tokens are blanked, `!command` keys are
  dropped, and the copy is removed when pi exits. Every secret in the host
  store is masked in trial records. Only the host `pi auth` refreshes a token.
  Trials are not sandboxed. See
  [the decision record](./.agents/docs/decisions/eval-host-pi-login.md).
- **Supervisor launch environment.** A multiplexer daemon does not pass the
  caller's environment to a new pane. `lotan supervisor start` therefore writes
  a filtered copy to a `0600` launch-env file. That file lives under
  `~/.lotan/supervisor` (`internal/supervisor`). Argv carries only the file's
  path, never a value. The pane first runs the hidden `lotan _supervisor-exec`
  wrapper (`internal/cli`). The wrapper loads the file, unlinks it, and execs
  the configured command. A denylist withholds pane markers and the worker-pane
  wire variables. The environment never reaches the registry, runtime state,
  transcripts, or the hub. Worker panes stay isolated by
  `[worker.env_policy]`. See
  [the handoff reference](./docs/scheduler-enterprise.md#caller-environment-handoff).
- **Untrusted text.** Pull-request review feedback and worker-controlled text
  are untrusted. `internal/term` scrubs terminal control characters, and
  `internal/scheduler` sanitizes review feedback before an agent sees it.
- **Merge authority.** The scheduler never merges a pull request
  (`NO MERGE BY DESIGN`). `internal/forge` and `internal/github` have no merge
  method. `internal/supervisorforge/boundary_test.go` keeps the merge-capable
  `internal/supervisorforge` out of the scheduler's import graph. The pane that
  wrote a change lands it. The one scheduler-side exception is
  `internal/update`, which requests auto-squash-merge only on its own
  asset-update pull request; the forge's branch rules decide when it lands.
  With `[server] enabled = true` the supervisor is thin, and `lotan-server`
  holds the deterministic merge and deploy backends. With `[server] enabled =
  false`, `lotan supervisor run` runs every deterministic flow locally and
  merges through `internal/supervisorforge`. The local supervisor implements
  that boundary with `gh`, and the hub implements it with `internal/hubforge`.
  `internal/hubcloseout` runs the `CheckMerge` release-train gate before every
  hub merge. Every supervisor merge names the reviewed head SHA, and the forge
  refuses a moved head.
- **Supervisor role.** A `RoleSupervisor` token (`internal/hubstore`, checked in
  `internal/hubserver/auth.go`) reaches the `SupervisorConnect` stream and the
  supervisor action routes, limited to its repositories. Release-train opens and
  holds, approval decisions and token administration need the admin role. The
  thin supervisor LLM runs `lotan supervisor` subcommands only. It runs no local
  `gh`, `bd`, `vault` or `ssh`, and it holds no Vault token.
- **Vault lease brokering.** `internal/hubvault` mints a policy-scoped,
  non-renewable token per lease. `internal/hubdispatch` revokes it when the lease
  ends. No supervisor action or flow returns a Vault token to a caller.
- **Credential rotation.** `internal/hubcmd` builds one `hubrotate.Executor`
  when `[security.rotation.rules.*]` declares a rule. The hub calls it for the
  admin rotate route and an approved `security-rotate` card, and the hosted
  `security` flow calls it through `HubSecurityAdapter` for `auto_rotate`
  rules. `internal/hubrotate` rotates with the server's own
  Vault token through `internal/hubvault`, or runs a trusted adapter argv
  through `internal/process` without a shell. An adapter inherits only an
  allowlist of ambient variables (never `GH_TOKEN` or `VAULT_TOKEN`), its own
  `env`, and the `LOTAN_*` rotation context. An adapter that names a
  `vault_policy` gets a token minted for that run and revoked when it ends.
  The executor scrubs that token and every newly generated secret from the
  bounded output and errors it returns. `internal/hubvault` keeps secret bytes
  and Vault response bodies out of its errors.
- **Untrusted repository isolation.** The hub runs no repository-controlled code
  from a checkout. `internal/hubcloseout` keeps bare, full (never partial) mirrors
  (`Mirrors`) and re-clones any partial mirror on sync, so a merge never
  lazily fetches blobs without forge auth. It runs git with hooks disabled
  and works in ephemeral detached worktrees.
  `internal/hubdeploy` runs only adapters from the server's own
  `--supervisor-config`, and `internal/hubrotate` runs only the rotation rules
  and adapters in its `[security.rotation.*]` tables. No repository, branch or
  mirror supplies an adapter or a rule.
  `NormalizeMirrorRemoteURL` rewrites SSH and empty mirror remotes to
  `https://<host>/<owner>/<repo>.git`. It refuses URLs with embedded userinfo
  or control characters. Forge auth reaches git only as an origin-scoped
  `http.<origin>.extraHeader` in `GIT_CONFIG_*` environment variables, never in
  argv, `.git/config` or an error.
- **Server forge (GitHub REST).** `internal/hubforge` is the hub's only GitHub
  client, and it speaks HTTPS REST. It authenticates with exactly one of a
  GitHub App installation token, a `token_file`, or a `token_env`. The App
  mode signs an RS256 JWT with `private_key_file` and can scope the token to a
  `repositories` allowlist. `internal/hubforge` never runs `gh`, follows no
  redirect with credentials attached, and scrubs secrets from every error.
  REST `GET` reads go through a bounded in-memory ETag cache and send
  `If-None-Match`, so a `304` serves the cached body.
  Without a configured forge the PR routes answer `503`.
- **Async PR closeout.** `POST /api/v1/repos/{repoId}/prs/{number}/closeout`
  answers `202` and runs `hubcloseout.PRCloseoutWorker` in the background,
  deduplicated per `(repo, PR)`. It archives an active OpenSpec change
  Go-natively, merges `origin/<default>` without rebasing, and fast-forward
  pushes the PR head branch. It never merges the PR, and it emits a supervisor
  wake on refusal or conflict. Shutdown drains the worker.

### Embedded assets

Two generated artifacts ship inside the binaries. Neither is committed to Git.
`mise run go:generate` builds both, and a bare `go build` in a fresh checkout
does not compile.

- **`payload.tar.gz`.** `internal/payload` embeds a deterministic gzip tar of
  the agent-asset suite: `.lotan/` personas, skills, workflows, schemas,
  scripts, adapter inputs, and `.beads/formulas`. The `lotan` commands `init`,
  `verify`, and `update` install and check it. `internal/adapters` renders the
  harness adapters from it. In a Git checkout, `lotan update` and the loop's
  release watch never write the repo scope's tracked assets in place.
  `internal/update` reconciles them in a temporary detached worktree at the
  base ref, pushes branch `lotan/update-assets-<version>`, opens or reuses a
  pull request with `gh`, and requests auto-squash-merge. Local copies are
  never committed and are refreshed in place in the primary checkout
  (`install.ReconcileLocal`): materialized overlay formulas, untracked by
  contract, and every payload path the checkout gitignores and does not track.
  A base ref that gitignores the payload roots (`.lotan/`, the core formulas)
  but tracks the rendered `.agents/` adapters holds a split install: its
  tracked half is published through the pull request
  (`install.ReconcileInstalled`) and its ignored half is reconciled in place.
  The user scope, and a root outside Git or whose base ref holds no install,
  are reconciled in place — the latter only while the checkout tracks none of
  the payload's files; otherwise nothing is modified or recorded.
- **Hub dashboard.** `internal/hubui` embeds the built React single-page app
  from `internal/hubui/web` (`dist/`). The hub serves it. `--ui-dir` serves a
  bundle from disk instead.

## 3. Core components and code map

`cmd/lotan` and `cmd/lotan-server` are thin `main` packages that stamp a
version and call `internal/cli` and `internal/hubcmd`. The `internal/`
directory is the full inventory. The groups below name the packages that
answer "where does X live?".

### Foundations

| Package | Owns |
|---|---|
| `internal/errs` | Deliberate error kinds; every kind matches `ErrScheduler` under `errors.Is` |
| `internal/config`, `internal/lifecycleconfig` | Layered TOML and environment configuration; the lifecycle declaration, which never runs configured commands |
| `internal/events`, `internal/journal` | The event vocabulary and the locked, append-only JSONL journal |
| `internal/model`, `internal/store` | Run state folded from journals, and the board built by replay |
| `internal/term`, `internal/strictjson`, `internal/fspath` | Terminal-safety scrubs, single-value JSON decoding, path helpers |

### External-process boundary

| Package | Owns |
|---|---|
| `internal/process` | The `Runner` seam for calls to `bd`, `git`, `gh`, and multiplexers; its recording fake |
| `internal/beads`, `internal/doltbeads` | The tracker client: CLI-backed and direct Dolt SQL |
| `internal/github`, `internal/forge` | Read-only pull-request and CI state; the forge-neutral interface the scheduler uses |
| `internal/worktrees`, `internal/worktreesweep` | Per-run worktrees; reaping of leftovers with a hidden-ref save |
| `internal/multiplexer` | The backend-neutral pane contract; a leaf package |
| `internal/zellij`, `internal/herdr`, `internal/herdrcore`, `internal/tmux`, `internal/headless` | One multiplexer adapter each; `headless` runs detached subprocesses |
| `internal/harness`, `internal/sandbox` | Harness command templating and environment; OS sandbox wrappers |

### Scheduler

| Package | Owns |
|---|---|
| `internal/scheduler` | The reconcile tick: ordered, idempotent phases over panes, `bd`, and forge state |
| `internal/conductor`, `internal/election` | One process per fleet; a leaderless `flock` election with no handoff |
| `internal/selection`, `internal/drains`, `internal/balance` | Which beads may start, drain admission, and per-domain pane budgets |
| `internal/throttle`, `internal/usage`, `internal/budget`, `internal/pressure` | Fleet sizing from subscription usage, API spend caps, memory pressure, and the disk hold |
| `internal/disk` | Disk hygiene: filesystem probes, a two-tier hysteresis policy, reclaim (caches, Git maintenance, archives, `/tmp`) under a host-wide lock, and the persisted `disk-state.json`; the tick reaches it through the `scheduler.DiskHygiene` seam |
| `internal/worker`, `internal/worktrees` | The pane wrapper and the worktree it runs in |
| `internal/health`, `internal/reload`, `internal/notify` | Failing-tick records, restart on binary change, operator notification |
| `internal/closeout` | The epic closeout gate, shared with the hub |

### Hub

| Package | Owns |
|---|---|
| `internal/hubserver` | The gRPC service, HTTP mux, authentication, relay of requests and terminal bytes, the audited supervisor action API, the push alert webhook route and its `AlertWebhookHandler` seam, the security ingest, read, rotate and audit routes and their `SecurityWebhookHandler`, `SecurityRotator` and `SecurityAuditor` seams, execution of approved `security-cve-merge` and `security-rotate` cards, and supervisor wake delivery |
| `internal/hubclient` | The conductor's best-effort connection to the hub, and the local handling of relayed hub requests, including a guarded branch reset |
| `internal/hubdispatch` | Lease broker: sweep, route by capability and by `host:` labels against the host name a client registered with, lease, claim, and push; optional per-lease Vault token hook |
| `internal/hubvault` | Vault client: server-token self-renewal, per-lease token mint, and revoke by accessor; rotation primitives (KV v2 key replacement with check-and-set, AppRole secret-id generation and accessor destroy, lease revocation) |
| `internal/hubstore` | Persistent store with database-enforced lease invariants |
| `internal/hubcloseout` | Server-side epic closeout over bare Git mirrors: hookless archive worktrees, lease-guarded push, release-train-gated pull-request merge, and the async PR closeout worker |
| `internal/hubforge` | The hub's pure-Go GitHub REST client (GitHub App, `token_file` or `token_env` credentials): PR list and merge, `UpdateBranch`/`BranchHeadSHA`, supervisor PR and release calls, and the server-side forge read view; no `gh`, and `internal/scheduler` never imports it |
| `internal/hubsupervisor` | Server-hosted supervisor flow host: runs the enabled subset of the `vault`, `alerts`, `unblock`, `closeout`, `renovate`, `deploy` and `security` flows, the silent `ReleaseTrainWatcher` (returns a repo to `patch-only` on `.0` tags with audit and SSE, no approval card), and `BranchSyncer` (continuous branch sync for held PRs) on server-native adapters, beside the dispatcher and closeout runner over the same bare mirrors. It also owns `HubActionRelay` (guarded hub drain admission), `WebhookRegistry` (alert webhook secrets and scope), `SecurityWebhookRegistry` (security ingest webhook secrets and repository scope), `HubSecurityAdapter` (the hosted `security` flow's beads in Dolt, `security-cve-merge` and `security-rotate` cards in `hub_approvals`, `auto_rotate` rotations through `internal/hubrotate`, bare-mirror reads, and the on-demand audit), `DeployRunner` (runs a deploy once its approval is decided) and `HubRenovateApprovals` (creates and withdraws `renovate-merge` cards in `hub_approvals`, with an SSE `approvals` update) |
| `internal/releasetrain` | Standard-library-only pull-request classification for the release-train gate (Conventional Commit titles; Release Please PRs by title version, with major or ambiguous versions failing closed to `ClassReleaseMajor`) and the `DepMatcher` for dependency-update PRs |
| `internal/hubdeploy` | Trusted deploy executor: runs only adapters from the server's own `--supervisor-config`, refuses on `deploy_hold` or missing approval, and runs argv without a shell under a scrubbed environment |
| `internal/hubrotate` | Trusted credential-rotation executor: runs one `[security.rotation.rules.*]` rule from the server's own `--supervisor-config` through a Vault-native backend (`vault_kv_v2`, `vault_approle`, `vault_lease_revoke`) or an `adapter` command, then the adapter's `verify_command`; a Result's status stays within the `hub_security_rotations` enum (a failed verification is `failed` with `VerifyPassed` false). Like `internal/hubdeploy`, it takes last run, approval state and force as `Request` inputs and opens neither the hub store nor the HTTP layer; `internal/hubserver` and `internal/hubsupervisor` call it and record each result in `hub_security_rotations` |
| `internal/supervisorflows` | Deterministic supervisor flows (closeout, renovate, alerts, unblock, deploy, self_release, security) that run without an LLM wake. `RenovateFlow` raises a `renovate-merge` approval card through its `RenovateApprovals` interface for a guardrail-blocked or green major PR, pinned to repo, PR number, head SHA, merge method and gate, and withdraws a pending card once its PR closes, merges, or moves to a new head. `SecurityFlow`, enabled locally by `[supervisor.security]` and on the hub by `[flows.security]`, polls GitHub Dependabot and Secret Scanning alerts into a `SecurityStore`, triages CVEs at or above `min_severity` against fix PRs, contains secret leaks, runs scheduled rotations and files the opt-in AppSec audit bead. Its `SecurityApprovals` (`security-cve-merge`, `security-rotate` cards) and `SecurityRotator` seams are nil in the local supervisor and backed by `HubSecurityAdapter` on the hub; with `poll_github = false` the hub runs it webhook-only, without a forge |
| `internal/supervisorforge` | The supervisor's write boundary (head-SHA-pinned merge, pull-request edits, release reads), implemented by `gh` in the local supervisor and by `internal/hubforge` on the hub; the scheduler never imports it |
| `internal/hubpb` | Generated protobuf code (gitignored) |
| `internal/webview`, `internal/hubui` | The board view the client pushes; the embedded dashboard |

### Asset suite and tooling

| Package | Owns |
|---|---|
| `internal/payload`, `internal/install`, `internal/update` | The embedded payload, its install scopes, and verified self-update |
| `internal/adapters`, `internal/overlay`, `internal/tiers` | Harness adapter rendering, layered overlays, and the agent tier ladder |
| `internal/telemetry`, `internal/journalotel`, `internal/sessiontrace` | OTLP providers, journal-to-log mirroring, and run spans |
| `internal/skillaudit`, `internal/personaaudit`, `internal/contextaudit` and their `*lint`, `*test`, `*eval`, `*std` siblings | Offline audits of skills, personas, and context files |

## 4. Cross-cutting contracts and error-handling strategy

### Recovery by replay

Every tick is a full reconciliation. It compares the world with the journals
and emits only the difference. Nothing lives in memory between ticks. A killed
conductor restarts with the same knowledge, and `internal/reload` reuses this
property to re-exec the loop when its binary changes.

### Refuse or degrade

One rule, stated in `internal/errs`, governs adapters:

- **Refuse** where a plausible but wrong value would otherwise be invented. The
  adapter returns an `errs` kind.
- **Degrade** where "nothing" is a legitimate answer. The adapter returns an
  absent or unknown value.

Examples: `internal/github` reports "no reporter has spoken" as unknown, never
green. `internal/sandbox` refuses to start when a requested backend is
unavailable instead of running the agent unsandboxed.

### Error propagation

- `internal/errs` kinds cover configuration, `bd`, zellij, herdr, herdr-core,
  and missing runs. `errs.Wrap` adds a kind while keeping the cause.
- `internal/beads` adds `ErrTransport`, `ErrUnreachable`, and `ErrNotFound` so
  callers tell a possibly-landed write from a request that never arrived.
- `internal/process` caps each captured stream at 64 MiB and kills the process
  group on timeout. `Describe` bounds failure text.
- `internal/cli` maps outcomes to exit codes: 0 success, 1 a conductor tick
  failed, 2 usage or configuration refusal.

### Fail closed

- A requested sandbox that cannot be provided is an error. Network
  `isolated` is refused on macOS Seatbelt, which has no per-process network
  namespace, and on Linux when `pasta` is missing.
- While a monitored mount stays below the disk hard floor after reclaim, the
  scheduler starts no new spawn and accepts no hub-worker lease. It never
  kills, signals, or parks a running worker. The hold lifts only when free
  space recovers past the hard floor plus hysteresis.
- `lotan update` verifies the checksum before it executes a candidate binary,
  and never downgrades.
- `internal/reload` never re-execs into a binary or configuration that would
  not start.
- A worker that reports or renews an expired, reassigned, or unknown lease
  receives `AbortLease`. That abort does not change the tracker.
- `lotan _supervisor-exec` refuses, with exit 2, an unsafe launch-env file:
  wrong directory, symlink, foreign owner, or not `0600`. It leaves that file
  in place. It unlinks a verified file before validating content. A corrupt,
  oversized, or foreign-supervisor file is consumed, then refused.
- `internal/hubserver` refuses a repository-scoped supervisor request whose
  repository, client, or lease it cannot resolve, and any non-canonical path
  (empty, dot, trailing or double-slash segments). An escaped slash stays inside
  its path segment, so it cannot shift the segments the policy reads.
- `lotan-server serve` refuses to start, with exit 2 and before it opens the
  hub store, on an invalid `--supervisor-config`. Refusals include an unknown
  key or flow name, a Vault setting that fails validation, and an alert source
  with `transport = "command"`. They also include an enabled flow without its
  backend: `alerts` without an enabled source or webhook, and `closeout` or
  `renovate` without a server forge (`SupervisorConfig.ValidateWithRuntime`).
  The `security` flow with `poll_github` on and no server forge is refused
  too. So are an out-of-range `[security]` setting, a security webhook without
  exactly one of `secret_file` and `secret_env`, and a rotation rule whose
  adapter is undeclared, whose Vault backend or adapter `vault_policy` has no
  `[vault]` table, or whose `vault_approle` adapter lacks `verify_command`.
- `lotan-server serve` refuses to start when both a `[forge]` table and
  `--forge-*` settings configure the server forge, or when `hubforge.New`
  rejects a mixed or incomplete credential mode.
- The PR merge and closeout routes answer `409` and act on nothing when the
  head moved or the release-train gate refuses.
- Approving a `renovate-merge` card (admin-only
  `POST /api/v1/approvals/{approvalId}/decide`) runs every pre-check before it records
  the decision: a pinned payload that `ParseRenovateApprovalDetails` accepts
  and that matches the card, a configured forge, the PR still open at the
  approved head SHA, merge readiness, and `hubcloseout.CheckMerge` with
  `HumanOverride`. Any refusal leaves the card pending, so the operator can
  retry. Once recorded, the hub merges pinned to that head and method and
  audits `approval.decide` and `pr.merge`. Only a `MergePR` failure after the
  decision leaves the card approved with the PR unmerged. Approving a
  `security-cve-merge` card runs the same head-SHA-pinned path, with the
  advisory ID in its audit detail.
- Approving a `security-rotate` card refuses, leaving it pending, when no
  rotation executor is configured (503), the payload does not match the
  card (409), or the rule's `repos` scope excludes the repository (403). Once
  recorded, the hub runs the rule with an approved approval
  and records the result in `hub_security_rotations`: a cooldown answers 409,
  an unknown rule 404, and an executor failure 502, each with the card
  approved. Rejecting the card marks its pending rotation `rejected`.
- The security ingest route answers `401` to a missing or unmatched
  credential, `403` to a worker, an out-of-scope supervisor, a webhook
  outside its `repos`, or an unknown repository for non-admin callers, `413` to
  a body over 4 MiB, `400` to an unknown or mismatched webhook format,
  a parse error, more than 500 findings, a missing repository, or a finding
  that looks like a raw credential (`secret-echo-blocked`), `404` to an
  unknown repository for an admin caller, and `503` when the webhook secret
  cannot be loaded. Non-admin ingest is report-only (forced `open` status), and
  webhook findings bind `source` to the authenticated path segment.
  A refusal before ingest stores nothing. Ingest stores findings one at a
  time, so a batch refused midway keeps the findings stored before the
  refused one. Every call records a `security.ingest` row in
  `hub_action_audit`, best effort. Error text in responses, audit rows and
  rotation records passes through `internal/security` scrubbing.
- The admin rotate route answers `503` without a rotation executor, `403` when
  the rule's `repos` scope excludes the repository, `404` to
  an unknown rule or adapter, `409` to an unelapsed cooldown, and `502` to a
  failed rotation. The admin call counts as the approval, and it passes the
  cooldown only when the request sets `force`. A cooldown refusal or failed
  run is still recorded in `hub_security_rotations`.
- The shared Renovate and deploy guardrail (`guardrailHit`) treats a path as
  secret material when a path segment is `secret` or `secrets`, or the
  basename contains `secret` or `.sops` or ends in `.pem` or `.key`. A directory whose name
  merely contains `secret` does not trip it. A refused or conflicting PR closeout
  run emits a supervisor wake.
- The alert webhook route answers `401` to a missing or unmatched secret,
  `403` to a worker or out-of-scope supervisor, `413` to a body over 1 MiB,
  `400` to invalid JSON, a missing `alerts` array, more than 200 alerts, or an
  alert whose status is neither `firing` nor `resolved`, and `503` when the
  handler cannot authenticate or authorize. Each refusal ingests nothing. An
  `Ingest` error answers 500. Every call records an `alert.webhook` row in
  `hub_action_audit`, best effort: a failed audit write is logged and never
  changes the response.
- A supervisor action route whose backend the server was not given (tracker
  writer, pull requests, closeout, deployer) answers 503 and acts on nothing.
- `SecurityFlow` is zero-echo: findings pass through `internal/security`
  scrubbing before they are stored, and its beads and wakes carry only a
  finding's fingerprint and coordinates, never a secret value. On the hub,
  `HubSecurityAdapter` refuses a bead or approval card whose text looks like a
  raw credential. An active leak gets one P0 `needs-human` bead and an urgent
  wake on every tick until the leak is contained or fixed, with no deploy hold
  and no history rewrite. A rotation runs at once only for an `auto_rotate`
  rule with a rotator and an elapsed cooldown. Any other rotation is recorded
  as pending approval behind a `security-rotate` card; with no approvals surface it is not attempted, and
  the leak keeps its bead and urgent wake.
- Every supervisor action records an `ok`, `denied`, or `failed` row in
  `hub_action_audit`. Refusals and failures are audited best effort. A
  successful action is audited after it runs, so an audit write that fails
  answers 500 `audit-failed`. The action stays applied and is reported, not
  hidden.
- A branch reset spends its `hub_reset_counters` budget before the relay, so a
  reset that dies midway is never retried without bound.
- When a Vault broker is configured, a lease whose token cannot be minted or
  whose accessor cannot be recorded is not dispatched. The hub releases the
  bead, and it revokes a minted token it failed to record. A failed mint
  stops dispatch for that tick, so a Vault outage costs one attempt per tick.
  `hubvault.ErrReauth` marks a server Vault token that only an operator can
  fix. A worker that cannot stage a lease's token refuses the lease.
- `internal/hubrotate` refuses, before it changes anything, an unknown rule or
  adapter, an unsafe request, a rule whose `rotation_cooldown` (5m to 168h,
  default 1h) has not elapsed unless an admin forced it
  (`ErrRotationCooldown`), and a rule that is not `auto_rotate` without an
  approved approval (`ErrApprovalRequired`). A force never stands in for an
  approval. It destroys an AppRole's previous secret-id accessor only after
  `verify_command` passes, so a failed verification leaves the old credential
  usable. `hubvault.RotateKVv2Secret` writes with check-and-set and gives up
  after three conflicting attempts with `ErrCASConflict`, having rotated
  nothing.
- `internal/hubclient` refuses a relayed `ResetBranch` for the default branch
  (`main`, `master`, the `[worktree] base_ref` branch, or the remote's `HEAD`)
  or for a branch whose checked-out worktree has uncommitted changes. A refusal
  changes nothing.
- Security-record writes in `internal/hubstore` are zero-echo. Each upsert
  of a finding, rotation, or audit checks its text fields against
  `internal/redact` credential signatures before it writes. A match returns
  `ErrSecretEchoBlocked` and persists nothing.

### Warn and continue

- **Hub connection.** `internal/hubclient` costs one warning per outage and
  reconnects with capped exponential backoff. It never blocks ticks and never
  changes their exit code.
- **Telemetry.** `internal/telemetry` is never fatal. Without an OTLP endpoint
  it touches no network. A failure prints at most one stderr line.
- **Notifications.** `internal/notify` never returns an error to the caller.
- **Supervisor launch environment.** A missing launch-env file, for example
  after a pane respawn, costs one warning. The supervisor command then starts
  without the caller's environment. The stale-file sweep in
  `lotan supervisor start` reports refused entries as warnings and leaves them
  in place.
- **Worktree sweep.** `internal/worktreesweep` failures become report errors
  and never fail the tick.
- **Disk hygiene.** A disk pass that cannot measure becomes a report error and
  never fails the tick. It keeps the previous disk hold, because an unmeasured
  disk is no evidence that it recovered. A failed `disk.hold_entered` or
  `disk.hold_cleared` journal write is also a report error; the hold lives in
  `disk-state.json`, not in the journal.
- **Vault revocation.** `internal/hubdispatch` revokes a lease's Vault
  accessor on every terminal path: report, abort, refusal, ack timeout, and
  expiry. Revocation and the sweep run after the dispatcher releases its lock,
  so a Vault outage never stalls worker streams. A failed revocation is logged,
  and the sweep on each tick retries every accessor whose lease has ended. The token TTL bounds any token the hub
  never recorded.
- **Branch sync.** `BranchSyncer` in `internal/hubsupervisor` pins each
  update-branch call to the PR head. A failing repository does not stop the
  others. A merge conflict is recorded in `hub_pr_sync_state` for its (head,
  base) pair, wakes once (`branch-sync-conflict`), and is not retried until
  either SHA moves. A forge rate limit (`supervisorforge.RateLimitError`) ends
  the tick and pauses the syncer until the forge's retry time. Any other forge
  error is recorded as `failed` with a scrubbed message and audited, and the
  next tick retries after a cooldown. The manual update-branch route maps the
  same cases to `409`, `429` with `Retry-After`, and `502`.
- **Forge rate limits.** A `hubforge.Client` keeps one backoff for its whole
  installation. A `429`, a rate-limited `403`, or a near-exhausted
  `X-RateLimit-Remaining` sets it until the forge's reset time. Until then,
  every call fails fast with `supervisorforge.RateLimitError` and sends nothing
  to GitHub. The epic closeout runner (`internal/hubcloseout`) and
  `CloseoutFlow` (`internal/supervisorflows`) treat that error like the branch
  syncer does: they end the tick cleanly and skip ticks until the retry time.
  `CloseoutFlow` lists a repository's open PRs at most once per tick.
- **Security ingest and rotation records.** A pushed batch that is stored
  but whose immediate `security` triage pass fails is still answered 200; the
  failure is logged and the next tick triages it. A rotation result whose
  `hub_security_rotations` write fails is logged, and the response still
  reports the rotation. A rotation run by the hosted flow is audited as
  `security.rotate` best effort.
- **Supervisor wakes.** `SendSupervisorWake` returns `ErrSupervisorOffline`
  when no permitted supervisor is connected, so the caller can buffer the
  wake. An approval-decided wake that is not delivered is only logged.
- **Failing ticks.** `internal/health` records one failure and one recovery
  event per episode, so a persistent failure does not grow the journal.
- **Asset-update publishing.** When `internal/update` is offline, has no
  remote, lacks an authenticated `gh`, or fails to push or open the pull
  request, it keeps the commit on the local branch, warns, and leaves the
  primary checkout clean. It does not advance the release record, so the
  release watch retries at its next check and a later `lotan update`
  publishes again. If auto-merge cannot be enabled, the update warns and
  leaves the pull request open for review.

### Durability and concurrency

- **Journals.** Appends take an exclusive `flock` and seek to the end. A torn
  final line is skipped on read. Journals are Unix-only.
- **Conductor election.** A held `flock` file descriptor is the lease. The
  kernel releases it on any exit. A hung conductor keeps the lock by design.
- **Hub leases.** `internal/hubstore` enforces one live lease per bead and
  increments the fencing token in the inserting statement. Migrations are
  numbered and forward-only, with shared DDL plus per-dialect statements in one
  transaction. Migration v5 adds the three `hub_security_*` tables. A decided approval never reopens: the first decision wins. A
  `renovate-merge` card ID derives from repo, PR number, and head SHA, so a
  rejected card never reappears for the same head. The
  hub assumes one active writer per store.
- **Hub dispatch.** `internal/hubdispatch` serializes every store and tracker
  operation under one mutex. It expires unacknowledged and unrenewed leases and
  releases the bead with a handoff note.
- **Bead close ownership.** The hub claims a leased bead in Dolt as
  `lotan-hub`, and `internal/worker` exports `LOTAN_HUB_LEASE` and
  `BEADS_ACTOR=lotan-hub` to a hub-leased agent, so the agent's `bd` and
  `.lotan/scripts/bead_tracker.py` close or release the bead under the hub's
  actor. A standalone run never inherits `LOTAN_HUB_LEASE`. The hub stays the
  backstop: on a `completed` lease report it closes a non-research bead that
  is still open and leaves a closed bead alone, so a close from both sides is
  idempotent. If the tracker write fails, the hub logs it and leaves the lease
  live, and expiry later releases the bead with a handoff note.
- **Bead create and drain.** A supervisor bead create with a drain writes the
  bead to Dolt and then the drain to the hub store, with no transaction across
  the two stores. If the drain write fails, the bead remains and the request
  fails with an error that names it.
- **Tracker commits.** `internal/tracker` makes tracker state durable at commit
  points and never pushes.

## 5. Architectural invariants and non-goals

### Invariants

- The journal is the only durable scheduler state. No package caches a board or
  run state across calls.
- Re-running a tick against unchanged state emits no new events.
- The scheduler owns each run's worktree. The agent starts inside it.
- The scheduler never merges a pull request, and it opens only the epic
  integration pull request. `internal/scheduler` never imports
  `internal/supervisorforge`, directly or transitively (`NO MERGE BY DESIGN`).
  The only automatic merge request is `internal/update` asking
  auto-squash-merge on its own asset-update pull request.
- Every hub merge passes the release-train gate in `internal/hubcloseout` and
  names the reviewed head SHA; repositories default to `patch-only`,
  `ReleaseTrainWatcher` returns a repo to `patch-only` silently on a `.0` tag
  (audit + SSE, no approval card), and only an admin `override` merges a green,
  clean held PR past the gate while keeping `patch-only`.
- With `[server] enabled = true`, the thin supervisor runs no local flow and
  holds no Vault token. `lotan-server serve` with `--supervisor-config` wires
  the deploy action backend, the flow host, and, when declared, the rotation
  executor and the security ingest webhooks. A configured server forge wires
  the pull-request merge and closeout backends. The flow host,
  `internal/hubsupervisor`, runs only the flows that `[flows.*]` enables, plus
  the release-train watcher and the branch syncer. Every flow except `vault`
  defaults to off, and the server refuses an unknown flow name.
- The branch syncer never touches drafts, Release Please pull requests, or
  dependency-update pull requests, and it never merges.
- With `[server] enabled = false`, `lotan supervisor run` runs the closeout,
  renovate, unblock, self_release, alerts, and deploy flows locally, and it
  renews its own Vault token.
- A server deploy runs only an adapter from the server's own
  `--supervisor-config`. A server credential rotation runs only a rule and
  adapter from that same file.
- A `RoleSupervisor` token never reaches an admin-only route.
- A supervisor branch reset is capped at `MaxBranchResets`. Only an admin
  override passes the cap.
- Only `lotan-server` holds the Vault server token that mints lease tokens.
  `internal/hubdispatch` revokes each lease token when its lease ends.
- `bd` is the only work queue. The scheduler keeps no second backlog.
- Every shell-out to `bd`, `git`, `gh`, or a multiplexer goes through
  `internal/process`, except the two bypasses named in `Runner`'s doc comment.
- `internal/multiplexer` imports only `internal/errs`, `internal/term`, and the
  standard library.
- The hub stores bearer tokens only as SHA-256 hashes.
- A conductor dials the hub. The hub never dials a conductor.
- Generated artifacts (`payload.tar.gz`, `*.pb.go`, `internal/hubui/dist/`)
  never enter Git.
- Telemetry failure never changes scheduler behavior or exit codes.

### Non-goals

- Lotan does not replace `bd`, Git, or the forge. It drives them.
- Lotan does not provide a per-repository web server. The hub is the only
  dashboard.
- Lotan does not terminate TLS or run an identity provider in the hub.
- Lotan does not provide a leader-election protocol with heartbeats.
- Lotan does not support non-Unix platforms. Journal locking uses `syscall.Flock`.
- Lotan does not restart a live worker pane when the conductor reloads.
