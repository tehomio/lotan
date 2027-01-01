# Scheduler: Hub dashboard

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-pause.md) · [Overview](./scheduler.md) · [Next →](./scheduler.md)

## Hub dashboard: the fleet board in a browser

One **`lotan-server`** process (`cmd/lotan-server`; command in `internal/hubcmd`, server in
`internal/hubserver`) is the hub every `lotan loop` on the LAN reports to, and
it serves the dashboard (`internal/hubui`) a browser reads. There is no
per-repository web server: the former `lotan web` console, `internal/web` and
its `[web]` table are gone, and a leftover `[web]` table in a layer is ignored.

```text
browser (hubui SPA) ──HTTP JSON · SSE · WebSocket──┐
                                                   ▼
lotan loop (elected conductor) ──gRPC HubService── lotan-server :7420
   internal/hubclient ◀── requests, terminal bytes ──  (registry in memory)
        │
        ├─ journal appends: input.answered, research.requested
        └─ hc unix socket (internal/hcrpc): terminals
```

- The **loop dials the hub**, never the reverse. It registers (`Register`), then
  holds one bidirectional `Connect` stream: it pushes its state, heartbeats and
  replies; the hub sends requests and terminal input.
- The hub keeps clients, their liveness and their last state **in memory only**;
  nothing survives a hub restart except what loops re-push when they reconnect.
- The browser never talks to a loop. Every action is an HTTP call the hub
  **relays** over the client's `Connect` stream and answers from the client's
  typed reply.

### Running the hub

`lotan-server serve` is the hub; `lotan-server --version` prints the release
version. It ships in every release beside `lotan` as
`lotan-server-<version>-<platform>` (same platforms, sidecars, flags and
self-check), and `lotan update` installs it beside `lotan` from the same
release (verified like `lotan`, both before either is replaced; a release
without it installs `lotan` alone with a note). A running hub is never
restarted by an update. From the bridge release (`shachar/0.7.x`) on, every
release also ships the canonical `lotan` and `lotan-server` (`cmd/lotan`,
`cmd/lotan-server`), the same commands under their new names; `lotan-server`
behaves exactly like `lotan-server`.

`serve` listens on one port and speaks HTTP/1.1 and HTTP/2 without TLS on it: an
HTTP/2 request with content type `application/grpc` goes to the gRPC
`HubService`; everything else goes to the HTTP mux (JSON API, event stream,
terminal attach, dashboard). Logs go to stderr; SIGINT and SIGTERM shut it down.

| Flag | Environment default | Default | Meaning |
|---|---|---|---|
| `--listen` | `LOTAN_SERVER_LISTEN` | `:7420` | address to listen on (`host:port`) |
| `--ui-dir` | `LOTAN_SERVER_UI_DIR` | empty | directory holding a dashboard bundle (`index.html`, `assets/`) served instead of the embedded one |
| `--stale-after` | `LOTAN_SERVER_STALE_AFTER` | `30s` | silence after which a client is stale (positive) |
| `--forget-after` | `LOTAN_SERVER_FORGET_AFTER` | `0` | silence after which a client is dropped; `0` keeps stale clients until they are forgotten through the API; otherwise longer than `--stale-after` |
| `--token-file` | `LOTAN_SERVER_TOKEN_FILE` | `~/.lotan/server.token` | private bearer-token file |
| `--db-driver` | `LOTAN_SERVER_DB_DRIVER` | `sqlite` | hub store: `sqlite` or `postgres`; a `postgres://` or `postgresql://` `--db-dsn` implies `postgres` |
| `--db-dsn` | `LOTAN_SERVER_DB_DSN` | `~/.lotan/hub.sqlite` | hub store path (SQLite) or connection URL (Postgres) |
| `--lease-ttl` | `LOTAN_SERVER_LEASE_TTL` | `5m` | bead lease time-to-live without renewal (positive) |
| `--lease-ack-timeout` | `LOTAN_SERVER_LEASE_ACK_TIMEOUT` | `2m` | how long a dispatched lease waits for the worker's acknowledgement before its bead is re-dispatched (positive) |
| `--dispatch-interval` | `LOTAN_SERVER_DISPATCH_INTERVAL` | `5s` | how often queued beads are dispatched to workers (positive) |
| `--closeout-interval` | `LOTAN_SERVER_CLOSEOUT_INTERVAL` | `30s` | how often the server-side epic closeout pass runs (positive) |
| `--strict-worker-auth` | `LOTAN_SERVER_STRICT_WORKER_AUTH` | `false` | refuse the admin `--token-file` as a worker credential; require per-worker tokens |
| `--insecure-no-auth` | none | `false` | serve the API and gRPC without authentication (trusted networks only; logs a warning) |
| `--allowed-origins` | none | empty | extra origins (`http(s)://host[:port]`, scheme required, matched exactly) allowed credentialed CORS, cookie-authenticated changes and terminal attach; repeatable |
| `--auth-config` | `LOTAN_SERVER_AUTH_CONFIG` | unset | declarative worker/supervisor-token file, synced on startup |
| `--oidc-config` | `LOTAN_SERVER_OIDC_CONFIG` | unset | OpenID Connect sign-in config (TOML, see [OpenID Connect sign-in](#openid-connect-sign-in)); refused with `--insecure-no-auth`; unset serves no OIDC route |
| `--repos-config` | `LOTAN_SERVER_REPOS_CONFIG` | unset | declarative repository mapping file |
| `--workspace-dir` | `LOTAN_SERVER_WORKSPACE_DIR` | `~/.lotan/hub-workspaces` | directory holding the bare git mirrors the server-side epic closeout works in |
| `--dolt-tls` | `LOTAN_SERVER_DOLT_TLS` | empty | TLS mode for shared Dolt trackers: empty (none), `true`, `skip-verify` or `preferred` |
| `--supervisor-config` | `LOTAN_SERVER_SUPERVISOR_CONFIG` | unset | trusted server-side supervisor config (see below); unset leaves the server-backed supervisor features off |

`serve` opens the hub store (`--db-dsn`, created with its directory when
missing) and applies its pending schema migrations. On Postgres the
migrations run under a session-level advisory lock (`pg_advisory_lock`, a
fixed key held on one connection), so replicas starting at the same moment on
a fresh database apply each version once instead of racing; a replica waits
while another migrates. It then reconciles `--auth-config` into it, and runs
the dispatcher (`--dispatch-interval`) and the server-side epic closeout
(`--closeout-interval`, in `--workspace-dir`) beside the gRPC and HTTP server until it is stopped. Dolt
tracker credentials, shared by every repository, come from the environment
only: `LOTAN_SERVER_DOLT_USER` and `LOTAN_SERVER_DOLT_PASSWORD`. The closeout
resolves the `[release]` policy from the built-in defaults and the user's
`~/.lotan/overlay/lifecycle.toml`; it never reads a repository's own files. It needs
`git` on the server and a configured server forge (see [Server forge](#server-forge)); it never runs `gh`. Without a forge the closeout pass fails each run with an unconfigured-forge error.
`lotan-server token mint|list|revoke` runs against the same store without
starting a server. `token mint --role` is `worker` (default), `supervisor` or
`admin`; a supervisor token (also `role = "supervisor"` in `--auth-config`) may
open `SupervisorConnect` and call the repo-scoped supervisor HTTP routes for its
`--repos` only, and is refused `403` on token admin, client forget, release-owner
changes, release run cancel, unfreeze and confirm, and other human-only endpoints. An `admin` token minted with named
`--repos` is held to them on every route (see
[Scoped admin tokens](#scoped-admin-tokens)). Token creation refuses the reserved
audit actor names `admin-token-file`, `dashboard` and `insecure-no-auth`, which
`hub_action_audit` uses for the admin `--token-file`, the browser session cookie
and `--insecure-no-auth` respectively so every audit row carries a non-empty
`actorName`, and any name starting with `oidc:` (look-alikes included), the
prefix of people signed in through OpenID Connect.
`lotan-server session list` and `lotan-server session revoke <session-id>` or
`session revoke --subject <provider-subject>` list and revoke those people's
sessions in the same store; a revocation is audited as `session.revoke` by
`lotan-server`. A valid `X-Lotan-Actor: <role>/<id>` header (sent as
`supervisor/<id>` by the supervisor runtime) is recorded in
`detail.declaredActor` and never affects authorization.

#### `--supervisor-config`

A TOML file the operator owns (never read from a repository). Every problem in it
(unreadable file, unknown key, invalid value) is a usage error, exit 2.

```toml
[vault]                      # optional; the server's own Vault client
address = "https://vault.example:8200"   # https, or http to loopback; no user info
token_file = "/etc/lotan/vault-token"    # required; re-read on every call
namespace = ""               # also: ca_cert, ca_path, timeout
renew_interval = "10m"       # 1m..24h; renews the server's own token
worker_policy = "lotan-worker"           # per-lease worker token policy (default for every repo)
lease_token_ttl = "7m"       # default: --lease-ttl + 2m; active leases refresh automatically before expiry
probe_policy = "lotan-vault-probe"       # optional ephemeral child token policy for probes (fail-closed)
seed_policy = "lotan-vault-seed"         # optional ephemeral child token policy for seeding (fail-closed)
probe_ttl = "60s"            # optional; 5s..10m, default 60s
seed_ttl = "60s"             # optional; 5s..10m, default 60s
default_mount = "kv"         # default KV-v2 mount
default_auth_mount = "kubernetes"        # default auth mount for reader_auth_role
[vault.worker_policies]      # optional overrides (case-insensitive): "<hub_repo_id>" or "<hub_repo_id>/<workflow>"
"org/app" = "lotan-worker-app"
# "org/app/deploy" = "lotan-app-deploy"  # approval-gated; minted only after the bead's deploy card is approved
# [vault.secrets."<id>"]     # hybrid registry: repos, source ("mechanical"|"human"), mount, path,
#                            # required_keys, reader_policy, reader_auth_role, reader_auth_mount,
#                            # generator ("ssh-ed25519"|"random"|"uuid"|"password-hash") or [..keys.<k>]

[guardrails]                 # optional; default ["destructive", "secrets"]
never_unattended = ["destructive", "secrets"]

[deploy]                     # optional deploy flow policy and adapters
require_approval = true
default_adapter = "homelab-k8s"   # optional; must name a declared adapter
[deploy.adapters.homelab-k8s]  # trusted deploy adapters for POST /api/v1/repos/{id}/deploy
command = ["/usr/local/bin/lotan-deploy-k8s", "--env", "prod"]  # absolute argv[0], no shell
timeout = "10m"
require_approval = true
vault_policy = "lotan-deploy-homelab"   # needs [vault]; mints a short-lived VAULT_TOKEN per run
# also: blast_patterns = ["infra/**"], env = { KUBECONFIG = "/etc/lotan/kubeconfig" }
# post-deploy smoke check, soak and runtime rollback (absolute non-shell argv like command):
# verify_command = ["/usr/local/bin/smoke", "--env", "prod"], verify_timeout = "2m"
# rollback_command = ["/usr/local/bin/lotan-rollback-k8s"], rollback_timeout = "5m"  # reads LOTAN_ROLLBACK_TARGET_SHA
# soak_window = "10m"          # 0 or 30s..24h; needs rollback_command
# soak_error_threshold = 3     # 1..100 (an explicit value <= 0 is refused); unset means 1

[flows.vault]                # defaults true when [vault] is present; all other flows default false
enabled = true
[flows.alerts]               # opt-in; needs >=1 enabled [alerts.sources.*], [alerts.webhooks.*], or [watcher] enabled = true
enabled = false
[flows.unblock]              # opt-in; mechanical unblocking + hub drain admission
enabled = false
[flows.closeout]             # opt-in; requires a server forge ([forge] or --forge-*); a PR the release train holds
enabled = false              # (release_hold, or capability/unknown in patch-only) is left alone, never escalated
[flows.renovate]             # opt-in; requires a server forge ([forge] or --forge-*)
enabled = false
[flows.deploy]               # opt-in; deploy approval cards + DeployRunner when adapters exist
enabled = false
[flows.defects]              # opt-in; escaped-defect flow (every repository becomes defect-managed)
enabled = false
[flows.devops]               # opt-in; DevOps velocity flow; with github_poll = true requires a server forge
enabled = false

[alerts]                     # optional alerts flow tuning (used when [flows.alerts] enabled = true)
poll_interval = "10m"        # 60s..24h (XOR poll_interval_seconds)
lookback_hours = 24          # 1..168
drain_mode = "auto"          # auto | ask | bead-only
noise_rewake_occurrences = 5 # 0 disables, else 1..1000
noise_rewake_cooldown = "6h" # 1m..168h in whole minutes
# [alerts.sources.<name>]    # transport = "http" | "mcp" ("command" refused); credential_env XOR credential_file XOR [..oidc]
# [alerts.webhooks.<name>]   # POST /api/v1/alerts/webhook/<name>; secret_file XOR secret_env (re-read through symlinks)
#
# [watcher]                  # optional incident-response watcher (satisfies [flows.alerts] when enabled = true);
#                            # default_check_interval (5m), job_timeout (45s), change_lookback (60m), change_providers,
#                            # silence_provider, incident_retention_days (90), check_retention_days (14),
#                            # notification_retention_days (30)
# [watcher.self_monitor]     # enabled (true), runner_offline_after (5m), check_stale_multiplier (3)
# [watcher.postmortem]       # enabled (true), on_severities (["sev1"]), recurrence_threshold (3),
#                            # recurrence_window (336h), auto_file_bead (true), bead_labels
# [watcher.topology]         # storm_window (5m); [watcher.topology.services.<name>] depends_on = [...] (must be acyclic)
# [watcher.quiet_hours]      # enabled (false), timezone (IANA, default UTC), start/end (HH:MM), bypass_severities, morning_digest
# [watcher.providers.<name>] # plugin (http|promql|loki|alertmanager|k8s|external-http|ext:*; external-exec/mcp forbidden on hub),
#                            # runner_tags, endpoint, secret_ref (logical ref for target service credentials; XOR secret_file/secret_env,
#                            # which are only allowed when plugin = "external-http" for plugin Bearer auth), tag_prefix, timeout, params
# [watcher.checks.<name>]    # enabled, repo, service, plugin, provider, runner_tags, interval, timeout,
#                            # failure_threshold, severity (sev1|sev2|sev3|info), runbook_ref, remediation, params
# [watcher.remediations.<name>] # enabled, repo, plugin, provider, action, runner_tags, require_approval (default true),
#                            # cooldown, backoff_multiplier, max_attempts_per_window, attempt_window,
#                            # circuit_breaker_duration, timeout, runbook_ref, fixed_params, allowed_params.<param>
# [notifiers.<name>]         # enabled, plugin (discord|slack|webhook|external-http; external-exec/mcp forbidden on hub),
#                            # webhook_url_file XOR webhook_url_env (re-read through symlinks), endpoint,
#                            # secret_file XOR secret_env, hmac_secret_file XOR hmac_secret_env, hmac_header,
#                            # events, min_severity, repos, repeat_interval (4h), timeout (10s)

# [defects]                  # breaker/retention knobs of [supervisor.defects]: poll_interval, retention_days, drain_mode,
#                            # max_drain_priority, max_open_defects_per_repo, max_daily_auto_prs_per_repo, storm_window,
#                            # storm_threshold, storm_cooldown, max_fix_attempts, recurrence_window
# [defects.webhooks.<name>]  # POST /api/v1/defects/ingest/<name>; mapper, target_repo, secret_file XOR secret_env
#                            # (re-read through symlinks), optional drain_mode; webhooks need [flows.defects]

[devops]                     # optional DevOps flow policy (used when [flows.devops] enabled = true)
poll_interval = "30m"        # 5m..24h, whole minutes
github_poll = true           # Layer 1 GitHub Actions polling; false scores ingested reports only
max_api_calls_per_tick = 100 # 10..500 GitHub calls per repository per tick
retention_days = 90          # 7..365
max_open_beads_per_repo = 3  # 1..20 open devops-velocity beads
cooldown = "24h"             # 1h..168h, whole hours, per regression fingerprint
drain_mode = "auto"          # auto | ask | bead-only; also max_drain_priority (0..4), parent_epic
# also: cpd_min_samples (5..50), cpd_window_size (10..200, >= 2x samples),
#       cpd_max_p_value (0.0001..0.05), cpd_min_relative_delta (0.05..2.0), cpd_min_absolute_ms
[devops.ingest."owner/repo"] # POST /api/v1/repos/{id}/devops/ingest Bearer secret for this repo only
secret_file = "/etc/lotan/devops/owner-repo/token"   # XOR secret_env; re-read through symlinks
# enabled = true

# Optional flow tuning: [unblock], [closeout], [renovate]

[supervisor.budgets]         # optional rolling 24h caps on governed supervisor actions; 0 refuses the action
max_fix_beads_per_24h = 3    # 0..50
max_clear_exhausted_per_24h = 1   # 0..20
max_kill_pane_per_24h = 1    # 0..20
max_lease_abort_per_24h = 1  # 0..20
# Optional per-repo overrides (keys lowercased):
# [repos."owner/repo".guardrails]   never_unattended = [...]
# [repos."owner/repo".closeout]     enabled, terminal_gate
# [repos."owner/repo".renovate]     enabled, auto_merge_majors, merge_method, max_fix_attempts, authors, labels
# [repos."owner/repo".deploy]       enabled, require_approval, adapter, [[..preflight_vault]]
# [repos."owner/repo".vault]        default_mount, default_auth_mount, probe_prefixes (trailing /), seed_prefixes (trailing /)
# [repos."owner/repo".acceptance]   mode ("required" default | "off"), max_remediation_rounds (0..5, default 2)
# [repos."owner/repo".release]      mode ("" | "none" | "release-please" | "workflow"), workflow_name,
#                                   release_pr_merge ("human" default | "auto"), allow_no_checks (false),
#                                   merge_method ("squash" default), timeout_minutes (45, 1..240);
#                                   [..release.components] allow, deny, release_pr_merge = { component = "auto"|"human" }
#                                   mode = "release-please" needs a server forge (startup exits 2 without one)
# [repos."owner/repo".release_pipeline]
#                                   enabled, archetype ("versioned-artifact" | "staged-monorepo" | "continuous-gitops"),
#                                   rc_qualify_workflow, staging_adapter, prod_soak_adapter (must name declared [deploy.adapters.*]),
#                                   freeze_on_soak_failure (true), auto_file_fix_bead (true),
#                                   require_attestation_for_release_pr, max_rc_cycles (1..2)
# [repos."owner/repo".release_control]   # lotan-server >= 0.26.0 only; add after 0.26.0 is settled, remove before rollback < 0.26.0 (exit 2 on unknown keys)
#                                   enabled (off by default; needs [release_pipeline] for the repo and a server forge),
#                                   approval_mode ("per_step" default | "single_gate"),
#                                   max_attempts (1..3, default 3), soak_minutes (15..1440, default 60),
#                                   soak_minutes_high_risk (default 120, not below soak_minutes), gate_paths (globs),
#                                   rollout_repo / rollout_file / rollout_marker (set together), rollout_branch,
#                                   rollout_workflows, instance_pin_prefix, fleet (versioned-artifact only),
#                                   require_probes (default true for staged-monorepo/continuous-gitops);
#                                   [..release_control.operator_targets."<name>"] workflow, repo, ref;
#                                   [..release_control.probes."<name>"] url (http/https) | workflow, repo, ref
# [repos."owner/repo".devops]       lifecycle [devops] SLO keys, layered over the repo's committed .agents/lifecycle.toml

[release_train]
watch = true                 # watch each repo's mirror for a new .0 tag and enter patch-only
watch_interval = "5m"
sync_held_prs = true         # optional; default true when a server forge is configured; BranchSyncer watches held PRs for merge conflicts (persisting conflict state and emitting branch-sync-conflict wakes) without proactively updating BEHIND branches
sync_interval = "5m"         # optional positive duration, default 5m

[release_prs]                # optional; Release Please PR manager cadence (repos with release mode "release-please")
poll_interval = "2m"         # positive, at most 1h
nudge_after = "60s"          # positive, at most 30m
sync_cooldown = "2m"         # positive, at most 30m (retained for config backwards compatibility)

[release_pipeline]           # optional; release pipeline manager & RC attestation gate (enabled = true needs a server forge, exit 2 without one)
enabled = false
poll_interval = "2m"         # 30s..1h
require_attestation_for_release_pr = true
deterministic_cap = "20m"    # positive, at most 20m
agentic_cap = "15m"          # positive, at most 15m
max_rc_cycles = 2            # 1..2

[dependencies]               # optional; selects pending dependency-update PRs
authors = ["renovate[bot]", "dependabot[bot]"]   # omitted uses default; [] disables author matching
labels = []                  # optional case-insensitive label matchers

[forge]                      # optional; the server's pure-Go GitHub client (see Server forge)
app_id = 123456
installation_id = 7890123
private_key_file = "/etc/lotan/forge/private-key.pem"
repositories = ["lotan", "tevel"]   # bare names or owner/repo; scopes the App token
```

**Release-control config compatibility (`lotan-server >= 0.26.0`).** The
`[repos."<id>".release_control]` table — including `require_probes`,
`[repos."<id>".release_control.probes."<name>"]` (`url`, `workflow`, `repo`,
`ref`), and `[repos."<id>".release_control.operator_targets."<name>"]` — is
only understood in full by `lotan-server >= 0.26.0`. Add these keys to
`--supervisor-config` only after `0.26.0` is settled (deployed and soaked), and
remove them before rolling back to a version `< 0.26.0`, because unknown keys
stop `lotan-server` with exit code `2` on older versions.

#### Server forge

`lotan-server` talks to GitHub over HTTPS REST and git, never through `gh`. The
forge client (`internal/hubforge`) serves the pull-request routes, the server
epic closeout's PR and CI reads, the supervisor's writes (merge at a verified
head SHA, title and body edits, close and reopen, release reads) and the
async PR closeout worker. Forge access activates only by explicit
configuration, in exactly one of two places:

- a `[forge]` table in `--supervisor-config`, or
- the standalone `--forge-*` flags, or their `LOTAN_SERVER_FORGE_*` variables.

Setting both is refused at startup, exit `2`, before the store or the listener
open. Any unknown key, invalid value or mixed credential mode in `[forge]` is
also exit `2`.

| `[forge]` key | `--forge-*` flag | `LOTAN_SERVER_FORGE_*` | Meaning |
|---|---|---|---|
| `app_id` | `--forge-app-id` | `LOTAN_SERVER_FORGE_APP_ID` | GitHub App ID (with `installation_id` and `private_key_file`) |
| `installation_id` | `--forge-installation-id` | `LOTAN_SERVER_FORGE_INSTALLATION_ID` | App installation ID |
| `private_key_file` | `--forge-private-key-file` | `LOTAN_SERVER_FORGE_PRIVATE_KEY_FILE` | App RSA private key (PEM, PKCS#1 or PKCS#8, 2048 bits or more); re-read on every token mint |
| `repositories` | `--forge-repositories` | `LOTAN_SERVER_FORGE_REPOSITORIES` | allowlist (`repo` or `owner/repo`) that scopes the App token and the client-side checks |
| `token_file` | `--forge-token-file` | `LOTAN_SERVER_FORGE_TOKEN_FILE` | a bearer token (PAT) file, re-read on every call |
| `token_env` | `--forge-token-env` | `LOTAN_SERVER_FORGE_TOKEN_ENV` | name of the environment variable holding a bearer token, read on every call |
| `host` | `--forge-host` | `LOTAN_SERVER_FORGE_HOST` | forge host (default `github.com`; a GitHub Enterprise Server hostname) |
| `api_url` | `--forge-api-url` | `LOTAN_SERVER_FORGE_API_URL` | REST base URL (default `https://api.github.com`, or `https://<host>/api/v3` for another host) |
| `ca_cert` | `--forge-ca-cert` | `LOTAN_SERVER_FORGE_CA_CERT` | extra PEM CA file for the API and git over HTTPS |
| `ca_path` | `--forge-ca-path` | `LOTAN_SERVER_FORGE_CA_PATH` | extra PEM CA directory for the API and git over HTTPS |
| `timeout` | `--forge-timeout` | `LOTAN_SERVER_FORGE_TIMEOUT` | bound on one forge API call, a positive duration (default `30s`) |

Use one credential mode: the three GitHub App fields (`app_id`,
`installation_id`, `private_key_file`), or `token_file`, or `token_env`. The
App mode mints an installation token for the `repositories` allowlist and caches
it until five minutes before it expires. Credentials are never passed on argv,
written to `.git/config`, or included in logs, audit rows or errors. Redirects
are not followed with credentials attached. REST `GET` reads cache `ETag`
responses and send `If-None-Match` (`304 Not Modified` does not count against
GitHub's primary rate limit), and a rate-limit response (`429`, `403` with
`X-RateLimit-Remaining: 0` or `Retry-After`, or low `X-RateLimit-Remaining`)
triggers an installation-wide backoff until reset so closeout and supervisor
flows pause cleanly instead of hammering the API.

Without a configured forge the PR routes and the PR closeout route answer
`503 unavailable`, even when `--supervisor-config` enables `[vault]` or
`[deploy]`. Forge access is opt-in: the PR routes never run `gh`, and with a forge configured
git receives only the forge token (ambient `GH_TOKEN` and `GITHUB_TOKEN` are not
forwarded to git).

**Async PR closeout.** `POST /api/v1/repos/{repoId}/prs/{number}/closeout`
answers `202` (allowed in `patch-only`) and runs in the background
over a detached, hookless mirror worktree, bounded to five minutes. The run
refuses the default branch and a head that moved since the request, archives an
active OpenSpec change Go-natively, merges `origin/<default>` without rebasing
only when GitHub reports the PR `CONFLICTING` or `DIRTY`, and fast-forward
pushes to the PR head branch only when `HEAD` moved. It never force-pushes and
never merges the PR. Each run appends a `pr.closeout.run` audit row (`ok` or
`failed`). A refusal or a merge conflict emits a supervisor wake, delivered
live or replayed when a supervisor reconnects, and aborts without a push. A
second request for the same PR while a run is in flight is accepted and does
nothing. Shutdown waits for active runs to finish.

With the flag set, `serve` mints worker Vault tokens through `[vault]` when a
policy applies, serves the deploy, alert webhook (`POST /api/v1/alerts/webhook/{source}`)
and pull-request routes from the config and the repository mirrors, and runs the
supervisor flow host (any enabled subset of `vault`, `alerts`, `unblock`,
`closeout`, `renovate`, `deploy`, `devops`, plus the release-train watcher) beside the
dispatcher and closeout. Missing required backends (such as `closeout` or
`renovate` without a server forge, `devops` with `github_poll = true` and no
server forge, `alerts` without an enabled source or webhook,
or `transport = "command"`) are refused at startup with exit `2` before the hub
store opens.

The server-hosted `unblock` flow measures each repository's shared drains
(`hub_drains`) and raises one `escalate` `SupervisorWake` (`flow: "unblock"`,
`kind: "epic-wedged"`, `target: <epic>`) per wedged epic drain under the
synthetic client `hub:<hub_repo_id>`, so its `dedup_key`
`unblock|epic-wedged|hub:<hub_repo_id>|<epic>` is the same however many
workers are attached; a standalone client's wedged drains wake from its own
`DrainView.wedged`, and worker clients' boards are never read for it. The
wake clears once the epic is workable, in progress, actively closing out or
done. The server-hosted `deploy` flow keeps every unfinished `deploy` bead in
an epic drain's post-merge set unblocked-false (no pending approval card, no
`DeployRunner` run) until that drain's closeout reaches `post-merge`, even
without an explicit `blocks` edge. See
[Post-merge children](scheduler-drains.md#post-merge-children) and
[lotan drain status](scheduler-drains.md#lotan-drain-status).

**DevOps flow.** `[flows.devops]` runs the deterministic DevOps velocity flow
every `[devops] poll_interval` for each hub repository whose committed
`[devops]` SLO table is enabled. The server reads that table straight from the
repository's bare mirror (`origin/<default>:.agents/lifecycle.toml`, at most
64 KiB, never checked out, nothing executed) and layers any
`[repos."owner/repo".devops]` override over it. Each tick polls completed
GitHub Actions runs through the server forge (ETag, rate-limit floor, jobs only
for newly seen runs within `max_api_calls_per_tick`), reads ingested test
timings and factory velocity (`hub_leases`, `hub_drains`), and wakes the
supervisor only for a confirmed regression that clears the open-bead cap and
the per-fingerprint cooldown. A report posted to the ingest route is stored
and, with the flow enabled, evaluated for that repository at once; once
stored, a failed evaluation (an unreachable bead tracker, say) is logged and
left to the next tick, never a failed ingest.

**Telemetry.** `serve` installs OTLP export with `service.name="lotan-server"`
and `lotan.component="server"`. It stays silent unless `OTEL_EXPORTER_OTLP_*`
(or the user OTLP file) configures an exporter, and an exporter failure never
stops the server. The DevOps flow records the 18 bounded-cardinality
`lotan.devops.*` metrics through it: CI run, queue, run, rerun and cache
metrics for polled and ingested runs, suite duration for ingested tests, the
per-suite flake rate and the rolling 7-day `flake.waste` gauge (minutes), the
`slo.*` compliance, budget and target gauges of every SLO keyed by
`lotan.devops.slo_kind`, regressions, self-heal wakes and beads, and factory
velocity.

An explicit flag wins over its environment variable. The hub announces a
heartbeat interval of a third of `--stale-after` (10 s by default).

**Access.** Every `/api/` route (except the sign-in routes below) and the gRPC
`HubService` require a credential: the admin token in `--token-file` (created `0600` on first serve),
or a per-worker token minted with `lotan-server token mint` or declared in
`--auth-config`. A worker token authenticates but gets `403` on the HTTP API.
The dashboard shell and `/healthz` stay public so the sign-in screen can load.
The browser signs in by posting the admin token to `POST /api/v1/auth/session`,
which sets an `HttpOnly`, `SameSite=Strict` cookie (`lotan_session`, an HMAC
derived from the token so the raw token never sits in the browser);
`DELETE /api/v1/auth/session` clears it. A state-changing request (any method
but `GET`/`HEAD`/`OPTIONS`) authenticated by that cookie must carry an `Origin`
equal to the request host or listed in `--allowed-origins`; otherwise it is
`403 forbidden-origin` and changes nothing. Bearer requests need no `Origin`,
and a hub run with `--insecure-no-auth` does not check one. An entry matches on
exact scheme, host and port (`http://x` never matches an `https://x` entry;
default ports are elided), and is the only source of allowed origins. Listed
origins get credentialed CORS (`Access-Control-Allow-Origin` and
`-Credentials`) on `/api/` responses, the event stream included, and a
preflight (`OPTIONS`) from one is answered `204` before authentication and
without credentials; a preflight from any other origin is `403`. Terminal
attach and its WebSocket also require a same-origin `Origin` (or a listed one).
An entry without a scheme, or with a path, stops startup.
`--insecure-no-auth` turns the credential check off. **The hub has no TLS and it
relays terminals: run it only on a trusted network.**

`GET /api/v1/auth/methods` answers without credentials with the server version,
the sign-in methods (`token`, plus `oidc` when `--oidc-config` is set, or `none`
alone under `--insecure-no-auth`) and the capabilities (`origin-check`, plus
`roles`, `step-up` and `session-revocation` with OIDC), and nothing else, so a
signed-out dashboard can tell whether to offer SSO. Signing in with the admin
token is audited (`auth.sign_in`, actor `dashboard`), keeps working when OIDC is
configured or the provider is down, and has full admin rights without
re-authentication.

#### OpenID Connect sign-in

`--oidc-config <file>` (TOML) turns on browser sign-in through any OpenID Connect
provider. An unknown key or invalid value stops startup and names the key; the
provider is contacted only when someone signs in, so the hub starts while it is
unreachable.

```toml
issuer = "https://id.example.com/realms/main"   # https (http only on loopback)
client_id = "lotan-hub"
client_secret_file = "/etc/lotan/oidc-secret"   # absolute; omit for a public client (PKCE only)
public_urls = ["https://hub.example.com", "https://hub.internal.example"]  # origins the hub is served under
# scopes = ["openid", "profile", "email"]       # must include openid
# groups_claim = "groups"
# username_claim = "preferred_username"         # the subject when absent
# admin_subjects = ["<provider subject>"]       # when set, only these subjects may be admin

[roles]                                         # provider groups per role; the highest mapped role wins
viewer = ["hub-readers"]
operator = ["hub-operators"]
admin = ["hub-admins"]

[second_factor]                                 # optional
roles = ["admin"]
amr = ["mfa", "otp"]                            # and/or acr = ["..."]

[session]
idle_timeout = "8h"                             # default 8h
absolute_timeout = "24h"                        # default 24h
reauth_window = "15m"                           # default 15m
```

- **Sign-in.** The dashboard's sign-in screen shows **Sign in with SSO** below
  the admin-token form only when `GET /api/v1/auth/methods` lists `oidc` (an
  error or an older hub shows the token form alone); it opens
  `GET /api/v1/auth/oidc/login?return=<address>` with the page it was on.
  That route starts the authorization code flow with PKCE and a single-use
  state and nonce bound to the browser. The short-lived `lotan_oidc`
  (`__Host-lotan_oidc` on HTTPS) cookie carries the pending sign-in itself
  (nonce, PKCE verifier, return address), encrypted and authenticated under a
  key the hub generates at start and keeps only in memory, so the hub holds
  nothing until a sign-in finishes and unfinished sign-ins cannot lock anyone
  out.
  The request's host must be one of `public_urls` (otherwise
  `400 unknown-host`); the callback,
  `GET /api/v1/auth/oidc/callback`, is built from that host, and the session
  belongs to it: its cookie is refused on any other host. The ID token's
  issuer, audience, signature, nonce and expiry are verified. Afterwards the
  browser returns to `return` when it is a path on the hub or a page on the
  hub's own public URL or on an exact `--allowed-origins` origin, and to `/`
  otherwise. The address is checked, and capped at 2 KiB, when the sign-in
  starts, so a pending sign-in only ever carries a short, safe address (an
  over-long or unsafe one becomes `/`); the cap keeps the cookie within the
  4096 bytes a browser keeps. A verified person whose groups map to no role gets
  `403 no-access` ("this account has no access to the hub") and no session; a
  role listed in `[second_factor]` without a matching `amr`/`acr` gets
  `403 second-factor-required`; a forged or stale response (wrong state, nonce,
  issuer, audience or signature) gets `401 sign-in-failed`; an unreachable
  provider gets `503 idp-unavailable`, while existing sessions and the admin
  token keep working. A sign-in must finish within ten minutes on the hub
  process that started it: a restart during a sign-in fails it and the person
  starts again, and a callback that already signed someone in is refused when
  presented again. At most 8 code exchanges run at once on a hub; a callback
  beyond that gets `503 idp-unavailable` at once, without spending its sign-in
  or expiring its binding cookie, so the person reloads the callback. A failed
  provider discovery is cached for 5 seconds, so sign-ins fail fast during an
  outage instead of each waiting on the provider; discovery does not run on the
  browser's request, so a closed tab neither fails it nor leaves a failure
  cached.
- **Sessions.** A session is a random secret in the cookie; the store
  (`hub_sessions`) keeps only its hash, the person's subject, username and
  role, and its host. The cookie is `HttpOnly` and `SameSite=Lax`; on an HTTPS
  public URL it is `Secure` and named `__Host-lotan_session`, on HTTP
  `lotan_session`. (The admin-token cookie is also `Secure` when the public URL
  of its host is HTTPS.) An OIDC sign-in on an HTTPS public URL also expires any
  admin-token cookie in the same response; to use the admin token again, sign in
  with it again. Only the first cookie of each session-cookie name in a request
  is considered. A session ends after `idle_timeout` without a request
  or `absolute_timeout` after sign-in, whichever comes first; there are no
  refresh tokens, so a removed group takes effect at expiry or revocation.
  `DELETE /api/v1/auth/session` signs out (revokes the session and clears the
  cookie); without `--oidc-config` it touches no session store. OIDC session
  store lookups, creations, revocations, and open-stream re-checks are bounded
  at 3 seconds, so a database that stops answering fails fast (`503 unavailable`
  on lookup or create) instead of hanging sign-in or API requests; admin-token
  sign-in and admin-token API calls do not touch the session store and stay
  unaffected. An admin with
  an all-repository credential lists sessions with `GET /api/v1/sessions` (`HubSessionList`, never a secret) and revokes one or
  every session of a person with `POST /api/v1/sessions/revoke`
  `{"sessionId":"..."}` or `{"subject":"..."}` (`{"revoked":N}`); the person's
  next request is `401`. A session's open `GET /api/v1/events` stream and
  attached terminal WebSocket end with it: the hub re-reads the session on
  every keepalive (`KeepAlive`, 15 seconds), at once on a revocation through
  this hub, and at the absolute deadline, then closes the event stream, or
  closes the terminal with `{"type":"closed","reason":"session ended"}`. An
  open stream is not a use: it does not extend the idle deadline, so a page
  left open with no requests ends after `idle_timeout`. Streams opened with a
  bearer token or the admin-token cookie are unaffected. With OIDC sign-in the
  hub deletes sessions that ended (revoked or expired) more than 24 hours ago,
  once at start and then hourly; until then an ended session still appears in
  the session list. There is no pruning without OIDC. A provider that sends no
  `auth_time` leaves the session's authentication time unknown: the session list
  shows it as `1970-01-01T00:00:00Z` and every action under Re-authentication
  needs a fresh sign-in.
- **Roles.** `viewer` reads hub state and streams (every listed read except
  token and session administration and terminal attach), including a
  repository's security summary, findings, single finding and rotations
  (`GET .../security/summary`, `.../security/findings`,
  `.../security/findings/{findingId}`, `.../security/rotations`) and its
  incidents, watcher checks and the connected watcher runners; `operator`
  adds the routine actions: answering questions, approval cards and
  escalations (resolve, park, unpark), adding and removing drains, `unblock`,
  lease `abort`, `clear-exhausted`, triggering an on-demand security audit
  (`POST .../security/audit`) and resolving or suppressing an incident or
  running a watcher check now (`POST .../incidents/{incidentId}/resolve`,
  `.../suppress`, `POST .../watcher/run-check`); `admin` (the existing admin role) may do
  everything the admin token can in the browser. The table is checked before
  any handler and is **default deny: a route not classified for viewer or
  operator is admin-only**, answered `403 forbidden-role` and audited.
  Rotating a credential (`POST .../security/rotate`) is admin-only, and the
  security ingest route (`POST /api/v1/security/ingest/{source}`) is an
  admin-only machine route for CI and scanners, not a person's. An
  operator may reject any card but approves only cards of allowlisted kinds,
  and none is allowlisted today: approving any card (`deploy`, `release-train`,
  `renovate-merge`, `release-pr-merge`, `release-plan-approve`,
  `release-promote`, `security-cve-merge`, `security-rotate`, `self_release`
  or an unknown kind) is admin-only. An
  operator's answer to a supervisor escalation reaches the supervisor marked as
  information only: it names the answering person and role, which the hub sets
  (values sent by the client are ignored), quotes the answer text (so a line in
  it cannot pose as an admin's answer), and it authorizes no merge, deploy,
  release, token or other privileged action; those still need an admin to
  decide the approval card. An answer to a worker question carries the
  answering person and role the same way. A supervisor token (`role=supervisor`)
  may answer routine (`!admin_only`) worker questions without a tracker lookup,
  is refused on `admin_only` questions, and never approves a deploy. An operator
  cannot answer an admin-only question (`lotan ask --admin-only`, which the
  `lotan-deploy` "Approve this deploy?" gate uses for every deploy, with or
  without a deploy bead) nor any question from a run that works a deploy bead:
  the client refuses it (`409 refused`, or `503 unavailable` when the tracker
  cannot say whether the bead is a deploy bead), writes nothing, and the
  question stays pending for an admin. The asking worker also ignores a
  non-admin answer to an admin-only question, so an operator's or supervisor's
  answer never approves a deploy. To prevent older clients from accepting
  non-admin answers without enforcing roles, the hub refuses non-admin
  (`operator`, `supervisor`, or other non-admin role) worker answers targeting
  clients older than `0.27.2` with `409 refused` (audited as denied
  `question.answer`, nothing relayed; admin answers remain allowed). The version
  gate follows the same admission rules as `Register` (failing closed on an
  empty version): pre-release `0.27.2-nightly.*` builds are refused, while
  unparseable versions (such as `dev`) are admitted. Rollout order: keep
  `roles.operator` empty until the hub, every supervisor and every client are
  upgraded, upgrade the hub first and upgrade clients promptly
  (`[update] follow = "hub"`), and until a client is upgraded the workaround for
  a refused supervisor relay is to answer the question directly in the hub UI
  (as an admin).
- **Re-authentication.** For an OIDC session, minting or revoking tokens,
  starting or attaching a terminal, deploying (and granting the blanket deploy
  authorization), rollback, rotating a credential
  (`POST .../security/rotate`), merging a pull request, promoting a release plan, opening the
  release train's capability window (`POST .../release-train/open`),
  acceptance and qualification waivers, supervisor-held approvals, approving
  any card (including `security-cve-merge` and `security-rotate`), supervisor messages, supervisor control (including `self_release`),
  an admin's answer to a supervisor escalation (it steers like a message; an
  operator's non-authorizing answer needs none), an admin's answer to a worker
  question (it can approve a deploy), setting or clearing the
  release owner, and creating, editing or closing beads need a sign-in within
  `reauth_window`; otherwise the answer is `403 step-up-required` and nothing
  happens. Signing in again (`GET /api/v1/auth/oidc/login?reauth=1`, which asks
  the provider for a fresh login with `prompt=login` and `max_age=0`) replaces
  the session. The dashboard shows a "Sign in again" link beside the error,
  pointing at `/api/v1/auth/oidc/login?reauth=1&return=<page>`; after signing in
  the person returns to that page and repeats the action, which is not retried
  automatically. A terminal attach refused this way is a failed WebSocket
  handshake and shows no link. The admin token is never asked.
- **Release ownership.** An OIDC admin who takes release ownership is recorded
  with the provider subject, and only that subject is the owner: a later person
  with the same username is not. An owner recorded before this change has no
  subject and must take ownership again. Token admins still match by token id
  and name.
- **Audit.** A person is recorded as `oidc:<username>` with the provider
  subject (`actorSubject`), so a username such as `lotan-server` is recorded as
  `oidc:lotan-server` and can never pass for a hub or token actor; a username
  with control or invisible characters is refused at sign-in. Sign-ins
  (`auth.sign_in`, refusals of a verified identity as `denied`),
  re-authentications (`auth.reauthenticate`), token mints and revocations
  (`token.mint`, `token.revoke`), terminal starts and attaches
  (`terminal.start`, `terminal.attach`), and worker question answers
  (`question.answer`, naming the run and question id in target and detail
  without raw answer text) are recorded for every credential (OIDC, admin token,
  and supervisor token) whenever a store is configured; worker answer relay and
  audit writes (and fallback `api.request` writes) are decoupled from request
  cancellation and bounded at 3 seconds so a closed browser tab cannot drop the
  audit row (if a post-ack `question.answer` audit write fails, the hub logs an
  error and returns `500 audit-failed`). Any other change by an OIDC session
  whose handler writes no row of its own is
  recorded as `api.request` with the route and outcome. One exception: an
  admin-token sign-in proceeds when its audit row cannot be written, and the hub
  logs an error (`admin-token sign-in allowed but its audit row was not
  written`) instead, so an audit outage does not lock out the fallback. A
  sign-in's audit write is bounded at 3 seconds, so a store that stops
  answering cannot hang a sign-in: an admin-token sign-in then proceeds as
  above, and an OIDC sign-in is undone (its session revoked, also within 3
  seconds) and gets `503 audit-failed`.

### Connecting a loop: `[server]`

Only the **elected conductor** of `lotan loop` (and `serve`) connects, from
the conductor's `OnConduct` hook: a follower never registers, a promoted
follower starts its own client, and the client stops when the role ends or the
loop returns. `tick` never connects. The hub address is user-wide, never a
repository layer:

```toml
# ~/.lotan/config.toml
[server]
address = "localhost:7420"   # host:port; the default is lotan-server's own port on this machine
```

The connection is best effort and never changes the loop's ticks, output or
exit code. An unreachable hub costs one stderr warning per outage
(`lotan: hub: hub at … is unreachable …`) and a reconnect with capped
exponential backoff. When the address is loopback and nothing answers, the
loop launches `lotan-server serve --listen <address>` detached (found beside
the `lotan` executable, else on `PATH`; output appended to
`~/.lotan/hub-server.log`, one launcher at a time through
`~/.lotan/hub-server.lock`). An auto-started hub therefore binds loopback
only; to serve the dashboard to the LAN, start `lotan-server serve` yourself
(it listens on `:7420` by default) and point each loop's `[server] address` at
it.

### Hub bead dispatch (worker mode)

For repositories whose tracker is a shared remote Dolt server, the hub can own
selection and claiming (`internal/hubdispatch`). A loop that registers with
`mode = "worker"` and its Dolt tracker gets `dispatch_mode = "hub"`, the
lease TTL and renew interval, and its canonical `hub_repo_id`: the lowercase
`owner/repo` name, or `dolt_host:dolt_port/dolt_database` when it has none.
Every `--dispatch-interval` the hub runs drain-ordered selection over the
repository's hub drains and leases each ready bead to the live worker (one that
has reported capacity, has a free slot and no hold) whose capabilities satisfy
the bead's capability labels. Free slots are filled in this order:

1. Every finished epic drain that needs an [acceptance run](#epic-acceptance-leases)
   at its `epic/<id>` tip, before any ready bead, so a busy fleet never
   starves an epic's last step before its merge. Several such epics follow
   the drain order of step 2. The hub reads each epic's tip from its bare
   mirror in the background (cached for 20 seconds); while that read is in
   flight the hub keeps one free slot per such epic back from ready beads, so
   the run takes the slot on the next dispatch. A failed read holds nothing.
2. Ready drained beads, drain by drain, in the standalone
   [drain ordering](./scheduler-drains.md#ordering): a drain's tier is its own
   bead's `bd` priority (an epic drain's epic, a one-bead drain's bead), read
   fresh each tick, and a drain whose bead has none ranks last. A lower tier
   is served first while it has a workable bead; drains of one tier share the
   slots, starting with the one holding the fewest leases, ties keeping drain
   list (rank) order.

A bead's own priority orders it only within its drain: a P0 bead under a P2
epic drain waits behind a P1 drain's work. This is intended, because the drain
is the unit an operator ranks. There is no command that moves a drain: to
reorder drains, change the drain bead's own priority with
`bd update <drain> --priority N`; the next tick uses it. A drain's stored rank
only breaks ties within a tier. A blocker drain the supervisor's `unblock`
flow admits (`auto_admit_blockers`) is stored at rank 0, so it leads its tier,
but it is tiered by the blocker bead's own priority like any other drain: a P3
blocker waits while a P1 drain has workable beads. Raise the blocker's priority
to serve it sooner. The flow never admits a blocker labelled `no-auto`, one whose
labels it cannot read, or one a person removed from the drain; it raises a
`blocker-held` wake instead (see
[Blocker admission](scheduler-enterprise.md#running-and-attaching)).

The worker with the most free slots wins, then the one with fewest leases, then
the lowest client id:

| Bead label | Worker capability it requires |
|---|---|
| `harness:<name>`, `provider:<name>`, `model:<name>` | the name is in the advertised list (any one of several labels) |
| `os:<goos>`, `arch:<goarch>` | the advertised OS / architecture |
| `worker-tag:<tag>` | the tag is in `[server] worker_tags` (every such label) |

A lease is a hub-store row (at most one live lease per bead), then the Dolt
claim, then a `DispatchLease` on the worker's `Connect` stream. A lease the
worker does not acknowledge within `--lease-ack-timeout` (2 minutes by default)
goes back to Dolt with a `[hub-lease-ack-timeout]` note, and the worker is told
to abort it. A refused lease goes back with no note. Either way the hub offers
that bead to other workers for a minute, and the lease's slot is handed back to
the worker, never past the free slots it last advertised. An active lease not renewed
before `--lease-ttl` runs out is marked `expired`. Its bead goes back to Dolt
with a `[hub-lease-expired]` handoff note and is leased again with the next
`fencing_token`. A worker that later renews or reports holding an expired,
reassigned or unknown lease gets `AbortLease` (and `LeaseRenewed{valid:false}`).
The hub ignores its reports. A `LeaseReport` of `completed` closes a
non-research bead in Dolt idempotently if it is still open (leaving an
already-closed bead or a research goal bead alone), `failed` releases the bead
with a `[hub-lease-failed]` note, and `parked` blocks it with a
`[hub-lease-parked]` note.

The hub saves each `LeaseReport` on its lease as `completing` before it writes
to Dolt, so a report that arrives while the tracker is unreachable is not lost.
The hub applies the saved report again on every dispatch tick and at start-up
until Dolt accepts it, then releases the lease. The first saved report wins; a
repeated report only retries it. A `completing` lease never expires, and its
bead is not dispatched again meanwhile; its reason reads `report pending:
<outcome>`. If the bead no longer exists, the report is dropped and the lease
released. An operator abort of a `completing` lease throws the saved report
away.

#### Epic acceptance leases

An epic drain whose epic carries an OpenSpec change runs the epic acceptance
gate before its integration PR may merge, while the repository's acceptance
mode is `required` (the default; `[repos."owner/repo".acceptance]` in
`--supervisor-config` sets `mode = "off"` or `max_remediation_rounds`). Once
nothing but post-merge work is left under the epic, the dispatcher reads the
tip of `origin/epic/<id>` from the repository's bare mirror (a tip at most 20 s
old; an older one is refreshed in the background first). When the epic's
`metadata.acceptance_json` has not passed or been waived at that tip, the hub
records `status = "running"` and `head_sha = <tip>` there and leases the epic
bead itself with `workflow = "acceptance"`, `target_branch = "epic/<id>"` and
`drain_epic = "<id>"`. There is one live acceptance lease per epic. A refused,
expired or aborted acceptance lease turns `running` back to `pending` and the
epic is leased again.

The worker never writes `acceptance_json`. Its `LeaseReport` carries the
`lotan.epic.acceptance.report/v1` manifest as `acceptance-report-v1:<json>` in
`reason`, and the hub evaluates it (`internal/acceptance`) whatever the
outcome:

- *pass:* `acceptance_json` records `passed` at the tip.
- *fail within the round cap:* one child task per blocking gap is filed under
  the epic. Each child carries an `acceptance-dedup: acceptance:<epic>:<sha>:<gap>`
  line in its description, so a retried report files no duplicates. The state
  becomes `remediating`, and the epic is accepted again at the new tip once
  the children close.
- *escalation:* a guardrail category or label (`needs-human`,
  `spec-contradiction`, or a top-level or per-repository `never_unattended`
  token), an exhausted round cap, or a missing, malformed or wrongly pinned
  manifest records `escalated` with its reason, files no child bead and sends
  an `epic-acceptance-escalated` supervisor wake. A new tip or an admin waiver
  clears it.

The epic bead goes back to `open` with a `[hub-acceptance]` note either way.
The server-side epic closeout keeps such an epic open until its acceptance has
passed or been waived at the branch head. It also records the acceptance stage
(`acceptance-queued`, `acceptance-running`, `acceptance-remediating` or
`acceptance-escalated`) with the acceptance status, head and round on the
drain's closeout, and the closeout flow drives those stages like `pr-open`.
`acceptance-queued` means a run is due at the tip but not leased yet (no
`acceptance_json` at the tip, or `pending` after a dropped lease): it waits for
a free worker slot. `acceptance-running` means `acceptance_json` is `running` at
the tip, that is, a lease holds the run. `lotan drain status`, the dashboard and
the closeout escalations show the stage as recorded.

The optional `--repos-config` file pins or restricts the repository-to-Dolt
mapping. A listed repository always uses its static mapping, whatever a worker
advertises:

```toml
allow_worker_advertised = true   # false: only [[repos]] entries are dispatched

[[repos]]
id = "org/repo"                  # optional; defaults to repo_name, else host:port/database
repo_name = "org/repo"
dolt_host = "dolt.internal"
dolt_port = 3306                 # optional
dolt_database = "repo"
dolt_prefix = "repo"             # optional
git_remote_url = "git@github.com:org/repo.git"  # optional
default_branch = "main"          # optional
```

### Running a loop as a hub worker

A loop runs as a hub worker with `[server] mode = "worker"` in
`~/.lotan/config.toml` or `lotan loop --hub-mode worker` (the flag wins;
`--hub-mode standalone` forces the ordinary loop). A worker needs
`[server] enabled = true` and a `server`-shape `[tracker]` (the shared Dolt
server); without either, `lotan loop` exits non-zero before its first tick,
and the shared-tracker refusal names the repair command
`lotan --repo <R> update --assets-only`, which seeds the tracker from the
committed `[tracker]` keys. `loop`, `serve`, `attach` and `drain start|restart`
run that per-repository seed themselves before the check, so an upgraded
worker whose only tracker identity is the committed keys starts without it.
`lotan tick` refuses to run in a worker-mode repository.

```toml
# ~/.lotan/config.toml
[server]
enabled = true
address = "hub.lan:7420"
mode = "worker"
worker_tags = ["gpu"]           # optional; matched by worker-tag:<tag> bead labels
# lease_renew_interval = "1m"   # optional; defaults to the hub's announced period
```

The worker registers its capabilities (every `[worker] harnesses` entry, the `[usage]
auth_keys` providers, OS, architecture, `worker_tags`, `max_slots` =
`[zellij] max_panes`) and its tracker (Dolt host, port and database, the
`.beads/config.yaml` `issue-prefix`, the `origin` remote URL and the
`[worktree] base_ref` branch). It records the `hub_repo_id` the hub resolves in
`<state dir>/hub-repo-id`. After each tick it advertises its free slots (the
leases its next tick would start: free panes capped by `max_spawns_per_tick`,
less the leases already waiting or being started, and none under a hold), its
held leases and a hold reason (operator pause, worker command or worktree
guardrail, API budget, provider throttle or memory pressure).

Each tick still runs every reconcile phase (reconcile, revive, park, dead
workers, reap, worktree sweep) over its runs, but never lists drains, closes
epics, calls `bd ready` or `bd claim`. Instead it takes the `DispatchLease`
messages the hub sent; a lease wakes the conductor's cadence at once. A worker
acknowledges an admitted lease only once its worktree and pane are up, so the
ack timeout must cover a tick already under way plus that start. A lease is refused
(`LeaseAck{accepted: false}`, nothing written to the tracker) when the local
guardrails a selected bead faces refuse it: no worker command, worktrees off
under `require_worktree`, a `never_unattended` or control-character label, an
operator pause, a memory, API-budget or provider hold, no free pane, the
per-tick spawn ramp, or a bead that already has a run here. A tick queues every
refusal before it starts the first admitted lease, so an excess lease goes back
to the hub before the slow worktree and pane start of the leases ahead of it.
An admitted lease
starts exactly like a claimed bead — `run.claimed` (with `lease_id` and
`fencing_token`), a worktree off `target_branch` when set (else the drain epic's
integration branch, as a drained child gets), a pane — and is answered
`LeaseAck{accepted: true, run_id}`. Because the hub claimed the bead in Dolt
as `lotan-hub`, the pane's wrapper reads the lease id from `run.claimed` and
exports `LOTAN_HUB_LEASE` and `BEADS_ACTOR=lotan-hub` to the agent (for both
the initial spawn and any revive) so `bd` and `.lotan/scripts/bead_tracker.py`
claim, close and release the bead under the hub's actor. Held leases are
renewed every renew
interval; a restarted worker reads them back from its runs' journals and sends
each one's `LeaseAck{accepted: true}` again (the hub ignores a repeated ack of
an active lease), since the previous process may have died before sending it.

A lease the hub brokered a Vault token for (`DispatchLease.vault_token`) hands
its run that access without the token touching argv, the journal or a report:
the worker writes the token to a unique `<run dir>/vault-token-*` file per lease (mode 0600), and the
pane's wrapper exports `VAULT_TOKEN_FILE` (that path), `VAULT_ADDR` and
`VAULT_NAMESPACE` to the agent only, dropping any inherited `VAULT_TOKEN`. While
the lease stays active, the hub automatically mints a fresh non-renewable token
before expiry during `LeaseRenew` (`LeaseRenewed.vault_token`), the worker
atomically rewrites `<run dir>/vault-token-*` in place, and every minted
accessor is revoked when the lease ends. Deploy-labelled, `post-merge`-labelled,
and `PostMergeSet` beads are leased with `workflow = "deploy"` (upgrade workers
before upgrading the hub so workers accept the `"deploy"` workflow). Before the
bead's deploy approval card is approved (or while `DeployHold` is set, or after
a blanket grant expires or is revoked), a `"deploy"` lease resolves its Vault
policy via `"deploy-plan"` (falling back to `"<owner>/<repo>"` or
`worker_policy`, or staging an empty placeholder `vault-token-*` file with
`VAULT_ADDR`/`VAULT_NAMESPACE` when only `"<owner>/<repo>/deploy"` is
configured). Approving the bead's deploy card immediately pushes an elevated
`"<owner>/<repo>/deploy"` token over `LeaseRenewed.vault_token` (blanket-settled
approvals elevate on the next `LeaseRenew`), and every base, refreshed, and
elevated accessor is revoked when the lease ends. The
file is removed when the agent exits, when the lease ends or is aborted, and
when the start fails, and any leftover is swept before the run is archived; a revived pane is not given one. A lease without a token
changes nothing.

A run's end becomes a `LeaseReport` the hub applies to Dolt: a reaped run
reports `completed` (with its pull request URL and branch), a run the
scheduler would release reports `failed`, and one it blocks or parks (blocked,
exhausted or off-workflow) reports `parked` (releasing and archiving the local
run once flagged so the slot frees and a later re-dispatch starts afresh). A
parked hub run is never auto-revived by the worker: the hub blocks the bead and
the worker leaves `needs-human` on it, so clearing the bead's blocked status
and `needs-human` label lets the hub re-dispatch it.
On `AbortLease` or `LeaseRenewed{valid: false}` the worker culls the run's pane
and journals it released, and drops every later tracker write for that bead;
it never calls `bd release`. A lease aborted while its worktree was being
created gets no pane: the run is journalled released, the worktree that start
created is removed and the run is archived. While the hub is unreachable the worker keeps
supervising its leased panes, queues acks and reports and delivers them after
the next `Hello` and capacity, and never selects or claims locally. Every
report is also journalled on the scheduler run (`lease.report_queued`, settled
by `lease.report_delivered` once sent), so a report a restart or reload would
lose is re-sent; the hub ignores a report for a lease no longer live.
A leased run a previous process claimed but never gave a pane (it ended
between `run.claimed` and the spawn) is handed back on the next tick as a
`failed` report, so the hub reopens the bead rather than the restored lease
being renewed forever (see
[Claims that never got a pane](scheduler-safety-resources-1.md#claims-that-never-got-a-pane)).
`lotan release --run <id>` of a leased run does not call `bd release`, which
refuses a bead the hub holds: it journals a `failed` report for the run's lease
(`lease.report_queued`), and the worker loop's own report for the vanished run,
or the next loop start's re-send, gives the lease back to the hub, which
reopens the bead.
A hub that answers without `dispatch_mode = "hub"` leaves the worker idle with
one warning.

In a worker-mode repository `lotan drain add|remove|list|status|allow` manage
the hub's shared drain list through `/api/v1/repos/{hub_repo_id}/drains`
(`add` posts `HubDrainAddRequest`, `remove` is `DELETE …/drains/{bead}`,
`allow` posts `HubDrainAllowRequest` to `…/drains/{bead}/allow`, `list` and
`status` read `HubDrainList`; `--json` prints the hub's document, whose
`progress` carries `postMerge`, `wedged` and `wedgedReason`). `status` text
keeps one summary line per drain (`<id> [<kind>] <closed>/<total> closed,
<workable> workable, <blocked> blocked, <needs-human> need a person`) and
indents the `closeout:`, `blocked:`, `needs-human:`, `no-auto:`, `post-merge:`
and `wedged:` lines under it when present, `closeout:` even when the hub could
not measure the drain (see
[Worker-mode `lotan drain status`](scheduler-drains.md#worker-mode-lotan-drain-status)). The hub
answers `add` with the new `HubDrainEntry` (201), or, for an `--if-absent`
bead already drained or covered by an epic drain, with the unchanged
`HubDrainList` (200), printed as a skip (`--json`:
`{"skipped":true,"bead_id","hub_repo_id","drains"}`). The hub keeps no
removal note, so `remove --note` warns that it is not recorded. The id is
the recorded `hub_repo_id`, else the lowercase `owner/repo` of the `origin`
remote, else the tracker's `host:port/database`. The hub's HTTP API needs its
admin token: `--hub-token-file PATH`, else `$LOTAN_HUB_ADMIN_TOKEN_FILE`, else
`[server] admin_token_file` (local-only, `~/` expanded), else `[server]
token_file`. A per-worker token gets HTTP 403, and the command says to pass
the admin token instead. `drain start|stop|restart|logs` are unchanged.
Inside the supervisor runtime (`lotan supervisor run`, and any `lotan supervisor`
verb with `LOTAN_SUPERVISOR_RUNTIME=1`), the CLI prefers
`$LOTAN_HUB_SUPERVISOR_TOKEN_FILE`, else `[server] supervisor_token_file`
(local-only, `0600` file rules, hidden inside worker sandboxes); a configured
but unreadable supervisor token file fails immediately with no fallback. When no
supervisor token is configured it falls back to the admin chain above, writes a
one-line stderr warning once per process, and reports
`hub_credential: "admin-fallback"` in `lotan supervisor status --json`
(`"supervisor"` when configured). Outside the supervisor runtime, `lotan
supervisor`, `lotan drain` and `lotan release owner` use the admin chain
unchanged, while the worker loop keeps sending `[server] token_file`.

### The incident watcher on the hub

The hub is the incident control plane; it never probes a target itself.
Watcher runners are its data plane: a client registering with
`mode = "watcher-runner"` uses a `worker` token, must name its `repo_name`
(the token must allow it, else `PERMISSION_DENIED`; an empty one is
`INVALID_ARGUMENT`), advertises `watch_capabilities` (plugins, `[a-z0-9._-]`
tags, `max_concurrent`), gets no `dispatch_mode` and is never enrolled in bead
dispatch. A `mode = "worker"` client that also advertises
`watch_capabilities` takes both bead leases and watch jobs on the same stream.
Watch frames (`WatchJobAck`, `WatchJobResult`, `WatchRunnerCapacity`) drain on
the stream's own queue, off the receive loop, so they never delay
heartbeats.

The `WatchDispatcher` sends each `WatchJob` to a runner registered for the
job's repository that carries the job's plugin and every runner tag, with the
most free slots. A job past its `deadline_at` is aborted (`AbortWatchJob`) and
reported as `timeout`; a refusal is `refused`; a runner that disconnects ends
its jobs as `error`. None of them is retried blind. A job a runner holds that
the hub does not know (one issued before a hub restart) is aborted, and on
startup every `hub_incident_actions` row still `dispatched` past its deadline
becomes `aborted`. `spec_json` is `lotan.watcher.job/v1` (`watcher.JobSpec`):
allowlisted params and `secret_ref` names only, plus, when
`[watcher] silence_provider` is set, the maintenance silence the runner checks
before it reports a failing probe or runs a remediation.

The `WatcherCoordinator` runs every hub tick:

- **Patrols.** Each enabled `[watcher.checks.*]` is dispatched every
  `interval` as a `probe`. Every result is a `hub_incident_checks` row.
  `failure_threshold` consecutive `failing`/`degraded` results open (or recur
  on) the `check:<name>` incident; `ok` resolves it. A result the runner
  reports `silenced` is recorded `suppressed` with `suppressed_by` and opens
  nothing: no incident, card, remediation or notification.
- **Blast radius.** With `[watcher.topology]`, a new incident on a service
  whose transitive dependency already has an open root is linked under it
  (`parent_incident_id`, a `correlated` event); a new root adopts the open
  roots of its dependants that opened or reopened within `storm_window` and
  withdraws their pending cards. A child raises no card, Tier 2 bead or
  notification while its root is open. When an incident resolves, its open
  children move up under its own open parent; otherwise they are unlinked and
  their next observation counts as a new incident.
- **Tier 0.** A new root collects recent changes within `change_lookback`:
  the hub's own `deploy.exec`, `deploy.rollback`, `pr.merge`, `pr.closeout`,
  `release_pr.merge` and `release_plan.promote` audit rows and deploy soaks,
  plus a `change_query` job to each `change_providers` entry. They are merged
  (bounded, scrubbed) into `evidence_json.recent_changes`, with one
  `change_correlated` event per source. A check with
  `params.diagnose_loki_query` also gets a `log_query` job whose summary
  becomes the incident's diagnosis (`triaged`).
- **Tier 1.** A new root whose check names a `remediation` passes the
  playbook's `allowed_params` (a refusal is a `denied`
  `incident.remediate` audit row and nothing else), the circuit breaker
  (an open circuit records a `circuit_open` action and escalates),
  `cooldown` times `backoff_multiplier` per consecutive failure (capped at
  7 days), and `max_attempts_per_window`. A still-failing `open` root re-runs
  the gate on each failing patrol, so Tier 1 resumes once a cooldown or a
  maintenance silence ends. By default it then opens one `hub_approvals` card
  of kind `incident-remediate` (`target_ref`
  `<incident_id>:<playbook>:<attempt>`, reused after a restart), sets the
  incident `awaiting_approval` and sends `approval_pending`. An approval
  dispatches the `remediate` job; a rejection records the action `rejected`
  and escalates with no job, and an approval whose playbook was since removed
  or disabled records the action `failed` and escalates with no job. Only `require_approval = false` dispatches
  unattended. A result with PreCheck, Execute and PostVerify all passing
  resolves the incident; any failure, an exhausted window or a deadline
  abort opens the circuit for `circuit_breaker_duration` and escalates.
- **Tier 2.** One bead per incident, labelled `incident-fp:<key>` (filed,
  or commented when still unfinished), carrying the forensic summary and the
  Tier 1 history. The incident becomes `escalated`, an `incident_escalated`
  notification goes out, and the supervisor gets an `incident-escalated`
  wake. When the incident resolves, its linked bead is reconciled: auto-filed
  beads without `needs-human` get a resolution note and are auto-closed;
  `needs-human` beads stay open with a resolution note and an actionable
  `incident-resolved-recheck` wake.
- **Postmortem.** A root that resolves with a severity in `on_severities`,
  or with `recurrence_threshold` resolutions within `recurrence_window`,
  files or updates one `postmortem-fp:<key>` bead (`postmortem_bead_id`,
  with `bead_labels`), logs `postmortem_requested`, wakes the supervisor
  (`incident-postmortem`) and sends `postmortem_due`. The bead's blast
  radius counts the root's child incidents at resolution.
- **Self-monitor.** No connected runner with an enabled check's
  `runner_tags` for `runner_offline_after` (counted from hub start, or from
  when the last matching runner dropped) opens the sev1
  `self:runner-offline:<tags>` incident (`source_kind = "self"`). A check
  without a real probe result (`ok`, `degraded`, `failing` or `suppressed`;
  a job that times out, is refused or errors does not count) for
  `check_stale_multiplier` intervals opens the sev2
  `self:check-stale:<check>` incident. Both resolve on recovery.

The `NotifierHub` delivers to each enabled `[notifiers.*]` whose `events`,
`min_severity` and `repos` match. A repeat of the same dedup key within
`repeat_interval` is skipped. Inside `[watcher.quiet_hours]` a notification
that is neither sev1 nor in `bypass_severities` is stored `held_quiet` until
the window ends, then delivered (as one digest per notifier with
`morning_digest`); held rows survive a restart. Every newly created pending
`hub_approvals` card routes as `approval_pending` (deduplicated per
`approval_id`). Thin-supervisor `needs_decision` escalations route as
`escalation_needs_decision`, most severe first. Every delivery is a `hub_notification_log` row (`sent` or
`failed`). Every event field (title, summary, service, runbook, URL, dedup
key and field keys and values) is scrubbed before it is stored or delivered.

**HTTP and SSE API.** Reads (`viewer`, `operator`, `admin`, or a `supervisor`
token scoped to the repository): `GET /api/v1/repos/{repoId}/incidents`
(`?status=&active=&roots=&service=&sourceKind=&parent=&limit=`),
`GET .../incidents/{incidentId}` (evidence with recent changes, the event and
action timeline and the blast-radius children),
`GET .../watcher/checks` (the newest run of each check, or one check's history
with `?check=&limit=`) and `GET /api/v1/watcher/runners` (the connected
runners, each row shown only when the token covers its repository). Actions,
for `operator`, `admin` and a scoped `supervisor`, each an audited row:
`POST .../incidents/{incidentId}/resolve` and `.../suppress` (`{"note"?}`) and
`POST .../watcher/run-check` (`{"check"}`; `202`, the result arrives as a
check run; `409 check-in-flight`, `503 no-runner`, `404 check-not-found` for a
check of another repository or a disabled one). Suppressing a resolved incident
is `409 incident-resolved`; with `[watcher] enabled = false` run-check and
remediate dispatch nothing and answer `503 unavailable`. `POST .../incidents/{incidentId}/remediate`
(`{"params"?}`) runs the incident's Tier 1 playbook on request: it is
`admin`-only, human-only (a `supervisor` or `worker` token gets `403`), needs a
recent OIDC sign-in, and its call is the approval, so no card opens while the
parameter allowlist, circuit breaker, cooldown and attempt window still apply
(`400 invalid-params`, `409 not-remediable` or `remediation-held`, `503 no-runner`
when no connected runner matches, which records no action, cooldown or
escalation); audited as
`incident.remediate.request`, recording the parameter names only. A `worker`
token is refused `403` on every one of these routes. An `incident-remediate`
card is decided with `POST /api/v1/approvals/{approvalId}/decide` like any
card: approving needs the `admin` role and, for an OIDC session, a recent
sign-in; an `operator` may reject; a `supervisor` or `worker` token gets `403`.
The decision is queued to the incident engine (`Host.QueueApprovalDecided`),
which dispatches the `remediate` job after an approval. Every write to the
incident ledger publishes an `incidents` SSE event (`{"hubRepoId"}`) to the
streams that cover the repository. The hub prunes the ledger once at start and
daily by `[watcher] incident_retention_days`, `check_retention_days` and
`notification_retention_days`. A hub with a `--supervisor-config` hosts the
dispatcher, coordinator and notifier hub; open `needs_decision` escalations
are offered to the notifiers every 30 seconds.

### Running the hub in k3s

The homelab runs one shared hub in the prod k3s cluster
(`infra/instances/prod/lotan-server`, namespace `infra`), reachable at
**`hub.example.com:7420`** (MetalLB `192.0.2.141`). It is the same
`lotan-server serve` process in a container image built from
`cmd/lotan-server/Dockerfile` (`registry.example.com/lotan-server:<X.Y.Z>`, the
exact stable release pinned in the chart's `image.tag`). The image is
`FROM cgr.dev/chainguard/git` pinned by digest, a distroless-style base that
provides `git` and the system CA certificates and no `gh`. It runs as
`65532:65532`, its entrypoint is `/lotan-server` with `serve` as the default
command. The base does ship `/bin/sh`; the server never shells out, and the chart
runs the image under the read-only contract below.

The pod runs with `readOnlyRootFilesystem: true`, `runAsNonRoot: true`,
`runAsUser`/`runAsGroup`/`fsGroup` `65532`, `allowPrivilegeEscalation: false`
and `capabilities.drop: ["ALL"]`. The hub writes only to two writable `emptyDir`
mounts: `--workspace-dir=/var/lib/lotan/workspaces` (where the mirrors and
worktrees live; the mirror persistence decision below moves it to a PVC) and
`/tmp`. `HOME` is unset or `/`; the server handles that and
writes nothing to the image. Forge access needs TCP `443` egress to
`api.github.com` and `github.com` (plus DNS). The `[forge]` table is added in a
second rollout, after the first has proven the read-only pod runs without it;
until then `/prs` and the closeout route answer `503`. Rollback is removing
`[forge]` or pinning the previous image tag; the store is untouched. To use it, set the user-wide address on each machine
and restart the loop:

```toml
# ~/.lotan/config.toml
[server]
address = "hub.example.com:7420"
```

The dashboard is then `http://hub.example.com:7420/`. A non-loopback
address never auto-starts a local hub, so the loop only dials the shared one.
The hub's registry is in memory and the pod has no volume for it (the
`--workspace-dir` PVC of the mirror persistence decision below holds only
mirrors and worktrees): a restart or an image upgrade empties it, and the loops re-register on their next reconnect.

**Mirror persistence (decision).** Give `--workspace-dir` a persistent volume
(a single-writer `ReadWriteOnce` PVC, sized for every mirrored repository plus
worktree headroom, a few GiB for the current repositories) instead of an
`emptyDir`, and keep `/tmp` an `emptyDir`. With an `emptyDir` every restart
re-clones every mirror in full: a 141 MiB pack spends minutes in `index-pack`
under the pod's `500m` CPU limit, during which that repository's epic
closeout and release-train flows skip it. On a persistent volume a restart
only runs an incremental `git fetch` per mirror, and the hourly mirror
maintenance still evicts mirrors of repositories that left the hub. Raising
the CPU limit is the fallback when no PVC is available: it shortens every
first clone but pays for it on each restart, so prefer the volume. Nothing
else is configured: the first clone of a missing mirror runs in the
background under its own 30-minute timeout (every other mirror git call keeps
the ordinary 60-second one), at most one per mirror whichever flow asked, and
in a side directory that is renamed into place only when complete. Periodic
passes (epic closeout, supervisor flows, the acceptance epic-tip read) skip a
repository whose mirror is still cloning rather than wait (a deploy card is
not published until its commit can be read), so other repositories are not delayed, and
the supervisor flows run again as soon as the clone completes (the closeout
pass picks it up on its next `--closeout-interval`); an explicit request (an approval-triggered deploy, a merge, a deploy commit
check) waits for it. A failed first clone is discarded, since git cannot
resume a clone, so keeping partial clones across attempts is not viable; the
mirror then backs off per repository (1 minute, doubling, capped at 30
minutes, reset by a success) instead of retrying every tick, and logs one
`hub mirror: first clone failed; backing off` warning per failure episode and
one `hub mirror: first clone recovered` when it succeeds. A side directory
left by a server stopped mid-clone is removed by mirror maintenance once it is
an hour old and no clone of it is running.

**Exposure, stated plainly.** Access is the bearer credential above, but the hub
has no TLS, so the token and terminal bytes cross the network unencrypted and
network reachability still matters. There is
no Ingress, SSO or Traefik route; the Service is a dedicated LoadBalancer with
`externalTrafficPolicy: Local`. The chart's NetworkPolicy admits TCP 7420 only
from `192.0.2.0/24` and `198.51.100.0/24`, which is the LAN together with the
tailnet (its subnet routers advertise exactly those routes). The cluster's
`infra` namespace baseline also admits same-namespace and `kube-system` pods to
it. Do not widen the CIDRs or add an Ingress without adding TLS first.

**Upgrading.** The chart pins an exact release, never a moving tag. Build the
image for the new version, then bump `image.tag` (and the chart's `appVersion`)
in a pull request; the nightly prod deploy rolls it out, or an operator runs
`mise run helm:install:service lotan-server -e prod`:

```sh
gh workflow run nightly_publish.yml --ref main -f target=shachar-image -f shachar_version=<X.Y.Z>
```

The first install is operator-run. See
[Platform services](./infrastructure.md#platform-services) for the full
deploy, rollback and exposure record.

### What a loop sends and answers

The loop's hub client (`internal/hubclient`) registers, heartbeats at the
interval the hub announces, and pushes the repository state whenever it
changes: the board view composed by `internal/webview` (scheduler and tracker
health, drains, the fleet's runs, attention, questions, Research approvals,
pending requests and eligible beads, each run joined to its local hc terminal
when its pane id is a live one) plus the beads closed in the last 24 hours,
read from `archive/` (runs reaped or done) and any active bead-closed run, so
the list survives a loop restart. It registers with `repo_name` (`owner/repo`
from the `origin` remote, else the first remote, else empty) and honours
`epics_only` backlog searches by returning only unfinished top-level
non-molecule epics.

It answers the hub's requests with typed replies; a refusal carries one of the
codes `REFUSED`, `NOT_FOUND`, `UNAVAILABLE`, `INVALID`, `UNSUPPORTED` or
`INTERNAL`:

- **Backlog search** over the unfinished beads, matching every query word
  against id, title and labels; each hit shows its id, title, status, priority,
  type and labels.
- **Answer a question**: the same `input.answered` record (actor `human`) that
  `lotan answer` appends. An invalid or unknown run is `NOT_FOUND`, a
  question not pending `REFUSED`, an empty answer or one over 16 KiB `INVALID`.
- **Request Research**: appends `research.requested` to the `_scheduler`
  journal after re-checking eligibility on a fresh tracker read (below).
- **Terminals**, relayed to the local herdr-core (hc) daemon over its unix
  socket (`internal/hcrpc`): list, start, kill, remove and attach. An attached
  terminal's output, input, resizes and close travel over the hub connection;
  closing the browser detaches without killing the terminal. A change in hc's
  terminal set is announced to the hub. With no hc socket these answer
  `UNAVAILABLE`.

These are the loop's only writes on the hub's behalf: two journal appends and
the hc terminal verbs. It creates no bead.

### Shared drains, leases and tokens (admin API)

The routes below are admin-only like the rest of `/api/` (a per-worker token
gets `403`), need the hub store (`503 unavailable` without one) and use
protojson bodies except `/api/v1/tokens`, whose fields are plain JSON
(`tokenId`, `name`, `role`, `repos`, `source`, `createdAt`, `revokedAt`,
`lastUsedAt`). A `{repoId}` is a canonical `hub_repo_id` such as `org/repo`,
path-escaped (`org%2Frepo`).

- `GET /api/v1/repos` (`HubRepoList`): every hub-managed repository with its
  Dolt mapping and a `tracker` health (`ok`, `error`) from a schema probe.
- `GET /api/v1/repos/{repoId}/drains` (`HubDrainList`): the repository's shared
  drains in dispatch order (drain bead priority read fresh, ties in rank
  order; rank order alone when the tracker is unreachable), each with its
  closeout in flight and live `progress` read from Dolt (unset when the
  tracker is unreachable). An entry's `rank` is its 0-based place in that
  order, so a measured `progress.rank` is always `rank + 1`.
  `POST .../drains` (`{"beadId","maxPriority"?,"note"?,"ifAbsent"?}`) admits an
  epic or bead as the last drain with the standalone rules (a closed or blocked
  bead is `409 refused`, a duplicate `409 already-drained`, a bead under an
  epic drain `409 under-active-drain`, a ceiling on a bead or outside 0..4
  `400`; `ifAbsent` turns the two `409`s into a `200` listing the drains) and
  answers `201` with the `HubDrainEntry`, its `setBy` naming the caller. A bead
  labelled `needs-spec`, `needs-human` or a `never_unattended` token is
  `409 guardrail-blocked`, and every outcome is audited as `drain.add`. `DELETE .../drains/{beadId}` removes
  one (`204`, `404 not-drained`), and `POST .../drains/{beadId}/allow` clears a
  no-auto bead (named by `{beadId}`, in or under exactly one drain) for
  unattended work until that drain ends.
- `GET /api/v1/leases?hub_repo_id=&state=` (`LeaseList`): by default the live
  leases (`pending_ack`, `active`, `completing`); `state` takes a comma list
  of states or `all`. `POST /api/v1/leases/{leaseId}/abort`
  (`{"reason"?}`, at most 256 bytes) releases the bead in Dolt with a
  `[hub-lease-aborted]` handoff note, marks the lease `aborted` (answering
  `200` with it) and orders its worker to kill the run; an ended lease is
  `409 lease-not-live`, an unknown one `404 lease-not-found`. Aborts spend the
  bead's `lease_abort` budget (`override` is admin-only, see below) and are
  audited as `lease.abort`.
- `GET /api/v1/tokens`, `POST /api/v1/tokens` (`{"name","repos","role"?}`;
  the response carries the raw `token` once) and `DELETE /api/v1/tokens/{tokenId}`.

#### Hub drain progress fields

A drain's `progress` (`lotan.hub.v1.DrainView`) is the measurement
`lotan drain status` makes, in protojson camelCase. Fields 21 to 23 are
additive, so an older client or hub reads them as empty or `false`, and the
minimum client version is unchanged:

| Field | Type | Meaning |
| --- | --- | --- |
| `postMerge` | string[] | the epic's unfinished post-merge set; `[]` when none |
| `wedged` | boolean | the epic drain cannot move by itself (0 workable, 0 in progress, no closeout progressing) |
| `wedgedReason` | string | one line naming what holds a wedged drain; `""` otherwise |

The same fields ride on `GET /api/v1/clients/{clientId}/state`
(`board.drains`), SSE `event: state` and `SupervisorStatusSnapshot.instances`.
While `closeout.stage` is `post-merge` the drain stays `done: false` and
active. When Dolt is unreachable `progress` is unset but `closeout` is still
reported from `hub_drains`.

`GET /api/v1/events` adds `drains` and `leases` events, each
`{"hubRepoId"}`, whenever a repository's shared drains or leases change; a
client re-reads the lists. It also sends `release-train` and `approvals`
events with the same body when a repository's release-train state or its
approval cards change, and a `devops` event when a repository's DevOps
telemetry (CI runs, tests or regressions) changes.

### Server-backed supervisor actions

The hub runs these actions itself, for an admin or for a `supervisor` token
scoped to the repository. Bodies are plain JSON with lowerCamelCase fields,
and an unknown field is `400`. Each route needs the hub store, and each one
with its own backend (tracker writes, forge, closeout flow or deploy
executor) answers `503 unavailable` until `lotan-server serve` configures
that backend. Every mutating route records its outcome (`ok`, `denied` or
`failed`) in `hub_action_audit`, including refusals. Routes marked *human*
are admin-only; a supervisor or worker token gets `403` there, and the refusal
is audited as `denied`.

- `GET /api/v1/repos/{repoId}/beads?status=&label=&type=&parent=&q=&limit=`:
  the repository's non-ephemeral beads (`status` is a comma list or `all`,
  unfinished by default; `limit` 1..500, default 100) as `{"hubRepoId",
  "beads"}`. `GET .../beads/{beadId}` returns one bead with its
  `description`, `notes`, `dependencies`, `metadata` and `comments` in
  `(created_at, id)` order. Every free-text field is secret-scrubbed. Both
  need a tracker with the read surface (`*doltbeads.Client`), else `503`.
- `POST /api/v1/repos/{repoId}/beads` (`{"title","description"?,"issueType"?,
  "priority"?,"labels"?,"parent"?,"blockedBy"?,"targetHost"?,"targetTags"?,
  "drain"?,"drainNote"?,"dedupKey"?,"fixesBead"?,"override"?}`): creates the
  bead in Dolt in one transaction. The
  transaction adds `host:<targetHost>` and `worker-tag:<tag>` labels and the
  parent and blocker edges. With `drain` the bead also becomes the
  repository's last shared drain and the dispatcher is woken, so only a worker
  on that host (with those tags) is leased it. The route answers `201` with
  `{"bead","drain"}`. A missing parent or blocker is `404`, and nothing is
  written. With `drain`, a bead labelled `needs-spec`, `needs-human` or a
  server or repository `never_unattended` token is refused
  `409 guardrail-blocked`. A `dedupKey` adds the label `dedup:<key>`; while an
  unfinished bead carries it (or a fix-bead budget entry of the last 24h links
  a bead that is not closed) the route answers `409 duplicate-fix-bead` with
  `existingBeadId`. A fix bead (`dedupKey` or `fixesBead`) spends the
  `fix_bead` budget of `fixesBead` (or of the repository).
- `PATCH /api/v1/repos/{repoId}/beads/{beadId}` (`{"addLabels"?,
  "removeLabels"?,"note"?,"block"?,"release"?,"deps"?:[{"dependsOn","type"}]}`)
  and `POST .../beads/{beadId}/close` (`{"reason"}`). A non-admin caller's
  `removeLabels` naming a guardrail label (`needs-human`, `needs-spec` or a
  `never_unattended` token, prefixed forms included), the `deploy` label (any
  case, `deploy:<x>`, `<dimension>:deploy`) or `security-secret-leak` is refused `409 guardrail-label`
  and audited `denied`; unpark through `unblock` below.
- `POST .../beads/{beadId}/unblock` (`{"reason","approvalId"?}`, audit action
  `bead.unblock`): the governed unpark of a bead that is `blocked` or carries
  `needs-human` / `claim-replication-halted`. It is refused `409` with
  `bead-closed`, `not-parked`, `open-blockers` (a `blocks` dependency is still
  open; the message lists them) or, for a gated bead (a `deploy` label, a
  label carrying one of the repository's `never_unattended` tokens or, for a
  non-admin caller, `security-secret-leak`),
  `approval-required` / `approval-mismatch` unless an approved approval of the
  same repository targets the bead (`approvalId`, when given, must be that
  card). A card the deploy flow settled under a blanket deploy grant never
  counts: only a person's approval unblocks. Otherwise it removes the held labels present, reopens the bead with
  the reason noted, aborts the bead's live lease (`503` when the hub does not
  dispatch leases), wakes the dispatcher, and resolves the connected
  supervisors' open escalations about the bead. The `200` reply is the bead
  with `removedLabels`, `abortedLease`, `previousStatus` and
  `escalationsResolved`.
- `GET /api/v1/repos/{repoId}/prs`: the open pull requests, each with its
  release-train `classification` (`patch-safe`, `release-patch`, `release-minor`,
  `release-major`, `capability` or `unknown`), `mergeAllowed` and `blockedReason`.

#### Hub-mediated Vault pre-flight, mechanical seeding, and worker probes

When `--supervisor-config` configures `[vault]`, `lotan-server` exposes
repo-scoped Vault diagnostics, immutable server-side mechanical seeding,
fail-closed deploy pre-flight, and lease-bound worker probes. All Vault policy,
secret registry, prefix allowlist, and pre-flight config comes solely from
trusted `--supervisor-config` (never from a repository); invalid keys, paths,
prefixes without a trailing `/`, out-of-range bounds, duplicate coordinates, a
`source = "human"` entry declaring a generator, or `preflight_vault` without
`[vault]` fail `lotan-server serve` startup with exit `2` before opening the
hub store.

**Configuration tables (`--supervisor-config`):**

| Table / Key | Purpose |
| --- | --- |
| `[vault]` `probe_policy`, `seed_policy`, `probe_ttl`, `seed_ttl`, `default_mount`, `default_auth_mount` | Optional single-op child token policies (`renewable: false`, minted on demand and revoked on `defer`; fail-closed if Vault refuses `/v1/auth/token/create`, never falling back to the broker token) plus default KV-v2 and auth mounts. |
| `[vault.secrets."<id>"]` | Registered secret entry: `repos` (`["owner/repo"]` or `["*"]`), `source` (`"mechanical"` or `"human"`), `mount`, `path`, `required_keys`, optional `reader_policy`, `reader_auth_role`, `reader_auth_mount`, and (for `mechanical` only) `generator` (`ssh-ed25519`, `random`, `uuid`, `password-hash`) or per-key `[vault.secrets."<id>".keys.<name>]`. |
| `[repos."<id>".vault]` | Per-repo `default_mount`, `default_auth_mount`, `probe_prefixes`, and `seed_prefixes` (each prefix must end with `/`, fail-closed). An explicit `[vault.secrets.*]` entry with `source = "human"` always wins over `seed_prefixes`. |
| `[[deploy.adapters.<name>.preflight_vault]]` / `[[repos."<id>".deploy.preflight_vault]]` | Declarative Vault pre-flight checks (`secret_id` or `mount`/`path`, `check_keys`, `required_keys`, `reader_policy`, `reader_auth_role`, `reader_auth_mount`, `auto_seed_mechanical` default `false`, `seed_mode` `create-only` \| `add-missing-keys`). |

**HTTP and gRPC contracts:**

- `GET /api/v1/repos/{repoId}/vault/status` (`RoleAdmin` or scoped `RoleSupervisor`; `403` for `RoleWorker`; `503` if `[vault]` is unset): returns Vault health, broker token validity/TTL, and the repository's non-secret `defaultMount`, `defaultAuthMount`, `probePrefixes`, `seedPrefixes`, and registered `secrets` summaries.
- `POST /api/v1/repos/{repoId}/vault/probe` (`RoleAdmin` or scoped `RoleSupervisor`): accepts `{"secretId"}` or `{"mount"?,"path"}` plus optional `checkKeys`, `requiredKeys`, `readerPolicy`, `readerAuthRole`, `readerAuthMount`. Verifies the target mount is KV v2 via `/v1/sys/internal/ui/mounts/` (KV v1 or non-KV mounts are refused with `422 unsupported-kv-version`), probes KV-v2 `/metadata/` (and `/data/` server-side only when `checkKeys` or `requiredKeys` is set, projecting sorted key names only), and evaluates Vault HCL/JSON ACL policies and auth roles into one verdict: `reader-missing` (role or policy `404`), `policy-denied` (probe token `403` on mount/metadata/data/role/policy lookup with `deniedActor: "probe-token"`, or reader ACL omits/denies `read` on `<mount>/data/<path>` or fails to parse), `missing` (secret or any required key absent), or `present`. A version is live when `destroyed` is `false` and `deletion_time` is empty or in the future (`deletion_time > now`, e.g. from `delete_version_after`); it is treated as deleted only when `destroyed` is `true` or `deletion_time <= now`. An unparsable `deletion_time` fails closed (zero-echo error). Audited as `vault.probe`.
- `POST /api/v1/repos/{repoId}/vault/seed` (`RoleAdmin` or scoped `RoleSupervisor`; OIDC admin sessions require a recent sign-in within the step-up reauth window, else `403 step-up-required`; bearer tokens are unaffected): verifies the target mount is KV v2 (`422 unsupported-kv-version` with zero writes on KV v1) and generates mechanical secrets strictly server-side (unknown JSON fields and caller literals refused with `400`). Refuses `source = "human"` with `403 human-secret-denied` even under `seed_prefixes`. Vault HTTP `403` during seeding (mount lookup, `add-missing-keys` KV-v2 read, or KV-v2 write) fails closed with `403 policy-denied` (zero writes and a `denied` `vault.seed` audit row) rather than `502 vault-error`. Defaults to `mode = "create-only"` (`cas=0`: returns `201` on create, `409 already-exists` if present); opt-in `mode = "add-missing-keys"` is allowed only for secrets registered in `[vault.secrets."<id>"]` with `source = "mechanical"` (unregistered `seed_prefixes` matches are refused with `403 seed-mode-not-allowed`, and path-only `preflight_vault` entries with `auto_seed_mechanical = true` and `seed_mode = "add-missing-keys"` fail startup with exit `2`). In `add-missing-keys` mode, a live version with a future `deletion_time` is preserved (only missing keys are written with `cas=current_version`, `200` with `noop: true` if all keys already exist), while a soft-deleted (`deletion_time <= now`) or destroyed latest version is refused with `409 secret-deleted` (zero writes) and an unparsable `deletion_time` fails closed. Returns only non-secret metadata (`publicKey` + `SHA256` fingerprint for `ssh-ed25519`, fingerprints/key names for other generators). Audited as `vault.seed`.
- `POST /api/v1/repos/{repoId}/deploy`: runs merged declarative (`adapter` + `repo`) and additive per-request `preflightVault` checks after hold and approval checks and before minting deploy tokens or executing the adapter. When `autoSeedMechanical` is `true` for a `missing` authorized mechanical secret whose reader policy allows `read`, pre-flight seeds it, verifies `present`, and audits `vault.seed`. Any non-`present` verdict fails closed with `409 vault-preflight-failed` (carrying non-secret verdicts), executes zero adapter commands, records a `denied` `deploy.exec` audit row, and attaches verdicts to `DeployRunner`'s `deploy-failed` wake.
- `HubService.Connect` worker probe (`ConnectRequest.vault_probe = 12`, `ConnectResponse.vault_probe_result = 9`): handled off the receive loop, fenced on `(lease_id, fencing_token)` against live leases owned by `client_id` (stale, aborted, expired, or foreign leases refused with `ERROR_CODE_REFUSED` and a `denied` audit row), scoped strictly to `lease.HubRepoID`'s allowlist, refuses KV v1 mounts with `ERROR_CODE_UNSUPPORTED`, and audited as `vault.probe` for `RoleWorker`. Workers have no seed RPC.
- Worker CLI `lotan vault probe --json` refusal `reason` values: whenever `error_code` is non-empty or on local `--timeout` expiry, the JSON response sets a stable `reason` string (omitted when the probe completes with a verdict) and exits `1` (local pre-IPC or I/O failures such as missing `$LOTAN_HUB_LEASE`, missing run dir, decode/write errors, or `context.Canceled` print only to stderr and exit `1`):
  - `not-configured`: `[vault]` is not configured on this hub.
  - `path-not-allowed`: the requested secret or path is not allowed for the lease's repository.
  - `unavailable`: the hub or Vault could not complete the probe (an older `0.27.2` hub that times out after 15 s, Connect disconnect, local `--timeout` expiry, missing hub store, or a hub/Vault runtime error such as an unparsable `deletion_time`).
  - `refused`: lease-fencing or authorization refusal (stale fencing token, expired/foreign/missing/mismatched lease).
  - `invalid`: malformed or invalid probe request.
  - `unsupported`: target mount is not a KV v2 secrets engine (e.g. KV v1).

**Operational notes (Vault outage bypass & `0.27.2` rollback):**

- **Emergency bypass when Vault is down:** there is no runtime override switch or flag to skip `preflight_vault`. When Vault is unreachable, sealed, or its token is expired, every deploy declaring a `preflight_vault` check fails closed with `409 vault-preflight-failed`. Rollbacks (`POST /api/v1/repos/{repoId}/rollback`) and verify commands skip Vault pre-flight, but deploy, rollback, and verify still fail for any adapter that sets `vault_policy` because the hub must mint a Vault token for the adapter. To unblock deploys during a Vault outage, edit `--supervisor-config` to remove or disable the affected `[[deploy.adapters.<name>.preflight_vault]]` / `[[repos."<id>".deploy.preflight_vault]]` entries and restart `lotan-server`; removing `preflight_vault` unblocks deploys and rollbacks only for adapters without `vault_policy`, as adapters that set `vault_policy` still need Vault to mint their token regardless of pre-flight.
- **Rollback to `0.27.2`:** `lotan-server` `0.27.2` rejects unknown keys in `--supervisor-config` at startup (`unknown key ...`). There are no hub store schema changes, so rolling back to `0.27.2` is clean when none of the new Vault keys are configured (including with an existing `0.27.2` `[vault]` table). Once any of the following keys are present in `--supervisor-config`, a rolled-back `0.27.2` hub will not start until they are removed:
  - `[vault]`: `probe_policy`, `seed_policy`, `probe_ttl`, `seed_ttl`, `default_mount`, `default_auth_mount`, and `[vault.secrets."<id>"]` (including `[vault.secrets."<id>".keys.<name>]`)
  - `[repos."<id>"]`: `[repos."<id>".vault]` (`default_mount`, `default_auth_mount`, `probe_prefixes`, `seed_prefixes`) and `[[repos."<id>".deploy.preflight_vault]]`
  - `[deploy.adapters.<name>]`: `[[deploy.adapters.<name>.preflight_vault]]`

**Zero-echo guarantee:** neither HTTP responses, gRPC `VaultProbeResponse` messages, `lotan supervisor vault` / `lotan vault probe` CLI output, `hub_action_audit` rows, nor server logs ever include secret values, private keys, passwords, bcrypt hashes, broker Vault tokens, or ephemeral child tokens.
- `POST .../prs/{number}/merge` (`{"headSha","method"?,"beadId"?,"override"?}`):
  merges at the reviewed head (`409 head-moved` otherwise). `patch-safe`,
  `release-patch`, and `release-minor` PRs are allowed in `patch-only`; a
  `release_hold`, a `capability` or `unknown` change in `patch-only` mode, or
  `release-major` in any mode is refused with `409 release-train-blocked`. An admin may
  pass `override: true` to merge a green, non-conflicting held PR (including `BEHIND`) while keeping the
  repository in `patch-only` (still refused under `release_hold`). A PR that
  GitHub reports as not mergeable is refused `409` with a readiness code
  (`pr-blocked`, `pr-mergeability-unknown`, ...) that names what GitHub
  reported; see [Merge refusals](#merge-refusals).
  An `epic/<id>` integration PR whose epic carries an OpenSpec change is also
  held by the epic acceptance gate while the repository's `[acceptance] mode`
  is `required` (the default): unless the epic's `metadata.acceptance_json`
  records a pass or an admin waiver at exactly `headSha`, the merge is refused
  with `409 acceptance-blocked` before the forge is called (`override` does not
  bypass it). An unreadable epic or tracker fails closed. The closeout route
  below is not gated, so the archive (and conflict sync when GitHub reports `CONFLICTING`/`DIRTY`) still lands before
  acceptance runs.
- *Human:* `POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive`
  (`{"headSha","reason"}`; a 40-hex SHA and a non-empty reason of at most
  1024 bytes): records an admin waiver pinned to that one head in the epic's
  `metadata.acceptance_json`, keeping the other metadata keys, audits
  `epic.acceptance.waive` and answers `200` with the updated acceptance state.
  A bead that is not an epic is `409 not-an-epic`; unreadable acceptance state
  is `409 acceptance-corrupt`. A later head is still blocked until acceptance
  passes or is waived again.
- `POST .../prs/{number}/closeout` (`{"headSha"?}`): allowed in `patch-only`
  (checks `headSha` if provided) and starts the server closeout pass (`202`).
- `POST .../prs/{number}/update-branch` (`{"headSha"?}`): merges the base branch
  into the PR branch (`202` accepted, `409 head-moved` or `409 merge-conflict`,
  `429 rate-limited`, `502 forge-error`). Remains available as an explicit
  on-demand operator action (for example on repositories with GitHub's strict
  up-to-date branch protection enabled).
- `POST .../prs/{number}/ready` (`{"headSha","reason","beadId"?,"approvalId"?}`):
  admitted for a repo-scoped supervisor token or human admin; audits every
  outcome as `pr.ready` with `reason` (trimmed, at most 256 bytes) and
  `detail.refusalCode`. Refuses moved heads (`409 head-moved`), Release Please
  and `release-bump/` PRs (`409 release-pr-refused`), `needs-human` on PR or
  bead labels (`409 pr-needs-human`), release ownership conflicts (`409
  release-owned-by-other`), and unresolvable or mismatched beads on `epic/<id>`
  or `sched/<slug>[-g<N>]` branches (`409 bead-mismatch`, `bead-required`,
  `bead-ambiguous`, or `bead-lookup-truncated` if any tracker listing reaches
  its limit; on `sched/<raw>`, candidates are the union of beads across all
  statuses matching `<raw>` and, when `<raw>` ends with a generation suffix
  `-g<N>` (`N >= 2`, no leading zeros), the stripped slug, and `needs-human`
  and `gate:draft-pr` apply if any candidate in that union carries them, even
  when `beadId` is passed explicitly). When the PR or any candidate bead
  carries `gate:draft-pr`,
  a person's approval is recorded as a `hub_approvals` card of kind `pr-ready`
  pinned to `(hubRepoId, prNumber, headSha)` (deterministic ID
  `pr-ready-<sha256[:16]>`, decided by a human admin on the dashboard or via
  `POST /api/v1/approvals/{id}/decide`, recorded in `decided_by` and the audit
  log); calling the route without an approved card opens one pending and
  answers `409 approval-required` (`{approvalId, approval}`), and a mismatched
  or cross-repo `approvalId` answers `409 approval-mismatch`. On success it
  runs `MarkPRReady` (`429 rate-limited`, `502 forge-error`) and answers `200`
  with `{ready: true, number, headSha, alreadyReady, beadId?, approvalId?,
  warnings?}`.
- `POST /api/v1/clients/{clientId}/reset-branch` (`{"branch","reason",
  "baseRef"?,"override"?}`): relays `ResetBranch` to the client over its
  Connect stream. `baseRef` defaults to `origin/<default branch>`. Resets are
  counted per repository branch, and past `MaxBranchResets` (default 1) the
  route answers `409 reset-cap-reached`. Only an admin's `override` passes the
  cap.
- `GET /api/v1/repos/{repoId}/release-train`: `mode` (`patch-only` by default, or
  `accepting-capabilities`), `lastMajorTag`, `deployHold`, `releaseHold`,
  `holdReason` and the `heldPrs`. *Human:* `POST .../release-train/open`
  opens the capability window and approves the pending release-train prompt.
  *Human:* `POST .../release-train/holds` (`{"deployHold"?,"releaseHold"?,
  "patchOnly"?:true,"reason"?}`). Every holds call clears
  `hub_release_train.hold_run_id`, so a hold a person sets or changes admits no
  release run's fix or release pull request. When a new `.0` tag is published,
  `ReleaseTrainWatcher` returns the repository to `patch-only` silently (writing
  an audit row and emitting a `release-train` SSE event, with no approval card).
- Release pipeline (`release-pipeline` SSE event; active only for repositories
  with `[release_pipeline]` enabled — when disabled, merges, Release Please PRs,
  approval cards and deploys are unaffected, writing calls to plan,
  qualification and promotion routes return `409 release-pipeline-disabled` with
  an audit row, and read routes stay available):
  - `GET /api/v1/repos/{repoId}/release-plans?state=&component=`, `POST .../release-plans`
    (validates `planId` against over-long ids, control characters, NUL and path
    separators; computes deterministic risk score and `migrations.go` AST collision checks;
    auto-admits `patch` plans into `active`, opens `release-plan-approve` cards
    for `batchable`/`solo` plans; gated by release ownership), `GET .../release-plans/{planId}`
    (includes linked qualifications and `waitingReason` when paused for a release
    owner), `POST .../release-plans/{planId}/freeze` (allowed for a supervisor even
    while an admin owns the release; audits `ownerName`, emits a
    `release-owner`/`release-plan-frozen` wake, and warns a non-owner admin; no
    unfreeze route exists), and *human* `POST .../release-plans/{planId}/promote`
    (verifies exact `head_sha` passing/waived attestation; `409 rc-qualification-required`
    otherwise; warns a non-owner admin).
  - `GET /api/v1/repos/{repoId}/release-qualifications?head_sha=&plan_id=&status=`,
    `POST .../release-qualifications` (requires a full-length 40- or 64-char hex
    `headSha` normalized to lowercase, rejects abbreviated SHAs and client-set
    `waived` or `superseded` with `400`, preserves admin waivers against
    supervisor overwrites with `403 qualification-waived` and never supersedes
    waived rows when another SHA is recorded, records
    `lotan.release.readiness/v1` attestation ungated, enforces `<=20m` Layer 1,
    `<=15m` Layer 2, and `<=max_rc_cycles` caps, supersedes older non-waived
    SHAs, and suppresses automatic advance to `promoting` while an admin owns
    the release), and *human* `POST .../release-qualifications/{qualId}/waive`
    (audited `RoleAdmin` waiver pinned to `head_sha` with non-empty `reason`
    `<=1024B`; warns a non-owner admin).
  - `GET /api/v1/repos/{repoId}/release-promotions?ring=&status=` and
    `POST .../release-promotions/{promoId}/soak-result` (`healthy` is accepted
    only for `ring1_prod_soak` promotions in `soaking` or `deploying` state
    without an active `release_hold` or frozen/cancelled/`needs_human` plan —
    returning `409` otherwise — opens `ring2_fleet`, releases the plan, is
    idempotent on an already-`healthy` promotion without overwriting an
    existing Ring 2 row, and is gated by release ownership; `failed` is never
    gated, runs automatic rollback only when the promotion is the current Ring 1
    promotion in `soaking`/`deploying` with its own linked deploy soak still
    running — never falling back to another soak — and otherwise records/audits
    the failure, engages `release_hold` and `patch-only`, freezes queued plans,
    and wakes a person without changing what is deployed, staying idempotent on
    repeats). For a repository under release control, `healthy` and `failed`
    are refused `403 release-control-soak` for every caller: only the hub's
    own soak measurement records a result, and a soak fails through its
    release run (`POST .../release-runs/{runId}/soak`). Without a configured plan checker, approving a
    plan under release control answers `503`.
  - `POST /api/v1/repos/{repoId}/prs/{number}/merge` enforces active plan and
    readiness gates (`409 release-plan-blocked`, `migration-version-collision`,
    `rc-qualification-required`, `release-promote-approval-required`), while
    preserving `release-train-blocked` for existing release-train holds.
  - Approving `release-plan-approve` or `release-promote` cards via
    `POST /api/v1/approvals/{approvalId}/decide` runs fail-closed pre-checks
    before resolving the card (any `409` leaves the card `pending`). Under
    release control, approving a plan whose contents cannot be approved (an
    undeclared coupling, an unknown operator target or host setting) is
    `409` with the `releasecontrol` code naming the item, and an approved plan
    leaves the train in `patch-only`.
- Release control (`[repos."<id>".release_control]`; `release-runs` SSE event;
  the run lifecycle is in [the release control reference](./scheduler-release-control.md)).
  The controller wakes the supervisor `release-plan-needed` for an approved
  plan without a run, and the attach route below creates it:
  - `POST /api/v1/repos/{repoId}/release-plans/{planId}/control`
    (`{"control": <lotan.release.control/v1>}`, decoded strictly; supervisor
    tokens may post it within their repositories). The first document creates
    the plan's run in `preparing` (at most one live run per plan), the same
    document again changes nothing, and a changed one replaces the contents of
    a run no person has approved yet, withdrawing its pending
    `release-control-approve` cards for other contents. Answers `200`
    `{"run","created","unchanged"}`, `400` with the `releasecontrol` code for
    an invalid document, `404 release-plan-not-found` for an unknown plan and
    another repository's plan alike, `409 release-contents-approved` once a
    person's approval is bound to the run's contents (cancel the run and
    attach again), `409 release-plan-state` for a released, cancelled or
    frozen plan and `409 release-run-conflict` when another attach won.
    Every outcome is audited as `release_run.attach`.
  - `GET /api/v1/repos/{repoId}/release-runs?state=&limit=` and
    `GET .../release-runs/{runId}` (`lotan.release.run/v1`: state, attempt,
    plan contents, soak and baseline, the current attempt's steps, open
    requests, and once the run updates the fleet each host group's target with
    its on-target, lagging and offline hosts). Open requests have the kinds
    `confirm`, `review`, `diagnosis` and `decision`. Supervisor tokens may
    read them. The list also carries `controlEnabled`, whether the repository's
    releases run under release control; `lotan supervisor self-release run`
    reads it to refuse a second release path.
  - `POST .../release-runs/{runId}/reviews` (`{"pr","headSha","verdict":"pass"|
    "fail","findings"}`, a full 40-character head; a failing verdict needs
    findings) and `POST .../release-runs/{runId}/soak` (`{"action":"extend"|
    "fail","minutes"?,"reason"}`; only while `soaking`; nothing shortens or
    passes a soak). Supervisor tokens may post both.
  - `POST .../release-runs/{runId}/rerun-failed-jobs`
    (`{"workflowRunId":int64,"reason"}`, strict JSON; reason required; admin
    with recent sign-in or repo-scoped supervisor). Reruns the failed jobs of
    a completed failed workflow run belonging to the attempt's commits at most
    once per attempt (live states `merging`, `qualifying`, `retrying`,
    `needs_human`; before rollout; no human hold or held plan). Refusals
    return `400 bad-request`, `409 release-run-workflow-mismatch`,
    `409 release-run-rerun-exhausted` (naming the prior workflow run), or
    `409 release-run-human-hold`, audited with the caller's reason and
    `detail.refusal`.
  - `POST .../release-runs/{runId}/resume` (`{"note"?,"reason"?,"retry"?}`;
    admin with recent sign-in keeps optional note and `"retry": true` to start
    the next attempt; a repo-scoped supervisor may resume with `"retry": false`
    and a required reason from `retrying` or `needs_human` only when no admin
    owns the release, no human hold or held plan stands, no rollout/rollback/operator
    step occurred, and the failed `main_ci` or `qualification` gate is green at
    the exact failed commit, never on a waiver). Supervisor refusals return
    `400 bad-request` (empty reason), `403 release-run-supervisor-denied`
    (`retry=true`, wrong state/step, or post-rollout), `409 release-run-gate-not-green`,
    or `409 release-run-human-hold`, each audited with the supervisor's reason
    and `detail.refusal`.
  - *Human:* `POST .../release-runs/{runId}/cancel`,
    `.../unfreeze` (`{"reason"?}`; only a `cancelled` or `released` run, else
    `409 invalid-release-run-state`: the plans the run's failed soaks froze return to
    their earlier states and the hold the hub set for it is lifted) and
    `.../steps/{stepId}/confirm` (the step the run paused on because its
    operator target has no configured workflow).
  - Every write obeys the release owner like the merge route, answers
    `409 release-control-disabled` without release control, `503` without
    the release controller and `404 release-run-not-found` for an unknown run
    or another repository's, and is audited, refusals included
    (`release_run.attach`, `.review`, `.soak`, `.rerun_failed_jobs`, `.resume`,
    `.cancel`, `.unfreeze`, `.confirm`).
  - The `oidc` auth tier: `POST /api/v1/release-steps/{stepId}/claim`
    (`{"nonce"}`) and `.../result` (`{"status":"planned"|"succeeded"|"failed",
    "summary"?,"plan"?:{"add","change","destroy","addresses"}}`) accept only a
    GitHub Actions OIDC token with audience `lotan-hub`, checked against
    GitHub's keys (`iss`, `aud`, `exp`, `nbf`). Hub tokens are `401` there, and
    an OIDC token is `401` on every other route. A claim must carry the step's
    one-time nonce (`401` otherwise) from a `workflow_dispatch` run of the
    target's configured workflow on its ref (`403` otherwise), for a target the
    approved plan names while the run is at that step and no admin owns the
    release (`409`); it moves the step from `dispatched` to `running`, stores
    the token's `run_id` and answers the target. A second claim is `409`. Only
    the run that claimed a step may report its result, also after an admin took
    over. Every refusal is audited `denied`.
  - Fleet target: the hub keeps one version target per host group (version,
    direction, `generation`) and sends it in `RegisterResponse`, on every
    `Connect` and `SupervisorConnect`, and again when it changes, so a host
    that was offline gets it when it registers. It sends only a version
    number. The run view lists each group's hosts as on target, lagging (a
    live loop on another version) or offline; offline hosts never block.
  - A plan's minimum client version for a repository makes the dispatcher
    lease that repository's beads only to workers at or above it (a dev build
    counts as below), except for a release run's own fix (`release-run:*`),
    conflict (`release-conflict`), and combined-change review
    (`release-combined-review`) beads. Attach refuses a `minClientVersion`
    above the plan's own `targetVersion`. The controller applies the highest
    `minClientVersion` of the items of each live run only once that run's
    rollout is verified live on the hub, applies it again on every pass (the
    dispatcher keeps it in memory, so a hub restart loses it), and lifts it as
    soon as the run rolls back or ends.
  - `POST .../prs/{number}/merge` of a host's asset pull request
    (`lotan/update-assets-<version>`) is `409 asset-workers-behind`, naming
    the hosts, until every live worker of the repository runs that version.
- `GET /api/v1/repos/{repoId}/release-owner`, *Human* `PUT .../release-owner`
  (`{"prs"?,"epics"?,"note"?,"expectedGeneration"?}`; `409 owner-changed` on a
  stale generation) and *Human* `DELETE .../release-owner`: at most one recorded
  release owner per repository (`lotan.release.owner/v1`, stored in
  `hub_flow_state` under `flow_name = "release-owner"`); no record means the
  supervisor owns the release. An owner taken by an OIDC admin also records the
  provider subject (`ownerSubject`) and is matched by it. Changes are audited (`release_owner.take`,
  `release_owner.return`), publish a `release-train` SSE event and wake
  connected supervisors (`release-owner-changed`). Principle: while an admin owns
  the release, only the owner moves it forward; stopping it and recording facts
  stay possible. A `supervisor` token is refused `409 release-owned-by-other`
  (naming the owner, audited `denied`) on merge, closeout and update-branch of
  listed and Release Please PRs, `bead create` with `fixesBead` equal to a listed
  epic or one of its children (`503` if the parent lookup fails), `deploy` and
  manual `rollback`, `POST .../release-plans`, and `POST .../soak-result` with
  `result = "healthy"`. Manual `/freeze`, recording `/release-qualifications`
  (with auto-advance suppressed), failed `soak-result`, hub-initiated rollback and
  auto-freeze after a failed soak, and all `GET` reads stay ungated. `closeout`,
  `ReleasePRManager`, and `ReleasePipelineManager` skip automatic merge, admit,
  staging deploy, promote, and Ring 2 fleet promotion steps while owned (recording
  `waitingReason` on the plan and clearing it on return) while conflict handling,
  CI nudges, tracking and approval cards continue. A non-owner admin proceeds with
  `warnings: ["release-owned-by:<name>"]` in the reply and `detail.ownerConflict:
  true` in the audit row (including on `/release-plans`, `/freeze`, `/promote`,
  `/waive`, healthy `/soak-result`, and approving `release-pr-merge`, `deploy`,
  `release-plan-approve`, or `release-promote` cards via
  `POST /api/v1/approvals/{approvalId}/decide`, where an owner approval also
  refreshes `lastActiveAt`). Ownership does not
  expire; after 12 hours without an owner action the hub raises one
  `release-owner-idle` escalation. The CLI wraps these routes in `lotan release
  owner [take|return]`.
- `POST /api/v1/repos/{repoId}/deploy` (`{"adapter","beadId"?,
  "deploySha"?,"changedFiles"?,"approvalId"?}`): runs a trusted adapter from
  the server's own config. A set `deploy_hold` is `409 deploy-hold`. Otherwise
  the hub verifies that `deploySha` (or, when omitted, the approval card's
  `commit`) is a valid 7–40 hex SHA (`400 bad-request` for an invalid
  `deploySha`; `409 approval-mismatch` when `deploySha` disagrees with the
  card's `commit`) and an ancestor of `origin/<default_branch>` after fetching
  the bare mirror; a missing or non-default-branch commit is
  `409 commit-not-on-default-branch` (even with an approved card; `503
  unavailable` when no commit verifier is configured). A deploy that needs
  approval (the adapter's `require_approval` or a high-blast-radius change)
  without an approved card is `409 approval-required` with the card's
  `approvalId`; when the target has no card yet, the route opens a pending
  one carrying `"commit"`. A failed run is `502 deploy-failed` with its bounded output. With
  `deploySha` (and optionally `previousSha`, else the last healthy soak's
  commit), an adapter that declares `verify_command` or `soak_window` is
  verified after the deploy and its soak recorded in `hub_deploy_soaks`
  (`postDeploy` in the response). A failed smoke check runs `rollback_command`
  at the previous commit, re-verifies it, sets `deploy_hold` and
  `release_hold`, and hands a forward-fix defect to the defects flow:
  `502 deploy-rolled-back`, or `502 rollback-failed` when the rollback did not
  verify (holds stay set either way). Lotan never reverts `main`.
- `GET /api/v1/approvals?hub_repo_id=&status=&kind=`, and *human*
  `POST /api/v1/approvals/{approvalId}/decide` (`{"decision":"approve"|
  "reject","note"?}`). Both follow the token's repository scope: the list
  holds only cards of repositories the token covers, and deciding a card of
  any kind whose repository the token does not cover is
  `404 approval-not-found`, as for an unknown id (audited `denied`, card and
  plan unchanged). The first
  decision wins, and a later one is `409`.
  Approving a `deploy` card verifies before resolving that the card's `commit`
  is a valid SHA and an ancestor of `origin/<default_branch>` (returning
  `409 commit-not-on-default-branch` and leaving the card `pending` otherwise;
  legacy pending cards without a `commit` can only be rejected).
  Approving a `release-train` card opens the window. When `RenovateFlow` blocks
  a PR on `renovate-guardrail` (using narrowed secrets path matching — exact
  `secret`/`secrets` path segments or secret-material basenames `*secret*`,
  `*.sops.*`, `*.sops`, `*.pem`, `*.key`, shared with `DeployFlow`) or a green
  PR on `renovate-major-approval`, it opens a deterministic `renovate-merge`
  card pinned to repo, PR number, `head_sha`, and `merge_method`, and withdraws
  pending cards whose PR closed, merged, or moved to a new head SHA. Under
  `auto_merge_majors = true`, a major update may auto-merge only when the
  repository does not deploy on merge (not `continuous-gitops`,
  `staged-monorepo`, deploy-enabled/adapter-configured, or a
  `release_control.rollout_repo` target), every changed file is a recognised
  library-dependency manifest/lockfile (or toolchain version /
  `.github/workflows/*` file), and no stateful/live component token matches;
  anything else (including unreadable or unavailable file lists) requires a
  `renovate-merge` approval card, and non-admin direct merges of those PRs are
  refused with `409 major-approval-required`. `renovate-fix` beads are filed
  with `gate:ready-pr` and explicit no-merge instructions (and
  `POST /api/v1/repos/{repoId}/beads` automatically adds `gate:ready-pr` and
  refuses `gate:merged-pr` on `renovate-fix` beads) so workers stop once checks
  are green; direct merges naming a `renovate-fix` bead are refused with
  `409 renovate-fix-no-merge`. Approving a `renovate-merge` card checks forge
  availability, card payload match, matching `head_sha`, merge readiness,
  `release_hold`, `deploy_hold`, active deploy soaks, and any non-terminal
  post-merge release run (`rolling_out`, `soaking`, `updating_fleet`,
  `rolling_back`, `needs_human`, `fixing`, `retrying`, including upstream runs
  targeting this repository as their rollout repository, failing closed when
  state is unreadable) before resolving the card (leaving it `pending` and
  retryable on `409`, including `409 rollout-in-progress`), then resolves the
  card, merges the PR server-side pinned to `head_sha` and `merge_method`, and
  audits both `approval.decide` and `pr.merge`; rejecting skips merge
  execution. A
  decision also wakes the connected supervisors that may see the repository
  with an `actionable` `SupervisorWake{kind: "approval-decided"}`, which opens
  no escalation and closes the ones about that card, its target or its bead.
  The hub withdraws a pending card on its own once its PR is merged, closed or
  moved past the pinned `head_sha`, or its bead closes (decided by
  `lotan-server:reconcile`).
  Approving a
  `release-pr-merge` card (a Release Please PR) runs the same fail-closed
  pre-checks before resolving the card (any `409` leaves it `pending`): no other
  tracked release PR of the repo `merging` or `verifying_release`
  (`release-in-flight`), no `release_hold`, the PR still open at the approved
  `head_sha` (`head-moved`) and merge-ready (honoring the trusted
  `allow_no_checks` policy). It then merges server-side, moves the tracked
  `hub_release_prs` row to `verifying_release` (`failed` with `last_error` when
  the forge merge fails), and audits `approval.decide` and `pr.merge`.
  Pending `release-pr-merge` cards returned by `GET /api/v1/approvals` include
  optional `queued` (`true`) and `queuedReason` (for example
  `queued behind release PR #658 (verifying_release)`) when another tracked
  release PR of the same repository (excluding the card's own `pr_number`) is
  `merging` or `verifying_release`; both fields are omitted when not queued, on
  non-pending or non-`release-pr-merge` cards (including decide responses), or
  if the in-flight lookup fails (clients fail open while approval enforcement
  stays fail-closed).
- `GET /api/v1/release-prs?repo=&state=`: the tracked Release Please PRs as
  `{"releasePrs":[...]}`, filtered by hub repo id and/or comma-separated
  lifecycle states (repeatable; `400` on an unknown state). A repository-scoped
  supervisor token sees only its own repositories (`403` when `repo` names
  another). Changes emit a `release-prs` SSE event (`ChangeReleasePRs`,
  `{"hubRepoId"}`).

#### Merge refusals

Three merges check readiness before they call GitHub: the admin override
merge (`POST .../prs/{number}/merge` with `override`), an approved Renovate
merge approval, and an approved `release-pr-merge` approval. A refusal names
what GitHub reported to the hub's credential (the GitHub App), both in the
`409` message and in the `pr.merge` audit row's detail. A merge without
`override` does not check readiness: GitHub itself refuses it, and the hub
answers `502 forge-error` with GitHub's message and no `blockers`.

- `mergeable` and `mergeableState`: GitHub's raw `mergeable` and
  `mergeable_state` for the pull request (also in the message, for example
  `GitHub mergeable_state=blocked`).
- For `pr-blocked`, `blockers`: one line per requirement the hub can see is
  unmet, read with the App's token: each rule on the base branch from
  `GET /repos/{owner}/{repo}/rules/branches/{base}` (with its ruleset id),
  judged against the PR's reviews and the check runs and commit statuses at
  the head. For example `ruleset 29077275 (tehomio/lotan): required check "ci"
  is in_progress on 3fd8c7f` or `requires 1 approving review(s); the pull
  request has 0`. A code-owner review, resolved review threads, required
  deployments, the merge queue, signed commits, restricted updates and every
  other rule type the hub does not judge (named by type, for example
  `ruleset 6 has a "code_scanning" rule`) are named as "not checked by the
  hub". Rule types that cannot block merging an existing pull request
  (`creation`, `deletion`, `non_fast_forward`, `required_linear_history`, the
  name patterns and `copilot_code_review`) are skipped. `blockersError`
  records a read that failed.
- An empty `blockers` list means every rule on the base branch that can block
  the merge was judged met, so GitHub blocks the merge for the App alone. The
  message then says so. Classic branch protection is not read.

GitHub evaluates `mergeable_state` per viewer. On 2026-12-24 the App read
`blocked` for `tehomio/lotan#753` (epic `lotan-3yyzy`, head `3fd8c7fe`) while
the owner's token read `clean`. The ruleset (`main-protection`, `29077275`)
requires the `ci` check, which was green, and zero approvals. The audit rows of
the three refusals (04:30 to 04:31 UTC) came from fresh reads. The hub's
conditional (`If-None-Match`) reads do not serve stale mergeability: GitHub
changes a pull request's `ETag` when its `mergeable_state` changes, even
with `updated_at` unchanged, and
the hub's view of `#778` turned `CLEAN` in the first poll after its `ci`
check passed. The same App-only block shows on `tehomio/tevel#3624`: its
ruleset has no required check and zero approvals, the App reads `BLOCKED` and
the owner reads `CLEAN`.

In both cases a person had started the latest workflow run on a bot-authored
PR: the close and reopen of `#753`, and a re-run on `tevel#3624`. In the
comparable cases the App reads `CLEAN`: `#746` and `tevel#3659`/`#3660`, where
the bot started the runs, and `#778`, which a person authored. The only
App-relative setting in those rulesets is the preview `pull_request` parameter
`require_extra_approval_for_unattributed_changes` ("Require an additional
approval for unattributed Copilot pull requests"). GitHub documents it as having
no effect at zero required approvals. Neither GitHub nor the App reports more
than `blocked`, so the hub cannot name GitHub's internal reason.

The way out, in order:

1. Read the refusal. If `blockers` names a requirement, meet it: wait for or
   re-run the check, add the approval, and so on. Then retry the merge.
2. If the message says GitHub blocks the merge for the App alone, compare the
   two views. `gh pr view <n> --json mergeStateStatus` is yours, and
   `mergeStateStatus` in `GET /api/v1/repos/{repoId}/prs` is the App's. When
   yours is `CLEAN`, merge it as a person at the reviewed head, for example
   `gh pr merge <n> --squash --match-head-commit <sha>`. That is what landed
   `#753`. The hub's merge gates (release train, epic acceptance) still apply,
   so check them first.
3. Do not close and reopen the PR, and do not comment, to refresh the App's
   answer. A comment did not change it for `#753`, and a person's reopen came
   before the block.
4. To let the hub merge such PRs itself, the remaining lever is the ruleset:
   clear "Require an additional approval for unattributed Copilot pull
   requests" on the base branch's ruleset. Then check that the App's
   `mergeStateStatus` turns `CLEAN`.

#### Release Please PR lifecycle manager

When a repository's trusted `[repos."<id>".release]` table in
`--supervisor-config` sets `mode = "release-please"` (requiring a server forge;
startup exits `2` without one), `lotan-server` runs `ReleasePRManager` on the
`[release_prs]` cadence (`poll_interval` default `2m`, max `1h`; `nudge_after`
default `60s`, max `30m`; `sync_cooldown` default `2m`, max `30m`, retained for
config backwards compatibility) and persists
state in `hub_release_prs` (migration v6):

- **Policy & defaults:** `[repos."<id>".release]` is trusted server-only config
  with fail-closed defaults: `release_pr_merge = "human"` (`"auto"` or
  `"human"`), `allow_no_checks = false`, `merge_method = "squash"` (`"squash"`,
  `"merge"`, or `"rebase"`), `workflow_name = "release-please"`, and
  `timeout_minutes = 45` (`1..240`). Optional `[repos."<id>".release.components]`
  narrows or overrides per component via `allow`, `deny` (`deny` wins), and
  `release_pr_merge = { <component> = "auto" | "human" }`.
- **Lifecycle:** tracks `release-please--*` PRs (and PRs labelled
  `autorelease: pending`) targeting the default branch while ignoring legacy
  `release-bump/*` branches. States progress through `discovered`,
  `nudged`, `awaiting_ci`, `awaiting_approval`, `merging`, `verifying_release`,
  and `released` (plus `failed` and `held`).
- **Conflict handling & durable CI nudge:** `BEHIND` Release Please PRs proceed
  directly through CI nudge and merge readiness without automatic
  `UpdateBranch` calls, while `CONFLICTING`/`DIRTY` PRs transition to `failed`
  and emit `release-pr-conflict`. A PR with no CI
  signal (`ciState == "unknown"`, when `allow_no_checks = false`), or whose
  workflow runs GitHub only holds for approval (`action_required`, usual on a
  bot's PR; also reported as `unknown`), waits
  `nudge_after` and receives at most one close-and-reopen nudge per head SHA
  (`nudge_sha` persisted before calling GitHub so restarts never repeat it,
  audited as `release_pr.nudge`).
- **Sequential merge & verification:** ready patch/minor PRs under `"auto"`
  policy merge one at a time per repository (`release_pr.merge`), holding
  subsequent component PRs until the post-merge `workflow_name` run on the merge
  commit succeeds (`release_pr.released`). Failures or timeouts mark the row
  `failed` (`release_pr.failed`) and emit `release-pr-failed`.
- **Approvals:** major (`X.0.0`) bumps and `"human"`-policy PRs raise a
  deterministic `release-pr-merge` approval card (`hub_approvals`) pinned to
  repo, PR number, `head_sha`, `merge_method`, component, version, and bump
  kind; deciding `approve` via `POST /api/v1/approvals/{approvalId}/decide` runs
  the fail-closed pre-checks above and executes the merge server-side.
- **RC attestation gate (agentic release pipeline, opt-in):** when the trusted
  release pipeline is enabled for a repository with attestation required,
  `ReleasePRManager` consults `hubsupervisor.AttestationGate` before merging or
  raising a merge card: a ready PR stays `held` with `last_error = "awaiting RC
  qualification for <sha7>"` until its exact `head_sha` holds a `passed` (with
  Ring 0b staging when its plan requires it) or admin-`waived` qualification,
  and, for a solo plan or a major bump, an approved `release-promote` card for
  that head (`"awaiting release-promote approval for <sha7>"`). A head move
  supersedes the component's older qualifications. The merge request carries
  the same `ReleaseReadiness` gate to `hubcloseout.CheckMerge`. Without the
  pipeline the manager behaves as above.
- `GET /api/v1/audit?hub_repo_id=&action=&since=&limit=` lists audit rows,
  newest first. `since` is RFC 3339, and `limit` defaults to 100 (at most
  1000).
- `POST /api/v1/alerts/webhook/{source}` (registered only when alert webhooks
  are configured): accepts Grafana Unified Alerting and Alertmanager JSON
  payloads (1 MiB body cap, at most 200 alerts), authenticates with a
  constant-time per-source Bearer token scoped strictly to that route and
  source (or an admin/authorized supervisor token; worker tokens are `403`),
  records an `alert.webhook` audit row, and returns
  `{"source","received","processed","wakes"}`. `AlertsFlow` stays the owner
  of every batch: with the incident engine hosted, each routed alert is first
  recorded in `hub_incidents` (fingerprint `alert:<source>|<key>`, one row per
  alert, a resolve resolves it; see
  [The incident watcher on the hub](#the-incident-watcher-on-the-hub)). When
  `[flows.defects]` is enabled every repository is defect-managed: the defects
  flow subscribes to those incidents and owns their beads (an open
  `alert-fp:<key>` bead is adopted, never duplicated), so the claimed alerts
  skip `AlertsFlow`'s new-alert wake. A firing alert correlated under an open
  root incident is suppressed (no bead, no wake).
- The defect APIs answer `501 not-implemented` unless `[flows.defects]` is
  enabled. `POST /api/v1/defects/ingest/{source}` (registered only when
  `[defects.webhooks.*]` are configured; 1 MiB body, at most 100 events) maps
  the delivery with the source's mapper (`grafana`, `alertmanager`, `sentry`,
  `glitchtip`, `otel`, `loki`, `k8s`, `git-revert`, `qa-probe`, `generic`),
  scrubs secrets and PII, records the defects, and audits `defect.ingest`;
  it authenticates like the alert webhook. Repository routes, for an admin or a
  supervisor scoped to the repository: `GET /defects?status=&originEpic=&limit=`
  (with the breaker state), `GET /defects/{defectId}` (events and retros),
  `GET /soaks?limit=`, `POST /defects/{defectId}/retro` (a
  `lotan.defect.retro/v1` report: backfills the defect's `origin_*` and links
  its forward-fix bead `caused-by` to the confirmed epic with
  `metadata.defect_origin`, files deduplicated `caused-by` sibling beads
  within the open-defect cap and one `gate:ready-pr`, `guardrail:tier2` bead for
  a Tier-2 eligible escape), and `POST /rollback` (`{"soakId"?,"previousSha"?,
  "reason"?}`: runs the soak's `rollback_command`, sets both holds; while an
  admin owns the release a `supervisor` token gets `409
  release-owned-by-other` and a non-owner admin a `release-owned-by:<name>`
  warning). *Human:*
  `POST /defects/resume` clears a storm pause or failed-rollback halt. Changes
  publish the `defects` SSE event.
- `POST /api/v1/repos/{repoId}/beads` and `PATCH .../beads/{beadId}` take
  `causedBy` (non-blocking `caused-by` edges) and `metadata` (a JSON object);
  an update `deps` entry may have type `caused-by`.
  An update replaces the metadata, except that the gate-owned keys
  `acceptance_json`, `supervisor_deploy_approval` and `openspec_change` keep
  their stored values: changing one is `409 metadata-protected` for every
  role. A new bead may carry `openspec_change` but neither of the other two
  (`400`).
- `POST /api/v1/repos/{repoId}/devops/ingest`: stores one
  `lotan.devops.report/v1` document (4 MiB body cap, `413`; invalid report,
  including a `started_at` or `completed_at` more than 5 minutes ahead of the
  hub clock, `400`). It accepts an admin or supervisor token whose repository scope
  covers the repository (otherwise `403`), or that repository's
  constant-time ingest Bearer secret, which
  is valid on this route and repository only (worker tokens are `403`; any
  other secret, repository or route is `401`; an unknown repository, and a
  configured secret that cannot be read, are indistinguishable from a wrong
  secret). It records a `devops.ingest` audit
  row (`ok` or `failed`), sends a `devops` event, and returns
  `{"hubRepoId","runId","attempt","jobsStored","testsStored",
  "regressionsDetected","wakes"}`. `503` when no ingest backend is configured.
- `GET /api/v1/repos/{repoId}/devops/{summary,series,regressions}`
  (an admin or supervisor token whose repository scope covers the
  repository, otherwise `403`; an ingest secret is `401`; a store failure is
  `503` with a neutral message). `summary`
  and `series` take `window=7d|14d|30d`. `summary` reports run counts, wall,
  run (without queue wait) and queue p50/p90, cache hit ratio, flake waste,
  top flakes, open regressions and any SLO verdicts; `series` takes
  `kind=ci_latency|ci_queue|cache_hit|suite_latency` (`subject` names the
  workflow, or the suite for `suite_latency`) and returns commit-ordered
  points with their change points; `regressions` takes `status`, `kind` and
  `limit` (1..500). Each answers `200` with `hasData: false` when empty and
  `501 unsupported` without a hub store.

**Rolling 24h budgets.** `hub_supervisor_budgets` caps the governed
remediation verbs per target within a scope (the client's hub repository, or
`client:<id>` for a standalone client), configured by `lotan-server`'s
`--supervisor-config` `[supervisor.budgets]`: `fix_bead` 3 per fixed bead,
`clear_exhausted` 1 and `kill_pane` 1 per run (shared with the server
`UnblockFlow`), and `lease_abort` 1 per bead. A spent cap answers
`409 {"error":"budget-exceeded","action","target","used","limit",
"windowHours":24}`. `override: true` passes it for an admin only; a
supervisor sending it gets `403`. Refusals are audited as `denied`, and every
audit `reason` and `detail` is secret-scrubbed.

A supervisor token scoped to named repositories gets `GET /api/v1/repos`,
`GET /api/v1/clients`, and the `leases`, `approvals` and `audit` collections
filtered to its repositories: without `hub_repo_id` they answer for every
repository it covers (audit rows without a repository stay all-repo only),
and a `hub_repo_id` outside its scope is `403`. `GET /api/v1/supervisors`
lists the supervisors whose credential scope it covers, so same-host
discovery (`lotan supervisor status|start|stop`) works with the supervisor's
own token. The bead, pane-tail and run-events reads follow the same scope: a
repository or client outside it is `403`. The `lotan supervisor` read and
governed verbs wrap these routes (see
[`.agents/docs/reference/scheduler-cli.md`](../.agents/docs/reference/scheduler-cli.md)).
Inside the supervisor runtime, a read the hub refuses with `403` is recorded
as one open escalation of kind `hub-read-denied` per route (the route as
target, the repository it names), which a repeat merges into; the command
names it on stderr (`finding: ... escalation <id>; do not retry it`).
Discovery that is refused the supervisor list asks again only with a
different token.

#### Scoped admin tokens

An admin token whose `--repos` do not include `*` is held to those
repositories on every HTTP route and gRPC call; an all-repo admin token (and
the `--token-file`, its session cookie and `--insecure-no-auth`) works as
before.

- **Default deny.** Every `/api/v1/` route is classified by method and path. A
  `/repos/{repoId}/...`, `/clients/{clientId}/...` or `/leases/{leaseId}/...`
  route needs the repository (of the client or lease) in scope; an unknown
  repository, client or lease is the same `403`, naming only the id asked
  for. `POST /api/v1/approvals/{id}/decide` answers a card of another
  repository exactly like an unknown id (`404` `approval-not-found`). A path without a rule,
  including an unknown one, is `403` (an all-repo token still gets `404`).
  Every refusal is audited as a denied `api.request`.
- **Lists are filtered.** `GET /api/v1/clients`, `repos`, `leases`,
  `approvals`, `release-prs` and `supervisors` show only rows of the token's
  repositories. `GET /api/v1/audit` returns only their rows: rows without a
  repository (global rows) are visible to all-repo tokens only, and a
  `hub_repo_id` outside the scope is an empty list. `GET /api/v1/events`
  sends only their clients, states, terminals, supervisors and repository
  events.
- **Supervisors.** A supervisor's credential scope is the union of the
  repositories of every token that connected (`SupervisorConnect`) or
  heartbeated (`POST /api/v1/supervisors/heartbeat`) as it; it resets only when
  the supervisor is forgotten (`DELETE /api/v1/supervisors/{id}` or the forget
  timeout). An all-repo token's heartbeat on an existing supervisor with a
  non-empty scope refreshes it without widening the scope, so an operator's
  `lotan supervisor heartbeat` does not lock the supervisor's own scoped token
  out. An empty scope or one with `*` is covered by all-repo tokens only;
  the supervisor's self-declared `managedRepos` is never trusted. A scoped
  token (admin or supervisor) may create a new supervisor id, but reaches an
  existing one (relay, runtime, events, delete, heartbeat, `SupervisorConnect`)
  only when its repositories cover that scope; otherwise the call is `403` or
  `PermissionDenied` and the live stream is kept. While a `SupervisorConnect`
  stream is open, a scoped heartbeat, delete or `SupervisorConnect` of its id
  also needs to cover the stream's token, even after the record was
  forgotten; the open stream re-registers a forgotten record on its next
  message. A supervisor events stream ends once the scope widens past the
  caller. A scoped supervisor refused a reconnect after an all-repo credential
  used its id recovers once no all-repo stream is open for the id and an
  all-repo admin forgets it (`lotan supervisor heartbeat --id <id> --offline`),
  after a hub restart, or after `DefaultSupervisorForgetAfter` (30 minutes);
  the refusal message names this recovery.
- **Token administration** (`GET|POST /api/v1/tokens`,
  `DELETE /api/v1/tokens/{tokenId}`) needs an all-repo admin token.
- **gRPC.** `PaneDigest`, a worker `Connect` hello, and a `SupervisorConnect`
  hello that binds a client session, need the client's repository in scope,
  checked before the session; an unknown client is the same
  `PermissionDenied`. A scoped (admin or worker) `Register` whose identity
  derives an existing client of a repository outside its scope is that same
  `PermissionDenied`, and the existing session and repository stay intact.
- **Push webhooks.** A scoped admin may post to
  `/api/v1/alerts/webhook/{source}` and `/api/v1/defects/ingest/{source}` only
  for a source whose repositories it covers, as a supervisor token may.
- **Foreign approval ids.** Naming another repository's approval card on
  `POST .../beads/{beadId}/unblock` or `POST .../deploy` answers exactly like an
  unknown id (`no such approval: <id>`).

### The hub's HTTP API

Bodies are protojson (lowerCamelCase fields, from `http.proto` and `hub.proto`);
an error is `{"error":code,"message":text}`. Request bodies are capped at 1 MiB
(413 `too-large`).

- **Hub state:** `GET /healthz`; `GET /api/v1/hub` (`HubInfo`);
  `GET /api/v1/clients` (`ClientList`, each client `live` or `stale`);
  `GET /api/v1/clients/{id}/state` (`RepoState`, kept while the client is
  stale); `DELETE /api/v1/clients/{id}` (forget a stale client, 204; a live one
  is 409 `client-live`); `POST /api/v1/supervisors/heartbeat`
  (`SupervisorHeartbeat`, returns `SupervisorInfo`), `GET /api/v1/supervisors`
  (`SupervisorList`), and `DELETE /api/v1/supervisors/{supervisorId}` (204) for
  interactive `lotan-supervisor` sessions (`lotan supervisor heartbeat`,
  which reports to `http://<[server] address>`, or to the hub URL in `LOTAN_HUB`
  when set). The heartbeat also keeps the same-host registry
  `~/.lotan/supervisor/registry.json` current (removed by `--offline`) even
  when `[server] enabled = false`, and on `herdr-core` stamps the pane's
  `lotan.supervisor` label. `lotan supervisor alerts [--json]` prints the
  effective local-only `[supervisor.alerts]` configuration
  (`lotan.supervisor.alerts/v1`). `lotan.hub.v1.RepoState` carries the additive
  `supervisor_skill_fingerprint` (field 4, SHA-256 of the supervisor skill
  surface, empty when none exists; no `hubversion.Min()` bump). A change pushes a
  client state, so `GET /api/v1/events` sends an `event: state` whose JSON key is
  `supervisorSkillFingerprint`.
- **Event stream:** `GET /api/v1/events` is server-sent events. It opens with a
  `hub` event, a `clients` event, a `supervisors` event and one `state` event
  per client with a state, then sends `clients`, `supervisors`, `state` and
  `terminals` (the client id whose terminal set changed), `drains`, `leases`,
  `release-prs` (`ChangeReleasePRs`, the `hubRepoId` whose shared drains,
  leases or tracked Release Please PRs changed), `release-runs` (a release
  run or step of that `hubRepoId` changed), and `deploy-auth`
  (`{hubRepoId}`, emitted on blanket deploy authorization grants, revocations,
  and `deploy_hold` changes) events as they happen,
  the whole snapshot again when the stream fell behind, and a keepalive comment
  every 15 s. A client id is a hash of machine id, host, repository key and
  state dir, so a restarted loop keeps it; a re-registration supersedes the old
  session, whose `Connect` stream ends `ABORTED`.
- **Blanket deploy authorization:** `GET /api/v1/repos/{repoId}/deploy-auth`
  (readable by admin tokens and by repository-scoped supervisor and worker
  tokens; returns `HubDeployAuthStatus` evaluated live against `deploy_hold`),
  `PUT /api/v1/repos/{repoId}/deploy-auth` (human-only admin route,
  `requireHuman`; grants or replaces the repository's blanket deploy authorization
  with `duration`, `expiresAt`, or `noExpiry: true`, plus optional `note`), and
  `DELETE /api/v1/repos/{repoId}/deploy-auth` (human-only, `requireHuman`; revokes the active
  grant with optional `note`). Mutations audit `deploy_auth.grant` /
  `deploy_auth.revoke`, emit SSE `deploy-auth`, and push `DeployAuthState` to
  the repository's connected workers.
- **Relayed routes** forward to the client over its `Connect` stream, bounded
  by a 15 s relay timeout:
  `GET /api/v1/clients/{id}/backlog?q=&limit=&epics_only=` (limit 1..200,
  default 50; `epics_only=1` or `true` returns unfinished top-level
  non-molecule epics only), `POST .../answers` (`AnswerQuestion`: run,
  questionId and text, at most 16 KiB; 204), `POST .../research`
  (`RequestResearch`; 204), `GET .../terminals` (`TerminalList`),
  `POST .../terminals` (`TerminalStart`; 201 with the `Terminal`), and
  `POST .../terminals/kill` and `.../terminals/remove` (204).
- **Run telemetry** (read-only, relayed): `GET .../runs/{runId}/pane-tail
  ?lines=N` (`PaneTailResponse`; 1..500, default 120 lines, at most 32 KiB of
  terminal- and secret-scrubbed text) and `GET .../runs/{runId}/events
  ?limit=N` (`RunEventsResponse`; 1..200, default 50 journal events, at most
  64 KiB, secret-scrubbed). A client that predates them answers 501.
- **Supervisor action routes** relay the deterministic-supervisor actions to
  the client the same way, each answering 200 with its result:
  `POST .../clear-exhausted` (`ClearExhaustedHTTPRequest`: `runId`, optional
  `reason` and `override`; `{"cleared":true}`), `POST .../drain-add`
  (`DrainAdd`: `beadId`, optional `reason`; `{"admitted":true}`) and
  `POST .../kill-pane` (`KillPaneHTTPRequest`: `runId`, optional `paneId`,
  `reason` and `override`; `{"killed":true}`). They need the hub store
  (`503 unavailable` otherwise), are audited (`run.clear_exhausted`,
  `drain.add`, `pane.kill`), and `clear-exhausted` and `kill-pane` spend the
  rolling 24h budgets above. The hub requires
  the id and bounds `reason` to 256 bytes (400); the client enforces the
  guardrails against its own state. `ClearExhausted` refuses (409) a run that
  is not live and exhausted, and journals `run.resumed` with actor
  `supervisor`. `DrainAdd` re-reads the bead and refuses (409) a `needs-spec`,
  `needs-human` or `[guardrails] never_unattended` label, then adds a drain
  noted with the reason. `KillPane` kills only the pane the live run holds (a
  `paneId` naming any other terminal, or one that is not a fleet worker, is
  refused), and answers 503 `unavailable` when the loop has no hc core. A loop
  that predates a command answers `UNSUPPORTED` (501), so the caller falls
  back.
- **Pane digests** (`GET .../pane-digests`, optional repeated `run_id`; gRPC
  `HubService.PaneDigest` with `client_id`, admin-only): the client answers one
  `PaneScreenDigest` per active run, ordered by run id, with the run's pane,
  the lowercase hex SHA-256 of that pane's screen and whether the run has a
  pending question. The client hashes each screen (read through its
  multiplexer, at most 2s per pane) and drops the text, so raw screen text never
  reaches the hub. A lost run, or one with no pane, has an empty `sha256`.
  Otherwise a run whose `<RunDir>/worker-heartbeat.json` is an ACP worker
  heartbeat for the run's spawn token reports the SHA-256 of its
  `state_digest` instead, without a screen read (so a headless ACP worker,
  whose pane has no screen, still reports progress). Otherwise an empty,
  unreadable or headless screen has an empty `sha256`. Over gRPC an unknown client is `NOT_FOUND`,
  an offline one `UNAVAILABLE`, a silent one `DEADLINE_EXCEEDED` and a loop
  that predates the request `UNIMPLEMENTED` (HTTP 501).
- **Managed supervisors** (`SupervisorConnect`): a managed supervisor runtime
  dials the additive `HubService.SupervisorConnect` bidirectional gRPC stream
  under the same bearer auth as `Connect`. Its first message is a
  `SupervisorHello` (`supervisor_id` required; a `client_id` and `session_id`,
  when set, must name that client's current session, and the stream ends
  `ABORTED` when it is superseded). Afterwards the runtime sends `Heartbeat`,
  `SupervisorRuntimeState`, `SupervisorEvent` and `SupervisorReply` messages
  and the hub sends `SupervisorCommand`s (message, approval, control,
  escalation). A newer stream for the same supervisor replaces the old one (`ABORTED`). While the
  stream is open the supervisor's `SupervisorInfo` has `managedRuntime: true`,
  `credentialRole` (`"supervisor"` or `"admin"`, so the dashboard can flag a
  supervisor connected with an admin token), `contextTokens`, `contextHighTokens`, `pendingApprovals`,
  `openEscalations` (active `needs_decision` or legacy empty-disposition
  escalations only), `parkedEscalations` (deferred escalations with
  `disposition: "parked"`), `triagingEscalations` (escalations still being
  verified, `disposition: "triaging"`, never counted as open),
  `needsYouEscalations` (sev1 `needs_decision` escalations that are not
  answered and whose cause the hub confirmed, or that waited out the 15-second
  check grace; the only escalations that wait on a person), `digestEscalations` (every other open escalation that is not
  triaging, plus the recently closed ones; never waiting) and
  `inFlightSubagents` from its latest state. When a worker's state push adds
  an unanswered `lotan ask` question, the hub pushes an actionable
  `SupervisorWake{flow: "question", kind: "worker-question"}` (details:
  `client_id`, `repo_key`, `repo_name`, `run`, `bead`, `question_id`,
  `question`, `asked_by`, `options`, `asked_at`, secret-scrubbed) at once, and
  only to supervisors whose token covers that client's repository. The
  runtime state carries `escalations`: the open `SupervisorEscalation`s (`id`,
  `dedupKey`, `flow`, `kind`, `repo`, `target`, `summary`, `diagnosis`,
  `recommendation`, `suggestedAction`, `clientId`, `runId`, `beadId`,
  `createdAt`, `updatedAt`, `disposition`, `parkedReason`, `resumeCondition`,
  `parkedAt`, `parkedUntil`, `parkedAckBy`, `triageDeliveredAt`, `triageDeadlineAt`, `triageExtended`,
  `severity` (`sev1`, `sev2` or `sev3`), `impact`, `atRisk`, `subject`,
  `cause`, `whatChanged`, `answer`, `answeredAt`, `checkedAt` and the hub's
  `needsYou`), oldest first, and `recentlyClosed`: the escalations closed in
  the last 24 hours, newest first, with `closedAt` and `closeReason`. A judgeable server wake (`non-transient-exhaustion`,
  `epic-wedged`, `branch-reset-exhausted`, closeout's in-progress Release Please CI wait `release-failed`, `deploy-failed`, `blocked-run`)
  opens its escalation `triaging` while the supervisor's LLM verifies it: the
  deadline is the queue backstop (`triage_max_queue_wait_seconds`, 600 s)
  until the wake is delivered, then `triage_timeout_seconds` (240 s) from
  delivery, extendable once by `triage_extend_seconds` (180 s) with
  `lotan supervisor triage extend`. The record fails open to `needs_decision`
  when the deadline passes, when the wake cannot be delivered or when the
  harness dies, and `lotan supervisor escalation update --escalate` promotes
  it at once (see [`docs/scheduler-enterprise.md`](scheduler-enterprise.md)). Legacy
  `POST /api/v1/supervisors/heartbeat` callers are unchanged. Routes, all
  behind the `/api/` auth guard: `GET /api/v1/supervisors/{id}/runtime`
  (`SupervisorRuntimeState`, kept while offline but then 409
  `supervisor-offline`; 404 `no-state` before the first push),
  `GET /api/v1/supervisors/{id}/events` (SSE: a `snapshot` of the runtime
  state first, then `event` (`SupervisorEvent`) as they happen, `snapshot`
  again on each new state or after falling behind, a keepalive comment every
  15 s; the stream ends when the supervisor is forgotten),
  `POST .../messages` (`{"text"}`, at most 16 KiB), `POST .../approvals/{approvalId}`
  (`{"verdict":"SUPERVISOR_APPROVAL_VERDICT_APPROVED"|"..._REJECTED","note"}`),
  `POST .../escalations/{escalationId}/resolve` (no body; closes an open
  escalation straight in the runtime's state, costing no model turn; 404
  `not-found` when the id is not open, 400 for a blank id or one over 128
  bytes), `POST .../escalations/{escalationId}/park` (optional JSON body
  `{"reason","resumeCondition","expiresAt","acknowledge"}`, `reason` and
  `resumeCondition` each at most 16 KiB, 413 `too-large` over the limit;
  `expiresAt` is an optional future RFC 3339 timestamp normalized to UTC;
  `acknowledge: true` records the authenticated human principal's name as
  `operator_ack` on the relayed command, and unknown fields such as a
  client-sent `operatorAck` are rejected with 400; moves an open escalation to
  `disposition: "parked"` out of the active queue; 404 `not-found` when the id
  is not open, 400 `bad-request` for a blank/overlong id, invalid JSON,
  malformed/non-future `expiresAt`, or a runtime `ErrInvalidEscalation` which
  maps to `INVALID` (400) rather than 503, and 409 `refused` when parking a
  `sev1` escalation without an in-cap future expiry — at most 72 hours
  unacknowledged — or `acknowledge: true`), `POST .../escalations/{escalationId}/answer` (`{"text"}`, at most
  1 KiB, 413 `too-large` over the limit; marks an open escalation `answered`, quiet until its state gets worse, and
  forwards the text to the supervisor),
  `POST .../escalations/{escalationId}/unpark` (no body;
  returns a parked escalation to `needs_decision`; 404 `not-found` when the id
  is not open, 400 for a blank/overlong id) and `POST .../control`
  (`{"action":"trim"|"recycle"|"wake"|"self_release"}`, or the
  `SUPERVISOR_CONTROL_ACTION_*` name), each relayed over the stream within the
  15 s relay timeout and answering 204 on the runtime's ack. Unknown supervisor
  404 `supervisor-not-found`; no open stream 409 `supervisor-offline`; no reply
  504 `client-timeout`; a runtime refusal maps like a client refusal.
- **Status mapping:** unknown client 404 `client-not-found`; a stale or
  unconnected client 409 `client-offline`; no reply in time 504
  `client-timeout`; a client refusal one to one with its message verbatim
  (`INVALID` 400 `bad-request`, `NOT_FOUND` 404 `not-found`, `REFUSED` 409
  `refused`, `UNSUPPORTED` 501 `unsupported`, `UNAVAILABLE` 503 `unavailable`,
  otherwise 500 `internal`).
- **Terminal attach:**
  `GET /api/v1/clients/{id}/terminals/attach?machine=&terminal=&cols=&rows=`
  (cols and rows 1..1000) attaches the terminal over the client's stream, then
  upgrades to a WebSocket; an error before the upgrade is an ordinary JSON
  response. Binary messages carry terminal bytes both ways (input is split into
  chunks of at most 32 KiB toward the client); the browser sends the text
  message `{"type":"resize","cols":N,"rows":N}`; when the terminal ends the hub
  sends `{"type":"closed","reason":R,"exitCode":N}` and closes the socket.
  Closing the socket detaches without killing the terminal.
- **UI mount:** `/` serves the dashboard's `index.html` (`no-cache`), an
  existing file is served as is (`assets/` cached immutable), any other
  extensionless path falls back to `index.html` so the single-page app can
  route it, and an unknown `/api/` path is a JSON 404. `lotan-server`
  serves the embedded bundle, or the directory `--ui-dir` names instead.

### The dashboard screens

`internal/hubui/web` is a Vite + React + TypeScript single-page app (Tailwind
CSS v4, Radix UI primitives, Lucide icons). It follows `/api/v1/events` and
re-renders on every event. Every screen labels each repository by its client
`repo_name` (`owner/repo`), falling back to the `repo_root` directory basename
and then `repo_key`, disambiguating colliding names by host (and short client
id when two clients share a name and host) while keeping `repo_key` in tooltips
and repo details. A stale client renders its last state read-only with every
action disabled.

- **Shell.** A persistent sidebar holds the workspaces (Overview, Supervisors
  with a count of pending questions, Terminals, Tokens), the `Live` or
  `Reconnecting…` state of the event stream, a searchable repository switcher,
  the theme menu and Sign out. From 1024 px it is always visible and collapses
  to an icon rail (kept in `localStorage` under `lotan.hubui.sidebar`); below
  that it is a slide-over drawer. The switcher filters by name, `repo_key` or
  host and stays usable with ten or more repositories; a live repository has a
  filled dot, a stale one a hollow dot and a `(stale)` label. Sign out calls
  `DELETE /api/v1/auth/session`; on a hub that needs no sign-in
  (`--insecure-no-auth`) the dashboard stays available and says so.
- **Command palette.** `Cmd/Ctrl+K` (or `/` outside a text field) opens a
  palette of routes, every repository (its tabs appear once you type),
  supervisors, the theme choices and Sign out. Type to filter; arrow keys move,
  Enter runs, Escape closes. It does not open over another dialog or menu.
- **Themes.** System is the default: dark-first, so it shows light only when
  the OS asks for light (`prefers-color-scheme: light`) and dark otherwise. The
  theme menu sets Dark, Light or System. An explicit choice persists in
  `localStorage` under `lotan.hubui.theme`, and an inline script in
  `index.html` applies it before first paint. Terminals re-theme live without reattaching.
- **Confirmations.** Destructive and irreversible actions share one
  `ConfirmDialog`: an accessible alert dialog with an explicit verb. Abort
  lease, Clear exhausted and Kill pane show an optional reason field (256 bytes
  at most); the release pipeline's Promote (a note), Freeze and Report soak
  failure show an optional one and Waive a required one (1024 bytes at most).
  The hub audit-logs every reason, with secrets redacted. The dashboard does
  not use `window.confirm()`. The dialog guards Forget client, Abort
  lease, Remove drain, Clear exhausted, Kill worker pane, Delete supervisor,
  Recycle session, Self-release, Take over release ownership, Return release
  ownership to supervisor, Kill and Remove terminal, Revoke token, and the
  Releases tab's Promote, Freeze, Waive, Mark healthy and Report failure, and
  a release run's Resume, Retry, Cancel run and step Confirm.
- **Overview** (`/`): a KPI strip whose **Needs you** counts only
  `needsYouEscalations` (danger-toned when non-zero; worker questions,
  approvals and the digest keep neutral counts), a **Needs you** section
  (only while a sev1 needs you: each flagged supervisor's needs-you
  escalations from `GET /api/v1/supervisors/{id}/runtime`, with what happened,
  what is at risk, **Do this** and what changed, and a link to respond on the
  supervisor; a supervisor whose runtime answers 404 or 409 shows its count),
  the **Supervisor** section (each supervisor's
  liveness, host, status text, last-seen age, needs-you, pending and digest
  counts, and an Attach link when its terminal is on a live client), the
  **Shared repositories** section (one panel
  per `hub_repo_id`: Dolt tracker health, shared drains with progress and
  closeout stage, Add drain and Remove, Allow `no-auto` on a drain, live leases
  with Abort, and attached worker-mode loops with their free and total slots,
  plus a **Deploy authorization** subsection (`DeployAuthPanel`, card variant)
  showing the blanket deploy authorization badge with a live countdown, a
  "Blocked by deploy hold" callout while held, a Revoke action behind a
  confirmation dialog, and the same Grant / Replace grant form as the Repository
  page; it refreshes on `deploy-auth` and `release-train` events),
  then **Registered loops**, one card per client (repository, host, version,
  live or stale, runs, attention, questions, active drains, `closed (24h)`; a
  worker-mode loop's active drains count its hub repository's shared drains).
  A stale client offers Forget (`DELETE /api/v1/clients/{id}`).
- **Repository** (`RepoPage`): displays the repository's blanket deploy
  authorization status badge (active, held by `deploy_hold`, or inactive) with
  a live countdown, a grant form (duration presets, custom duration or expiry, or
  `noExpiry` behind a confirmation dialog, plus an optional note), and a Revoke
  action behind a confirmation dialog. Live-updates on `deploy-auth` and
  `release-train` SSE events.
- **Supervisors** (`/supervisors`): one card per registered supervisor (live or
  stale, host, status text, a text warning while connected with an admin token
  per `credentialRole`, and, for a managed runtime, its context tokens,
  pending approvals, a sev1 badge and needs-you count from
  `needsYouEscalations`, a neutral digest count from `digestEscalations`,
  quiet neutral parked and triaging counts from `parkedEscalations` and
  `triagingEscalations` when non-zero, and in-flight subagents). The
  Supervisors navigation badge counts only `needsYouEscalations`: no worker
  question, approval, digest, parked or triaging escalation raises it. A stale supervisor offers Delete
  (`DELETE /api/v1/supervisors/{id}`). Beside pending approvals, a fleet-wide
  **Active release PRs** panel lists tracked Release Please PRs across
  repositories (`GET /api/v1/release-prs`, live-updated on `release-prs` SSE;
  hidden when none are tracked). Pending `release-pr-merge` approval cards show
  the pinned PR, component, version, bump kind, and head SHA; a
  `release-plan-approve` card shows the plan, its train kind (`patch`,
  `batchable`, `solo`), risk score and reasons, target version and admitted
  items, and under release control the release contents of the plan's run; a
  `release-control-approve` card shows the plan, run and digest it binds, what
  changed since the last approval, and the release contents; a
  `release-promote` card shows the plan and the exact head SHA and RC tag it
  promotes; an `incident-remediate` card shows the service, severity, Tier 1
  playbook with its action and plugin, attempt, incident, correlated change
  count, runbook and the allowlisted parameters it runs with, says that
  approving needs the admin role and a recent sign-in and that rejecting
  escalates to Tier 2, and links to the repository's Incidents tab. Release contents list the planned items with their coupling (an
  undeclared one in red), companion pull requests, operator steps, host
  settings, the soak length and the database rollback proof; above them, in
  text before the Approve button, every operator target is named (as a
  Terraform root when its path has a `tf` or `terraform` segment) with the
  warning "Any planned change will be applied, including deletions." These
  cards link to the repository's Releases tab when a loop on it is
  registered. The action audit log's filter offers the `release_plan.*`,
  `release_qual.*`, `release_promo.*` and `release_run.*` actions and
  re-fetches on `release-pipeline` and `release-runs` events.
- **Supervisor workstation** (`/supervisors/{id}`): two columns from 1024 px. The
  primary column holds the chat and wake stream, which follows
  `GET /api/v1/supervisors/{id}/events`, keeps its place while you read
  (raising **Jump to latest** on new activity), and renders replies as safe
  Markdown with no raw HTML; Cmd/Ctrl+Enter sends. Below it is the status
  snapshot. Above both columns, **Needs you** lists the escalations the hub
  flags `needsYou` (sev1 only), one with `whatChanged` first. The sticky right
  rail holds the context-token meter, the controls (Wake, Trim context,
  Recycle session and Self-release, the last two behind a confirmation),
  pending deploy and release approvals with Approve, Reject and a note (a
  dangerous deploy carries a solid danger badge), worker questions, a
  collapsed **Digest** that counts as nothing waiting (groups: *Your
  decision, not urgent*, *Overdue chores* (`chore-overdue`), *In hand*
  (`sev3`), *Answered* with "You said: …", and *Recently closed* with the
  close reason and age), **Parked**
  escalations (when non-empty), a collapsed read-only **Triaging** section
  (when non-empty: escalations the supervisor's LLM is still verifying, each
  with when it was delivered, its deadline and whether it was extended),
  in-flight subagents, and skills and plugins.
  Messages, approvals and controls use `.../messages`, `.../approvals/{id}` and
  `.../control`, and are disabled while the runtime has no open
  `SupervisorConnect` stream (its last state stays visible read-only).
  Each **Needs you** card shows a solid sev1 badge, flow and kind,
  repository, target and age, then *What changed* (when the state got worse
  after an answer, with the earlier answer), *What happened* (summary and
  diagnosis), *At risk* (impact and the at-risk classes) and *Do this* (the
  recommendation, else the suggested action). A not-urgent digest decision
  shows its severity, summary, diagnosis and suggestion; an in-hand or
  answered one offers only *Dismiss*. Actions on a needs-you or not-urgent
  card: *Send answer* posts `{"text"}` to
  `POST .../escalations/{escalationId}/answer` (the card stays until the
  runtime marks it answered);
  *Clear exhaustion*, offered only for an exhausted run the hub state lists for
  a live client, confirms via `ConfirmDialog`, posts to
  `POST /api/v1/clients/{id}/clear-exhausted` and then closes the card; *Park*
  posts optional `{"reason","resumeCondition","expiresAt","acknowledge"}` to
  `POST .../escalations/{escalationId}/park` — `sev2`/`sev3` escalations park
  with optional reason and resume condition alone, while `sev1` (or
  unknown-severity) escalations show a warning and require either a future
  expiry within the 72-hour unacknowledged cap (presets `4h`, `24h` default,
  `72h` minus a 5-minute clock-skew margin, or a custom RFC 3339 timestamp) or
  checking **Acknowledge SEV1 park** (sending `acknowledge: true`, required for
  `No expiry` or custom expiries beyond the cap), displaying any `409 refused`
  error inline without closing; *Dismiss* posts to
  `POST .../escalations/{escalationId}/resolve`. **Parked** lists deferred
  escalations quietly below the actionable panels with their parked reason,
  resume condition, parked age, expiry countdown (`parkedUntil`, when set) and
  who acknowledged the park (`parkedAckBy`, when set), offering *Unpark*
  (`POST .../escalations/{escalationId}/unpark`) and *Dismiss*
  (`POST .../escalations/{escalationId}/resolve`).
- **Terminals** (`/terminals`): per client, the hc machines' terminals with
  Attach, Kill and Remove (after a confirmation), and a start form (machine,
  working directory, name). Attach (`/terminals/{client}/{machine}/{terminal}`)
  is an xterm.js view over the attach WebSocket.
- **Tokens** (`/tokens`): lists worker, supervisor and admin tokens (never a secret), mints
  one from a name, repositories (`owner/repo` list or `*`) and role, showing the
  raw secret once with a Copy button, and revokes one after a confirmation.
- **Repository** (`/repos/{client}`), with `ReleaseTrainPanel` (showing
  `patch-only` / `accepting-capabilities` mode, holds, `Enter capability mode`,
  the current release owner and since when with **Take over** as `dashboard` and
  **Return to supervisor** (both behind a confirmation dialog) updated live on
  `release-train` SSE events, and held PRs with `Update branch` and admin `Merge` override), a **Release
  PRs** panel below it for tracked Release Please PRs (`GET /api/v1/release-prs`
  + `release-prs` SSE, hidden when none are tracked), and eleven tabs:
  - *Active work*: runs needing attention first, each with a severity pill and,
    on a live standalone client, Clear exhausted; a run with a worker pane can
    be attached or killed (after a confirmation). Then the runs in progress,
    each with stage, lifecycle, branch and PR, and an Attach link when its
    run has a live hc terminal. Scheduler and tracker failures show above them.
  - *Closed & drains*: the drain list in drain order with priority and any
    ceiling, closed/total progress, workable, blocked and needs-human beads,
    and the closeout of each finished epic. On a live standalone client an Add
    drain form admits another bead or epic. A worker-mode client keeps no
    drain list of its own (and omits local journal drains from its pushed
    `board.drains` snapshot): the tab shows its hub repository's shared drains
    (`GET /api/v1/repos/{hubRepoId}/drains`, re-fetched on `drains` and
    `leases` events and on a reconnect, with Retry on a failed load) with
    active drains shown by default and any done/closed drains collapsed behind
    a `Completed (n)` toggle, their progress, closeout stage, Add drain, Remove
    and `no-auto` Allow, and the tab badge counts the active ones. Each drain
    row (shared or standalone) shows a `wedged` danger pill with its visible
    `wedgedReason`, the `post-merge`, `blocked` and `needs-human` ids, and the
    closeout stage with its pull-request, release pull-request and release-run
    links (`post-merge` toned as active, `awaiting-release-pr` as a warning,
    `release-failed` as danger). The tab badge turns hot when any active
    drain is wedged or `release-failed`; the Overview KPI strip is unchanged.
    The Supervisors screen's compact drain rows (worker, standalone and
    status-snapshot drains) carry the same `wedged` pill, with its reason as
    a sub-line, and a `N post-merge` count. Then `Closed (24h)`.
  - *Backlog*: top-level epics on open and when the search box is cleared
    (`epics_only=1`); a non-empty query searches all unfinished beads. A table
    on wide screens and stacked rows on phones; a live standalone client gets a
    one-click Drain per bead.
  - *Questions & research*: pending run questions with an answer form (option
    buttons prefill the text; the answer is the `input.answered` journal
    record), the research approval findings inline (ID, severity, title and
    status), research approvals and pending research requests, and a Request
    research form (a bead id, or the eligible beads listed).
  - *Benchmarks*: read-only golden snapshots and local runs side by side, with
    per-arm metrics (median cost, cost per pass, efficiency), a cost against
    pass-rate Pareto chart and a candidate-vs-baseline comparison that can opt in
    to comparing across dataset versions. Every call is a `GET`; nothing here starts
    a run.
  - *Dependencies*: pending dependency-update pull requests (matched by
    `[dependencies]` `authors` and `labels`), with `Update branch` and admin
    `Merge` actions.
  - *Defects* (`/repos/{client}/defects`): read-only. Banners for the defect
    breakers (`storm_paused`, a failed-rollback halt, `oscillating` defects)
    and for a newest deploy that was rolled back or whose rollback failed;
    the active post-deploy soak windows (error budget, time left) and recent
    deploys; and the deduplicated escaped defects with occurrence counts and
    `caused-by` epic and commit badges. Details expands a defect's escape
    retro (sibling findings, guardrail proposals, the Tier-2 bead) and recent
    events. It reads `GET .../defects`, `.../defects/{defectId}` and
    `.../soaks`, re-fetched on `defects` events and on a reconnect; there are
    no resume, retro or rollback controls (`lotan defect`, `lotan rollback`).
    A standalone loop, a hub without `[flows.defects]` (`501`), an empty
    repository and a failed load (with Retry) each show their own state.
  - *Incidents* (`/repos/{client}/incidents`): the incident watcher of the hub
    repository. A **runner-offline** alert banner while a self-monitor
    `sev1` (`source_kind = "self"`, runner offline) is active, with the runner
    tags and the checks it starves. The **check health** strip: the newest
    run of each patrol check with its status, failure streak, a
    *Maintenance* badge and the silence that suppressed it, *No recent
    result* while a check-stale self-monitor incident is active, the last
    result, duration, plugin and runner, the number of connected watcher
    runners of the repository, and **Run check** (`202`; the result arrives
    as a check run). The **incident list**, filterable by status (active by
    default), source kind and service: each root incident with its linked
    blast-radius children nested under it, severity and status, occurrence
    count, Tier 2 and postmortem beads and, while a Tier 1 card waits, a link
    to Pending approvals, with **Resolve** and **Suppress** behind a
    confirmation that records an optional note. **Timeline** opens a drawer
    with the summary and diagnosis, the Tier 2 and postmortem beads and the
    runbook, the correlated recent changes (`evidence.recent_changes`), the
    blast-radius children (each opens in place; a child opens its root), the
    event and Tier 1 action timeline (pre-check and post-verify results,
    errors) and the incident's facts. It reads `GET .../incidents`,
    `.../incidents/{incidentId}`, `.../watcher/checks` and
    `GET /api/v1/watcher/runners`, re-fetched on the repository's `incidents`
    events and on a reconnect. Resolve, Suppress and Run check are operator
    actions on the hub: a `403` refusal shows its reason and turns them off on
    the tab, while every read stays available; any other refusal (`409
    check-in-flight`, `503 no-runner`) shows inline. Tier 1 remediation is
    decided on its `incident-remediate` card, never here. A standalone loop, a
    hub without the incident API (`404`), a quiet repository and a failed
    load (with Retry) each show their own state.
  - *Releases* (`/repos/{client}/releases`): the agentic release pipeline of
    the hub repository. A banner when the release train is frozen (release
    hold, with its reason). Under release control the **release run** panel
    leads: the newest run still in progress (else the newest), its state,
    attempt, plan and approved digest; open requests (a person's decision or
    step confirmation, the supervisor's review or diagnosis); the current
    attempt's steps with their status, target, release tag and pull requests,
    an operator step's reported Terraform plan counts and result, and
    **Confirm** on a step waiting for a person; the soak's elapsed time
    against its planned window, sample count and extensions, with each signal
    (ok, borderline, failed or no data) beside the baseline it is judged
    against or its fixed rule; each fleet host group's target with its
    lagging and offline hosts; and the release contents. **Resume** and
    **Retry** (the next attempt) appear on a run that needs a person, and
    **Cancel run** on any run in progress; all are admin-only on the hub. It
    reads `GET .../release-runs` and `.../release-runs/{runId}`, re-fetched on
    the repository's `release-runs` events and on a reconnect, and stays
    hidden on a hub without release control. The **release plan** card (the
    newest plan still in flight; *All release plans* switches to another):
    train kind and state, the risk score against the solo threshold with its
    reasons, a migration version collision as a blocking banner, a frozen
    plan's reason, exhausted RC cycles, the plan-approval, promotion-approval
    and Ring 0b staging gates, claimed migration versions, the RC cycle count
    and the admitted items, with **Promote** (enabled once the plan's RC head
    has a passing or admin-waived attestation) and **Freeze**. The **RC
    qualification & attestation** panel: status and whether it attests the
    plan's head, RC tag, head and cycle `N/max`, Layer 1 and Layer 2 elapsed
    against their `20m` and `15m` caps, Ring 0b staging, Golden Tier A and B
    with cost, filed beads, any waiver, earlier qualifications, and **Waive**.
    The **promotion rings** tracker:
    Ring 0 (RC sandbox), Ring 0b (staging, or not required), Ring 1
    (production soak) and Ring 2 (fleet rollout), each with its release tag,
    commit, failure reason and fix bead; a soaking Ring 1 offers **Mark
    healthy** and **Report failure** (which freezes the train). It reads
    `GET .../release-plans`, `.../release-qualifications` and
    `.../release-promotions`, re-fetched on the repository's
    `release-pipeline` events and on a reconnect. Promote and Waive are
    admin-only on the hub; a refusal (`403`, or a `409` such as
    `rc-qualification-required`) stays in the dialog. A standalone loop, a hub
    without the pipeline (`404`), a repository with no plans and a failed load
    (with Retry) each show their own state.
  - *Velocity* (`/repos/{client}/velocity`): read-only DevOps velocity of the
    client's hub repository over a `7d`, `14d` or `30d` window
    (`GET /api/v1/repos/{repoId}/devops/{summary,series,regressions}`,
    re-fetched on that repository's `devops` events and on a reconnect). A KPI
    strip (lowest SLO compliance, lowest error budget left, CI execution and
    queue-wait p90, cache hit, flake waste), execution-time and queue-wait
    trend charts with the SLO-evaluated p90 line (coloured by verdict) and
    confirmed change-point markers, a Table view fallback, then the open
    Confirmed regressions and the Top flakes. A hub without a DevOps store
    (`501 unsupported`) shows an informational state, an empty window explains
    itself, and a failed load offers Retry; a standalone client has no hub
    repository and so no velocity.
  - *Security*: strictly read-only security view for hub-managed repositories
    (`GET /api/v1/repos/{hubRepoId}/security/{summary,findings,findings/{id},rotations}`,
    re-fetched on `security` SSE events and reconnects), displaying KPI counts,
    an urgent P0 secret-leak containment banner (zero raw secret bytes),
    filterable redacted findings with an inspectable detail drawer, credential
    rotations & rule schedule status, and periodic AppSec audits. Zero mutation
    controls live here.

### Building and developing the dashboard

The app lives in `internal/hubui/web/` (`package.json`, `package-lock.json`,
`src/`, `test/` and `e2e/` are in git). Its bundle is built into the gitignored
`internal/hubui/dist/` and embedded in the binary with `//go:embed`; **no build
output is committed**.

- `mise run go:generate` (`go generate ./...`) runs `web/build.sh`: `npm ci`
  when the lockfile changed, then `tsc --noEmit` and `vite build`. Node
  (`engines`: `>=24`) must be on `PATH` wherever Go code is built; a bare
  `go build` in a fresh checkout fails on the missing embed, as with
  `internal/payload`. The release build runs the same `go generate`.
- `mise run hubui:build` (type check and bundle) and `mise run hubui:test`
  (the vitest suite in `test/`) run the same checks on their own.
- `mise run hubui:verify` is the browser gate. It builds the bundle, then runs
  Playwright with `@axe-core/playwright` in Chromium against WCAG 2.2 AA. The
  tests run `vite preview` on `dist/` and mock every hub REST and SSE call
  (`e2e/fixtures.ts`), so no `lotan-server` runs. Each spec (`shell`,
  `overview-repos`, `supervisors`, `ops-screens`, `releases`, `velocity`, `incidents`) runs at desktop (1440 px) and
  mobile (390 px) widths in dark and light themes, and fails on a console or
  page error. Screenshots land in `internal/hubui/web/test-results/screenshots`
  and the HTML report in `playwright-report/`; both are gitignored.
- `mise run hubui:verify:live` (`npm run verify:live`,
  `playwright.live.config.ts`) runs the unmocked suite in `e2e-live/` against
  a running `lotan-server` at `HUBUI_LIVE_BASE_URL`, signing in with
  `HUBUI_LIVE_TOKEN` through `POST /api/v1/auth/session`. Nothing is
  intercepted and the browser's own `EventSource` follows the event stream. It
  checks the HttpOnly session cookie, live `release-pipeline`, `approvals` and
  `release-train` events, dotted SPA routes and WCAG 2.2 AA in the same four
  projects, and fails on any console or page error. The event journey writes
  to the hub: it creates a throwaway batchable release plan, rejects its card
  at once and re-asserts the deploy hold unchanged. `HUBUI_LIVE_READONLY=1`
  skips that journey. Without both variables every test skips, unless
  `HUBUI_LIVE_STRICT=1` makes that a failure. The event journey needs the
  server's trusted `[release_pipeline]` enabled (`--supervisor-config` with a
  server forge); the RC sandbox runs it against the RC's container started
  that way. Screenshots land in `test-results/live/screenshots`.
- `mise run hubui:verify:setup` installs Chromium with its OS packages
  (`npx playwright install --with-deps chromium`; it may need sudo). Run it once
  on a fresh Linux host and in CI, where it is part of the `web-and-harness`
  job; `hubui:verify` itself installs only the browser binary.
- **Frontend dev loop:** start a hub (`lotan-server serve`), then `npm run dev`
  in `internal/hubui/web/`. Vite proxies `/api` (WebSocket included) to
  `LOTAN_HUB` (default `http://127.0.0.1:7420`). To try a bundle without
  rebuilding the binary, point `--ui-dir` (or `LOTAN_SERVER_UI_DIR`) at a built
  `dist` directory.

### The wire contract

Proto package `lotan.hub.v1` in `proto/lotan/hub/v1/` (generated into
`internal/hubpb`). The hub serves `/lotan.hub.v1.HubService/*` only; any other
service path, the retired pre-rename package included, is `UNIMPLEMENTED`, and
a loop dials `lotan.hub.v1` with no fallback.
`hub.proto` holds `HubService` (`Register` and the bidirectional `Connect`
stream, plus the `SupervisorConnect` managed-runtime stream, which the hub does
not yet serve and answers `UNIMPLEMENTED`) and its messages, `http.proto` the HTTP JSON bodies. Times are RFC 3339
UTC strings and durations Go duration strings; no 64-bit integers. It is a
module of the root `buf.yaml` (`mise run buf:lint`, rules `STANDARD` plus
`COMMENTS`; breaking category `WIRE_JSON`). `internal/hubpb` holds only `doc.go` and `buf.gen.yaml` in git;
`mise run go:generate` writes the gitignored `*.pb.go` with buf and the
`go.mod` `tool` plugins `protoc-gen-go` and `protoc-gen-go-grpc`, so buf must
be on `PATH` (pinned in `mise.toml`).

On `Connect` the first client message must be `hello`, else `INVALID_ARGUMENT`;
the hub then sends Requests and the client answers each with a Reply of the
same id.

`Register` refuses a client below the hub's minimum version with
`FAILED_PRECONDITION upgrade required (min X, have Y)`, and one without a
repository key or host with `INVALID_ARGUMENT`. `internal/hubversion` embeds
`min_version` (the oldest admitted client, raised by hand on a breaking
protocol change) and orders release versions: X.Y.Z numerically, a nightly
(`X.Y.Z-nightly.<stamp>.<sha7>`) before the stable X.Y.Z it leads to, nightlies
by stamp. A version that does not parse (`dev`, `0.0.0-push.<sha7>`) is always
admitted. Only heartbeats refresh a client's liveness (a stale client's
heartbeat makes it live again); a state push replaces the stored state.

### The request flow and its three events

A research request is journalled intent, never a spawn from the dashboard. Three
events on the `_scheduler` journal carry it:

| Event | Data | Written by |
|---|---|---|
| `research.requested` | `bead, title, domain, requested_by` (`web`, naming the dashboard surface) | the loop's hub client, actor `human` |
| `research.dispatched` | `bead, run, domain` | the scheduler, after the run's `run.spawned` |
| `research.withdrawn` | `bead, domain, reason` | the scheduler, when the request fails the predicate at dispatch |

The fold keeps the pending requests in journal order. A duplicate request for a
bead already pending changes nothing; `research.dispatched` and
`research.withdrawn` remove the request for their bead. The `domain` key holds
the fleet's registered name: the one fleet admits every pending request, whatever
`domain` an earlier release journaled with it.

The fleet admits the request on its next tick, **ahead of drain selection** and
exempt from drain membership (the one exception to
[the drain list being the only source of work](scheduler-drains.md#what-the-fleet-works)),
as a `workflow=research` run under
`[worker] research_command` (see
[the Pi worker command binding](scheduler-configuration-zellij-1.md#scheduler-worker-command-binding)).
That run is exempt from the `needs-spec` veto for that one bead and is still
bounded by slots, the spawn ramp, the memory guard and, in subscription billing mode, the usage throttle (see
[the run lifecycle](scheduler-lifecycle-selection.md)). A memory hold, a
guardrail block (`never_unattended`, control labels) or a failed start keeps the
request pending; an unset or invalid `research_command` is one tick error and keeps every
request, even when admission is paused, out of capacity or blocked by another
spawn guard. The pane follows the Research runbook's "Running inside a scheduler
pane" section: its requester questions arrive as `lotan ask` questions,
answerable from the dashboard or in the pane.

### Withdraw and refusal reasons

The hub client (at request time) and the scheduler (at dispatch time) call the one
predicate, `selection.ResearchVeto`, so the two cannot drift. It returns the
first failing check's reason, in the order they are checked:

- `is not open or blocked (status "<status>")`
- `does not carry needs-spec`
- `is a molecule bead`
- `already has a run`
- `already has a pending research request`
- `already has a Research root` — any Research root, open (in flight or
  abandoned) or closed (published), naming the bead as its goal
- `no fleet is registered`

Eligibility needs only a registered fleet: a bead is never refused for carrying
no label. The hub client refuses with the reason (`REFUSED`). The scheduler withdraws with it
(`research.withdrawn`); it passes no pending set at dispatch, because the
request it is dispatching is itself pending, so the pending-request reason is a
request-time refusal only. An epic is not refused for being an epic, and a
tracker-`blocked` `needs-spec` bead is eligible.

### The completion rule

Research has two endings, and a research run ends differently from a Build run.
The ending depends on the mode of the publish. On an initial publish with a goal
bead, Research converts the goal into the capability epic and releases it to
`open` (no longer `needs-spec`). On an amendment publish, Research closes its
goal bead. On abandon, it releases the goal bead to `open`. The scheduler leaves
the run alone until its worker has exited; then, if `bd` shows the goal bead in
any status other than `in_progress` (open after an initial publish, closed after
an amendment publish, open after abandon), it records `run.bead_closed` with
reason `research ended — bd shows the goal bead handed back` and reaps it with
reason `research ended; the pane handed its goal bead back`. Both reason strings
keep their "handed back" wording for either ending: they are journaled and kept
byte-identical. A research run is not held by `reap.require_pr_merged`: Research
publishes through its own planning PR, not a run PR. A Build run that ends
evidence-only (no pull request) is held when `reap.require_pr_merged = true`;
its release handoff is in [`scheduler-safety-resources-4.md`](./scheduler-safety-resources-4.md).
A worker that exits with the bead still `in_progress` is a dead worker, as in Build; a respawned pane
resumes the existing Research root rather than starting a second one. No tick
re-selects a converted goal. It is now an epic, and selection structurally
refuses any bead whose `issue_type` is `epic`, whatever its labels: the epic is
only expanded into its unblocked children. The epic stays open while its children are unfinished, and the epic
drain closes it, which closes the goal. An abandoned bead's Research root makes
it ineligible for a new request, and while it still carries `needs-spec`
ordinary selection vetoes it, so no tick starts it again on its own.

### Running it

- **One hub per user, many loops.** Every conductor reports to the one
  `[server] address`; two state dirs of one repository register as two
  clients.
- **Load.** The state is recomposed every 10 s and pushed only when it
  changed; each composition issues the same scoped tracker reads the board
  needs (the unfinished `bd list`, the Research roots and the drains'
  measurement).
- The committed `.agents/scheduler.toml` carries `research_command` only
  commented out: which agent runs a Research pane is a property of the machine.
