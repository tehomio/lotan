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
| Pi, Claude, Codex, Agy | Agent harnesses that run inside worker panes, the LLM harness `lotan supervisor run` drives (Agy by default, or Pi), and in-pane subagent backends (`agy`, `pi`) | `internal/harness`, `internal/agyacp` (shared `agy acp` client), `internal/subagent`; for the supervisor, `internal/supervisorrun` |
| zellij, herdr, herdr-core, tmux | Terminal multiplexers that host panes | `internal/multiplexer` and its adapters |
| OpenTelemetry (OTLP) collector | Optional trace, metric, and log sink for the CLI and for `lotan-server` (`service.name=lotan-server`) | `internal/telemetry`, `internal/journalotel`, `internal/audit` |
| HashiCorp Vault | Optional per-lease worker tokens, server-mediated diagnostics and mechanical seeding, deploy pre-flight, and credential rotation | `internal/hubvault`, `internal/hubdeploy`, `internal/hubrotate` |
| GitHub Actions OIDC | Identity of the CI jobs that claim and report release operator steps; the hub verifies their tokens against GitHub's published JWKS | `internal/hubserver` (`GitHubOIDC`, `JWKSKeySet`) |
| OpenID Connect provider | Optional identity provider for hub browser sign-in of people in the `viewer`, `operator` and `admin` roles; the hub validates `--oidc-config` at startup and contacts the provider only from its sign-in and callback routes | `internal/oidcrp` (`github.com/coreos/go-oidc/v3`, `golang.org/x/oauth2`) |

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
  hub -.->|OTLP, optional| otel
  hub -->|SQL| dolt[(Dolt tracker)]
  hub -->|HTTPS REST and git, never gh| gh
  hub -.->|HTTPS, optional| vault[HashiCorp Vault]
  ci[GitHub Actions operator job] -.->|HTTP, OIDC bearer| hub
  hub -.->|HTTPS JWKS fetch| gh
```

## 2. Containers and boundaries

### Processes

| Container | Entry point | Owns |
|---|---|---|
| `lotan` conductor | `cmd/lotan` calling `internal/cli` | Reconcile loop for one repository's fleet |
| `lotan worker` wrapper | `internal/worker`, started by the conductor in each pane | One agent process, its signals, and its resource limits |
| Agent harness | Command from `[worker]` config, or a `[worker.profiles.<name>]` command | The agent's own session |
| `lotan-server` hub | `cmd/lotan-server` calling `internal/hubcmd` (`serve`, plus the offline store commands `token mint\|list\|revoke` and `session list\|revoke`) | Client registry, bead dispatch, leases, dashboard, epic closeout, the pure-Go GitHub client when a `[forge]` table or `--forge-*` flags configure one, and, with `--supervisor-config`, hosted supervisor flows |
| `lotan watcher` (`run` or `runner`) | `cmd/lotan` calling `internal/cli/watcher_cmd.go` (also packaged as a distroless image in `cmd/lotan/Dockerfile.watcher-runner` and `deploy/docker-compose.watcher.yml` with `standalone` and `hub` profiles) | Standalone single-process incident watcher over local SQLite (`watcher.StandaloneEngine`), or a gRPC `watcher-runner` data-plane daemon (`watcher.RunnerClient`) executing hub-dispatched `WatchJob`s |

The conductor never starts the agent directly. It starts the worker wrapper,
which journals the agent's lifetime and forwards signals.

`[worker] harnesses` is an ordered, local-only list drawn from `pi`,
`claude`, `codex`, `agy` and `generic`; the scalar `[worker] harness` is an
alias of its first entry. Every harness after the first needs a local-only
`[worker.profiles.<name>]` command. The scheduler picks each pane's harness
(`buildPaneModelOn` in `internal/scheduler/panemodel.go`): it routes the pane
only to providers some listed harness serves
(`config.ProviderHarnessCompatible`), then `harness.Select`
(`internal/harness/select.go`) picks the first listed harness that serves the
launch provider. The pane takes that harness's profile command and adapter. A
provider no listed harness serves counts neither as activation drift nor as
spare cap, and a pane `Select` cannot place is a configuration refusal. The
scheduler passes no bead `harness:<name>` requirements to `Select` yet. On a
fleet that lists more than one harness, the wrapper argv carries `--harness
<name>` and `run.spawned` and `run.revived` record `worker_harness`. A
single-harness fleet's argv and journal keep their shape. Agy panes take their
models from the `agy-tiers.toml` companion of the tier ladder, and
`adapters.OrchestratorFloorForAgy` (`internal/adapters/orchestrator_floor.go`)
refuses an orchestrator that has no agy model or shares one with a mechanical
persona. The `main-sync` pane always
runs on the first listed harness. The `agy`
adapter (`internal/harness/agy.go`) requires an `agy acp` command, refuses
`--server`, adds `--process-per-session`, and exports the routed model family
as `LOTAN_AGY_FAMILY`.

### State

- **Journals.** Each run has an append-only JSONL journal. The scheduler and
  the worker both write it. The journal is the only scheduler state.
  `internal/store` replays journals to rebuild the board on every call.
- **Home layout.** Per-repository runtime state and machine-local config live
  under `~/.lotan/repos/<repo key>/` (64-hex SHA-256 of the Git common dir),
  including the local supervisor's standalone defect store `defects.sqlite`.
  Portable user-level configuration, lifecycle, tier, blast-radius and overlay
  files live under `~/.lotan/overlay/` and `~/.lotan/overlay/repos/<key>/`
  (keyed by lowercase `owner/repo` from `origin`, `<host>/<owner>/<repo>` for
  non-GitHub hosts, or the path-hash fallback), designed for dotfiles backup.
  Machine-local user config and registries live under `~/.lotan/`.
- **Asset roots.** `internal/assetroots` resolves where a repository's agent
  assets live. The worker, harness adapters, sandbox, scheduler, supervisor
  adapters, and `internal/releaseqa` all read that answer. The Lotan source checkout
  (`config.IsLotanSource`) keeps every root in the checkout. Every other
  repository is a consumer. Its core payload is `~/.lotan/user-assets` (with
  repo-relative `.lotan/` references rewritten to absolute paths), its
  formulas are `~/.beads/formulas`, and its rendered adapters are
  `~/.lotan/repos/<repo key>/rendered`. Outside any repository (user scope),
  rendered adapters live at `~/.lotan/user-assets/rendered`. Overlays compose
  only the two user layers (`~/.lotan/overlay` and
  `~/.lotan/overlay/repos/<key>`); committed `.agents/overlay/` is never read.
  OpenSpec stays in the checkout. `config.TrackerDir` is the single
  tracker-location rule: the checkout, unless the checkout has no `.beads/` and
  the externalized `~/.lotan/repos/<repo key>/tracker` exists. Tier ladders and
  lifecycle policies (acceptance, release) load through the layered config
  (`config.LifecycleOptions`, `Roots.TierLoadOptions`), never from one file.
  Resolution only stats paths and never creates them.
- **Host rollback store.** `internal/update` keeps pre-upgrade snapshots under
  `$XDG_STATE_HOME/lotan/rollback/` (default `~/.local/state`), in `0700`
  directories. Each snapshot holds the `lotan` binary, a sibling
  `lotan-server` when present, and the reconcile records, with SHA-256
  digests in `manifest.json`; the newest three are kept by default.
  `hold.json` (`0600`) is the anti-oscillation pin that records a version
  rolled back from, or a rollback that itself failed.
- **Fleet follow state.** Every following loop and supervisor on a host
  shares `~/.lotan/fleet-target.json` (the hub's target and the generation the
  host applied, settled, refused or failed), an updater `flock` beside it, and
  one marker per process under `~/.lotan/fleet-loops/`, written and scanned
  under one markers lock. A host acts once per generation.
- **Tracker.** `bd` owns bead state. The scheduler keeps no second queue.
  An epic's acceptance state is a versioned JSON document stored in the epic
  bead's `acceptance_json` metadata key (`internal/acceptance`). An epic's
  paid skill-eval budget lives in its `eval_budget_usd` metadata key, with
  spend recorded as append-only `lotan.skill.eval.spend/v1` comments
  (`internal/evalbudget`).
- **Skill-eval evidence store.** `internal/skilleval` stores verified
  child-plan evidence at `<git-common-dir>/lotan/eval-evidence`, or
  `~/.lotan/eval-evidence` outside Git. Every worktree shares the store, and
  entries survive worktree removal. Each entry lives at
  `skills/<name>/<reuse-key>/<identity-digest>/`, and a non-passing run never
  replaces a passing entry.
- **Hub store.** `internal/hubstore` persists repositories, drains, leases
  (a `completing` lease also holds the worker's saved report), token hashes, and supervisor state in SQLite (default) or Postgres.
  Supervisor state covers approvals (`hub_approvals`), an action audit log
  (`hub_action_audit`), per-repository release-train holds
  (`hub_release_train`, patch-only unless set otherwise), per-repository
  Release Please pull-request lifecycle rows (`hub_release_prs`), per-pull-request
  branch-sync outcomes (`hub_pr_sync_state`), reset counters
  (`hub_reset_counters`), Vault token accessors per lease (`hub_vault_leases`,
  keyed by `(lease_id, token_accessor)` so rotated tokens overlap safely),
  a rolling-window budget and dedup ledger of governed supervisor mutations
  per hub repository or standalone client (`hub_supervisor_budgets`, removed
  with its repository), one blanket deploy grant per repository with its
  expiry and revocation (`hub_deploy_auth`, removed with its repository),
  and versioned JSON state documents keyed by flow name
  and state key (`hub_flow_state`), covering hosted supervisor flows and
  per-repository release-owner records (`flow_name = "release-owner"`) with
  their highest issued generation (`release-owner-generation`). Defect
  state covers post-deploy soaks (`hub_deploy_soaks`), defects deduplicated by
  fingerprint (`hub_defects`), their ingested events (`hub_defect_events`), and
  retros (`hub_defect_retros`). These rows are keyed by repository ID without a
  foreign key, and repository deletion removes them explicitly. The
  hub-hosted `defects` flow writes them in the hub store.
  `OpenDefectsSQLite` opens the same schema as a standalone local SQLite
  file, which the local supervisor's `defects` flow uses per repository.
  The incident ledger (`IncidentStore` on `Store`, migration v15) covers
  incidents deduplicated by repository and fingerprint (`hub_incidents`, with
  parent/child blast-radius links), their timelines (`hub_incident_events`),
  patrol check runs (`hub_incident_checks`), remediation action attempts
  (`hub_incident_actions`), and the outbound notification queue with dedup and
  quiet-hours holding (`hub_notification_log`). Like defects, these rows carry
  no foreign key to `hub_repos`. `lotan watcher run` opens a local SQLite file
  through `hubstore.Open`, reuses migration v15 without seeding `hub_repos`,
  writes incidents under `watcher.DefaultStandaloneRepoID` (or the configured
  repo), and stores local Tier 1 pending approvals in `hub_incident_actions`
  (`status = 'pending_approval'`).
  Events and actions cascade from their incident, repository deletion removes
  all five tables explicitly, and `PruneIncidents` applies retention.
  `lotan-server` calls it at start and daily with the `[watcher]`
  `incident_retention_days`, `check_retention_days` and
  `notification_retention_days` windows.
  Release pipeline state (`ReleasePipelineStore` on `Store`) covers release
  plans (`hub_release_plans`), release-candidate qualifications
  (`hub_release_qualifications`), and ringed promotions
  (`hub_release_promotions`). Each table references `hub_repos` with
  `ON DELETE CASCADE`. Release run state (`ReleaseRunStore` on `Store`,
  `internal/hubstore/release_runs.go`) covers release runs (`hub_release_runs`)
  and ordered steps (`hub_release_steps`). Runs cascade from `hub_repos`, and
  steps cascade from `hub_release_runs`; `ReleaseRunStore` also manages
  nullable `hub_release_train.hold_run_id` for run-scoped hold exceptions. Each
  step row holds a `lock_holder` instance ID and `lock_expires_at`
  (`DefaultReleaseStepLockTTL`, two minutes) for adopt-after-restart and
  two-server rolling updates. Browser sign-in sessions (`SessionStore` on
  `Store`, `hub_sessions`, hub migration v14) are hub-wide, not per repository. Each
  row holds a non-secret session ID, the identity provider subject, a fixed
  `viewer`, `operator`, or `admin` role, and caller-chosen idle and absolute
  deadlines; a lookup by secret slides the idle deadline but never past the
  absolute one, and `GetSession` reads a row by ID without sliding it.
  Sessions are revoked by ID, by secret hash, or for every session of a
  subject. A hub with OIDC sign-in prunes sessions that ended more than 24
  hours earlier (`PruneSessions`) at start and then hourly. Audit rows carry
  `actor_subject` for signed-in people. The hub keeps registered clients and
  their last pushed state in memory only.
- **DevOps telemetry.** The `DevOpsStore` interface, embedded in the hub
  `Store`, persists CI run, job, test, and regression time series in
  `hub_devops_runs`, `hub_devops_jobs`, `hub_devops_tests`, and
  `hub_devops_regressions`, created by hub migration v10. These tables carry no
  foreign key to `hub_repos`.
  `DeleteRepo` deletes their rows explicitly. `PruneDevOps` enforces retention:
  it deletes run, job, and test rows older than a cutoff, plus regressions
  resolved before it. `OpenDevOpsSQLite` opens a standalone local SQLite file
  at `~/.lotan/repos/<repo key>/devops.sqlite` and applies only migration v10
  to it. `lotan devops
  record --store` and the standalone `devops` supervisor flow write it, and
  `lotan devops status|report|check --local` read it. The standalone flow keeps
  its own JSON state in `~/.lotan/supervisor/devops-state.json`.
- **Security store.** The `SecurityStore` interface, embedded in
  `hubstore.Store`, persists security findings (`hub_security_findings`,
  unique per repository and fingerprint), containment and rotation attempts
  (`hub_security_rotations`), and periodic audit runs (`hub_security_audits`),
  created by hub migration v11. These tables have no foreign key to
  `hub_repos`, so `OpenSecuritySQLite` can open the same migrations and
  queries as a standalone SQLite security store. `DeleteRepo` deletes a
  repository's security rows in the same transaction. With a hub store,
  `lotan-server` calls `PruneSecurityRecords` at start and daily to delete
  terminal findings, rotations, and audits older than 90 days. Pruning keeps
  the latest succeeded rotation per repository and rule, the latest audit per
  repository, and every non-terminal row.
- **Standalone security store.** With `[supervisor.security] enabled = true`,
  the local supervisor opens one `OpenSecuritySQLite` store per repository at
  `~/.lotan/repos/<repo key>/security.sqlite` (`internal/cli/supervisor_flows.go`),
  with the repository key as its `hub_repo_id`. A repository whose store
  cannot open is skipped for that tick with a log line.

### Protocols

- **Conductor to hub.** One gRPC `HubService` (`proto/lotan/hub/v1/hub.proto`).
  The conductor dials the hub, registers, and holds a bidirectional `Connect`
  stream. The hub never dials the conductor. On that stream the hub pushes
  a dispatched worker its repository's `DeployAuthState` (blanket deploy
  grant and `deploy_hold`) on connect, after each `LeaseRenew`, every 30
  seconds, and on every grant, revocation, hold or release-owner change. Its
  `effective` is true only for an active grant with no `deploy_hold`, no
  `release_hold` and no admin release owner (an unreadable owner record
  counts as owned), and the
  CLI and workers act on `effective` alone. Registration advertises every
  configured `[worker] harnesses` entry as a harness capability
  (`workerIdentity` in `internal/cli/hub_worker.go`). A completed acceptance lease
  returns its report in `LeaseReport.Reason` as
  `acceptance-report-v1:<compact JSON>` (`internal/acceptance`). On each
  `LeaseRenew`, the worker also reports the staged Vault token expiry per held
  lease (`LeaseRenew.vault_token_expires_at`). When an active lease's token
  enters its refresh margin or lags behind the hub's latest accessor, the hub
  mints a fresh non-renewable token and returns it in
  `LeaseRenewed.vault_token`. The
  `Connect` contract also defines a read-only, lease-bound Vault probe:
  `ConnectRequest.vault_probe` (`VaultProbeRequest`) names a lease, its
  fencing token and a secret by registry id or KV mount and path, and
  `ConnectResponse.vault_probe_result` (`VaultProbeResponse`) answers with a
  verdict (`present`, `missing`, `policy-denied` or `reader-missing`), key
  names and booleans. Neither message carries a secret value. The host relay in
  `internal/hubclient` forwards these messages over `Connect`.
  `internal/hubserver` (`Service.dispatchVaultProbe`, `handleWorkerVaultProbe`
  in `vault_api.go`) handles each probe on a bounded goroutine (32 slots) off
  the `Connect` receive loop, verifies lease ownership, fencing token, live
  state, and expiry against the store, and calls `Options.Vault` scoped to the
  lease's repository. `internal/hubcmd` wires `Options.Vault` when
  `--supervisor-config` declares `[vault]`; without `[vault]`, the handler
  answers `ERROR_CODE_UNAVAILABLE`.
  The `Connect` contract also defines watch jobs. A runner registers
  with mode `watcher-runner` and `RegisterRequest.watch_capabilities`
  (`WatchRunnerCapabilities`: probe plugins, operator tags,
  `max_concurrent`, OS and architecture). A watcher runner must name its
  `repo_name` (else `INVALID_ARGUMENT`), gets no `dispatch_mode`, and is
  never enrolled in bead dispatch. A `worker` that also advertises
  `watch_capabilities` takes bead leases and watch jobs on one stream.
  `internal/hubserver` hands both kinds of stream to `Options.Watch` (the
  `WatchRouter` seam, `hubsupervisor.WatchDispatcher`) and drains their watch
  frames on a per-stream queue off the receive loop, so watch work never
  delays heartbeats. With `Options.Watch` nil, no stream gets watch jobs.
  `internal/hubcmd` sets it whenever `--supervisor-config` is given.
  `watcher.RunnerClient` (`internal/watcher/runner_client.go`, launched by
  `lotan watcher runner`) implements the runner side. It registers with mode
  `watcher-runner` and `WatchRunnerCapabilities`, reads its `RoleWorker` token
  file on each RPC for live rotation, and holds the `Connect` stream with
  heartbeats and capped exponential-backoff reconnects. It resolves
  `secret_ref` locally through `watcher.DefaultSecretResolver`, runs dispatched
  jobs bounded by `max_concurrent` and job deadlines, cancels active jobs on
  `AbortWatchJob`, and scrubs and bounds every `WatchJobResult` before sending.
  `ConnectResponse.dispatch_watch_job`
  carries a `WatchJob`: a probe, query, silence check or remediation step for
  one repository and incident. Its `spec_json` (`lotan.watcher.job/v1`,
  `watcher.JobSpec`) holds allowlisted params and
  `secret_ref` names and no raw secret, and its optional ephemeral
  `vault_token` is never persisted or logged. `abort_watch_job`
  (`AbortWatchJob`) stops a stale or revoked job. The runner answers on
  `ConnectRequest` with `watch_job_ack` (`WatchJobAck`, accept or refuse),
  `watch_job_result` (`WatchJobResult`: status, severity, scrubbed summary
  and evidence) and `watch_runner_capacity` (`WatchRunnerCapacity`: free
  slots, held job ids, capabilities and hold reason). Each frame names a job
  by `job_id` and `attempt`.
- **Sandboxed pane to host.** A sandboxed pane has no route to the hub, so
  `internal/worker/vault_probe.go` defines a file IPC in the pane's run
  directory: the pane's `RequestVaultProbe` writes a
  `vault-probe-req-<id>.json` file (schema
  `lotan.worker.vault-probe-req/v1`) and polls for the matching
  `vault-probe-resp-<id>.json`. `internal/hubclient` (`workerLoop`) scans
  `HubWorker.HeldLeaseDirs()` on a 100 ms ticker and claims requests with
  `ClaimVaultProbeRequestsN` (rename to `.inflight`). It refuses a mismatched
  `lease_id`, stamps the held lease's fencing token, relays over `Connect` for
  up to 15 seconds, and answers with `WriteVaultProbeResponse`.
  `scheduler.RemoveRunVaultFiles` calls `RemoveVaultProbeFiles` so no probe
  file reaches the run archive. `lotan vault probe`
  (`internal/cli/vault_cmd.go`) calls `RequestVaultProbe` with
  `$LOTAN_HUB_LEASE` and the run directory. It refuses every other `vault`
  subcommand because seeding stays supervisor- and server-only.
- **Scheduler to ACP worker.** A `lotan worker` whose harness is `agy`
  (`--harness agy`, or `agy` first in `[worker] harnesses`) drives the
  `agy acp` subprocess over ACP rather than exec'ing it on the pane's
  terminal. The wrapper still builds the environment, sandbox and limits
  prefix, and `internal/worker/acp_pane.go` passes the result to
  `RunACPWithRetry` (`internal/worker/acp_runner.go`, `retry.go`). Its
  session factory (`internal/cli/worker_acp.go`) adapts `*agyacp.Client`
  directly (`internal/agyacp`) with `ProcessGroup: true` and passes the
  wrapper's environment unchanged. On `session/new`, it registers the
  `lotan-subagent` stdio MCP server (`<lotan> subagent mcp`) in `mcpServers`
  and appends delegation instructions in `systemPrompt.append`.
  `lotan worker --oneshot --harness agy`
  runs one ACP session with no run journal, run directory, sandbox or limits.
  On an agy fleet the `main-sync` pane launches through it
  (`internal/scheduler/mainsync.go`). An ACP worker shows a stream in its
  pane, not the agent's input line, so the scheduler does not type into it.
  While the run directory holds a `worker-acp.json` marker (schema `lotan.worker.acp/v1`)
  for the run's spawn token and a live pid, `deliverPaneMessage`
  (`internal/scheduler/deliver.go`) writes each scheduler message, the stale
  brief, the sync and rebase notices, review-loop feedback and the usage
  handoff request, as an atomic 0600 `steer-<id>.json` (schema
  `lotan.worker.steer/v1`, `kind` `brief`, `refresh`, `review` or
  `handoff`). The worker polls the run directory, claims each file by rename
  to `.acked` (`ClaimSteerFilesN`, at most 32 per pass) and steers its text
  into the session. For every other run, the scheduler types through
  `Mux.WriteChars`. The worker also keeps `worker-heartbeat.json` (schema
  `lotan.worker.heartbeat/v1`) current. Operators inspect and steer the run
  directory with `lotan attach --run <run-id>`
  (`internal/cli/worker_attach_cmd.go`), which streams `worker-stream.jsonl`
  and writes `kind` `operator` `steer-*.json` files. `lotan brief --run
  <run-id>` (`internal/cli/lifecycle_cmd.go`) writes `steer-*.json` when
  `worker-acp.json` names a live ACP worker. The conductor's
  `hubclient.Actions.PaneDigest` (`internal/hubclient/actions.go`) hashes that
  heartbeat's `state_digest` for a live run holding a pane when the spawn
  token matches, skipping `ScreenReader`. Otherwise it hashes the multiplexer
  screen. A lost run, or one holding no pane, has an empty digest. The
  scheduler also reads a spawn-matching `worker-heartbeat.json` for off-screen
  activity (`internal/scheduler/paneactivity.go`), stall confirmation
  (`internal/scheduler/stalls.go`), and provider rate-limit holds
  (`internal/scheduler/providerhold.go`). For those runs it skips
  `Mux.DumpScreen` and `budget.ClassifyScreen`, falling back to screen
  sampling only without a matching heartbeat.
- **Fleet version target.** `RegisterResponse`, the `Connect` stream and the
  `SupervisorConnect` stream can carry a `FleetTarget`: a release version
  only, plus direction (up or rollback), a per-host-group generation, an
  allowlisted list of per-repo host settings (key, value, repo and minimum
  client version), and an early-group flag. The host
  downloads and verifies the release itself. Only a host with
  `[update] follow = "hub"` acts on it, and config validation refuses that
  key together with `auto_update = true`, so each host has one update
  source. `internal/hubserver/fleet_target.go` keeps one in-memory target
  per host group (`Options.FleetGroup`, else `DefaultFleetGroup`).
  `SetFleetTarget` refuses a target that does not raise the group's
  generation and pushes a new one, without blocking, to the group's open
  `Connect` and `SupervisorConnect` streams. A host that misses the push gets
  the target at its next `Register` or stream attach. The target is not
  persisted: the release controller sets it again on start from its stored
  run. Only the release controller sets a target, so a hub with no
  repository under release control never sets one. `internal/hubclient` receives the target
  from `Register` and `Connect`, and `internal/supervisorrun` receives it from
  `SupervisorConnect`; `internal/cli` offers it to `update.Follower`
  (`internal/update/hub_follow.go`).
- **Browser to hub.** HTTP JSON, a server-sent event stream, and a WebSocket
  for terminal attach. The hub relays each browser action over the client's
  `Connect` stream. It stamps a relayed `AnswerQuestion` (the answer to a
  worker's `lotan ask` question) with the authenticated caller's `actor` and
  `role`, overwriting any sent in the body, and writes a `question.answer`
  audit row for every caller. The client journals those fields as the
  `answered_by` and `role` keys of `input.answered`. The unauthenticated `GET /api/v1/auth/methods`
  (`AuthMethods` in `proto/lotan/hub/v1/http.proto`) tells a signed-out
  client the server version, the sign-in methods (`token`, `oidc`, or
  `none`) and capabilities. With `--oidc-config` the hub also serves
  `GET /api/v1/auth/oidc/login` and `GET /api/v1/auth/oidc/callback`
  (`internal/hubserver/oidc.go`), and the admin session routes
  `GET /api/v1/sessions` and `POST /api/v1/sessions/revoke`
  (`HubSessionList`, `RevokeSessionsRequest`); without it none of the four
  is registered. An event stream or attached terminal opened by an OIDC
  session stays bound to that session (`internal/hubserver/session_watch.go`):
  it ends once the session is revoked or reaches its idle or absolute
  deadline. An open stream does not slide the idle deadline. Streams opened
  with a bearer token, the admin-token cookie, or `--insecure-no-auth` are
  not bound.
- **Supervisor to hub.** A supervisor holds a gRPC `SupervisorConnect`
  stream and calls the HTTP supervisor action API
  (`internal/hubserver/supervisor_actions.go`). That API covers repository
  and client discovery, bead list and show (read straight from Dolt), bead
  create (optionally targeted by `host:` and worker-tag labels, drained, and
  deduplicated by a `dedup:<key>` label), bead update, close, and unblock (the
  governed unpark of a parked bead), pull-request list, merge, closeout,
  update-branch, and ready (`POST /api/v1/repos/{repoId}/prs/{number}/ready`,
  action `pr.ready`, called by `lotan supervisor pr ready`), release-train
  read (which also reports `renovateRolloutHold` and
  `renovateRolloutHoldReason` for the local CLI Renovate flow), open, and holds, release-owner read,
  take, and return (`GET`/`PUT`/`DELETE /api/v1/repos/{repoId}/release-owner`),
  release-pipeline plans, RC qualifications, and ringed promotions
  (`/api/v1/repos/{repoId}/release-{plans,qualifications,promotions}*` in
  `internal/hubserver/release_pipeline.go`, refreshed by
  `ChangeReleasePipeline` `release-pipeline` SSE events), tracked Release
  Please PR list (`GET /api/v1/release-prs`, refreshed by `ChangeReleasePRs`
  `release-prs` SSE events), deploy (merging repository-level
  `Options.RepoPreflightVault` and request `preflightVault` checks), the
  repository's blanket deploy
  authorization read (`GET /api/v1/repos/{repoId}/deploy-auth`, refreshed
  by `deploy-auth` SSE events), Vault diagnostics and mechanical seeding
  (`GET /api/v1/repos/{repoId}/vault/status`, `POST .../vault/probe`, and
  `POST .../vault/seed` in `internal/hubserver/vault_api.go`, wired by
  `internal/hubcmd` when `[vault]` is configured and called by
  `lotan supervisor vault status|probe|seed`; without `[vault]` they answer
  `503 unavailable`), incident list and show, resolve and suppress, watcher
  check list and run-check, and the connected watcher runners
  (`/api/v1/repos/{repoId}/incidents*`, `.../watcher/*` and
  `GET /api/v1/watcher/runners` in `internal/hubserver/incidents.go`,
  refreshed by `ChangeIncidents` `incidents` SSE events), approvals list and
  decide (approving a
  `renovate-merge` or `release-pr-merge` card makes the hub merge that PR
  itself; deciding `release-plan-approve` or `release-promote` advances or
  cancels the linked release plan; a decided `incident-remediate` card is
  queued to the incident engine through `Host.QueueApprovalDecided`), a plan's release control document
  (`POST /api/v1/repos/{repoId}/release-plans/{planId}/control` in
  `internal/hubserver/release_attach.go`), an admin's unfreeze of a frozen plan
  (`POST /api/v1/repos/{repoId}/release-plans/{planId}/unfreeze` in
  `internal/hubserver/release_runs.go`), release runs (list and show, combined-change
  review verdicts, soak extend or fail, resume, rerun-failed-jobs, cancel, unfreeze,
  and step confirm under
  `/api/v1/repos/{repoId}/release-runs*` in
  `internal/hubserver/release_runs.go`, refreshed by `ChangeReleaseRuns`
  `release-runs` SSE events), the audit log, lease abort, defect and soak
  reads, defect retros,
  runtime rollback (`internal/hubserver/defects.go`), and
  relays to a client: `ResetBranch`, `ClearExhausted`, `DrainAdd`,
  `KillPane`, and the read-only run telemetry `pane-tail` and `events`. The
  hub pushes a `SupervisorWake` down each stream whose token scope allows the
  wake's repository, and it does not wait for a reply. Besides flow wakes, a
  worker's state push that adds an unanswered `lotan ask` question makes the
  hub push a `question`/`worker-question` wake
  (`Service.SendSupervisorWakeForRepo`, carrying `admin_only` from
  `QuestionView`) only to supervisors whose token
  covers that client's repository. A hub-dispatched non-acceptance lease that
  parks awaiting an owner decision (`supervisorflows.ParkAwaitsOwner`) queues
  an immediate `unblock`/`parked-needs-human` wake
  (`supervisorflows.ParkedNeedsHumanWake`) sharing `UnblockFlow`'s dedup key.
  Taking or returning release ownership pushes
  `release-owner`/`release-owner-changed` to permitted supervisors. Freezing
  another owner's release plan pushes `release-owner`/`release-plan-frozen`.
- **Supervisor escalations.** The supervisor runtime (`internal/supervisorrun`)
  owns its escalations and pushes them, with those closed in the last 24 hours
  (`recently_closed`), in its `SupervisorRuntimeState` over
  `SupervisorConnect`. Each `SupervisorEscalation`
  (`proto/lotan/hub/v1/hub.proto`) carries a severity (`sev1`, `sev2`,
  `sev3`) that `supervisorflows.Classify` derives from the wake's facts, never
  from the flow name alone, plus what is at risk, a `subject` that merges
  escalations about the same thing, a `cause` whose disappearance closes
  it (a record with the same `alert:` cause merges too, so one alert is one
  card; a merge never lowers its severity), and the `merged_keys` of later
  wakes merged into it, so the hub's level pruning keeps it open while any of
  its keys is still reported or one of them belongs to another flow.
  `supervisorflows.Subject` gives worker questions (`<repo>|question|<target>`)
  and other owner-only decisions (`<repo>|owner-decision|<kind>|<id>`) their
  own subjects so they never merge into other bead escalations. The hub
  (`internal/hubserver/registry_escalations.go`) stamps
  `checked_at` and `needs_you` on every state it stores or serves. An
  unanswered `needs_decision` escalation whose cause the hub has checked counts
  as needs-you when it is `sev1` (severity stays for alerts) or an owner-only
  decision (`supervisorflows.IsOwnerDecisionKind`: worker questions,
  `parked-needs-human`, `blocker-held`, or `owner-decision` action) regardless
  of severity; owner-only decisions also skip the runner's triage wait. The
  rest, plus the recently closed, is the digest.
  `SupervisorInfo` (`proto/lotan/hub/v1/http.proto`) carries both counts, and
  the dashboard shows needs-you apart from the digest. `SupervisorRuntimeState`
  also carries `degraded` and `degraded_reason` (`proto/lotan/hub/v1/hub.proto`).
  When a live managed supervisor sets `degraded`, `internal/hubserver`
  (`Registry`) reports `SUPERVISOR_STATUS_DEGRADED` and `degraded_reason` on
  `SupervisorInfo` in `GET /api/v1/supervisors`. The operator answers,
  resolves, parks and unparks an escalation through
  `POST /api/v1/supervisors/{supervisorId}/escalations/{escalationId}/{answer,resolve,park,unpark}`,
  which the hub relays as a `SupervisorCommand`. The hub stamps the
  relayed `SupervisorEscalationAnswer` (`proto/lotan/hub/v1/hub.proto`) with
  the authenticated caller's `actor` and `role`, overwriting any sent in the
  body. `Dispatcher.AnswerEscalation` (`internal/supervisorrun/attach_server.go`)
  refuses (`ErrEscalationRefused`) an answer to an escalation tied to a
  tracked admin-only worker question. Otherwise it passes an admin's (or a
  role-less older hub's) answer to the supervisor LLM as operator input; any
  other role's answer arrives quoted, naming the actor and role, and marked as
  information that authorizes no privileged action.
  An answer marks the
  escalation `answered` and is remembered by subject
  (`internal/supervisorrun/answers.go`). The record, the memory, and
  `SupervisorEscalation` (`proto/lotan/hub/v1/hub.proto`) carry `answered_by`,
  `answer_role`, and `answer_information_only` (true for any role but admin).
  That attribution survives a reopen and an unattributed re-answer. Parking
  accepts `SupervisorEscalationParkRequest` (`proto/lotan/hub/v1/http.proto`)
  with optional `expires_at` and `acknowledge` fields.
  `handleSupervisorEscalationPark` (`internal/hubserver/api.go`) validates
  `expires_at` as a future RFC 3339 timestamp and rejects invalid or past
  values with `400`. When `acknowledge` is true, the hub stamps `operator_ack`
  on `SupervisorEscalationPark` (`proto/lotan/hub/v1/hub.proto`) from the
  authenticated human principal, never from the body. `SupervisorEscalation`
  (`proto/lotan/hub/v1/hub.proto`) reports `parked_until` and `parked_ack_by`
  for parked escalations. A later wake on that subject stays
  quiet unless `supervisorflows.Worse` says it got worse, which reopens it
  with `what_changed`; a parked escalation that gets worse reopens the same
  way. Getting worse never makes an escalation better in another way: it
  keeps the higher severity, the union of what is at risk, and blocking once
  either state blocked, including a state restored from answer memory.
- **Alert source to hub.** Grafana Unified Alerting and Alertmanager push
  JSON to `POST /api/v1/alerts/webhook/{source}`
  (`internal/hubserver/alerts_webhook.go`). The hub registers that route only
  when `Options.AlertWebhooks` supplies an `AlertWebhookHandler`. It caps the
  body at 1 MiB and a delivery at 200 alerts, normalizes each alert to a
  `supervisorflows.AlertsFeedMessage`, and passes the batch to the handler's
  `Ingest`. `internal/hubcmd` supplies that handler only when the `alerts` flow
  is enabled and `[alerts.webhooks.*]` declares a webhook. Its `Ingest` feeds
  the hosted `alerts` flow through `hubsupervisor.Host.IngestAlertWebhook`.
  That method records each routed alert in `hub_incidents` first when the
  incident engine (`Options.Incidents`, a `WatcherCoordinator`) is hosted,
  under fingerprint `alert:<source>|<key>`. It then fans the alert out to
  every `IncidentSubscriber` that claims its repository. Claimed alerts skip
  `AlertsFlow`, so one alert never gets two beads; unclaimed alerts go
  through `AlertsFlow.IngestMessages` as before. A firing alert correlated
  under an open root incident reaches neither path. When the hub hosts the
  `defects` flow, its subscriber claims every repository, so `DefectsFlow`
  owns every alert's bead and adopts an open `alert-fp:<key>` bead instead
  of filing a duplicate.
- **Defect source to hub.** Error trackers, probes, and other defect sources
  push JSON to `POST /api/v1/defects/ingest/{source}`
  (`internal/hubserver/defects.go`). The hub registers that route only when
  `Options.DefectWebhooks` is set, which `internal/hubcmd` does when
  `[flows.defects]` is enabled and `[defects.webhooks.*]` declares a source.
  The source's configured mapper normalizes the body through
  `internal/defects`. `hubsupervisor.Host.IngestDefectEvents` records the
  events in the source's `target_repo`.
- **Operator CI job to hub.** A release run's operator step dispatches a
  `workflow_dispatch` run with a one-time nonce. That job calls
  `POST /api/v1/release-steps/{stepId}/claim` with the nonce, then
  `POST /api/v1/release-steps/{stepId}/result` to report a Terraform plan's
  counts and addresses (`planned`) or its outcome (`succeeded`, `failed`)
  (`internal/hubserver/release_claims.go`). Both calls carry a GitHub Actions
  OIDC token for audience `lotan-hub`. A claim moves the step from
  `dispatched` to `running` and stores the token's `run_id` as the step's
  `external_ref`, and the hub tells the controller through
  `ReleaseRunController.StepReported`.
- **CI to hub (DevOps telemetry).** In CI, `lotan devops record`
  (`internal/cli/devops_cmd.go`) parses JUnit XML, `go test -json`, or generic
  JSON into one `lotan.devops.report/v1` document. With `--push` it sends that
  document with a Bearer ingest token to
  `POST /api/v1/repos/{repoId}/devops/ingest` (`internal/hubserver/devops.go`).
  The target comes from `--ingest-url`, `[supervisor.devops] ingest_url`, or
  `--hub-repo` against the `[server]` hub. The URL must be `https`, or `http`
  on loopback, with no user info.
  The hub caps the body at `devops.MaxIngestBytes` (4 MiB), parses it with
  `devops.ParseGenericJSON`, and hands it to the `DevOpsIngester` that
  `Options.DevOps` supplies. `internal/hubcmd` supplies one when
  `--supervisor-config` enables `[flows.devops]` or declares a
  `[devops.ingest."owner/repo"]` secret, and otherwise the route answers
  `503`. Its `IngestDevOpsReport` calls `hubsupervisor.Host.IngestDevOpsReport`,
  which rejects a report completed more than `devops.MaxClockSkew` ahead of
  its clock, stores the report and, with the flow enabled, records the newly
  stored run and suite metrics and runs the `devops` flow once for that
  repository without a forge poll. Once the report is stored, an evaluation
  failure is logged, not returned, so the ingest still answers `200`. Admin
  and supervisor tokens whose repository scope covers the repository read the
  stored series through
  `GET /api/v1/repos/{repoId}/devops/{summary,series,regressions}`, which read
  `Options.Store` directly. A stored report publishes a `devops` change
  (`ChangeDevOps`) on the server-sent event stream. `lotan devops status`,
  `report`, and `check` read either those routes (`--hub-repo`) or the local
  store.
- **Forge to local supervisor (DevOps telemetry).** With `[server] enabled =
  false`, the standalone `devops` flow polls GitHub Actions workflow runs and
  jobs through `internal/forge` and writes them to the local `devops.sqlite`.
- **Hosted DevOps flow.** With `[flows.devops]` enabled, the `devops` flow
  runs every `[devops] poll_interval` for each hub repository whose committed
  `[devops]` SLO table is enabled. `hubsupervisor.MirrorDevOpsSLOResolver`
  reads that table from the bare mirror with `git cat-file` and `git show`
  of `origin/<default>:.agents/lifecycle.toml`. It refuses a blob over
  `MaxLifecycleTOMLBytes` (64 KiB), checks nothing out, and runs nothing from
  the repository. It then layers the `[repos."owner/repo".devops]` override
  over the table. `HubForgeDevOpsSource` polls completed GitHub Actions runs
  through `internal/hubforge` with ETags, reads jobs only for newly seen runs,
  and makes at most `max_api_calls_per_tick` calls per repository. It is
  wired only when `github_poll` is on. `HubFactoryVelocitySource` reads
  factory velocity from `hub_leases` and `hub_drains`. `DoltDevOpsBeads`
  counts open `devops-velocity` beads in Dolt and never creates one.
  `HubDevOpsStateStore` keeps the flow's state in `hub_flow_state`. Each run
  publishes a `devops` SSE change for every repository it evaluated.
- **Security scanner to hub.** A scanner or CI job pushes a report to
  `POST /api/v1/security/ingest/{source}` (`internal/hubserver/security.go`).
  The route is always registered. It parses the body with `internal/security`
  (`generic`, `govulncheck`, `trivy`, `gitleaks` or `sarif`, defaulting to the
  source's configured format) and resolves the repository from `hub_repo_id`
  or the findings. With `Options.SecurityWebhooks`, which `internal/hubcmd`
  supplies only when `[security.ingest.webhooks.*]` declares a webhook (which
  `--supervisor-config` refuses unless `[flows.security] enabled = true`),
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
  (`internal/supervisorrun`). `agy`, the default, runs `agy acp` over
  `internal/agyacp` (`AgyACPDriver`) and speaks ACP (JSON-RPC 2.0). Its
  `session/new` call appends a system prompt that
  names the `lotan-supervisor.md` skill file to follow and passes the
  `[supervisor.runtime] mcp_servers` list as `mcpServers`, so the harness
  reaches those MCP servers directly. `pi` is opt-in and runs
  `pi --mode rpc`.
- **Worker to in-pane subagent broker.** `lotan subagent mcp`
  (`internal/cli/subagent_cmd.go`) serves a stdio JSON-RPC 2.0 MCP server
  (`subagent.ServeMCP`) exposing one tool, `lotan_run_subagent`.
  `internal/worker/acp_pane.go` registers it as `lotan-subagent` on every `agy`
  ACP worker's `session/new`. `lotan subagent run` calls `subagent.Run`
  directly and prints plain output or
  a `lotan.subagent.run/v1` JSON document. The broker spawns
  `agy --no-server --output-format json` (prompt on stdin) or
  `pi -p --no-session` (prompt after `--`) in an isolated process group. It
  kills the process group after exit or timeout (`DefaultTimeout`, 10 minutes,
  or `$LOTAN_SPAWN_BUDGET_SECONDS`). `lotan worker` exports
  `LOTAN_SUBAGENT_CONFIG` with host-resolved `[antigravity] claude_review_order`
  and `[usage] stale_after_seconds` as JSON. `lotan subagent` prefers it when
  `LOTAN_RUN` is set, `LOTAN_REPO` matches the repository, and neither
  `--config` nor `LOTAN_CONFIG` is set.

### Trust boundaries

- **Hub credentials.** `internal/hubserver` authenticates gRPC and HTTP
  callers with a bearer token from a private token file or with per-worker
  tokens. `internal/hubstore` stores token hashes only, each with a `worker`,
  `admin`, or `supervisor` role. It likewise stores only the SHA-256 hash of a
  browser session secret (`NewSessionSecret`); the `viewer` and `operator`
  roles are valid for sessions only, never for a bearer token. A person
  signed in through OIDC acts as `oidc:<username>` and audit rows carry their
  provider subject; `IsReservedActorName` refuses any token name with the
  `oidc:` prefix. Built-in credentials, hub-initiated actors,
  and unauthenticated calls use reserved actor names (`admin-token-file`,
  `dashboard`, `insecure-no-auth`, `unauthenticated`, `lotan-server`,
  `hubsupervisor`, `hubcloseout`, `lotan-server:reconcile`). `MintToken` and
  `LoadAuthConfig` refuse those names for tokens. `IsReservedActorName` matches
  them after NFKC normalization (`golang.org/x/text/unicode/norm`), removal of
  invisible and whitespace runes, and case folding, so look-alikes match too.
  Both also refuse token names containing control, format, default-ignorable or
  variation-selector runes, or U+2800. `internal/hubserver` records
  audit rows without a `Principal` as `unauthenticated` with an empty role.
  Hub-initiated writes attach a reserved hub actor through `WithHubActor` (or
  `hubstore.DefaultHubActor`), so audit rows are never empty or
  `unauthenticated`.
  The optional `X-Lotan-Actor` header adds a
  validated `declaredActor` hint to `hub_action_audit` detail and never grants
  authorization. The `lotan` CLI never truncates the supervisor id in that
  header. It warns once per process when `hubserver.ValidDeclaredActor` rejects
  the id, so the hub drops the hint. `SupervisorInfo.credential_role` (`proto/lotan/hub/v1/http.proto`)
  exposes each connected supervisor's authenticated role. For Vault it stores
  token accessors, never
  token values. Each minted lease token travels inside `DispatchLease` or a
  `LeaseRenewed.vault_token` refresh, and the hub never logs or persists it. The
  worker's `internal/scheduler` stages it as a mode-0600 `vault-token-*` file,
  unique per lease, in the run's state directory. On refresh, `HubWorker` writes
  the new token to a mode-0600 `O_EXCL` temp file and atomically renames it over
  the same regular `vault-token-*` file. `run.claimed` records only the
  non-secret file basename (`vault_token_file`) and initial expiry
  (`vault_token_expires_at`), which lets `HubWorker` recover the staged path
  across conductor restarts. `internal/scheduler` passes only that path to
  `internal/worker`. `internal/worker` exports `VAULT_TOKEN_FILE`,
  `VAULT_ADDR`, and `VAULT_NAMESPACE` to the leased agent alone and drops any
  inherited `VAULT_TOKEN`. The token never enters argv, the journal, a report,
  or the run directory's archive. `internal/worker` removes the file when the
  agent exits. `internal/scheduler` removes it when the lease ends or aborts or
  the start fails. A Vault probe request file from the pane carries no
  fencing token. `internal/hubclient` refuses any request whose `lease_id`
  differs from the held lease and stamps `VaultProbeRequest.fencing_token` from
  `HubWorker.HeldLeaseDirs()` (`worker.HeldLeaseDir`), never from the sandbox.
  Workers use only gRPC
  `Register` and `Connect`, plus one HTTP read: `GET
  /api/v1/repos/{repoId}/deploy-auth` for a repository in the token's scope.
  Any other HTTP route, or an unknown or out-of-scope repository, gets
  `403`. Supervisors
  use only gRPC `SupervisorConnect` and an allowlist of HTTP routes, limited
  to the token's repositories (`supervisorAdmitted` in
  `internal/hubserver/auth.go`). The repository, client, lease, approval,
  audit, and supervisor list reads return only rows the token covers. A
  `hub_repo_id` outside the token's scope gets `403`. An admin token minted with named repositories is held to them too.
  `requireAuth` sends it through `scopedAdminAdmitted` (`internal/hubserver/auth.go`),
  which classifies every `/api/v1/` route and refuses a route without a rule.
  Repository, client, lease, and supervisor routes need the target in the
  token's scope. Token administration needs an all-repository admin token.
  List, audit, and event reads return only in-scope rows; rows without a
  repository reach all-repository tokens only. A refusal for a foreign target
  matches the refusal for an unknown one. A supervisor's credential scope is
  the union of the repositories of every token that connected or heartbeated
  as it (`Registry.SupervisorScope`); an all-repository heartbeat on an
  existing record does not widen a non-empty scope. A scoped token reaches,
  replaces, or removes that supervisor only when it covers the scope and any
  open stream's token. gRPC `Register`, `Connect`, `PaneDigest`, and
  `SupervisorConnect` apply the same repository and coverage checks
  (`authorizeClient`).
  All-repository admin tokens keep full access. See
  [Scoped admin tokens](docs/scheduler-web.md#scoped-admin-tokens).
  Token administration, client forget, approval decisions,
  release-train open and holds, release-owner take and return, release-plan
  promotion (`POST /api/v1/repos/{repoId}/release-plans/{planId}/promote`),
  release-qualification waivers
  (`POST /api/v1/repos/{repoId}/release-qualifications/{qualId}/waive`), release
  run cancel, unfreeze and step confirm, release-plan unfreeze, defect
  resume, epic acceptance waivers, manual security rotation
  (`POST /api/v1/repos/{repoId}/security/rotate`), manual incident
  remediation (`POST /api/v1/repos/{repoId}/incidents/{incidentId}/remediate`,
  whose call is the approval, so no card opens), and blanket deploy grant and
  revocation (`PUT` and `DELETE` on `deploy-auth`, each audited in
  `hub_action_audit`) are human-only (admin); a supervisor or worker token gets
  `403`, audited as `denied` (`AuditDenied`). A repo-scoped supervisor token
  may call `POST /api/v1/repos/{repoId}/release-runs/{runId}/rerun-failed-jobs`
  and `POST /api/v1/repos/{repoId}/release-runs/{runId}/resume` (the latter
  only with `retry=false`, a non-empty reason, and a green failed `main_ci` or
  `qualification` gate before any rollout, rollback or operator step); worker
  tokens get `403` audited as denied. Each
  supervisor action re-checks the repository scope in its handler, and a
  supervisor may reset a branch only `MaxBranchResets` times (default 1)
  before an admin must override. Rolling 24-hour budgets in
  `hub_supervisor_budgets`, set by `[supervisor.budgets]` in
  `--supervisor-config`, cap fix-bead creation per fixed bead, clear-exhausted
  and kill-pane per run, and lease abort per bead, per hub repository or
  `client:<id>` scope. The governed HTTP routes and the hosted `unblock`
  flow's `HubActionRelay` (`internal/hubsupervisor`) share those budgets, and
  only an admin's `override` passes a spent cap. Audit targets and reasons
  pass through `internal/security` line scrubbing, and audit details are
  scrubbed string by string (keys included) so the stored row stays valid
  JSON. Bead reads, run telemetry, and question wakes pass through
  `redact.Secrets` (`internal/redact`) before they are stored or returned.
  The
  `--insecure-no-auth` flag disables authentication, and the hub serves no TLS.
  Run it on a trusted network.
- **OIDC relying-party config.** `--oidc-config` (or
  `LOTAN_SERVER_OIDC_CONFIG`) names the operator's own TOML file: issuer,
  client ID, an absolute `client_secret_file`, public URLs, scopes, the
  group-to-role map (`viewer`, `operator`, `admin`), admin subjects,
  second-factor rules and session lifetimes. `internal/hubcmd` refuses it
  together with `--insecure-no-auth`. `internal/oidcrp` reads the client
  secret only to check it and for the code exchange, and no error carries a
  secret, code or token. Its `Client` runs the authorization code flow with
  PKCE and a single-use state and nonce bound to the browser, and verifies the
  ID token's signature, issuer, audience, expiry and nonce before it maps the
  identity to a role. The hub holds nothing for a sign-in that has not
  finished: `Client.Begin` seals its start time, nonce, PKCE verifier,
  callback URL and return address with AES-256-GCM into `Start.Binding`,
  which the hub sets as the HttpOnly `lotan_oidc` cookie (`__Host-lotan_oidc`
  on HTTPS), and `Client.Finish` opens it. Each sign-in's key is derived by
  HKDF from its state and a random per-process key that lives only in memory
  and is never logged, so the browser carries the pending sign-in but can
  neither read nor forge it, and a binding opens only with its own state. The
  hub keeps only a set of spent states, to which a state is added once the
  provider's ID token and nonce verify; see
  [the decision](./.agents/docs/decisions/oidc-sign-in-state.md). A verified
  callback creates a `hub_sessions` row bound
  to the public URL's host and sets a random secret as the session cookie
  (`__Host-lotan_session` on an HTTPS public URL, `lotan_session` on plain
  HTTP, `SameSite=Lax` so the provider redirect carries it). The admin token
  stays a full-rights fallback. `lotan-server session list|revoke`
  (`internal/hubcmd/session_cmd.go`) and the session API revoke one session
  or every session of a subject; the next request is `401`, and the
  session's open streams end.
- **Human role tiers.** `requireAuth` holds an OIDC session to the route
  table in `internal/hubserver/tiers.go`, keyed by the matched `ServeMux`
  pattern and default deny: a `viewer` reaches `viewerRoutes` (hub state
  reads and streams, including the repository security reads), an
  `operator` adds `operatorRoutes` (answering
  questions and approval cards, answering, resolving, parking and unparking
  supervisor escalations, drain, unblock, abort, clear, and the on-demand
  security audit), and any unlisted
  route is admin-only (`403 forbidden-role`, audited), as are the release
  control actions (release contents, reviews, soak, cancel, run and plan unfreeze,
  release owner). The security ingest
  route is deliberately unlisted: it is a machine route for scanner
  webhooks, never a person's. `stepUpRoutes`
  (token administration, terminal start and attach, deploy and deploy
  grant, rollback, manual security rotation, manual incident remediation,
  Vault mechanical seeding, merge,
  promotion,
  release-train open, waivers,
  supervisor-held approvals, supervisor messages and control, release-owner
  take and return, bead create, update and close, release-run resume,
  failed-jobs rerun, operator-step confirm and release-plan unfreeze), an
  admin's
  question or escalation answer, and
  approving any approval card whose kind is not in the (empty)
  `operatorApprovableKinds` allowlist (`dangerousApprovalAdmitted`, admin
  only: deploy, release train, Renovate and release-PR merges, `pr-ready`,
  release-plan approval and promotion, release-contents approval,
  `security-cve-merge`, `security-rotate`, and `incident-remediate`, which
  stays admin-only whatever the allowlist holds, among them) need a
  provider sign-in within
  `session.reauth_window` (default 15
  minutes). A session whose ID token carried no `auth_time` never counts as
  recent, and a re-authentication asks the provider for `prompt=login` and
  `max_age=0`; otherwise `403 step-up-required` points at
  `/api/v1/auth/oidc/login?reauth=1`. Admin tokens are never asked to step
  up. Only an admin's answer approves a deploy. `internal/hubclient` enforces
  three answer tiers (`internal/events/vocabulary.go`): `admin` (or empty)
  answers any question; `supervisor` (`RoleSupervisor`) answers routine
  questions without a tracker read and is refused on admin-only questions
  (`lotan ask --admin-only`, used by `lotan-deploy`'s "Approve this deploy?"
  gate and by `lotan skill eval run` over an epic's eval budget); `operator` and other roles are refused on
  admin-only questions and on any question from a run working a `deploy` bead.
  The hub (`internal/hubserver/api.go`) refuses relaying a non-admin answer to
  a client older than `0.27.2` (`409`, audited `denied`). Inside the
  supervisor runtime, `lotan answer` (`internal/cli/question_cmd.go`) stamps
  `role=supervisor` and refuses admin-only questions, and `lotan supervisor
  answer` (`internal/cli/supervisor_decide_cmd.go`) refuses admin-only
  questions before calling the hub. The worker's `FindAnswer` skips a
  non-admin answer to an admin-only question, and the deploy pane's
  `askApproved` (`internal/cli/supervisor_deploy_adapter.go`) counts only a
  `yes` whose role is admin or empty (a local answer or an older hub).
  `auditHumanChange` writes an `api.request` row for every
  state-changing OIDC request whose handler audited nothing itself.
  An audit row's repository and target carry only values the server
  resolved against its own records or configuration, or caller text passed
  through `security.SafeIdentifier`, which fails closed to the redaction
  placeholder. `auditRequestTarget` (`internal/hubserver/audit.go`) keeps
  an `api.request` path's literal route words and scrubs every caller
  segment; a path that matches no route keeps only registered route words.
- **Browser session and origins.** The dashboard signs in either with the
  admin token, for an `HttpOnly`, `SameSite=Strict` `lotan_session` cookie
  derived from it (audited as a sign-in), or through OIDC as above. Because a browser attaches that cookie on another page's behalf,
  `checkCookieOrigin` (`internal/hubserver/origin.go`) refuses with
  `403 forbidden-origin` any cookie-authenticated state-changing request (any
  method but `GET`, `HEAD`, `OPTIONS`, `TRACE`) whose `Origin` is neither the
  request host nor an exact scheme, host and port entry of
  `--allowed-origins`. The check runs before any handler or audit row, in
  `requireAuth`, `authenticateWebhookRoute` (alert and defect ingest routes)
  and the session `DELETE`. Bearer requests and `--insecure-no-auth` skip it.
  `--allowed-origins` is the one list of cross-origin callers: `corsHandler`
  gives listed origins credentialed CORS on `/api/` (the event stream
  included) and answers their preflight before authentication, refusing any
  other preflight; terminal attach and its WebSocket accept only the same
  origins. `ValidateAllowedOrigins` stops startup on an entry that is not
  `http(s)://host[:port]`.
- **GitHub Actions OIDC tier (release operator steps).** `POST
  /api/v1/release-steps/{stepId}/claim` and `/result` accept only a GitHub
  Actions OIDC token (`RoleOIDC`), checked first in `requireAuth`. Hub tokens,
  session cookies and `--insecure-no-auth` never admit them, and no other
  route accepts an OIDC token. `GitHubOIDC` verifies an RS256 signature
  against keys that `JWKSKeySet` fetches from GitHub's JWKS URL and caches,
  refetching an unknown key id at most once a minute. It then checks the
  GitHub issuer, the `lotan-hub` audience, and `exp` and `nbf` with one
  minute of leeway. The step handlers add more checks. The token must be a
  `workflow_dispatch` run of the operator target's repository, workflow and
  ref as configured in the server's own config
  (`Options.ReleaseOperatorTargets`), never in the plan or the repository.
  A claim must present the step's one-time nonce; the hub stores only its
  SHA-256 (`NewReleaseStepNonce`, `ReleaseNonceHash`) and compares in constant
  time. A result must come from the workflow run that claimed the step. The
  audit trail records every refusal as `denied` and never names the token.
- **Push webhook credentials.** A per-source webhook Bearer secret
  (`RoleWebhook`) is checked in constant time by `WebhookRegistry` for
  `POST /api/v1/alerts/webhook/{source}` and by `DefectWebhookRegistry` for
  `POST /api/v1/defects/ingest/{source}`. Both routes share
  `authenticateWebhookRoute` in `internal/hubserver/auth.go`. A secret is
  valid only on its own route and source. `httpPrincipal` and `grpcPrincipal`
  never consult it, so it opens no other route or stream. Each route also
  admits an all-repository admin token, and a repository-scoped admin or
  supervisor token whose scope `AllowsSupervisor` accepts for the source. A
  worker token gets `403`.
- **DevOps ingest credential.** A per-repository ingest Bearer secret
  (`RoleDevOpsIngest`) is checked by `DevOpsIngester.AuthenticateIngest` in
  constant time. `requireAuth` consults it only after no hub credential
  matched and only for `POST /api/v1/repos/{repoId}/devops/ingest`
  (`devOpsIngestRepo`), and only for that path's repository. It opens no read
  route, no other repository, and no gRPC stream. The DevOps ingest and read
  routes are on the supervisor route allowlist and, being under `/api/v1/repos/{repoId}/`, inside the
  repository-scoped admin gate (`scopedAdminAdmitted`). Each handler also
  checks the token's repository scope for every role with
  `principalAllowsHubRepo`, so a repository-scoped admin token reaches only
  its own repositories, as a supervisor token does. An
  out-of-scope token and a worker token get `403`. An unknown repository, a repository without a secret, and a wrong
  secret all answer the same `401`, so the route is no existence oracle. A
  configured secret that cannot be read also answers `401`: the hub logs it
  and fails closed.
  `hubsupervisor.DevOpsIngestRegistry` takes each secret from exactly one of
  `secret_file` and `secret_env` in `[devops.ingest."owner/repo"]`. It re-reads
  the secret on every check, so a rotated symlinked file applies live, and no
  error echoes it.
- **Security webhook credential.** A per-source Bearer secret from
  `[security.ingest.webhooks.<source>]` (`RoleWebhook`) is checked by
  `hubsupervisor.SecurityWebhookRegistry.Authenticate` in constant time. The
  registry re-reads `secret_file` or `secret_env` on every call, so a rotated
  mounted secret applies without a restart. The credential is valid only on
  `POST /api/v1/security/ingest/{source}` for its own source and, when `repos`
  is set, only for those repositories. `httpPrincipal` and `grpcPrincipal`
  never consult it. The route shares `authenticateWebhookRoute` with the
  alert and defect routes when a security webhook is configured. It also
  admits an all-repository admin token, and a repository-scoped admin or
  supervisor token scoped to the source's repositories and the target
  repository; without a configured webhook only that target-repository check
  applies. A worker token gets `403`. The repository-scoped security reads,
  rotate and audit routes also check the token's scope in the handler
  (`principalAllowsHubRepo`), and a store error never reaches the answer.
- **Server supervisor config.** Vault access, deploy adapters, hosted flows,
  guardrails, alert sources and webhook secrets, the `[defects]` breaker policy
  and defect webhook secrets, the DevOps policy and ingest secrets, the
  `[security]` flow settings, security ingest webhooks and rotation adapters
  and rules, per-repository flow, security and DevOps SLO overrides and release
  policies, the release-train watcher, branch sync, and the
  dependency-update matcher come only from the operator's own
  `--supervisor-config` TOML (`internal/hubcmd`), never from a repository.
  `[release_train]` sets `watch`, `watch_interval`, `sync_held_prs` (default
  on; turns on the conflict watch over held PRs), and `sync_interval`. `[repos."<id>".release]` sets a repository's
  trusted release policy (`mode = "release-please"`, `release_pr_merge`,
  `allow_no_checks`, `merge_method`, `workflow_name`, `timeout_minutes`, and
  component allow/deny or merge overrides). `[release_prs]` sets the manager's
  `poll_interval` and `nudge_after` cadence; its `sync_cooldown` is still
  accepted for compatibility but unused, since the manager no longer updates
  branches. `[release_pipeline]` and `[repos."<id>".release_pipeline]` set the
  release pipeline policy: enablement, archetype, `rc_qualify_workflow`, staging
  and prod-soak adapters, attestation gate, and RC cycle cap.
  `[repos."<id>".release_control]` turns on supervisor release control for one
  repository and sets its attempt cap, soak lengths, `gate_paths`, GitOps
  rollout location (`rollout_repo`, `rollout_file`, `rollout_marker`,
  `rollout_branch`, `rollout_workflows`, `instance_pin_prefix`), `fleet`,
  `operator_targets` (workflow, repository and ref per target name),
  `require_probes`, and `probes."<name>"` (each setting either an HTTP(S) `url`
  or a GitHub Actions `workflow`, `repo`, and `ref`). The
  parser refuses release control without an enabled release pipeline for that
  repository, `fleet` with an archetype other than `versioned-artifact`,
  missing probes when `require_probes` holds (explicitly or for a configured
  `staged-monorepo` or `continuous-gitops` archetype; at run time the
  controller enforces the same default from the run's plan archetype unless
  `require_probes = false`), a probe setting neither or both of `url`
  and `workflow`, and
  one operator target name that two repositories define differently, since
  the claim route resolves a target by name. The repository file schemas
  have no such table. `[dependencies]`
  sets
  the `authors` and `labels` that mark a dependency-update pull request
  (default `renovate[bot]` and `dependabot[bot]`). `[repos.<name>.acceptance]`
  sets a repository's epic acceptance `mode` (`required`, the default, or
  `off`) and `max_remediation_rounds` (0 to 5, default 2). The hub's
  acceptance dispatch, closeout runner, closeout flow and merge route all
  resolve the policy from there, never from a repository's own
  `[acceptance]`. Without the file the hub mints no Vault tokens, runs no
  deploys, and hosts no flows. With a configured server forge it still runs
  the branch syncer on these defaults.
- **Agent sandbox.** `internal/sandbox` optionally wraps the agent in macOS
  Seatbelt, Linux bubblewrap, or an operator command prefix. It denies the
  private `~/.lotan` roots and masks credential locations. Inside that denied
  root it re-exposes, read-only and only when they exist, a consumer's core
  and rendered asset roots, the entries of its own per-repository user layer
  except its `config.toml`, and the `skills`, `workflows`, `personas`, and
  `scripts` directories of `~/.lotan/overlay`. User configuration files, tokens,
  and other repositories' layers stay masked: no `config.toml` crosses into the
  sandbox. `lotan worker` sets `LOTAN_TRACKER_IDENTITY` and
  `LOTAN_SUBAGENT_CONFIG` in every pane. They carry only non-secret tracker
  identity and subagent broker settings, never secrets or other `config.toml`
  entries. The sandbox mounts
  `<StateDir>/hub-state` (`Spec.HubStateDir`) read-only after all writable binds
  in bubblewrap and write-denied in Seatbelt. The host writes `deploy-auth.json`
  (`lotan.hub.deploy-auth-mirror/v1`) there by atomic rename, so sandboxed
  workers read hub deploy authorization without forging it. On Linux, network
  `isolated` runs bubblewrap inside rootless `pasta` (passt), which gives each
  agent its own network namespace. Only the `allow_host_ports` loopback ports
  and a loopback user-level `[tracker] server_port` are bridged in, never the local
  `lotan-server` port, and a loopback host resolver is reached through a
  forwarded DNS address. `lotan init` in a consumer repository
  (`install.InstallRepoRender`) sets `isolated` by default in that
  repository's private `config.toml` when both bubblewrap and `pasta` are
  present. For `Spec.Harness == "agy"` (`internal/sandbox/agy.go`), the sandbox
  masks host `~/.gemini` and exposes only a read-only allowlist of credential
  and runtime entries. The allowlist covers `antigravity-oauth-token-unified`,
  `installation_id`, `bin`, and `builtin` under `antigravity-cli`, plus
  `plugins/lotan`, `config.json`, and `skills.json` under `config`. Non-`agy`
  harnesses keep `~/.gemini` fully masked. Linux bubblewrap mounts a `0700`
  tmpfs over `~/.gemini`, binds the writable `Spec.AgyAppDataDir` at
  `~/.gemini/antigravity-cli`, and overlays the allowlist read-only. macOS
  Seatbelt stages allowlist symlinks in a fresh per-spawn `0700` directory under
  `<StateRunDir>` (torn down via `os.RemoveAll`) and exports
  `LOTAN_AGY_GEMINI_DIR` and `LOTAN_AGY_APP_DATA_DIR` through
  `WrapResult.EnvOverrides`. When `Spec.AllowPiFailover` is true, the sandbox
  exposes `~/.pi/agent/auth.json` read-only and keeps the rest of `~/.pi`
  masked. `lotan worker` starts
  that wrapper in its own process group and signals the whole group, so no
  agent outlives its pane.
- **Worker Vault token guard.** `internal/worker`
  (`internal/worker/vault_guard.go`) isolates each worker's `vault` CLI token
  storage from the operator's `~/.vault-token`. Before starting the child,
  `worker.Run` creates a `0700` guard directory beside the run journal (falling
  back to `os.TempDir()`). It writes a `0600` `vault.hcl` and a `0700` POSIX
  `sh` token helper, then exports `VAULT_CONFIG_PATH` (`EnvVaultConfigPath`) to
  the child. Injection runs after `[worker.env_policy]` deny rules, so broad
  rules such as `VAULT_*` do not disable it. Setting `VAULT_CONFIG_PATH` in
  `Options.ExtraEnv` (`[worker.env]`) skips the guard. The helper confines
  `store`, `get`, and `erase` to the guard directory, never touching
  `~/.vault-token`. On `get`, it falls back to `$VAULT_TOKEN_FILE` for leased
  workers. `worker.Run` removes the guard directory when the child exits. The
  guard intercepts only `vault` CLI token-helper calls; `[worker.sandbox]`
  masks `~/.vault-token` from direct filesystem access. See
  [the security reference](./docs/scheduler-security.md#worker-vault-token-guard).
- **Eval credentials.** `skill`, `persona`, and `context eval run` without
  `--key-env` seed each trial with an access-only copy of the operator's Pi
  login (`internal/evalcore`). Refresh tokens are blanked, `!command` keys are
  dropped, and the copy is removed when pi exits. `internal/evalcore` masks
  every secret in the host store and any `TrialSpec.Secrets` from trial outputs
  before truncation. Only the host `pi auth` refreshes a token.
  See [the decision record](./.agents/docs/decisions/eval-host-pi-login.md).
- **Eval trial sandbox.** `internal/evalcore` confines each Pi trial and every
  code grader with its own allowlist sandbox, separate from `internal/sandbox`:
  bubblewrap on Linux, a `sandbox-exec` Seatbelt profile on macOS. Only the
  trial scratch directory is writable. The real `$HOME`, the host repository,
  and `TrialSpec.BlockedReadPaths` stay unreadable, and graders run without
  network. A repository fixture is checked out with `git archive` into a
  standalone single-commit repository, so the trial holds no link back to the
  host repository. Toolchain shims (mise) are resolved once on the host to
  concrete install roots exposed read-only. Pi's output and the grader inputs
  sit beside the scratch, not in it, and host code touching the scratch after
  Pi ran never follows a symlink out of it (the agent may plant any).
  `PiRunner.UnsafeNoSandbox` is the only opt-out.
- **Epic eval budget.** `internal/evalbudget` is advisory accounting over `bd`
  comments, as any tracker writer can append an entry. When estimated spend
  exceeds an epic's remaining budget, `lotan skill eval run` raises an
  admin-only journal question (`worker.AskAdminOnly`) with no self-approval
  flag.
- **Eval provider-refusal waivers.** `internal/cli` (`lotan skill eval waive`)
  refuses to run whenever `$LOTAN_RUN` (`worker.EnvRun`) is set. Only a human
  operator outside a worker pane may waive a `provider-refused` trial.
  `internal/skilleval` (`Waive`, `WaiveSuite`) writes tamper-checked
  `lotan.skill.eval.waiver/v1` files under `waivers/<trial>.json`, bound to the
  frozen `plan.json`, `case_digest`, and `record_sha256` from `run.json`.
  Single-skill runs write `run.json` alongside `records/` so record digests stay
  pinned. Corpus reuse carries and re-verifies `waivers_sha256` and never reuses
  unwaived refusals.
- **QA probe isolation.** `.lotan/scripts/qa_probe.py` runs each adversarial QA
  probe in a scrubbed scratch environment. It strips inherited `LOTAN_*`,
  `BEADS_*`, `DOLT_*`, `SHACHAR_*`, and `TEVEL_SCHEDULER_*` variables so the
  probe cannot reach the parent run or tracker. It points `HOME`, `XDG_*`,
  `TMPDIR`, `GOCACHE`, `GOBIN`, and `LOTAN_STATE_DIR` into a fresh scratch
  directory and exports `GOTELEMETRY=off` and `LOTAN_QA_PROBE=1`. `internal/cli`
  enforces the boundary by refusing mutating `lotan` subcommands whenever
  `LOTAN_QA_PROBE` is set. See
  [the QA isolation reference](./docs/scheduler-defects-qa.md#qa-probe-isolation).
- **RC Layer 2 QA isolation.** `internal/releaseqa` runs the bundled
  `qa-breaker` persona inside `internal/evalcore` against an ephemeral loopback
  `lotan-server` with an ephemeral bearer token. By default, `internal/releaseqa`
  locates `qa-breaker` through `internal/assetroots` (the checkout for the Lotan
  source repository, else `~/.lotan/user-assets` with a fallback to
  `~/.lotan/personas/qa-breaker.md`). It mounts only the RC diff,
  risk profile, and affected specs, blocks reads of the host repository, and
  removes `edit` and `write` tools. It masks the probe token in trial outputs
  and reports, and verifies `git status` and `HEAD` before and after the run.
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
- **Supervisor harness secrets.** `internal/supervisorrun` resolves each MCP
  server's `env_from` and `headers_from` from the supervisor's environment at
  harness start. The config names only the variables, never the values. The
  resolved values reach the harness only inside `session/new`, and the runner
  redacts them from the harness stderr it logs. `internal/supervisorrun` strips
  `VAULT_*` and `LOTAN_*` token and secret variables from the harness
  environment. It keeps `LOTAN_HUB_SUPERVISOR_TOKEN_FILE`, a path rather than a
  secret, so harness-invoked verbs retain the supervisor token. Every escalation
  text field passes through `internal/redact` before the store writes it.
- **Untrusted text.** Pull-request review feedback and worker-controlled text
  are untrusted. `internal/term` scrubs terminal control characters, and
  `internal/scheduler` sanitizes review feedback before an agent sees it.
- **Escaped-defect ingest.** Defect-source webhook payloads are
  untrusted. `internal/defects` normalizes them to `lotan.defect.event/v1`. It
  control-scrubs (`internal/term`) and secret/PII-redacts (`internal/redact`)
  every free-text field synchronously, before a store, bead, evidence bundle
  or wake prompt sees it. Bodies above `MaxBodyBytes` and oversized batches
  are refused. Worker evidence reaches an agent only inside
  `<untrusted-flow-data>` delimiters that the payload cannot close.
- **Merge authority.** The scheduler never merges a pull request
  (`NO MERGE BY DESIGN`). `internal/forge` and `internal/github` have no merge
  method. `internal/supervisorforge/boundary_test.go` keeps the merge-capable
  `internal/supervisorforge` out of the scheduler's import graph. The pane that
  wrote a change lands it. With `[server] enabled = true` the supervisor is thin, and `lotan-server`
  holds the deterministic merge and deploy backends. With `[server] enabled =
  false`, `lotan supervisor run` runs every deterministic flow locally and
  merges through `internal/supervisorforge`. The local supervisor implements
  that boundary with `gh`, and the hub implements it with `internal/hubforge`.
  `internal/hubcloseout` runs the `CheckMerge` release-train gate before every
  hub merge, and for an `epic/<id>` integration pull request whose epic carries
  an OpenSpec change under acceptance mode `required` it also applies the
  `internal/acceptance` merge gate. For a pipeline-enabled repository
  (`Options.ReleasePipelineEnabled`),
  `POST /api/v1/repos/{repoId}/prs/{number}/merge` populates
  `releasetrain.ActivePlanGate` from `hub_release_plans` and, when
  `Options.ReleasePipelineRequireAttestation` holds, `releasetrain.ReadinessGate`
  from `hub_release_qualifications` before calling `CheckMerge`. A nil gate
  applies no check, so opted-out repositories are unaffected. Every supervisor
  merge names the reviewed head SHA, and the forge refuses a moved head.
  Under release control the merge route also holds a
  `lotan/update-assets-<version>` pull request until every live worker of
  the repository runs that version (`Service.RepoWorkersAt`).
- **Release-plan merge authority and run-scoped holds.** When release control
  supplies an approved plan (`releasetrain.PlanAuthorization`), that plan is
  the merge authority for the pull requests, epics, fix PRs and patch or minor
  Release Please PR it names. Such a PR may merge even in `patch-only` and
  without a `release-pr-merge` card, but only while the plan is approved and
  neither frozen nor cancelled, no open plan of the repository has an
  unresolved migration collision, its approved digest still matches the plan's contents, checks are green at the
  head, and any required combined-change review
  (`releasetrain.CombinedReviewRequired`) passed at exactly that head. A major
  release still needs its card. A `release_hold` blocks every merge, with one
  exception: a hold the hub set for a failed soak names its run in
  `hub_release_train.hold_run_id`, and while `updated_by` is still the hub's
  own actor it admits that run's fix and release PRs. A hold that a person set
  or changed admits nothing, and a run never takes over or lifts it. `hubcloseout.CheckMerge`, the `supervisorflows`
  closeout flow and `ReleasePRManager` all apply this rule through the one
  `releasetrain.CheckHold`. A nil plan authorization changes nothing.
- **Epic acceptance waiver.** Only an admin token may call
  `POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive`
  (`internal/hubserver/acceptance_waive.go`). It writes a waiver pinned to one
  40-hex head SHA into the epic's `acceptance_json`, keeps the other metadata
  keys, and audits `epic.acceptance.waive`. A later head is gated again.
  `lotan supervisor epic waive` calls that route, or, with `--local`, writes
  the same pinned waiver through `bd` for a standalone repository.
- **Acceptance panes.** The scheduler runs an epic acceptance audit as a
  read-only pane in a detached worktree at the exact `epic/<id>` tip, and
  reads its report from `<runDir>/acceptance-report.json`. A standalone
  scheduler evaluates the report itself, writes `acceptance_json`, and files
  remediation child beads. A hub worker holding an acceptance lease sends the
  report to the hub and refuses any direct `acceptance_json` write for that
  bead. `[worker] acceptance_command` is local-only and falls back to
  `[worker] command`.
- **Supervisor role.** A `RoleSupervisor` token (`internal/hubstore`, checked in
  `internal/hubserver/auth.go`) reaches the `SupervisorConnect` stream and the
  supervisor action routes, limited to its repositories. Release-train opens and
  holds, release-owner take and return, release-plan promotion,
  release-qualification waivers, release run resume, cancel, unfreeze and step confirm,
  release-plan unfreeze, approval decisions, defect resume, epic
  acceptance waivers, client forget and token administration need the admin
  role. Inside the supervisor runtime (`lotan supervisor run` or
  `LOTAN_SUPERVISOR_RUNTIME=1`), `internal/cli` selects
  `$LOTAN_HUB_SUPERVISOR_TOKEN_FILE`, then `[server] supervisor_token_file`.
  Those runtime HTTP calls, including `supervisorflows.HubRelay` and hub drain
  calls, send `X-Lotan-Actor: supervisor/<id>` as a declared-actor hint. Outside
  that runtime, CLI commands use the admin token order. The thin supervisor LLM
  runs `lotan supervisor` subcommands only. It runs no local `gh`, `bd`, `vault`
  or `ssh`, and it holds no Vault token.
- **Release ownership.** The supervisor owns a repository's release by default.
  An admin takes ownership with `lotan release owner take`
  (`PUT /api/v1/repos/{repoId}/release-owner`, `internal/hubserver/release_owner.go`)
  and returns it with `return` (`DELETE`). An admin who takes it through an
  OIDC session is recorded by provider subject (`OwnerSubject`), and
  `isReleaseOwner` matches that subject, never the reusable username. While
  an admin owns a release, only the owner advances it; stopping it and recording facts stay ungated. The hub
  refuses supervisor tokens (`409 release-owned-by-other`) on deploys, manual
  rollbacks, fix-bead creation for listed epics, and listed or Release Please
  PR mutations. It also refuses supervisor tokens on release-plan creation and
  healthy soak reports. A non-owner admin receives a conflict warning and audit
  marker on those routes and on admin-only release-pipeline mutations. The
  `ownerConflict` and `ownerName` audit detail appears on every outcome of a
  non-owner admin action: success, denial (including acceptance-gate refusals), and failure.
  `RenovateFlow` does not merge the owner's listed PRs or Release Please PRs.
  `ReleasePipelineManager` skips automatic admission, Ring 0b staging,
  promotion, and Ring 2 promotion, and records `waitingReason` on the plan.
  Manual plan freeze, qualification evidence recording (with auto-advance
  suppressed), failed-soak rollback and auto-freeze, and reads stay ungated.
- **Vault lease brokering.** `internal/hubvault` mints policy-scoped,
  non-renewable tokens per lease and rotates them before expiry on `LeaseRenew`.
  `internal/hubdispatch` revokes every recorded accessor when the lease ends. No
  supervisor action or flow returns a Vault token to a caller.
- **Vault diagnostics, mechanical seeding, and deploy pre-flight.** `[vault]`
  (`probe_policy`, `seed_policy`, `probe_ttl`, `seed_ttl`, `[vault.secrets.*]`),
  `[repos."<id>".vault]` (`probe_prefixes`, `seed_prefixes`), and
  `preflight_vault` entries come only from `--supervisor-config`, never from a
  repository. `hubvault.PolicyResolver` enforces repository scope, prefix
  allowlists, and secret source. It refuses `source = "human"`
  (`ErrHumanSecretDenied`) and unregistered `add-missing-keys` targets
  (`ErrAddMissingKeysUnregistered`). It wraps every request-validation failure
  (mount, path, key names, reader policy, role, and auth mount, seed mode,
  generator spec) so that it matches `hubvault.ErrInvalidRequest`, which keeps
  malformed input apart from policy denials and Vault failures.
  `hubvault.Client.Probe` and `Seed` verify
  that the mount is a KV v2 engine (`ErrUnsupportedKVVersion`), treat a future
  `deletion_time` as live, and fail closed on an unparsable timestamp. Both run
  under short-lived, non-renewable ephemeral tokens when `probe_policy` or
  `seed_policy` is configured (`withOpToken`) and revoke each token on
  completion. `Client.Seed` generates mechanical secrets server-side
  (`ssh-ed25519`, `random`, `uuid`, `password-hash`) and writes KV v2 with
  check-and-set (`create-only` uses `cas=0`; `add-missing-keys` preserves
  existing keys and refuses partial pairs with `ErrPartialPairExists` or
  deleted versions with `ErrSecretDeleted`). Neither
  HTTP routes nor CLI verbs accept literal secret values. Probe, seed, and
  pre-flight responses and audit rows are zero-echo: they carry only verdicts,
  key names, versions, lengths, public keys, and fingerprints.
  `internal/hubdeploy` runs Vault pre-flight (`VaultPreflighter`) before minting
  an adapter token or running the deploy command, combining adapter, repository,
  and request specs additively (`MergePreflightSpecs`) so requests cannot weaken
  declarative checks. Opt-in `auto_seed_mechanical` seeds only missing mechanical
  secrets and re-probes them; human secrets are never seeded. After pre-flight
  passes, `hubdeploy.Request.RecheckAuth` re-reads live `deploy_hold`,
  `release_hold`, blanket-grant, and release-owner state before token minting or
  command execution, and may only narrow authority.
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
  `--supervisor-config`. No repository, branch or mirror supplies an adapter.
  Its verify and rollback commands obey the same absolute, non-shell argv
  rules. Only `Execute` is gated on `deploy_hold` and approval. `ExecuteVerify`
  is a read-only check, and `ExecuteRollback` is the emergency path.
  `internal/hubrotate` runs only the rotation rules and adapters in the
  `[security.rotation.*]` tables of that file; no repository, branch or mirror
  supplies a rotation rule.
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
  Go-natively. It merges `origin/<default>` without rebasing only when GitHub
  reports the PR `CONFLICTING` or `DIRTY`. It fast-forward pushes the PR head
  branch only when `HEAD` moved. It never merges the PR, and it emits a
  supervisor wake on refusal or conflict. Shutdown drains the worker.
- **Watcher plugins.** `internal/watcher`,
  `internal/watcher/builtin`, and `internal/watcher/extplugin` define the
  incident-response plugin layer. `lotan-server` registers only notifier
  plugins (the built-in Discord, Slack and webhook notifiers and one
  SSRF-guarded `external-http` plugin per external `[notifiers.*]` entry).
  `lotan watcher` (`internal/cli/watcher_cmd.go`) registers all eight built-in
  plugins (`http`, `promql`, `loki`, `alertmanager`, `k8s`, `discord`, `slack`,
  `webhook`) plus configured `external-http` and `external-exec` plugins for
  both `watcher.StandaloneEngine` and `watcher.RunnerClient`.
  `watcher.DefaultSecretResolver` resolves logical `secret_ref` names
  locally from `secret_file` or `secret_env` on each call, following symlinks
  for live rotation. Raw secrets never cross plugin requests or errors.
  `watcher.ScrubText`, `ScrubSummary`, `ScrubEvidence`, and
  `FrameUntrustedData` strip whole escape sequences
  (`term.StripEscapeSequences`, before any JSON round-trip), redact known
  secrets and PII
  through `internal/redact`, and wrap external output in
  `<untrusted-flow-data>` delimiters. `watcher.SSRFGuardDialContext`
  (`NewSSRFGuardedHTTPClient`) validates every resolved IP at dial time, unmaps
  IPv4-in-IPv6, dials the validated IP directly to block DNS rebinding, and
  refuses redirects. `DiscordNotifier`, `SlackNotifier`, and `WebhookNotifier`
  use this client by default, and `extplugin.HTTPPlugin` enables it when
  `SSRFGuard` is set. `extplugin.HTTPPlugin` (`external-http`) speaks
  `lotan.watcher.plugin.req/v1` and `lotan.watcher.plugin.resp/v1` and may run
  on both hub and runners (`RunnerOnly() == false`). `extplugin.ExecPlugin`
  (`external-exec`) and `extplugin.MCPPlugin` (`external-mcp`) report
  `RunnerOnly() == true` (`watcher.IsRunnerOnlyKind`) and must never run on
  `lotan-server`. `ExecPlugin` runs a static absolute `BinaryPath` directly
  without a shell under a scrubbed environment plus `EnvAllow`. `MCPPlugin`
  invokes only tools in `AllowedTools` and frames outputs in
  `<untrusted-flow-data>`.
- **Incident engine.** `internal/hubsupervisor` holds the hub's incident
  control plane. With `--supervisor-config`, `internal/hubcmd` builds the
  `WatchDispatcher` (`Options.Watch`), the `WatcherCoordinator` from
  `[watcher]` (the host's `Incidents`, ticked by `Host.Run`) and its
  `NotifierHub` from `[notifiers.*]`. It binds the coordinator to the HTTP
  API through the late-bound `hubsupervisor.IncidentEngine` adapter
  (`Options.Incidents`), and offers open `needs_decision` escalations to the
  notifiers every 30 seconds. Incident reads come from the store; resolve,
  suppress, run-check and remediate go through the coordinator, so a manual
  action withdraws cards, notifies and publishes the `incidents` SSE event
  exactly as an engine transition does.
  The hub never probes a target itself: watcher runners are the data plane.
  `WatchDispatcher` sends each `WatchJob` to an attached runner registered for
  the job's repository that carries its plugin and every required tag, bounds
  it by a deadline, and reports every outcome to the `WatcherCoordinator`. It
  is never a bead dispatcher. It re-scrubs and re-bounds each runner result,
  because the hub trusts a runner to run a job, not to size what the hub
  stores. A job without a repository is rejected, and a `worker`-mode runner
  registered without one never attaches. `WatcherCoordinator` (run slot and wake flow `watcher`) runs the
  `[watcher.checks.*]` patrols and folds their results and every push alert
  into the incident ledger. It links blast-radius children under an open root
  over `[watcher.topology]` and suppresses their cards, beads and
  notifications. Tier 0 correlates recent changes from the hub's own audit
  rows, deploy soaks and `change_query` jobs. Tier 1 remediation passes the
  playbook's `allowed_params` allowlist, cooldown with backoff, attempt window
  and circuit breaker. It then needs an `incident-remediate` approval card
  unless the playbook sets `require_approval = false`. `Host` routes decided
  `incident-remediate` cards to `WatcherCoordinator.ApprovalDecided`, and
  every `Tick` applies the same logic to any `pending_approval` action whose
  card was already decided, withdrawn or deleted, so a dropped decision event
  never strands an incident in `awaiting_approval`. Tier 2
  files or updates one `incident-fp:<key>` bead and wakes the supervisor
  (`incident-escalated`). It also runs the `[watcher.postmortem]` loop
  (`postmortem-fp:<key>` bead, `incident-postmortem` wake) and
  `[watcher.self_monitor]`, which opens the hub's own `self:*` incidents for
  an offline runner group or a stale check (only a real probe outcome, not a
  `timeout`, `refused` or `error` job end, counts as a fresh result).
  `NotifierHub` is the one outbound
  path for incident events, pending incident approvals, postmortems and
  thin-supervisor `needs_decision` escalations. It routes each to the
  matching `[notifiers.*]` by event, minimum severity and repository,
  deduplicates within `repeat_interval`, and holds non-sev1, non-bypass
  events through `[watcher.quiet_hours]`. It scrubs every event field before
  storing or delivering it.
- **In-pane subagent isolation.** `internal/subagent` enforces read-only review
  personas and prevents prompt-to-flag injection. For `agy`, it sends the
  prompt on stdin and passes `--dangerously-skip-permissions` only for `author`
  or `review_shell` personas. For `pi`, it passes the prompt after `--` and
  strips `edit`, `write`, and (without `review_shell`) `bash` from `--tools`
  for `review` personas. Captured stdout and stderr cap at 16 MiB.
  `internal/cli/probe_guard.go` refuses `lotan subagent` during probe runs.

### Embedded assets

Two generated artifacts ship inside the binaries. Neither is committed to Git.
`mise run go:generate` builds both, and a bare `go build` in a fresh checkout
does not compile.

- **`payload.tar.gz`.** `internal/payload` embeds a deterministic gzip tar of
  the agent-asset suite: `.lotan/` personas, skills, workflows, schemas,
  scripts, adapter inputs, and `.beads/formulas`. The `lotan` commands `init`,
  `verify`, and `update` install and check it, and `lotan spec export-checker`
  reads `.lotan/scripts/spec_check.py` from it through `payload.Entry`.
  `internal/payload/archive` (`HarnessBundles`) declares the required non-empty
  runtime files for `pi` and `agy`. Generation checks every bundle via
  `VerifyHarnessBundles`, and `lotan verify` checks each configured harness via
  `payload.HarnessBundle`. `internal/adapters` renders the harness adapters from
  it. `internal/cli` resolves `init`, `verify`,
  `activate`, and `tiers resolve` by the detected scope: the Lotan source
  checkout (`config.IsLotanSource`), a consumer repository, or outside any
  repository (the user scope). The removed `--stealth` flag is hidden and
  exits 2 before any read or write, as does `--user` on `activate` and
  `tiers resolve`. On `init`, `update`, and `verify`, the hidden `--user` is a
  deprecated alias for the user scope, because older releases still send it.
  That alias reads only the user-global configuration layers
  (`config.LoadUser`) and never reads the selected repository for scope,
  assets, registration, or migration guards. The one exception is the
  process-wide telemetry export policy. It still reads the repository's
  `[telemetry]` opt-out, read-only, so it can only suppress export. `lotan update`,
  `update --assets-only`, and the loop's release watch target only the user
  scope (`~/.lotan/user-assets`, through `update.ReconcileUser`). They never
  write a repository checkout's tracked files, run no `git push`, and open no
  pull request. After the user scope is reconciled they re-render every
  registered consumer (`~/.lotan/repos.json`), and in a consumer repository
  `install.RetireCheckoutInstall` removes the untracked files an older
  in-checkout install left under `.lotan/`, `.beads/formulas`, and
  `.agents/` once no run is live. Before the first write,
  `install.MigrateUserLayout` runs an idempotent one-time copy-forward
  migration and seed (snapshotting `~/.lotan/overlay` to
  `~/.lotan/migrations/user-scope-default-install/overlay.orig/` for rollback).
  The release watch runs these steps through `update.Request.AfterReconcile`.
- **Hub dashboard.** `internal/hubui` embeds the built React single-page app
  from `internal/hubui/web` (`dist/`). The hub serves it. `--ui-dir` serves a
  bundle from disk instead.

## 3. Core components and code map

`cmd/lotan` and `cmd/lotan-server` are thin `main` packages that stamp a
version and call `internal/cli` and `internal/hubcmd`. Two test-only `main`
packages, `internal/itest/seamserver` and `internal/itest/seamlotan`, call
`hubcmd.Main` with `hubcmd.Option` seams and `cli.MainWith` with `cli.Option`
seams (release control clock and cadence, OIDC keys, hub follow interval) for
the integration suite. The `internal/`
directory is the full inventory. The groups below name the packages that
answer "where does X live?".

### Foundations

| Package | Owns |
|---|---|
| `internal/errs` | Deliberate error kinds; every kind matches `ErrScheduler` under `errors.Is` |
| `internal/config`, `internal/lifecycleconfig` | Layered TOML and environment configuration; the lifecycle declaration, which never runs configured commands |
| `internal/events`, `internal/journal` | The event vocabulary and the locked, append-only JSONL journal |
| `internal/model`, `internal/store` | Run state folded from journals, and the board built by replay |
| `internal/term`, `internal/strictjson`, `internal/fspath` | Terminal-safety scrubs (including `StripEscapeSequences`, the one escape-sequence stripper `internal/security`, `internal/watcher` and hub audit scrubbing share), single-value JSON decoding, path helpers |

### External-process boundary

| Package | Owns |
|---|---|
| `internal/process` | The `Runner` seam for calls to `bd`, `git`, `gh`, and multiplexers; its recording fake |
| `internal/beads`, `internal/doltbeads` | The tracker client: CLI-backed and direct Dolt SQL; `beads.Creator` is the narrow child-bead creation seam, kept apart from `Client` |
| `internal/github`, `internal/forge` | Read-only pull-request and CI state; the forge-neutral interface the scheduler uses |
| `internal/worktrees`, `internal/worktreesweep` | Per-run worktrees; reaping of leftovers with a hidden-ref save |
| `internal/multiplexer` | The backend-neutral pane contract; a leaf package |
| `internal/zellij`, `internal/herdr`, `internal/herdrcore`, `internal/tmux`, `internal/headless` | One multiplexer adapter each; `headless` runs detached subprocesses |
| `internal/harness`, `internal/sandbox` | Harness command templating and environment, including a consumer's rendered skills and adapter directories, per harness (`pi`, `claude`, `codex`, `agy`, `generic`); provider- and requirement-based harness selection (`Select`); OS sandbox wrappers for agents |
| `internal/agyacp` | Shared Agent Client Protocol (ACP) JSON-RPC 2.0 stdio client (`Client`) for `agy acp`, used by `internal/cli/worker_acp.go` and `internal/supervisorrun.AgyACPDriver`: session lifecycle, queued steering, fail-closed permission cancellation, optional process-group teardown, and secret-scrubbed stderr capture (`StderrRing`) |
| `internal/subagent` | In-pane subagent broker (`Run`) and stdio MCP server (`ServeMCP`, tool `lotan_run_subagent`): 4-layer tier and overlay resolution, read-only review enforcement, process-group subprocess isolation, and `[antigravity] claude_review_order` cross-family failover |
| `internal/assetroots` | The read-only resolution of a repository's core, rendered, formula, tracker, OpenSpec, and user-layer roots, and the worker environment that names them |

### Scheduler

| Package | Owns |
|---|---|
| `internal/scheduler` | The reconcile tick: ordered, idempotent phases over panes, `bd`, and forge state |
| `internal/conductor`, `internal/election` | One process per fleet; a leaderless `flock` election with no handoff |
| `internal/selection`, `internal/drains`, `internal/balance` | Which beads may start, drain admission, and per-domain pane budgets |
| `internal/throttle`, `internal/usage`, `internal/budget`, `internal/pressure` | Fleet sizing from subscription usage (including independent dual-family `agy-gemini` and `agy-claude` quota observation through `conductor.AgyUsage.ObservationForFamily`), API spend caps, memory pressure, and the disk hold |
| `internal/disk` | Disk hygiene: filesystem probes, a two-tier hysteresis policy, reclaim (caches, Git maintenance, archives, `/tmp`) under a host-wide lock, and the persisted `disk-state.json`; the tick reaches it through the `scheduler.DiskHygiene` seam |
| `internal/worker`, `internal/worktrees` | The pane wrapper, the ACP execution loop (`acp_runner.go`) and the agy pane path into it (`acp_pane.go`), run-dir steering IPC (`steer.go`), heartbeat and rolling stream log (`acp_state.go`, `acp_stream.go`), worker error classification and bounded retry (`retry.go`), and the worktree it runs in |
| `internal/watchdog` | Pure worker-health assessment (`Assess`: `Healthy`, `Crashed`, `Unresponsive`) and the bounded replacement decision (`Decide`: `Replace` or `GiveUp`); it touches no pane, process, or file, and the tick's worker-health phase (`internal/scheduler/workerhealth.go`) is its caller |
| `internal/health`, `internal/reload`, `internal/notify` | Failing-tick records, restart on binary change, operator notification |
| `internal/closeout` | The epic closeout gate, shared with the hub |
| `internal/acceptance` | Epic acceptance as a pure library: the `acceptance_json` state, `lotan.epic.acceptance.report/v1` report validation, `Evaluate` (pass, remediate with deduplicated child beads, or escalate under a round cap and guardrails), admin waivers pinned to a head SHA, and the `CheckMergeGate` merge gate. `hubcloseout.CheckMerge` calls the merge gate for the hub merge route, the `supervisorflows` closeout flow holds the squash-merge until acceptance passes or is waived at the PR head, and `internal/scheduler` gates standalone epic closeout on it |

### Hub

| Package | Owns |
|---|---|
| `internal/hubserver` | The gRPC service, HTTP mux, authentication (bearer tokens, the admin-token cookie, OIDC sign-in and sessions in `oidc.go`, and the human role route table in `tiers.go`), relay of requests and terminal bytes, the audited supervisor action API with its rolling 24-hour budgets, guardrails and fix-bead dedup, the hub's per-escalation check state behind the needs-you and digest counts, the push alert webhook route and its `AlertWebhookHandler` seam, the incident and watcher read and action routes (`incidents.go`) behind the `IncidentBackend` seam (`Options.Incidents`) and the daily incident-ledger prune, the `WatchRouter` seam (`Options.Watch`) that hands `watcher-runner` and watch-capable worker streams their watch frames off the receive loop, the DevOps ingest and read routes and their `DevOpsIngester` seam, the defect ingest route and defect, soak, retro (which backfills the retro-confirmed origin onto the defect row and its primary forward-fix bead) and rollback routes behind the `DefectWebhookHandler` and `DefectsBackend` seams, `PostDeploy` (the one post-deploy verify, soak and auto-rollback path), the security ingest, read, rotate and audit routes and their `SecurityWebhookHandler`, `SecurityRotator` and `SecurityAuditor` seams, the Vault diagnostics and mechanical seeding routes and lease-fenced worker `VaultProbe` handler (`vault_api.go`) behind the `VaultService` seam (`Options.Vault`) and deploy Vault pre-flight (`Options.RepoPreflightVault`), both wired by `internal/hubcmd` when `[vault]` is configured, execution of approved `security-cve-merge` and `security-rotate` cards, supervisor wake delivery, the release run routes behind the `ReleaseRunController` and `ReleasePlanSource` seams, the OIDC-tier release step claim and result routes (`GitHubOIDC`, `JWKSKeySet`), and the per-host-group fleet version target (`SetFleetTarget`, `FleetStatus`, `RepoWorkersAt`). `internal/hubcmd` sets `ReleaseRuns`, `ReleasePlans`, `ReleaseOIDC`, `ReleaseOperatorTargets` and `ReleaseControlEnabled` only when a repository enables release control; otherwise those routes answer `409` or `503` |
| `internal/hubclient` | The conductor's best-effort connection to the hub, the atomic `<StateDir>/hub-state/deploy-auth.json` mirror of `DeployAuthState`, and the local handling of relayed hub requests, including a guarded branch reset and secret-scrubbed `PaneTail` and `RunEvents` reads |
| `internal/hubdispatch` | Lease broker: sweep, route by capability and by `host:` labels against the host name a client registered with, lease, claim, and push; optional per-lease Vault token mint, lock-free refresh on `LeaseRenew`, and end-of-lease revocation; epic acceptance leases (`workflow = "acceptance"`, pinned to the `epic/<id>` tip, leased ahead of drained beads; beads then follow drains tiered by each drain bead's priority) whose reports the hub evaluates into `acceptance_json`, deduplicated remediation child beads or an `epic-acceptance-escalated` wake; a parked non-acceptance lease awaiting an owner decision (`supervisorflows.ParkAwaitsOwner`) queues an immediate `parked-needs-human` wake (`supervisorflows.ParkedNeedsHumanWake`) sharing `UnblockFlow`'s dedup key; a per-repository minimum client version (`SetMinClientVersion`, in memory, set by the release controller) withholds leases from workers below it or with an unparseable version |
| `internal/hubvault` | Vault client: server-token self-renewal, per-lease token mint, and per-accessor lease revocation (`RevokeLease`); ephemeral-token KV v2 probe and ACL policy evaluation (`Probe`, `ACLPolicy`); server-side mechanical secret generators (`ssh-ed25519`, `random`, `uuid`, `password-hash`) and CAS seeding (`Seed`); trusted policy and secret-registry authorization (`PolicyResolver`); and rotation primitives (KV v2 key replacement with check-and-set, AppRole secret-id generation and accessor destroy, lease revocation) |
| `internal/hubstore` | Persistent store with database-enforced lease invariants |
| `internal/oidcrp` | The hub's provider-neutral OpenID Connect relying party: `--oidc-config` parsing and validation (`LoadConfig`, `ParseConfig`), role mapping (`RoleFor`, `RequiresSecondFactor`), and a `Client` with lazy provider discovery, PKCE sign-in (`Begin`, `Finish`) and ID-token verification; `oidcrptest` is its fake provider |
| `internal/hubcloseout` | Server-side epic closeout over bare Git mirrors: hookless archive worktrees, lease-guarded push, release-train-gated pull-request merge, and the async PR closeout worker. Its runner keeps a drain epic under the acceptance gate open until acceptance passed or was waived at the `epic/<id>` head, and records the `acceptance-queued` (due, no run leased yet), `acceptance-running`, `acceptance-remediating` or `acceptance-escalated` stage with the acceptance status, head and round on the drain's closeout |
| `internal/hubforge` | The hub's pure-Go GitHub REST client (GitHub App, `token_file` or `token_env` credentials): PR list and merge, `UpdateBranch`/`BranchHeadSHA`, head-pinned `MarkPRReady` (GraphQL `markPullRequestReadyForReview`), `ReadRepoFile`, bounded workflow artifact zip reads (`ReadWorkflowArtifactFile`), Git Data API empty commits (`CreateEmptyCommit`), supervisor PR and release calls, and the server-side forge read view; no `gh`, and `internal/scheduler` never imports it |
| `internal/hubsupervisor` | Server-hosted supervisor flow host: runs the enabled subset of the `vault`, `alerts`, `unblock`, `closeout`, `renovate`, `deploy`, `defects`, `devops` and `security` flows, plus `chores` over every hub repository's tracker (`TrackerChoreBeads`), the silent `ReleaseTrainWatcher` (returns a repo to `patch-only` on `.0` tags with audit and SSE, no approval card), `BranchSyncer` (a read-only conflict watch over held and plan-named PRs that never updates a branch; for a planned PR it files one drained conflict fix bead per try through `ReleaseFixBeads` and wakes a person with `release-conflict-escalated` after two tries fail), `StaleReconciler` (closes or parks supervisor escalations and withdraws pending `hub_approvals` cards whose bead closed, whose PR merged, closed or moved head, or that an active fix bead already covers, and closes an open `renovate-fix` bead whose PR is no longer open, removing its drain and aborting its lease; it also prunes level-flow escalations a successful server run stopped reporting, resolves an escalation as a duplicate while a pending approval card targets its PR, closes one whose `workflow:<name>` cause has a successful default-branch run of that workflow that started after the escalation was created, and closes those whose cause a flow run or alert webhook batch reported gone (`PruneCleared`); it never closes a sev1 or owner-only decision as a card duplicate, and never parks one on a fix bead; every escalation a pass leaves open is stamped checked, and `CheckOne` runs the same rules at once on a new or worsened needs-you candidate) and, when configured, `ReleasePRManager` (the `release-prs` slot: drives Release Please PRs of `release-please`-mode repos through `hub_release_prs`, letting a `BEHIND` branch proceed without an update, failing a `CONFLICTING` or `DIRTY` one, running at most one close/reopen CI nudge per head SHA, raising `release-pr-merge` approval cards for major or human-policy merges, merging one PR per repo at a time, and verifying the post-merge release workflow on the merge commit) and, when `Options.ReleasePipeline` is set, `ReleasePipelineManager` (the `release-pipeline` slot: drives the `hub_release_plans` of pipeline-enabled repositories from admission through RC qualification, ingests `rc_qualify.yml` runs and `rc-sandbox-report` artifacts at `main`'s tip via `SyncMainQualification`, reconciles a synced plan under `Host.ReconcileReleaseQualification` via `ReconcilePlanQualification`, runs Ring 0b staging via `DeployRunner.RunStaging`, promotion and the Ring 1 production soak; applies decided `release-plan-approve` and `release-promote` cards; handles soak results through `HandleSoakFailure` and `HandleSoakHealthy`; and is the `AttestationGate` that holds `ReleasePRManager` until a Release Please PR's exact head SHA or forge-verified base commit is qualified) and, when `Options.ReleaseControl` is set, `ReleaseController` (the `release-run` slot, also run after every release approval decision: runs each approved plan of a repository with release control as a persisted release run in `hub_release_runs` and `hub_release_steps`, following the `internal/releasecontrol` step table through merge, `main` CI, qualification and promotion, release, per-archetype rollout, operator steps, soak, fleet and rollback, and binds the run to a `release-control-approve` card when the plan card did not cover the digest of its contents, and applies the approved runs' minimum client version to the dispatcher through `ReleaseClientVersions`; its `PlanAuthorization` is the plan source of closeout, the branch syncer and `ReleasePRManager`, and its `ReleaseControlHooks` change the pipeline manager's cycle cap, promote approval and soak rules for controlled repositories) on server-native adapters, including `ServerUnblockSource`, which reports the parked runs of live clients and the parked drained beads of hub repositories (status `blocked`, or labelled `needs-human` or `claim-replication-halted`) with their open and closed blockers and the open-or-gone state of the PRs they name, beside the dispatcher and closeout runner over the same bare mirrors. It also owns `HubActionRelay` (guarded hub drain admission), `WebhookRegistry` and `DefectWebhookRegistry` (webhook secrets and scope), `SecurityWebhookRegistry` (security ingest webhook secrets and repository scope), `HubSecurityAdapter` (the hosted `security` flow's beads in Dolt, `security-cve-merge` and `security-rotate` cards in `hub_approvals`, `auto_rotate` rotations through `internal/hubrotate`, bare-mirror reads, and the on-demand audit), `HubDefectsAdapter` (wires `DefectsFlow` to every hub repository, its Dolt tracker, the `hubcloseout` bare mirrors for origin correlation, and `PostDeploy`), `DeployRunner` (runs a deploy once its approval is decided, then `PostDeploy`), the DevOps adapters (`ServerDevOpsTargets`, `MirrorDevOpsSLOResolver`, `HubForgeDevOpsSource`, `HubFactoryVelocitySource`, `DoltDevOpsBeads`, `HubDevOpsStateStore`, `MeterDevOpsMetrics`, `DevOpsIngestRegistry`) and `HubRenovateApprovals` (creates and withdraws `renovate-merge` cards in `hub_approvals`, with an SSE `approvals` update). `Host.IngestAlertWebhook` records push alerts in the incident ledger and fans them out to `IncidentSubscriber`s (the hosted defects flow's subscriber among them). The incident engine lives here too: `WatchDispatcher` (routes beadless `WatchJob`s to watcher runners), `WatcherCoordinator` (patrols, blast-radius correlation, Tier 0/1/2, circuit breaker, postmortem, self-monitor, `incident-remediate` cards, and the operator resolve, suppress, run-check and remediate actions), `NotifierHub` (routing, dedup, quiet hours over `hub_notification_log`) and `IncidentEngine` (the late-bound `hubserver.IncidentBackend` adapter over the coordinator) |
| `internal/releasetrain` | Standard-library-only pull-request classification for the release-train gate (Conventional Commit titles; Release Please PRs by title version, with major or ambiguous versions failing closed to `ClassReleaseMajor`), the `DepMatcher` for dependency-update PRs, and the release-plan and readiness checks (`CheckActivePlan` over an `ActivePlanGate`, `CheckReadiness` over a `ReadinessGate`) that `hubcloseout.CheckMerge` applies. It also holds the release-control merge authority (`PlanAuthorization`, `CheckPlanAuthorization`, `CombinedReviewRequired`) and the shared run-scoped hold decision (`Hold`, `CheckHold`) |
| `internal/releaseplan` | Pure decision logic of the release pipeline, with no I/O and no dependency beyond the standard library and `internal/releasetrain`: the deterministic risk scorer (`ScoreCandidate` sorts a candidate into the `patch`, `batchable` or `solo` train), the `go/parser` detector of `internal/hubstore/migrations.go` version collisions, the shared `release-plan-approve` and `release-promote` approval card contracts, `lotan.release.sandbox/v1` sandbox-report parsing (`ParseSandboxReport`), manifest-and-changelog path checks (`AllowedReleasePRFiles`, `ReleasePRChangesOnlyManifestAndChangelog`), and the `lotan.release.readiness/v1` attestation, which `AttestationSatisfied` accepts only for the exact SHA passed to it (passed, or waived by an admin with a reason). `NewReadinessGate` and `NewBaseReadinessGate` build the gate `CheckMerge` enforces |
| `internal/releasecontrol` | Pure decision logic of supervisor release control, with no I/O and no dependency beyond the standard library, `internal/hubversion` and `internal/releaseplan`. It owns the `lotan.release.control/v1` plan contents (`Parse`, `Validate`, `CheckApprovable`) and the approval `Digest`. It also owns the per-archetype step table (`Steps`), the run state machine (`CheckRun`), the next-action rule (`Next`) and the failure, rollback, CI-rerun and retry stop rules (`OnFailure`, `CanRollBack`, `DecideCI`, `CheckRetry`), and the run state in which an operator step may run (`OperatorStepState`). Everything fails closed: unknown fields, undeclared coupling, changed approved contents and foreign retry changes all refuse or stop. `internal/hubserver` uses it to check release step claims and plan approval refusals; `internal/releasesoak` and `hubsupervisor.ReleaseController` consume it |
| `internal/releasesoak` | Soak measurement and evaluation for supervisor release control, importing only the standard library and `internal/releasecontrol`. It defines the signal-reader interfaces (`Sources`), pre-rollout baseline capture (`BaselineAccumulator`, `CaptureBaseline`), minute-by-minute evaluation (`Evaluator`), and supervisor `ApplyExtend` and `ApplyFail` actions. Missing data never passes: unreadable signals block `OutcomeHealthy`, extend the soak after 10 minutes, and escalate at twice the planned length. It writes no database state (`MarshalState` and `MarshalBaseline` target `hub_release_runs`); `hubsupervisor.ReleaseController` supplies the sources and persists the result |
| `internal/releasegolden` | Two-tier Golden Bug-Bead Regression engine over `internal/bench` (`.agents/benchmarks/release-regression/`): Tier A zero-LLM deterministic binary replay under a 5-minute ceiling (`RunTierA`), deterministic risk/component/recency slicing and fail-closed USD-capped Tier B agentic replay (`SelectTierBSlice`, `RunTierB`), task auto-scaffolding (`ScaffoldTask`), and graduation (`GraduateTask`) |
| `internal/releaseqa` | Layer 2 context-isolated, repo-read-only, diff-scoped `qa-breaker` RC QA (`Run`, `ParseVerdict`, `lotan.release.qa.run/v1`) over `internal/evalcore`: probes a booted RC `lotan-server` with an ephemeral token under a 15-minute ceiling and optional USD cap, and enforces a clean working tree and strict verdict allowlist |
| `internal/hubdeploy` | Trusted deploy executor: runs only adapters from the server's own `--supervisor-config`, and runs argv without a shell under a scrubbed environment. A deploy (`Execute`) refuses on `deploy_hold`, a commit outside the default branch (`VerifyCommit`), a missing approval that no live blanket deploy grant covers, or a failed Vault pre-flight (`VaultPreflighter`, `MergePreflightSpecs`, `ErrVaultPreflightFailed`, run before minting any adapter Vault token or executing the command). An adapter may also declare a verify command (`ExecuteVerify`, a read-only post-deploy check), a rollback command and a soak window. `ExecuteRollback` is the emergency path: it ignores `deploy_hold` and approval, restores the previous deploy SHA, then re-runs verify. A rollback that does not verify comes back as `FailedRollback` for the caller to escalate |
| `internal/hubrotate` | Trusted credential-rotation executor: runs one `[security.rotation.rules.*]` rule from the server's own `--supervisor-config` through a Vault-native backend (`vault_kv_v2`, `vault_approle`, `vault_lease_revoke`) or an `adapter` command, then the adapter's `verify_command`; a Result's status stays within the `hub_security_rotations` enum (a failed verification is `failed` with `VerifyPassed` false). Like `internal/hubdeploy`, it takes last run, approval state and force as `Request` inputs and opens neither the hub store nor the HTTP layer; `internal/hubserver` and `internal/hubsupervisor` call it and record each result in `hub_security_rotations` |
| `internal/defects` | Pure-Go escaped-defect core: the `lotan.defect.{event,origin,evidence,retro}/v1` schemas, redacting webhook normalization for ten vendor sources, fingerprints, deterministic circuit breakers (repro gate, repo caps, soak collapse, storm, recurrence, failed rollback), sanitized evidence, and Tier-2 guardrail eligibility; `DefectsFlow` in `internal/supervisorflows` consumes it |
| `internal/supervisorflows` | Deterministic supervisor flows (closeout, renovate, alerts, chores, unblock, deploy, defects, devops, self_release, security) that run without an LLM wake. `Classify`, `IsOwnerDecisionKind`, `Subject`, `Cause` and `Worse` (`severity.go`) derive an escalation's severity, owner-decision status, subject, cause and worsening from wake facts, and a flow reports a cause it saw disappear through `Env.ClearCause` (`FlowReport.Cleared`). `ChoresFlow` raises one `chore-overdue` wake per overdue `human-chore` bead, whose due date `lotan supervisor bead create --due` stamps in `metadata.due_at`. `DevOpsFlow` detects CI, test, cache, and flake regressions and SLO breaches over a `DevOpsStore`, and caps its open `devops-velocity` beads per repository. `DefectsFlow` persists through the `hubstore` defect tables and `hub_flow_state`, attributes each deployed defect to its originating epic through the `DefectsOrigins` port (`lotan.defect.origin/v1`: the soak's deploy bead, a deploy bead whose approval attestation names the commit, or the deployed merge commit's subject, each confirmed in the tracker and walked to an epic, else `legacy-unattributed`), files forward-fix beads with a non-blocking `caused-by` edge to that origin, and applies the `internal/defects` breakers before any drain. `RenovateFlow` files `renovate-fix` beads with `gate:ready-pr`, raises a `renovate-merge` approval card through its `RenovateApprovals` interface for a guardrail-blocked PR or a green major PR (unless `auto_merge_majors` is enabled and `ClassifyStatefulOrLiveMajor` admits it), pinned to repo, PR number, head SHA, merge method and gate, and withdraws a pending card once its PR closes, merges, or moves to a new head. It merges nothing while `RolloutHold` or `ReleaseOwnerHoldAll` is set, and never merges a `RenovateTarget`'s owner-held PRs (`ReleaseOwnerHeld`, `ReleaseOwnerPRs`, plus Release Please PRs). `CloseoutFlow` never merges `renovate/*` branches. `UnblockFlow` raises an actionable `park-resolved` wake for a parked bead whose recorded prerequisites have all resolved, or an escalate `parked-needs-human` wake (`ParkedNeedsHumanWake`) when `ParkAwaitsOwner` holds; it never unparks the bead itself. With `auto_admit_blockers` it drains an eligible open upstream blocker, but holds back one carrying a consent label (`no-auto`, matched as a label token), one whose labels its source could not read, and one a person removed from the drain after the flow saw it in the drain (each drain entry it adds or sees is remembered in its supervisor counters); each held blocker raises one escalate `blocker-held` wake, and only a person drains it. `ParseReleasePRApprovalDetails` and `ReleasePRApprovalID` define the pinned payload and deterministic card ID for `release-pr-merge` approvals. `SecurityFlow`, enabled locally by `[supervisor.security]` and on the hub by `[flows.security]`, polls GitHub Dependabot and Secret Scanning alerts into a `SecurityStore`, triages CVEs at or above `min_severity` against fix PRs (fast-tracking none blocked by a `SecurityTarget`'s release train or admin release owner, failing closed when either record is unreadable), contains secret leaks, runs scheduled rotations and files the opt-in AppSec audit bead. Its `SecurityApprovals` (`security-cve-merge`, `security-rotate` cards) and `SecurityRotator` seams are nil in the local supervisor and backed by `HubSecurityAdapter` on the hub; with `poll_github = false` the hub runs it webhook-only, without a forge |
| `internal/supervisorforge` | The supervisor's write boundary (head-SHA-pinned merge, pull-request edits, release reads), implemented by `gh` in the local supervisor and by `internal/hubforge` on the hub; the scheduler never imports it |
| `internal/supervisorrun` | The supervisor runtime: harness drivers (`AgyACPDriver` over `internal/agyacp`, plus `pi`), `runtime-state.json` (`Store`, `EscalationStore`), and `HubBridge` (`SupervisorConnect` wakes, `FleetTarget` handoff, and cached `RuntimeState.ReleaseRuns` rollout-outage escalation) |
| `internal/hubpb` | Generated protobuf code (gitignored) |
| `internal/webview`, `internal/hubui` | The board view the client pushes; the embedded dashboard (including the needs-you escalations — sev1 alerts and owner-only decisions — shown apart from the supervisor digest, the per-repository and supervisor Release PRs panels and `release-pr-merge` approval cards, refreshed by `release-prs` and `approvals` SSE events, the per-repository Velocity screen over the DevOps read routes, refreshed by `devops` SSE events, the read-only per-repository Security tab over the security read routes, refreshed by `security` SSE events, the per-repository Incidents tab over the incident and watcher routes (check health, runner-offline alert, blast-radius grouped incidents, timeline drawer, operator Resolve, Suppress and Run check), refreshed by `incidents` SSE events, `incident-remediate` approval cards beside the other pending approvals, and the overview and per-repository deploy authorization panel, refreshed by `deploy-auth` SSE events) |
| `internal/watcher` | Neutral incident-response watcher core used by `lotan-server` and `lotan watcher`: the `lotan.watcher.job/v1` watch job spec (`JobSpec`, `JobKind*`), the seven plugin interfaces (`ProbePlugin`, `LogQueryPlugin`, `MetricQueryPlugin`, `SilencePlugin`, `ChangeProvider`, `RemediationPlugin`, `NotifierPlugin`), `RunnerOnlyPlugin`, thread-safe `Registry`, fail-closed `ParamSchema` allowlist, `SecretResolver` (`DefaultSecretResolver`), redaction and `<untrusted-flow-data>` framing (`ScrubText`, `ScrubSummary`, `ScrubEvidence`, `FrameUntrustedData`), dial-time SSRF guard (`SSRFGuardDialContext`, `NewSSRFGuardedHTTPClient`), `StandaloneEngine` (`standalone.go`, single-process patrol, silence, topology grouping, local `hub_incident_actions` approvals via `DecideLocalAction`, and notifications over local SQLite), and `RunnerClient` (`runner_client.go`, gRPC `watcher-runner` daemon with heartbeats, reconnects, local `secret_ref` resolution, and `ExecuteWatchJob`) |
| `internal/watcher/builtin` | Compiled-in watcher plugins registered by `RegisterAll` (`lotan-server` registers only the notifiers; `lotan watcher` registers all eight): `HTTPPlugin` (HTTP/JSON probes and `*arr` remediations), `PromQLPlugin`, `LokiPlugin`, `AlertmanagerPlugin`, pure-Go Kubernetes REST `K8sPlugin` (no `client-go` or `kubectl`), and SSRF-guarded `DiscordNotifier`, `SlackNotifier`, and `WebhookNotifier` |
| `internal/watcher/extplugin` | External watcher plugin adapters: `HTTPPlugin` (`external-http`, registered by `lotan-server` for external notifiers, `lotan.watcher.plugin.req/v1` / `lotan.watcher.plugin.resp/v1`) and runner-only `ExecPlugin` (`external-exec`) and `MCPPlugin` (`external-mcp`) |

### Asset suite and tooling

| Package | Owns |
|---|---|
| `internal/payload`, `internal/install`, `internal/update` | The embedded payload, its install scopes, and verified self-update with pre-upgrade snapshots, post-swap health and soak probes, and automatic rollback; hub fleet-target following |
| `internal/adapters`, `internal/overlay`, `internal/tiers` | Harness adapter rendering, layered overlays, and the agent tier ladder |
| `internal/telemetry`, `internal/journalotel`, `internal/sessiontrace` | OTLP providers, bounded-cardinality fleet metrics (`lotan.fleet.*` in `fleet.go`), journal-to-log mirroring, and run spans |
| `internal/audit` | Structured, secret-redacted fleet audit log (`lotan.fleet.audit/v1`) emitted by `internal/harness`, `internal/throttle`, `internal/scheduler`, and `internal/worker` to OpenTelemetry logs (the package also provides a `0600` rolling NDJSON `FileSink` library sink, not yet wired by the scheduler) |
| `internal/skillaudit`, `internal/personaaudit`, `internal/contextaudit` and their `*lint`, `*test`, `*eval`, `*std` siblings | Offline audits and eval harnesses for skills, personas, and context files; `internal/skilleval` owns pre-run cost estimation (`Estimate`), reuse verification, and the shared evidence store (`GitEvidenceStore`) |
| `internal/evalbudget` | Epic skill-eval budget ledger over `internal/beads`: `eval_budget_usd` metadata, append-only `lotan.skill.eval.spend/v1` comments (`hold`, `settle`, `approve`, `set-budget`), and parent-epic scope resolution (`ResolveScopes`) |
| `internal/researchstd` | Embedded research-source catalog (`sources.toml`) cited by the `skill`, `persona`, `context`, and `spec` standards manifests behind `lotan standards status` and `lotan standards check` |
| `internal/specstd` | Embedded spec-authoring standards manifest (`standards.toml`), hydrated from `internal/researchstd`, and fail-closed `.agents/spec-standards.toml` overlay loader (`Resolve`, `Load`, `Merge`) that only tightens limits and rules; backs `lotan spec standards` (`lotan.spec.standards/v1`) |
| `internal/speclint` | Static structural and hygiene linter (`Lint`) behind `lotan spec lint` for canonical OpenSpec files (`openspec/specs/**/spec.md`) against the locked `specstd` rules (required sections, unique requirement titles, required scenarios, valid relative links, path and secret leaks, and kebab-case paths); confines bounded reads to the repository root with `os.Root`, runs offline without executing commands, and reports `lotan.spec.lint/v1`. `internal/speclint/python_lint_parity_test.go` locks `.lotan/scripts/spec_check.py` structural lint findings and exit codes to `internal/speclint` |
| `internal/specaudit` | Offline spec auditor (`Audit`) behind `lotan spec audit` over `internal/speclint` and the resolved `internal/specstd` manifest (including `.agents/spec-standards.toml` overlays); checks locked and advisory spec, domain `README`, and TOML waiver-file rules (auto-discovering `waiver_file` from `.agents/lifecycle.toml` `[spec_tests]` or `.agents/spec-waivers.toml`), refuses unrecognized machine checks, attaches hydrated `internal/researchstd` rubric criteria when requested, and reports `lotan.spec.audit/v1` |
| `internal/spectrace` | Offline, language-neutral spec-to-test traceability behind `lotan spec check`: OpenSpec `### Requirement:` headings (plus active change deltas) against `@spec-ref:`/`@spec-waiver:`/`@spec-drift-reviewed:` test comments, Go `itest.Register` `SpecRefs` and a TOML waiver file, checked both ways under the lifecycle `[spec_tests]` policy; reports `lotan.spec.check/v1`. `.lotan/scripts/spec_check.py` (bundled in `payload.tar.gz` and exported or drift-checked by `lotan spec export-checker`, `lotan.spec.export-checker/v1`) mirrors comment-based traceability and adds core structural spec lint in zero-dependency Python 3.11+ for repositories without `lotan`. `internal/spectrace/python_parity_test.go` locks its traceability findings and exit codes to `internal/spectrace` |

## 4. Cross-cutting contracts and error-handling strategy

### Recovery by replay

Every tick is a full reconciliation. It compares the world with the journals
and emits only the difference. Nothing lives in memory between ticks. A killed
conductor restarts with the same knowledge, and `internal/reload` reuses this
property to re-exec the loop when its binary changes.

### Worker replacement

The tick's worker-health phase replaces a worker that fails without
reporting an exit while its pane stays open. `internal/watchdog` judges two
shapes:

- **Crashed.** The recorded wrapper pid is gone (`ESRCH`), and no
  `worker.finished` or `worker.failed` arrived within
  `guardrails.dead_worker_grace_seconds`. The pid is probed only when the run
  has a spawn token and `worker.started` arrived for the current attach.
  Adopting a pane with a different wrapper clears the predecessor's pid in the
  fold, so a dead predecessor never reads as this pane's crash.
- **Unresponsive.** An ACP worker's `worker-heartbeat.json` for the current
  spawn token has not advanced for `stall.grace_seconds`, and the worker shows
  no other sign of activity. A rate-limited worker is never unresponsive, and
  a heartbeat without a readable stamp is never stale.

Before acting, the scheduler re-checks the run against its freshly read
journal. A worker that reported its exit after the board snapshot is left to
the dead-worker and reap phases.

The scheduler then journals `run.respawned` (`by: watchdog`) and ends the
pane. Revive re-dispatches the run with a fresh spawn token. The journal
bounds replacements per episode. In these cases the scheduler instead
journals `run.exhausted` (reason `worker-watchdog`), and park hands the run to
a person:

- The next failure after the bound.
- A run at a merge or deploy step, or with revive off.
- A pane the scheduler refuses to end: the home pane, or a pane that is not
  one of this fleet's worker panes. No `run.respawned` is written, so the run
  is never stranded behind a pending replacement.
- A pane ended for replacement that is still open after a five-minute grace
  (`workerReplacementGrace`), for example a close that silently did nothing.

The watchdog treats an inconclusive probe as alive: replacing a live worker
discards work in flight. Reported exits stay with the dead-worker phase,
vanished panes with revive, and fully silent panes with the spawn-budget
backstop. See [the input-failures reference](./docs/scheduler-input-failures-2.md).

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
- `internal/acceptance.CheckMergeGate` returns a `*BlockedError` that wraps
  `ErrAcceptanceBlocked` and carries a stable reason (`acceptance_missing`,
  `_running`, `_remediating`, `_stale`, `_escalated`). It fails closed: only a
  passed verdict or an admin waiver for the exact 40-hex head SHA satisfies
  it. An invalid or unparseable worker report escalates instead of passing.
- `lotan devops check` exits 0 on a pass or when `[devops]` is disabled, 1 on
  an SLO breach (or open regressions with `--fail-on-regression`), and 2 on
  usage, config, parse, or store or hub read errors. It sees no runner speed,
  so this repo's CI treats its exit 1 as a warning. The Tier-1 wall-clock gate
  runs later in `.github/workflows/ci.yml` and scales suite time by a
  same-runner suite-like probe (spawns, file writes, and SQLite writes). It
  warns on the normalized ceiling without retrying and fails only above the hard
  stop (see [the testing reference](./docs/testing.md)).
- `internal/worker/retry.go` (`ClassifyError`, `RetryPolicy`,
  `RunACPWithRetry`) classifies harness and session errors into `transient`
  (`rate_limit`, `overloaded`, `timeout`, `connection`, `startup_eof`) or
  `fatal` (`auth`, `config`, `invalid_argv`, `sandbox_refusal`, `canceled`,
  `unknown`). Unrecognized errors and mid-run stream closes after progress fail
  closed as `fatal`. Transient errors retry with capped exponential backoff and
  equal jitter (default 4 attempts, 1 s base, 30 s max). Retries honor context
  and signal cancellation and scrub secrets from single-line diagnostics.
- `internal/process` caps each captured stream at 64 MiB and kills the process
  group on timeout. `Describe` bounds failure text.
- `internal/cli` maps outcomes to exit codes: 0 success, 1 a conductor tick
  failed, 2 usage or configuration refusal. `init` and `update` exit 1, writing
  nothing, when the home path needs shell quoting
  (`install.UnsafeCoreRootError`).
- `internal/subagent` returns `ErrUsage` for invalid inputs or unknown
  personas, and `lotan subagent` exits 2 without invoking a model. Subprocess
  or runtime failures exit 1; timed-out runs record `exit_code` 124 in
  `lotan.subagent.run/v1`. `ServeMCP` returns JSON-RPC errors for protocol
  errors and sets `isError: true` on tool failures or non-zero `exit_code`.

### Fail closed

- Checkout retirement (`install.RetireCheckoutInstall`) removes only files
  `git ls-files --others` reports, and never touches the Lotan source
  checkout. While a run of the repository is live it removes nothing and
  reports the files as deferred. The liveness check (`hasLiveRun` in
  `internal/cli`) fails closed: an empty state directory, an unreadable runs
  directory or board, or a configuration that does not load counts as live.
- Legacy home-root core retirement (`install.RetireLegacyUserCore`, run by a
  user-scope reconcile) removes a file under the old `~/.lotan/` core
  directories only when the file is an unedited copy. Its bytes must equal the
  current payload entry, carry the generated marker, or match a digest in the
  `internal/install/legacy_payload_sha256.txt` list of released files. The
  list is frozen at v0.21.0, the last release whose user install wrote the
  home-root core, so a new release tag needs no update to it.
  It keeps and reports every other file and every symlink. `lotan verify`
  lists a kept file (`Report.LegacyUserCore`, check `legacy-user-core`) as a
  warning, never a failing finding, so `update.ProbeHealth` does not roll an
  update back over a user edit; drift under `~/.lotan/user-assets` still fails.
- An eval trial refuses (`ErrRefused`) before any model call when its sandbox
  cannot run: `Preflight` probes the backend, and any OS other than Linux
  or macOS is refused.
- A requested sandbox that cannot be provided is an error. Network
  `isolated` is refused on macOS Seatbelt, which has no per-process network
  namespace, and on Linux when `pasta` is missing. For `Spec.Harness == "agy"`,
  `internal/sandbox` refuses to start when `Spec.AgyAppDataDir` is missing,
  relative, symlinked, or overlaps `~/.gemini`. It also refuses any allowlist
  entry or `~/.pi/agent/auth.json` whose symlink dangles, escapes its root, or
  targets a private app root or server token.
- While a monitored mount stays below the disk hard floor after reclaim, the
  scheduler starts no new spawn and accepts no hub-worker lease. It never
  kills, signals, or parks a running worker. The hold lifts only when free
  space recovers past the hard floor plus hysteresis.
- Per-harness runtime bundle verification fails closed when any required file
  is missing or empty: `internal/payload/gen` checks all `archive.HarnessBundles`
  entries via `archive.VerifyHarnessBundles`, and `internal/cli/verify_cmd.go`
  checks each configured harness via `payload.HarnessBundle`.
- Dual-family `agy` quota observation (`conductor.AgyUsage.ObservationForFamily`
  in `internal/conductor/agy.go`) tracks `gemini` (`gemini-5h`, `gemini-weekly`)
  and `claude` (`3p-5h`, `3p-weekly`) independently. Once a family has been
  observed, a stale or absent window holds or halts only that family
  fail-closed and never affects the other.
- Config load refuses, with exit 2, a worker harness configuration it cannot
  honour: a `usage.auth_keys` provider that no listed harness serves
  (`config.ProviderHarnessCompatible`: the `agy-gemini` and `agy-claude`
  providers need `agy`, every other provider a non-`agy` harness), an `agy`
  provider whose family the layered `agy-tiers.toml` does not define, and any
  positive `[usage.api_budget]` cap while `agy` is listed, because the
  Antigravity subscription cannot be metered against a hard budget.
- **ACP server requests.** `agyacp.Client` (`internal/agyacp`) cancels every
  `session/request_permission` request from `agy acp` and returns JSON-RPC
  method-not-found (`-32601`) for other server requests. `StderrRing` scrubs
  configured secret literals and `internal/redact` patterns, and drops any
  truncated leading line so a split secret never survives rotation.
- **In-pane subagent failover.** `subagent.Run` (`internal/subagent`) fails
  closed (`ErrUsage`) on invalid requests, unknown personas, or unreadable tier
  ladders without spawning a subprocess. A malformed `LOTAN_SUBAGENT_CONFIG`
  fails closed (`ErrUsage`, exit 2) in `subagent.ParseConfigEnv` without echoing
  the value. Inside a worker sandbox (without `--config` or `LOTAN_CONFIG`),
  `lotan subagent` treats an unreadable `~/.lotan` layer as absent
  (`Request.TolerateUnreadableHome`). For cross-family Claude reviews, it
  walks `[antigravity] claude_review_order` (`agy-3p`, `pi-anthropic`). It
  skips a backend with no binding, no binary, or a halted quota snapshot
  (`throttle.AgyLimits` or Anthropic rotation at 95%). It fails over only on
  rate limit, quota exhaustion, missing binary, or `pi-anthropic` auth failure.
  Timeouts and other non-zero exits return directly without failover. When
  every Claude backend is unavailable or exhausted, it degrades to `agy-gemini`
  with `degraded: true`, `cross_family: false`, and every attempt recorded.
- `lotan update` verifies the checksum before it executes a candidate binary,
  and never downgrades.
- **Self-update rollback.** `update.Apply` refuses any candidate at or below
  the version pinned in `hold.json`, and refuses every upgrade while the hold
  records a failed rollback; an unreadable hold also refuses. It captures a
  snapshot before the first rename, and a failed capture aborts the swap.
  Post-swap health or soak probes (`ProbeHealth`) check version, user-scope
  `lotan verify`, and optional server `/healthz`. On failure, `Rollback`
  restores the snapshot (checksums first, `lotan-server` before `lotan`),
  re-reconciles user assets with the restored binary, and pins the failed
  version. Both `ProbeHealth` and `Rollback` run child commands in isolated
  temporary directories with a scrubbed user-scope environment
  (`update.UserScopeEnv`), so repository selectors cannot redirect them. Before
  the restored binary reconciles user assets, `Rollback` calls
  `install.ClearUserGeneratedAdapters` to remove marker-bearing generated user
  agent adapters without following symlinks, leaving unmarked files untouched.
  `Rollback` detects whether a restored pre-unification binary still needs
  `--user`, fails closed if reconcile leaves user scope, and reports
  `AssetsReset` only when a reset occurred. If asset reset or post-rollback
  verification fails, `hold.json` records a failed rollback and blocks further
  upgrades until an operator removes it. `ReleaseWatch` reports a hold or
  rollback and stays on its current version. `SelfReleaseFlow` in
  `internal/supervisorflows` snapshots before install and rolls back when
  user-scope `lotan init --yes` or `lotan verify` fails after it.
- **Hub fleet follow.** `update.Follower` refuses a target, changing nothing,
  when it names a host setting off the compiled list in
  `internal/lifecycleconfig` (only `acceptance.mode`) or an older version
  that is not a rollback onto one of the host's own snapshots. Order up: every
  loop drains (`hubclient.Drain` advertises zero free slots), the one process
  holding the updater lock calls `update.Apply` with the pinned version, each
  loop restarts onto the new binary through its reload watch, the host
  settings are written, and only then do loops take leases again; the
  supervisor re-execs last. Order down: every loop drains, the settings are
  removed, and `update.Rollback` restores the target version's snapshot. A
  marker scan that cannot list the directory or read a live process's marker
  blocks the update. A failed update leaves the host on its version and
  resumes leases; a failed rollback keeps every loop drained and logs
  `ESCALATE` for an operator, and while `hold.json` keeps `failed_rollback`
  no later generation moves the host. A new `hubclient.Drain` drains until
  the follower's first step, so a restarted loop takes no lease before it
  read the host's state. An unreadable `fleet-target.json` stops no work,
  and the next offer replaces it.
- **Blanket deploy authorization.** The deploy route and the hosted
  `DeployRunner` (`internal/hubsupervisor`) read `deploy_hold` and the
  repository's blanket grant last, after the tracker and approval-store
  reads, just before `Execute`; a hold seen on the first read keeps the
  deploy refused even if it lifts before the last one, and a grant that
  turned live after the guardrail reads were skipped does not apply. A
  person-approved deploy skips the grant's tracker reads. A live grant stands
  in for a missing approval, but `deploy_hold` always overrides it (`409`),
  and it never overrides an operator's rejected deploy card. The grant binds
  to the named bead through one check, `hubserver.BlanketDeployRefusal`,
  shared by the route, `DeployRunner`, and `DeployFlow` (through
  `hubsupervisor.NewBlanketGuard`, before it settles a card under a grant and
  before it dispatches one settled earlier): it applies only to an open,
  unblocked, `deploy`-labelled bead at a named commit, and not while another
  bead's deploy card for the same adapter and commit was rejected or is for a
  guarded or unreadable bead; the `deploy.exec` audit's `blanketRefused`
  names the reason. A card `DeployFlow` settled under a grant counts as the
  grant, not a person's approval, so it lapses when the grant does. A newer
  card for the same bead, adapter and commit governs instead
  (`hubserver.DeploySuccessor`): `DeployRunner` then refuses the settled card,
  and the route, when a settled card is refused, opens one fresh pending card
  for a person. Release ownership is re-read just before the route's
  executor, and an unreadable `never_unattended` token list refuses the
  runner's grant. `DeployFlow`, the deploy route
  and `DeployRunner` share one label check
  (`supervisorflows.UnattendedLabelGuardrail`): a grant never stands in for a
  person on a `needs-spec`, `needs-human` or `never_unattended` bead, and a
  bead whose labels cannot be read gets no grant (fail closed). A grant never
  satisfies a release pipeline, `release-control-approve`, `release-pr-merge`,
  `security-cve-merge` or `security-rotate` card: the deploy route accepts only
  a `deploy` card, so a CVE fast-track merge or a credential rotation never runs
  under a grant. It runs no deploy, on the route or hosted, while an admin owns
  the release or `release_hold` is set (a person's hold or a release run's
  freeze after a failed soak). `lotan drain deploy-auth` grants and revokes
  through the hub's admin `deploy-auth` routes when the repository is on a hub,
  and otherwise journals `deploy_auth.granted` and `deploy_auth.revoked` in the
  `_scheduler` run, which the local `DeployFlow` reads. It refuses to grant or
  revoke inside a worker pane (`LOTAN_RUN` set). A grant or revocation whose
  audit
  row cannot be written answers `500`. A failed `DeployAuthState` evaluation
  pushes nothing to workers; the hub logs a warning and the next push
  retries.
- **Post-deploy rollback.** The deploy route and `DeployRunner` both hand a
  successful hub deploy to `PostDeploy` in `internal/hubserver`. It acts only
  when the adapter declares a verify command or a soak window. When the verify
  command fails, it runs the rollback command at the previous commit and sets
  `deploy_hold` and `release_hold`. The rollback ignores caller cancellation.
  The holds stay set whether or not the rollback verifies, and the deploy
  route answers `502`. A hosted `defects` flow then files a forward-fix
  defect.
- **Defect rollback halt.** When a soak rollback fails, from the `defects`
  flow or from `PostDeploy`, the soak is marked `rollback_failed`. The flow
  halts every autonomous defect action for that repository and wakes
  `defect-rollback-failed`. The halt lives in `hub_flow_state` and lifts only
  on an explicit operator resume (`POST /api/v1/repos/{repoId}/defects/resume`
  on the hub).
- **Release pipeline opt-in.** Repositories without `[release_pipeline]`
  enabled (`Options.ReleasePipelineEnabled` nil or false) are unaffected on
  merges, Release Please PRs, approvals, and deploys. Write calls to the
  release-plan, qualification, and promotion routes (and approving
  `release-plan-approve` or deciding `release-promote` cards) answer
  `409 release-pipeline-disabled` and audit `denied`. Read routes stay open.
  `Options.ReleasePipelineRequireAttestation` gates Release Please merges
  separately for opted-in repositories.
- **Release attestation hold.** For a repository whose release pipeline
  policy requires attestation, `ReleasePRManager` asks the `AttestationGate`
  (`ReleasePipelineManager.CheckReleasePR`) before it merges or raises a merge
  card. It first supersedes non-waived qualifications of that component pinned
  to any other head; waived rows and rows of a head a `promoting` or `soaking`
  plan is pinned to are never superseded. The PR stays `held` until the
  effective qualification of its exact head SHA (an admin waiver of that head
  when one exists, else the latest row) passed (with Ring 0b staging when the
  plan requires it) or holds an admin waiver, no governing plan is `frozen` or
  `cancelled`, and, for a solo plan or a major bump, the `release-promote`
  card for that head is approved (an admin's direct promotion of a
  promote-approval plan at that head counts as the approval). When the PR head
  lacks its own qualification, both merge gates also accept a Release Please PR
  on its base commit's qualification if `hubserver.VerifyReleasePRBaseCommit`
  (`ReleasePRContentForge`) confirms from the forge that `baseSHA` is a full
  commit SHA matching the base branch tip and the PR changes only
  `.release-please-manifest.json` and the changelog allowed by
  `release-please-config.json` read at `baseSHA` (never `headSHA`); any missing
  input, stale base, disallowed or unsafe path, or forge error fails closed. Both merge gates
  (this one and the hub's `POST /api/v1/repos/{repoId}/prs/{number}/merge` route) consider only the plans
  of the PR's component and component-less plans
  (`hubserver.ComponentReleasePlans`), and resolve first the `promoting` or
  `soaking` plan whose approved promote card names the head
  (`hubserver.ApprovedReleasePlanForHead`), so a newer plan never displaces the
  head a person approved. A `frozen` or `cancelled` plan, whether the one the
  qualification names or the component's active plan, holds the head
  (`hubserver.ReleasePlanHeld`). A gate read error also holds the row. The same `ReleaseReadiness` gate rides the merge request
  into `hubcloseout.CheckMerge`. Recording a qualification
  (`POST /api/v1/repos/{repoId}/release-qualifications`) requires a full 40- or
  64-hex commit SHA, refuses client-supplied `waived` or `superseded` statuses,
  and answers `403 qualification-waived` if a non-admin tries to modify a waived
  row.
- **RC qualification workflow.** `.github/workflows/rc_qualify.yml` guards every
  job to `refs/heads/main`, so `.github/workflows/release.yml` (`workflow_call`)
  never widens its `lotan-release` Vault OIDC role to pull-request branches.
  Push runs skip `rc_tag` unless repository variable `LOTAN_RC_QUALIFY_ON_PUSH`
  is `'true'`, and every downstream job requires
  `needs.rc_tag.result == 'success'`. `workflow_dispatch` on `refs/heads/main`
  runs regardless of that variable. `rc_sandbox_layer1` runs the deterministic
  stack and Tier A Golden replay (`internal/releasegolden`). `rc_agentic_layer2`
  fails closed when `run_agentic_qa` or `run_tier_b` is true without
  `LOTAN_RC_LLM_API_KEY`, and skips cleanly otherwise. When the key is present,
  it boots an ephemeral loopback RC `lotan-server` and runs
  `lotan release qualify --layer 2` (`internal/releaseqa` and Tier B
  `internal/releasegolden`). `internal/releaseqa.Run` refuses missing approval,
  endpoint, or probe token, timeouts above 15 minutes, and unpriced or exceeded
  USD caps. It also fails closed on any repository working-tree or `HEAD`
  mutation, any `must-fix` finding, or output outside `ParseVerdict`'s strict
  allowlist. `rc_attest` runs after
  Layer 1 completes and posts `lotan.release.readiness/v1` to
  `POST /api/v1/repos/{repoId}/release-qualifications` when hub credentials are
  set. It exits non-zero if Layer 1 or Layer 2 failed. For release-controlled
  repositories, the hub also ingests `rc_qualify.yml` runs at `main`'s tip
  directly through `internal/hubforge`
  (`ReleasePipelineManager.SyncMainQualification`), reading workflow runs, jobs,
  and the bounded `rc-sandbox-report` zip artifact (`lotan-rc-sandbox-report.json`,
  4 MiB zip / 2 MiB entry limits, symlink and path-traversal checks) without
  requiring hub credentials in GitHub Actions. Ingestion records `run_attempt`
  on the readiness document and never overwrites a waived row or downgrades a
  recorded pass on re-run. It re-reads a higher attempt of the same run ID and
  treats a queued or running higher attempt after a recorded failure as pending.
  Only `hubforge.ErrArtifactNotFound` or an unparsable report defaults
  `database_rollback` to `unproven`; other artifact read errors fail the sync so
  the next pass retries. `ReleaseController` reconciles a newly synced plan
  through `Host.ReconcileReleaseQualification` under the `release-pipeline` flow
  slot (returning immediately when another pipeline pass already holds the
  slot). Layer 1's advisory
  `pg_downgrade` stage runs `v(N-1)`, the RC, `v(N-1)` and the RC on one
  Postgres database and checks that no row is lost. Only a pass sets the
  sandbox report's `database_rollback` to `proven`; a failure leaves it
  `unproven` and never fails the RC. See
  [the release pipeline reference](./docs/scheduler-release-pipeline.md).
- **RC cycle cap.** `ReleasePipelineManager` follows a plan's most recently
  started qualification, so a fix commit's RC replaces an older head's at any
  cycle number. It counts each failed RC qualification once, files and drains
  a repro-first bug bead, and returns the plan to `active` for a fix. After at most `MaxRCCyclesCeiling` (2) cycles, or
  fewer by policy or plan, the plan goes `needs_human` and wakes
  `rc-qualification-exhausted`; automated cycles stop until a person fixes the
  head or an admin waives the RC. A failed Ring 0b staging deploy fails the
  qualification. Staging still refuses on `deploy_hold` or a missing approval,
  and only a person's `release-plan-approve` decision counts as one; a refused
  staging deploy leaves the qualification open and wakes
  `release-staging-blocked` instead of using a cycle.
- **Release soak freeze.** Failed soaks are never gated on release ownership.
  `HandleSoakFailure` fails closed first: it sets `release_hold` and
  `patch-only` and freezes queued plans (`hubserver.FreezeQueuedPlans`, each
  move checked against the transition table and written conditionally) before
  anything else. The current Ring 1 promotion has one definition for the hub
  routes and the manager (`hubserver.IsCurrentRing1`): no other Ring 1
  promotion of the same repository and component, of any plan, started later
  and could have rolled out. Automatic rollback runs through `hubserver.PostDeploy` only for
  the current Ring 1 promotion of that component while it is `soaking` or
  `deploying` and its own linked deploy soak (`SoakID`) is still running
  (`soaking` or `verifying`). It never falls back to another soak ID. An empty
  `SoakID`, unreadable or cross-repo soak, missing rollbacker, or unverified
  rollback records `rollback_failed` (filing the fix bead at P0) and keeps every
  hold for a person; so does a due rollback reported through
  `POST /soak-result` when no `Options.OnReleaseSoakFailure` handler is wired. Any other Ring 1 promotion records `frozen` without
  changing what is deployed. `rollback_failed` means a rollback was due and the
  runtime was not restored; when no rollback was due (a late or repeated report
  on a healthy, superseded or finished promotion) the promotion is never
  `rollback_failed`, also when the soak-failure callback of
  `POST /soak-result` errors. In all cases the handler files and drains a
  repro-first fix bead linked by `caused-by` to the originating epic, audits
  `release_promo.soak_failed`, and wakes `release-soak-freeze`. The handler is
  idempotent and resumes an interrupted run. `HandleSoakHealthy` refuses a Ring 1
  promotion already `rolled_back`, `rollback_failed`, or `frozen`, so a late
  healthy report cannot open Ring 2. For a repository with release control,
  both handlers refuse with `ErrSoakControlled`: only the release run measures
  and records its soak, and a soak fails through that run.
- **Release runs.** `ReleaseController` reconciles each controlled
  repository's live runs oldest first; a failing repository does not stop the
  others, and its errors are joined. Its first run comes one interval
  (`DefaultReleaseControlInterval`) after the hub starts, so a restart never
  runs a step early. It then runs on that interval and after every release
  approval decision, operator step report or attached control document. An
  approved plan without a run wakes the supervisor with
  `release-plan-needed`; the supervisor attaches the plan's control document
  (`POST /api/v1/repos/{repoId}/release-plans/{planId}/control`, `lotan
  release run attach`, `ReleaseController.AttachControl`), which creates the
  run, at most one live run per plan. A changed document replaces only
  contents no person has approved yet; after that, changing them takes a
  cancel and a new attach. See
  [the release control reference](./docs/scheduler-release-control.md).
  A run starts no step and merges nothing
  until an approval covers the current digest of its contents, risk class and
  migrations; a changed digest stops it until a person approves a new card.
  Only an auto-admitted patch plan binds without a card, and only when every
  item is a pull request the plan lists that scores `patch` with no
  migration, carries no `needs-human` or `claim-replication-halted` label,
  and no person rejected the run's contents card. A
  step persists its intent before it acts and its result after, and takes the
  step row lock with the server's instance ID, so two servers never run one
  step. After a restart, a returned release or a resume, the controller looks
  up the outside effect of an unfinished step (merged PR, revert branch,
  workflow run, fleet target) before it acts again. Directly before every
  merge, revert, operator dispatch and fleet target, the run reads the
  release owner, a person's `release_hold` on the released and the target
  repository, and the plan again. While an admin owns the release, such a
  hold stands, the plan is frozen or cancelled, or a migration collision is
  unresolved, the step acts on nothing and waits with that reason; an
  unreadable record counts as a no. A rollback that waits this way wakes the
  supervisor `release-needs-human`. Rollout
  verification (20 minutes), operator-step claims (15 minutes) and supervisor
  waits (30 minutes) are bounded; an expired bound fails the attempt or
  escalates. A rollout or revert PR with failed checks, or one not merged an
  hour after the hub first waited on its head (`ReleaseMergeWaitTimeout`),
  stops the run for a person instead of waiting. If a verified tag-only Flux
  rollout PR has no check runs after `ReleaseFluxChecksGrace` (1 minute), the
  controller persists intent on the step (`FluxChecksTriggeredPR`,
  `FluxChecksTriggeredSHA`) and pushes at most one empty commit via
  `hubforge.Client.CreateEmptyCommit` (GitHub Git Data API, fast-forward
  `force: false`) to trigger `pull_request` workflows; a conflict
  (`hubforge.ErrCommitConflict`) or forge error waits instead of failing. It
  pushes this commit only when the PR's head branch lives in the rollout
  repository (`supervisorforge.PRSummary.HeadInBaseRepo`, failing closed when
  unknown). Otherwise it skips the trigger and waits with a reason. A rollout and an operator step are deploys: while `deploy_hold`
  is set (or cannot be read) on the released repository or the one the step
  acts through, the run merges no rollout PR and dispatches no operator job,
  and waits; a rollout already merged is still verified, and its rollback
  ignores `deploy_hold`. A failure after rollout
  opens one revert PR of the rollout merge,
  records the other plans it will freeze on the attempt's fix step, then
  sets `release_hold` with the run in `hold_run_id` in one write
  (`UpsertReleaseTrainRunHold`), so a hold never stands without its run, and
  freezes them, so a crash in between loses no frozen plan. When a person's `release_hold` is
  already active the run leaves that row unchanged (no `hold_run_id`) and
  goes to `needs_human`. The controller reads and rewrites
  `hub_release_train` only under the server's per-repository release-state
  lock (`ReleaseControllerOptions.LockReleaseState`, wired to
  `hubserver.Server.LockReleaseState`), so a concurrent `deploy_hold` write
  is kept; `ReleaseTrainWatcher` takes the same lock (`Lock`) for its
  `patch-only` rewrite, and keeps a standing hold's `updated_by`. Automatic rollback is skipped, and the run needs a human, when
  database rollback is unproven, an operator step ran or the revert conflicts.
  A failed operator step never retries. While a run is `retrying` after a
  failed `main_ci` step, `ReleaseController` re-reads workflow runs at that
  failed commit. If every run at that commit is green, no rollout merged, no
  admin owns the release, and no plan hold stands, the hub marks the fix step
  succeeded and resumes the run into `merging` (`EventResume`) without a
  waiver. `ReleaseController.RerunFailedJobs`
  (`POST /api/v1/repos/{repoId}/release-runs/{runId}/rerun-failed-jobs`) reruns
  failed jobs of a completed failed workflow run for an attempt's commit,
  before any rollout, rollback or operator step, with no human hold or held
  plan. It claims one `releasecontrol.StepCIRerun` row atomically in
  `hub_release_steps` before calling the forge, capping failed-jobs reruns at
  one per attempt. The next attempt starts only after the
  run's labelled fix PRs merge, nothing else landed, and no fix touches
  `gate_paths`, adds a migration or follows a person's hold; a run has at most
  three attempts, which replace the RC cycle cap. A finishing run lifts its
  own hold and returns the plans still frozen by it before it records
  `released`; if that fails the run is not recorded released and the next
  pass tries again. A cancelled run keeps its freeze until an admin posts
  `POST /api/v1/repos/{repoId}/release-runs/{runId}/unfreeze` (`lotan
  release run unfreeze`), which also serves a released run whose thaw
  failed; a run still in progress is refused. Any frozen plan, including a
  live run's own plan or one a supervisor froze, also has an admin way out:
  `POST /api/v1/repos/{repoId}/release-plans/{planId}/unfreeze`
  (`ReleaseController.UnfreezePlan`, in
  `internal/hubsupervisor/release_control_unfreeze.go`) returns it to the
  state the freezing run recorded, to plan approval when it has a migration
  collision, or else to `needs_human`. Every stop wakes the
  supervisor from the `release-run` flow (`release-step-failed`,
  `release-needs-human` and related kinds); every `release-needs-human` wake
  and the freeze's `release-step-failed` are sev1. Each escalation is stored
  on the step that waits on its answer, and the controller's first pass
  after a start raises again, once per run, those of a stopped, rolling-back
  or retrying run and of every step still in flight or waiting, because an
  undelivered wake lives only in hub memory; the supervisor merges a repeat
  quietly. Deciding a run's `release-control-approve` card never closes its
  `release-run` escalations, though both target the run id. If the hub itself
  goes down during a rollout or soak, it cannot roll itself back. `HubBridge`
  (`internal/supervisorrun/hub_rollout_outage.go`) caches non-terminal release
  run snapshots from `SupervisorConnect` wakes in `RuntimeState.ReleaseRuns`
  (`runtime-state.json`) and clears terminal runs. When `SupervisorConnect`
  stays lost for `DefaultHubLostRolloutDelay` (10 minutes) during `rolling_out`
  or `soaking`, `HubBridge` records a local sev1 `hub-lost-during-rollout`
  escalation (`EscalationKindHubLostDuringRollout`) with `RolloutRevertCommand`.
  It fires once per outage per active run and resets when the stream reconnects.
- **Release control.** A repository without release control
  (`Options.ReleaseControlEnabled` nil or false) gets
  `409 release-control-disabled` on every release run write route. With no
  controller (`Options.ReleaseRuns` nil) the route answers `503`. Release run
  writes pass the release-owner check first. The controller's refusals
  (`ReleaseRunRefusal`, `releasecontrol.RunTransitionError`) answer with their
  code, `409` unless the refusal sets a status. The attach route answers an
  invalid control document `400` and an unknown plan, or a plan of another
  repository, `404 release-plan-not-found`. Any other error answers `500`
  without its text. Under release control,
  only the hub's own soak measurement records a promotion's soak result:
  `POST /soak-result` answers `403 release-control-soak` for `healthy` and
  `failed` alike (a soak fails through its release run). When a repository
  configures or requires release probes, rollout verification
  (`internal/hubsupervisor`) and soak evaluation (`internal/releasesoak`) fail
  closed. A missing reader, an unreadable or in-progress workflow probe, or an
  empty probe slice blocks rollout and extends or escalates the soak; it never
  passes.
  `POST .../resume` with `"retry": true` is admin-only and starts the next
  attempt instead of continuing at the stored step. A repo-scoped supervisor
  token may call `POST .../resume` with `"retry": false` and a non-empty reason
  only from `retrying` or `needs_human`. The failed step must be `main_ci` or
  `qualification` and green at the exact failed commit (never on a waiver),
  before any rollout, rollback or operator step, with no admin owner, human
  `release_hold`, or held plan. Every refusal writes an audit row and returns
  its typed error code (`403` or `409`). Approving a `release-plan-approve` card
  first asks the plan source (`ReleasePlanApprovalChecker`); a refused plan
  (for example an undeclared coupling) answers `409` naming the item and
  leaves the card pending, and a hub with release control but no checker
  answers `503`. `hubsupervisor.ReleaseRunAPI` is the `ReleaseRunController`
  over `ReleaseController`, which is itself the plan source and checker, and
  `hubsupervisor.HubFleet` is its fleet target store over the hub's
  per-group targets, where a target with no group goes to every group
  (`SetFleetTargetAll`). An operator step's `detail_json` keys are shared:
  the controller writes `target`, `nonce_hash` (`hubserver.ReleaseNonceHash`
  of the nonce from `NewReleaseStepNonce`) and `dispatched_at`, the claim and
  result routes write `claim`, `plan` and `result`, each side keeps the
  other's keys, and the run view never shows `nonce_hash`. The approval
  keeps the train in `patch-only`, because the approved plan itself is the
  merge authority. Setting or changing a release hold by hand clears
  `hold_run_id` in the same write that changes the row
  (`UpsertReleaseTrainRunHold`); setting or lifting only `deploy_hold` while
  a run holds the train leaves the run's hold, `hold_run_id` and author as
  they are. A plan-authorization read error refuses the merge
  with `500`.
- **Release step claims.** The OIDC-tier routes answer `503` without a
  verifier (`Options.ReleaseOIDC`) and `401` for a missing or invalid token
  or a wrong nonce. A token from the wrong repository, workflow, ref or event,
  or an unconfigured operator target, answers `403`. A claim answers `409`
  unless every check passes: the step is an operator step and still
  `dispatched`, the run's approved plan names its target, and the run is in
  exactly the state `releasecontrol.OperatorStepState` gives for that step.
  The step must also belong to the run's current attempt and be its earliest
  unfinished step, and no admin may own the release. The claim also applies
  the controller's own pre-step checks again (`releaseClaimHeld`), so a
  person's decision taken after the dispatch stops the job: a `deploy_hold`,
  or a `release_hold` other than the one the hub set for this run, on the
  run's repository or the workflow's repository answers
  `409 release-train-blocked`; a frozen or cancelled plan, or an open plan
  with an unresolved migration collision, answers `409 release-plan-held`.
  So a run that is rolling back, retrying, waiting for a person or finished
  never releases an operator job. An unreadable release-owner record, train,
  hold or plan answers `503`. The
  `dispatched` to `running` move is one conditional update, so a second claim
  gets `409`. A result needs a `running` step and the claiming `run_id`, and
  is recorded even while an admin owns the release.
- **Minimum client version.** While a repository has a minimum client
  version, `internal/hubdispatch` leases its beads and acceptance runs only to
  workers at or above it. A worker whose version does not parse, such as a
  dev build, is held back. `ReleaseController` sets it to the highest
  `minClientVersion` of the items of the repository's approved, live runs
  (`ReleaseControllerOptions.ClientVersions`, the narrow
  `ReleaseClientVersions` interface the dispatcher implements). A run still
  waiting for its contents approval restricts no worker. The controller
  applies the minimum again on every pass because it is not persisted, and
  clears it when the run ends or the repository leaves release control. When
  a run's contents do not parse, or two items' versions do not compare, the
  pass reports the failure. It leaves the minimum unchanged, neither lowered
  nor cleared. Under release control the merge route refuses a
  `lotan/update-assets-<version>` pull request with
  `409 asset-workers-behind` while any live worker runs an older version.
  `SetFleetTarget` refuses (`ErrFleetTarget`) a target that is invalid or
  does not raise its group's generation.
- `internal/reload` never re-execs into a binary or configuration that would
  not start.
- A worker that reports or renews an expired, reassigned, or unknown lease
  receives `AbortLease`. That abort does not change the tracker.
- `lotan _supervisor-exec` refuses, with exit 2, an unsafe launch-env file:
  wrong directory, symlink, foreign owner, or not `0600`. It leaves that file
  in place. It unlinks a verified file before validating content. A corrupt,
  oversized, or foreign-supervisor file is consumed, then refused.
- Inside the supervisor runtime (`lotan supervisor run` or
  `LOTAN_SUPERVISOR_RUNTIME=1`), a configured supervisor token file
  (`$LOTAN_HUB_SUPERVISOR_TOKEN_FILE` or `[server] supervisor_token_file`) fails
  closed when unreadable or unsafe. `internal/cli` never falls back to an admin
  token when a supervisor token file is set.
- Whenever `LOTAN_QA_PROBE` is set, `internal/cli` (`probe_guard.go`) refuses
  mutating `lotan` subcommands with exit 2 before reading config, state, or
  telemetry.
- `lotan release` without `--run` refuses, with exit 2, a live run whose
  `WorkerPID` is active unless the run is at its own terminal step. When the
  run carries a `LOTAN_SPAWN` token, the caller must present it; an operator
  passes `--run` to force release.
- `internal/hubserver` refuses a repository-scoped supervisor or admin request
  whose repository, client, or lease it cannot resolve, any admin route
  `scopedAdminAdmitted` has no rule for, and any non-canonical path
  (empty, dot, trailing or double-slash segments). An escaped slash stays inside
  its path segment, so it cannot shift the segments the policy reads.
- `lotan-server serve` refuses to start, with exit 2 and before it opens the
  hub store, on an invalid `--supervisor-config`. Refusals include an unknown
  key or flow name, a Vault setting that fails validation, and an alert source
  with `transport = "command"`. They also include `alerts` without an enabled
  source or webhook. `SupervisorConfig.ValidateWithRuntime` refuses `closeout`,
  `renovate`, a `release-please` policy, or an enabled `[release_pipeline]`
  (global or per-repository) without a server forge. It also refuses defect
  webhooks without `[flows.defects]`, out-of-range `[defects]` or
  `[release_pipeline]` bounds, undeclared pipeline adapters, and soak windows
  without a rollback command.
  `SupervisorConfig.ValidateWithRuntime` also refuses `devops` with
  `github_poll = true` without a server forge. A `[devops]` value outside its
  bounds, a `[devops.ingest."owner/repo"]` entry that sets both or neither of
  `secret_file` and `secret_env`, and a `[repos."owner/repo".devops]` override
  with an unknown or out-of-bounds key are refused the same way.
  The `security` flow with `poll_github` on and no server forge is refused
  too. So are an out-of-range `[security]` setting, a security webhook without
  exactly one of `secret_file` and `secret_env`, and a rotation rule whose
  adapter is undeclared, whose Vault backend or adapter `vault_policy` has no
  `[vault]` table, or whose `vault_approle` adapter lacks `verify_command`.
  `validatePreflightVault` also refuses any `preflight_vault` entry without
  `[vault]`, with an unknown `secret_id`, with `auto_seed_mechanical` and
  `add-missing-keys` on an unregistered path, or with a mount or path that
  contradicts `[vault.secrets.*]`.
- `lotan-server serve` refuses to start when both a `[forge]` table and
  `--forge-*` settings configure the server forge, or when `hubforge.New`
  rejects a mixed or incomplete credential mode.
- The PR merge and closeout routes answer `409` and act on nothing when the
  head moved or the release-train gate refuses.
- `hubcloseout.CheckMerge` refuses with a stable `MergeBlockedError` reason
  when given a release plan or readiness gate. For a pipeline-enabled
  repository, `POST /api/v1/repos/{repoId}/prs/{number}/merge` loads
  `ActivePlanGate` from `hub_release_plans` and, when
  `Options.ReleasePipelineRequireAttestation` holds, `ReadinessGate` from
  `hub_release_qualifications` before calling `CheckMerge`. An active (not cancelled or released) plan
  refuses every non-Release-Please PR on a migration collision
  (`migration-version-collision`), and, outside the plan's own PRs and epics,
  refuses a capability or unclassifiable change while the train is solo or an
  RC is in flight, and a patch-safe change only when both hold
  (`release-plan-blocked`). `HumanOverride` bypasses the plan check, but not the
  release hold or the readiness check. A PR that an approved plan names skips
  the mode and active-plan checks. It still faces the hold, the migration
  collision, acceptance and readiness checks, and it fails closed when the plan
  is unapproved, its digest has changed, checks are not green, or a required
  combined-change review has not passed at the head. Under a hold, only the
  hub-set run-scoped exception (`releasetrain.CheckHold`) admits anything. A
  required readiness gate refuses a
  Release Please PR without an attestation for its exact head SHA or
  forge-verified base commit (`rc-qualification-required`) and a solo or major release without a
  `release-promote` approval (`release-promote-approval-required`). The merge
  route emits those four reasons as their specific `409` error codes and keeps
  `409 release-train-blocked` for other release-train refusals.
- **Release ownership.** Release-owner lookups fail closed across routes and
  background managers. A supervisor token calling a release-owned guarded route
  answers `409 release-owned-by-other`, audits `denied`, and acts on nothing.
  An unreadable release-owner record answers `503` to a supervisor and proceeds
  with a `release-owner-unreadable` warning for an admin. A failed fix-bead
  scope lookup (the parent walk toward a listed epic) follows the same split: `503`
  to a supervisor, a `release-owner-scope-unchecked` warning for an admin.
  `ServerRenovateTargets` reads the owner record through `ReleaseOwnerReader`;
  when the record is unreadable, `RenovateFlow` merges no PR for that
  repository. On qualification
  evidence recording, an unreadable owner record suppresses auto-advance to
  `promoting` while still storing the qualification. In `ReleasePipelineManager`,
  an unreadable owner record aborts the repository's reconcile pass or fails
  `HandleSoakHealthy` without advancing any plan. `PUT
  /api/v1/repos/{repoId}/release-owner` answers `409 owner-changed` when
  `expectedGeneration` does not match the stored generation.
- Approving a `renovate-merge` card (admin-only
  `POST /api/v1/approvals/{approvalId}/decide`) runs every pre-check before it records
  the decision: a pinned payload that `ParseRenovateApprovalDetails` accepts
  and that matches the card, a configured forge, the PR still open at the
  approved head SHA, merge readiness, `hubcloseout.CheckMerge` with
  `HumanOverride`, and `checkRenovateRolloutHold` (`409 rollout-in-progress`). Any refusal leaves the card pending, so the operator can
  retry. Once recorded, the hub merges pinned to that head and method and
  audits `approval.decide` and `pr.merge`. Only a `MergePR` failure after the
  decision leaves the card approved with the PR unmerged. Approving a
  `security-cve-merge` card runs the same head-SHA-pinned path, with the
  advisory ID in its audit detail, and also applies release ownership like a
  `release-pr-merge` card: an admin owner's conflict is recorded in the audit
  detail and answered as a warning.
- **Renovate merge gating.** `RenovateFlow` files `renovate-fix` beads with
  `gate:ready-pr`. Both `internal/scheduler/grants.go` (`claimGate`) and
  `POST /api/v1/repos/{repoId}/beads` (`enforceRenovateFixGateLabels`, using
  `lifecycleconfig.GateLabel`) attach `gate:ready-pr` when no canonical
  `gate:*` label is supplied. Both refuse `gate:merged-pr` (`400 bad-request`
  on the hub; config error in the scheduler). `CloseoutFlow` never merges
  `renovate/*` branches. Non-override
  `POST /api/v1/repos/{repoId}/prs/{number}/merge` calls naming a
  `renovate-fix` bead fail closed with `409 renovate-fix-no-merge`. Even when
  `auto_merge_majors = true`, `supervisorflows.ClassifyStatefulOrLiveMajor`
  requires a `renovate-merge` card unless four conditions hold. First, the
  repository does not deploy on merge (`SupervisorConfig.DeploysOnMerge` on the
  hub, `localDeploysOnMerge` locally). Second, changed files are readable and
  non-empty. Third, every path is a library manifest, lockfile, toolchain file,
  or `.github/workflows/*` file outside live, infra, or migration directories.
  Fourth, no stateful or live component token matches. Non-admin direct merges
  of major Renovate PRs read changed files through `PRFileLister` (failing
  closed when absent or unreadable) and answer `409 major-approval-required`.
  Renovate auto-merges, direct merges, and approved `renovate-merge` cards hold
  during `release_hold` (`hubcloseout.CheckMerge` on hub routes, `RolloutHold`
  in `RenovateFlow`). They also hold (`409 rollout-in-progress` on hub routes
  via `checkRenovateRolloutHold`) during `deploy_hold`, an active deploy soak,
  or any non-terminal post-merge release run. Those runs follow
  `hubstore.RenovateHoldReleaseRunStates` (`hubstore.ReleaseRunHoldsRenovate`
  fails closed on unknown states) for the repository or targeting it via
  `Options.RolloutRepoFor` or a release step's `TargetRepo`.
  `ServerRenovateTargets` (`RenovateRolloutReader`) and
  `checkRenovateRolloutHold` fail closed when hold, soak, run, or step state is
  unreadable. `GET /api/v1/repos/{repoId}/release-train` exposes
  `renovateRolloutHold` and `renovateRolloutHoldReason`. The local CLI flow
  (`internal/cli/supervisor_flows.go`) consumes those fields fail-closed and
  holds deploy-on-merge repositories when no hub hold source is configured or
  readable.
- Approving a `security-rotate` card refuses, leaving it pending, when no
  rotation executor is configured (503), the payload does not match the
  card (409), or the rule's `repos` scope excludes the repository (403). Once
  recorded, the hub runs the rule with an approved approval
  and records the result in `hub_security_rotations`: a cooldown answers 409,
  an unknown rule 404, and an executor failure 502, each with the card
  approved. Rejecting the card marks its pending rotation `rejected`.
- The security ingest route answers `401` to a missing or unmatched
  credential, `403` to a worker, an out-of-scope supervisor or
  repository-scoped admin, a webhook outside its `repos`, or an unknown
  repository for any caller but an all-repository admin, `413` to
  a body over 4 MiB, `400` to an unknown or mismatched webhook format,
  a parse error, more than 500 findings, a missing repository, or a finding
  that still looks like a raw credential after scrubbing
  (`secret-echo-blocked`, naming the field, never its value), `404` to an
  unknown repository for an all-repository admin, and `503` when the webhook
  secret or a scope check cannot be loaded. Non-admin ingest is report-only (forced `open` status), and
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
- Approving a `release-pr-merge` card follows the same fail-closed order,
  validated by `ParseReleasePRApprovalDetails`. Its pre-checks refuse with `409`
  (leaving the card pending) when the head moved, `release_hold` is active, or
  another release PR of the repository is `merging` or `verifying_release`.
  Merge readiness accepts a PR without CI checks only when the trusted
  `Options.ReleaseAllowNoChecks` policy allows it (unset means never).
  `releaseMergeMu` serializes the claim step (re-checking in-flight rows,
  resolving the approval, and marking `hub_release_prs` `merging`) without
  holding the lock across forge I/O. The hub then merges pinned to the approved
  head SHA and method, moving the row to `verifying_release` on success or to
  `failed` with `last_error` when `MergePR` fails.
- Approving a `release-plan-approve` or `release-promote` card follows the same
  fail-closed order: every pre-check runs before `ResolveApproval`, so any `409`
  leaves the card pending. `release-plan-approve` checks
  `releaseplan.ParsePlanApprovalDetails`, the repository and plan match, zero
  migration collisions, no `release_hold`, and a `draft` or
  `awaiting_plan_approval` plan state. Approval activates the plan and opens
  the capability window; rejection cancels an awaiting plan. `release-promote`
  checks `releaseplan.ParsePromoteApprovalDetails`, the repository and plan
  match, `awaiting_promotion_approval` state, zero collisions, no
  `release_hold`, and `releaseplan.AttestationSatisfied` for the exact
  `headSha`; a card for a head the plan no longer carries answers
  `head-mismatch` before any state refusal. Approval moves the plan to
  `promoting`. Rejection only resolves the card; `ReleasePipelineManager`
  then moves the plan whose head is the card's head to `needs_human`, so a
  stale card moves no plan.
- Deploy runs (`POST /api/v1/repos/{repoId}/deploy`) and `deploy` approval
  decisions (`POST /api/v1/approvals/{approvalId}/decide`) fail closed on
  default-branch ancestry through `Options.DeployCommitCheck`
  (`hubcloseout.Mirrors.VerifyCommitOnDefaultBranch`). Missing, invalid, or
  off-branch commits answer `409 commit-not-on-default-branch` and leave
  pending cards unresolved; an unwired verifier answers `503`. `internal/hubcmd`
  wires the same check onto `DeployRunner.VerifyCommit`, which runs before the
  runner reads the bead labels, hold, grant and release owner that decide the
  deploy, so a hold or revocation set during the git wait still stops the
  command. A deploy held on the first read skips the commit check and stays
  refused, so an unverified commit never runs.
- `POST /api/v1/repos/{repoId}/prs/{number}/ready` requires `headSha` and
  `reason`, accepts repo-scoped supervisor or admin tokens, and audits
  `pr.ready`. It refuses a moved head (`409 head-moved`), release PRs, and
  `needs-human` on the PR or any candidate bead. It resolves beads from
  `epic/` and `sched/` branches fail closed, refusing missing, ambiguous,
  mismatched, or truncated lookups. When the PR or any slug-matching bead
  carries `gate:draft-pr`, it requires a human-approved `pr-ready` card in
  `hub_approvals` pinned to repository, PR, and head. Without one, it opens a
  pending card and answers `409 approval-required`.
  `hubforge.Client.MarkPRReady` re-checks the PR head before running GraphQL
  `markPullRequestReadyForReview` and returns
  `supervisorforge.ErrMarkReadyHeadMismatch` if the head moved.
- The shared Renovate and deploy guardrail (`guardrailHit`) treats a path as
  secret material when a path segment is `secret` or `secrets`, or the
  basename contains `secret` or `.sops` or ends in `.pem` or `.key`. A directory whose name
  merely contains `secret` does not trip it. A refused or conflicting PR closeout
  run emits a supervisor wake.
- The PR merge route refuses an epic integration pull request with `409
  acceptance-blocked` before it calls the forge unless the epic's acceptance
  passed or was waived at exactly the PR head; an admin `override` does not
  bypass it. An epic, policy or `acceptance_json` the hub cannot read also
  refuses the merge. The closeout route is not gated, so the archive and any
  conflict-triggered base merge land before acceptance runs. The closeout flow
  keeps driving the archive and conflict sync through the acceptance stages,
  waits without merging while acceptance is unsatisfied, and raises a tracked
  `epic-acceptance-escalated` wake while acceptance is escalated.
- Epic acceptance fails closed on the hub. An acceptance worker never writes
  `acceptance_json`; `internal/hubdispatch` evaluates its report whatever the
  lease outcome, and a missing, malformed or wrongly pinned manifest, or a
  tracker that cannot file remediation beads, escalates. The dispatcher leases
  no acceptance run while the policy, a valid epic branch tip, or the epic's
  `acceptance_json` cannot be read, and never overwrites a corrupt
  `acceptance_json`. The closeout runner keeps the epic open while any of
  those is unreadable, and the closeout flow reads a corrupt
  `acceptance_json` as escalated.
- Under `[acceptance] mode = "required"`, a standalone scheduler holds an
  OpenSpec epic's closeout open until acceptance passed or was waived at the
  `epic/<id>` tip. An unreadable policy, remote or branch count holds it open
  for the tick, and a corrupt `acceptance_json` or failed remediation filing
  escalates for a person.
- `lotan spec check` exits 1 on any coverage gap, dangling reference, invalid
  waiver, malformed annotation, or unreviewed drift on a bound requirement,
  and 2 on invalid options, an unreadable repository, or a Git failure. It
  skips with 0 only when `[spec_tests]` is disabled and no flag forces the
  check. The rest of the offline `lotan spec` family (`standards`, `lint`,
  `audit`, `export-checker` in `internal/cli/spec_cmd.go`) follows the same
  0/1/2 contract: 0 on clean, warnings only, or matching checker; 1 on error
  findings or checker drift; 2 on usage, invalid overlay, refusal, or
  operational failure. `lotan spec export-checker` confines writes to the
  repository root, refuses symlinks and overwrites without `--force`, writes
  with `O_NOFOLLOW`, and never modifies `.github/`. `.lotan/scripts/spec_check.py`
  enforces the same 0/1/2 exit-code contract for traceability and structural
  lint (with `--strict-warnings` promoting advisory warnings to exit 1). CI
  runs `mise run go:specs:lint` (`lotan spec audit`) and `lotan spec check` on
  every pull request against the base branch and on every push to `main`.
- `internal/evalcore` records a Pi trial whose `rawStopReason` or `stopReason`
  is `refusal` as `provider-refused` (`StatusProviderRefused`), distinct from
  `invalid`. It never retries or judges a refused trial, and `evalcore.Decide`
  returns `run-more` for any unwaived refusal. `lotan skill eval run` and
  `lotan skill eval score` exit 1 on any unwaived `provider-refused` trial.
  `internal/skilleval` refuses (`ErrRefused`) waivers for non-refused trials,
  reused suite skills, symlinks, missing manifests, or mismatched `plan.json`,
  `record_sha256`, or `waivers_sha256` digests. `Score` and `ScoreSuite`
  exclude verified waived refusals from pass-rate denominators and surface
  their waiver metadata in score reports.
- The alert webhook route answers `401` to a missing or unmatched secret,
  `403` to a worker or out-of-scope supervisor, `413` to a body over 1 MiB,
  `400` to invalid JSON, a missing `alerts` array, more than 200 alerts, or an
  alert whose status is neither `firing` nor `resolved`, and `503` when the
  handler cannot authenticate or authorize. Each refusal ingests nothing. An
  `Ingest` error answers 500. Every call records an `alert.webhook` row in
  `hub_action_audit`, best effort: a failed audit write is logged and never
  changes the response.
- A supervisor action route whose backend the server was not given (tracker
  writer or reader, pull requests, closeout, deployer) answers 503 and acts on
  nothing. The governed relay routes (clear-exhausted, drain-add, kill-pane)
  and lease abort also answer 503 without a hub store, because they cannot
  audit or budget the action. The defect, soak, retro, resume and rollback
  routes answer 501 when the hub does not host the `defects` flow.
- The defect ingest route authenticates like the alert webhook route. It
  answers `404` to an unknown source, `413` to a body over 1 MiB, and `400` to
  a body its mapper refuses, and ingests nothing on any refusal. Every call
  records a `defect.ingest` audit row, best effort.
- A governed action whose rolling 24-hour budget is spent answers
  `409 budget-exceeded` and acts on nothing; a supervisor that sends
  `override` gets `403`. The `unblock` flow's relay refuses the same way
  (`supervisorflows.ErrRelayRefused`), and a failed budget read fails the
  action. That relay (`HubActionRelay`) also refuses a drain admission for a
  bead carrying `no-auto`, `needs-spec` or `needs-human` as a label token, or
  a label with a control character, and audits the refusal as denied. A drain admission or drained bead create for a bead labelled
  `needs-spec`, `needs-human`, or a `never_unattended` token (the server's
  and repository's `[guardrails]` plus `Options.NeverUnattended`) answers
  `409 guardrail-blocked`. A supervisor bead update that removes such a
  guardrail label, a `deploy` label or a `security-secret-leak` label answers
  `409 guardrail-label`; only an
  admin or the governed unblock route removes one. A bead create whose `dedupKey` matches an
  unfinished bead, or a live fix-bead budget entry, answers
  `409 duplicate-fix-bead` with the existing bead ID and writes nothing.
- Bead unblock (`POST /api/v1/repos/{repoId}/beads/{beadId}/unblock`) answers
  `409` and acts on nothing for a closed or unparked bead, a bead with open
  blocking dependencies, or a gated bead (a `deploy` bead or one carrying a
  `never_unattended` token, or, unless the caller is an admin, a
  `security-secret-leak` bead) without a person-approved `hub_approvals` card
  targeting it; a card `DeployFlow` settled under a blanket grant does not
  count. It answers `503` when the bead holds a live lease and the hub has no
  dispatcher. Otherwise it removes the held labels, reopens the bead while any
  old lease still keeps it from dispatch, then aborts that lease. A failed step
  stops the sequence, and the audit row records the steps already applied.
  Resolving the bead's open supervisor escalations is best effort.
  `lotan supervisor bead unblock` is its CLI.
- The DevOps ingest route answers `401` to a missing, unmatched or unreadable
  secret, `403` to a worker or out-of-scope token, `413` to a body over 4 MiB,
  `400` to a report that fails `devops.ParseGenericJSON` or
  `devops.ErrInvalidReport` (including a time more than `devops.MaxClockSkew`
  in the future), and `503` when `Options.DevOps` is unset or the store is
  unavailable. Each refusal stores nothing. A failure to store the report
  answers `500`. Once it is stored the ingest answers `200`: a failure to
  record metrics or run the `devops` flow is logged and left to the next
  tick. Every request that reaches body parsing records a `devops.ingest` row
  in `hub_action_audit`, best effort. The DevOps read routes answer
  `501 unsupported` without a hub store, `403` to an out-of-scope token, and
  `503` on a store read error. A `503` names no store error; the hub logs it.
- A DevOps SLO table read from a mirror that exceeds 64 KiB or fails
  validation is an error for that repository. The flow logs it and skips that
  repository, and the other repositories still run.
- `SecurityFlow` is zero-echo: findings pass through `internal/security`
  scrubbing before they are stored, and its beads and wakes carry only a
  finding's fingerprint and coordinates, never a secret value.
  `security.ScrubFinding` reduces a `secret_leak` to its coordinates: it
  clears advisory, alias, package, ecosystem and version fields and a
  token-like rule ID, and replaces a non-provider external ID with a stable
  `leak-<hex>` token. Every kind's `secret_type` is normalised onto a closed
  vocabulary (`NormalizeSecretType`, unknown types become `generic`). A
  finding of any other kind whose structural field still looks like a
  credential is refused (`AssertFindingClean`), not rewritten. On the hub,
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
- `lotan devops record` validates the report before it writes anything. It
  writes `--output`, then `--store`, then `--push`, and exits 2 at the first
  failure, so a refused or unreachable push still leaves the local copy. The
  push has a 30-second timeout and no retry. It never sends a token to a URL
  that fails `config.IsSafeEndpointURL`.
- `lotan supervisor run` refuses to start when an enabled built-in plugin is
  not wired (`internal/supervisorrun/validate.go`). For `devops` that means
  `DevOpsFlow` without targets or a state store.
- `internal/hubclient` refuses a relayed `ResetBranch` for the default branch
  (`main`, `master`, the `[worktree] base_ref` branch, or the remote's `HEAD`)
  or for a branch whose checked-out worktree has uncommitted changes. A refusal
  changes nothing.
- Security-record writes in `internal/hubstore` are zero-echo. Each upsert
  of a finding, rotation, or audit checks its text fields against
  `internal/redact` credential signatures before it writes. A match returns
  `ErrSecretEchoBlocked` and persists nothing.
- The Vault probe run-dir IPC (`internal/worker/vault_probe.go`) treats every
  file as untrusted. It accepts only a 16-character lower-hex request id, so a
  name taken from the directory cannot leave the run directory.
  `readVaultProbeFile` opens each file once with `O_NOFOLLOW|O_NONBLOCK` and
  checks `fstat` for a regular file, refusing symlinks and FIFOs without
  blocking. It reads at most 16 KiB (`VaultProbeMaxBytes`,
  `ErrVaultProbeTooLarge`). It writes each file mode 0600 through an fsynced
  tmp file and a rename, so a reader never sees a partial file. A claimed
  request that fails these checks keeps its request id so the host can still
  answer it with an error. `internal/hubclient` bounds probe claims per scan
  (`VaultProbeMaxClaimsPerScan`, 16), per lease (4), and globally (16). It
  answers `refused` on a `lease_id` mismatch and `unavailable` on a 15-second
  timeout or `Connect` disconnect, and deletes every `.inflight` file when done.
  Each error response and `lotan vault probe --json` carry a stable `reason`
  from `VaultProbeErrorReason` (`not-configured`, `path-not-allowed`,
  `unavailable`, `refused`, `invalid`, or `unsupported`), including
  `unavailable` on a host-wait timeout.
- Hub Vault HTTP routes (`internal/hubserver/vault_api.go`) admit `admin` and
  repository-scoped `supervisor` tokens and refuse workers (`403`). They
  validate mounts, paths, key names, and seed modes before calling
  `Options.Vault`, reject unknown JSON fields on `vault/seed` (`400`) so no
  literal secret value enters the hub, and answer `503 unavailable` when
  `Options.Vault` is nil or Vault requires re-authentication
  (`hubvault.ErrReauth`). Resolver validation failures
  (`hubvault.ErrInvalidRequest`) map to `400` (`bad-request`). Policy denials
  map to `403` (`human-secret-denied`, `path-not-allowed`,
  `seed-mode-not-allowed`, and `policy-denied` on Vault HTTP `403` via
  `hubvault.ErrVaultPolicyDenied`), seed conflicts to `409`
  (`already-exists`, `cas-conflict`, `partial-pair-exists`, `secret-deleted`),
  non-KV-v2 mounts to `422` (`unsupported-kv-version`), and other Vault errors
  to `502` (`vault-error`). Errors from `Options.Vault` that map to `400`,
  `403`, `409`, or `422` are audited as `denied`; the rest as `failed`. Probe
  and seed audit rows scrub and bound targets
  (`safeAuditIdentifier`, 128 bytes) and record only non-secret metadata, with
  zero secret echo.
- The hub worker `VaultProbe` handler (`internal/hubserver/service.go`,
  `vault_api.go`) runs off the `Connect` receive loop under a 32-slot semaphore
  (`maxWorkerVaultProbes`) so slow Vault I/O never stalls worker streams. It
  fails closed with `ERROR_CODE_REFUSED` on a missing, foreign, stale-fenced,
  non-live, or expired lease or a policy denial, `ERROR_CODE_INVALID` on bad
  inputs, including resolver validation failures (`hubvault.ErrInvalidRequest`),
  `ERROR_CODE_UNSUPPORTED` on a non-KV-v2 mount, and
  `ERROR_CODE_UNAVAILABLE` when `Options.Vault` is nil, all 32 slots are busy,
  or the store or Vault fails. Every worker probe writes a
  `RoleWorker` `vault.probe` audit row with scrubbed targets and zero secret
  echo.
- `POST /api/v1/repos/{repoId}/deploy` validates each request `preflightVault`
  spec (`400`), merges repository-level `Options.RepoPreflightVault` and
  request specs through `hubdeploy.MergePreflightSpecs`, and fails closed with
  `409 vault-preflight-failed` (audited as `denied` with non-secret pre-flight
  results) on `hubdeploy.ErrVaultPreflightFailed`. `hubsupervisor.DeployRunner`
  enforces the same adapter and repository `preflight_vault` checks before
  minting an adapter token or running the deploy command. When
  `auto_seed_mechanical` is set on a missing mechanical secret, `hubVaultService`
  seeds and re-probes it, auditing each step with zero secret echo; human
  secrets and any seed or re-probe failure still fail closed. Both
  `handleDeploy` and `hubsupervisor.DeployRunner` wire
  `hubdeploy.Request.RecheckAuth` to re-read live `deploy_hold`, `release_hold`,
  blanket grants, and release ownership after pre-flight passes; any hold,
  revocation, ownership conflict, or store error fails closed before token
  minting or command execution.
- `internal/hubclient` rewrites `<StateDir>/hub-state/deploy-auth.json` with
  `connected=false` and `effective=false` on startup, failed `Register`, and
  `Connect` stream disconnect, so sandboxed workers fail closed when offline.
- `hubclient.Actions.Answer` enforces three answer tiers: `admin` (or empty)
  passes; `supervisor` passes routine questions without a tracker read and is
  refused (`REFUSED`) on admin-only questions; `operator` and other roles are
  refused (`REFUSED`) on admin-only questions and on `deploy`-bead runs (or
  `UNAVAILABLE` when the tracker lookup fails). Refusals journal nothing.
  `worker.FindAnswer` and `WaitForAnswer` skip a non-admin answer to an
  admin-only question.
- Hub `handleAnswer` (`internal/hubserver/api.go`) refuses non-admin answers
  relayed to clients older than `minAnswerRoleClientVersion` (`0.27.2`) with
  `409`, audited as `denied`. It writes a `question.answer` audit row for
  every caller under `signInAuditTimeout` (3 seconds), decoupled from request
  cancellation. When the client accepts an answer and the audit write fails,
  the hub logs the error and returns `500 audit-failed`.
- `Dispatcher.AnswerEscalation` (`internal/supervisorrun/attach_server.go`)
  refuses (`ErrEscalationRefused` / `REFUSED`) answers to escalations tied to
  admin-only worker questions. `reopenAnsweredAdminOnlyEscalation`
  (`internal/supervisorrun/prompt_panes.go`) reopens an answered escalation
  whose admin-only question is still pending. Inside the supervisor runtime,
  `lotan answer` refuses admin-only questions and stamps `role=supervisor`,
  and `lotan supervisor answer` refuses admin-only questions pre-relay and
  reopens the escalation (`EscalationStore.ReopenQuestionEscalation`) if the
  hub refuses the relay while the question stays pending.
- `EscalationStore.ParkWithOptions` (`internal/supervisorrun/escalations.go`)
  refuses (`ErrEscalationRefused` / `REFUSED`) parking a `sev1` escalation
  without an `operator_ack` or a future expiry within
  `MaxSev1UnackedParkDuration` (72 hours). `HubBridge`
  (`internal/supervisorrun/hub_bridge.go`) maps `ErrInvalidEscalation` to
  `ERROR_CODE_INVALID` (HTTP `400`).
- `lotan-server serve` refuses to start on an `--oidc-config` that names an
  unknown key, holds an invalid value, or points at a missing or empty client
  secret file; the error names the key, never the secret. Loading never
  contacts the provider. `oidcrp.Client` discovers the provider on first use,
  under a 10-second timeout that ignores the caller's cancellation, so a
  closed tab neither fails discovery nor leaves its error cached for other
  sign-ins. It returns `ErrUnavailable` while the provider is
  unreachable, retrying on the next call, so the hub starts and keeps serving
  without it. A sign-in fails closed with a distinct error for an unknown
  public URL, an unknown, used, expired or foreign-browser state, a provider
  refusal, an ID token that fails verification, an identity with no role, or
  a missing second factor. A pending sign-in expires 10 minutes after it
  starts, on the monotonic clock. Starting one stores nothing in the hub, so
  there is no cap to fill. A callback that fails before provider verification
  leaves its state unspent, and a state already spent is refused before any
  provider call. A hub restart replaces the per-process key, so a sign-in in
  flight fails closed and the person starts again. A refused callback creates no session: `403`
  (audited) for an identity with no role or no second factor, `401` for a
  forged, stale or foreign-host response, `503 idp-unavailable` while the
  provider is unreachable, when the admin token still signs in. A failed
  discovery is remembered for 5 seconds, during which sign-ins fail at once
  without contacting the provider. At most 8 code exchanges run at once; a
  callback over that bound answers `503 idp-unavailable` at once and leaves
  its state unspent. A callback refused with `idp-unavailable` keeps the
  browser's binding cookie so it can retry; every other callback outcome
  clears it. A sign-in's audit write runs under a 3-second timeout that
  ignores the request's cancellation. An OIDC sign-in whose audit row cannot
  be written is undone (the new session is revoked, also within 3 seconds,
  and a failed revocation is logged) and answers `503 audit-failed`. An
  admin-token sign-in is the fallback when everything else is down, so a
  failed audit write is logged and the sign-in proceeds.
- OIDC session-store reads, writes, and revocations (`oidcPrincipal`,
  `handleOIDCCallback`, `revokeCookieSessions`, `sessionLive`) run under a
  3-second `signInStoreTimeout` (`internal/hubserver/auth.go`). `requireAuth`
  answers `503 unavailable` when the session store stalls or cannot be read,
  never falling through to a weaker credential; admin-token authentication
  does not touch the session store and stays available. A session-bound stream
  re-reads its session every keepalive (15 seconds by default) and at once
  when this hub revokes a session or signs one out. A revocation through the
  offline `lotan-server session revoke` takes effect at the next keepalive.
  A failed re-read is logged and keeps the stream open, while the absolute
  deadline is still enforced from memory. An attached terminal whose session
  ends closes with reason `session ended`. An OIDC session reaches
  only the routes `tiers.go` lists for its role; a new route is admin-only
  until it is classified there. A dangerous route without a recent sign-in
  answers `403 step-up-required` and runs nothing.
- `internal/hubclient` scrubs a relayed `PaneTail` or `RunEvents` answer
  before it leaves the worker. Pane text passes through `redact.Secrets` and
  `term.ScrubTerminalText` and is capped at 32 KiB. Journal events are
  redacted and capped at 64 KiB, keeping the newest. An unknown run or missing
  journal answers `NOT_FOUND`, a run holding no pane answers `REFUSED`, and a
  missing or failed screen reader answers `UNAVAILABLE`.
- `internal/watcher` and `internal/watcher/extplugin` fail closed on input,
  network, size, and placement checks. `ParamSchema.Validate` rejects unknown keys, missing required keys,
  type mismatches, pattern/enum/range violations, and shell metacharacters
  (`ContainsShellMetachars`). `SSRFGuardDialContext` returns `ErrSSRFBlocked`
  on invalid addresses, empty DNS results, or any resolved IP in a blocked
  range (`IsBlockedIP`), and `NewSSRFGuardedHTTPClient` refuses redirects.
  `ResolveFile` caps secret reads at `MaxSecretFileBytes` (16 KiB) and rejects
  empty or NUL-containing values without echoing secret content. Requests are
  capped at `MaxRequestBytes` (32 KiB), summaries at `MaxSummaryBytes` (512
  bytes), and evidence and external plugin responses at `MaxEvidenceBytes` (64
  KiB). External responses decode with `DisallowUnknownFields` and require
  `ResponseSchema` (`lotan.watcher.plugin.resp/v1`). `ExecPlugin` rejects
  non-absolute or metacharacter `BinaryPath` values and caps stderr at 4 KiB.
  `MCPPlugin` rejects any tool outside `AllowedTools`. `IsRunnerOnlyKind` flags
  `external-exec` and `external-mcp` as runner-only so `lotan-server` refuses
  them.
- The incident HTTP API fails closed. A hub without an incident engine
  (`Options.Incidents` nil) answers the action routes `503 unavailable` and
  lists no runners; `[watcher] enabled = false` makes run-check and
  remediate dispatch nothing and answer `503`. Manual remediation is
  admin-only, human-only and needs a recent OIDC sign-in; a refused
  allowlist answers `400`, a held or unremediable incident `409`, and no
  matching runner `503` with no action, cooldown or escalation recorded. An
  `incident-remediate` card is never operator-approvable. Unknown or foreign
  incident and approval IDs are echoed only as a scrubbed identifier.
- The incident engine in `internal/hubsupervisor` fails closed on
  remediation. A Tier 1 playbook whose params fail
  `allowed_params` records a denied `incident.remediate` audit row and
  dispatches nothing. An open circuit, a busy incident, a cooldown or an
  exhausted attempt window dispatches nothing; the circuit and window cases
  escalate to Tier 2. An approved `incident-remediate` card whose playbook
  was since removed or disabled, or whose incident's circuit opened
  meanwhile, escalates with no job; a rejected card escalates with no job.
  A Tier 1 result passes only when PreCheck, Execute and PostVerify all pass.
  Any other result, a refusal, a lost runner or a deadline abort opens the
  circuit for `circuit_breaker_duration` and escalates. A job no matching
  runner can take (`ErrNoWatchRunner`) fails its remediation the same way.
  The operator seams return their failures: `ResolveIncident` returns the
  store error, and `RunCheck` returns `ErrCheckInFlight` while the check's
  job runs and an error wrapping `ErrNoWatchRunner` when no dispatcher or
  runner can take it (a patrol `Tick` keeps the check due instead). An admin
  `Remediate` on an incident awaiting approval keeps its pending card when
  the circuit, cooldown or attempt window would hold the run. A runner's
  result status outside the `watcher.Status` values is stored as `error`.
- `lotan watcher` (`internal/cli/watcher_cmd.go`), `watcher.RunnerClient`, and
  `watcher.StandaloneEngine` fail closed on config, dispatch, and remediation.
  Config loading exits `2` on unknown TOML keys, cyclic `[watcher.topology]`
  dependencies, invalid durations, timezones, or severities, conflicting
  `*_file`/`*_env` fields, or an unreadable `--token-file` at runner startup.
  `RunnerClient` refuses duplicate active job IDs or jobs beyond
  `max_concurrent` with `WatchJobAck{Accepted: false}` and returns
  `StatusRefused` for invalid `JobSpec` payloads or unsupported job kinds.
  `StandaloneEngine` enforces `allowed_params`, cooldowns, attempt windows,
  circuit breakers, and `require_approval` locally; rejecting a pending action
  in `hub_incident_actions` escalates the incident without running the playbook.
- `internal/skilleval` estimates run cost before calling a model (`skill-history`,
  `model-history`, `token-history`, `price-floor`, or `unknown`). It refuses
  with exit 2 when the estimate exceeds `--max-cost-usd`. When `--bead`
  (default `$LOTAN_RUN`) resolves to an epic with `eval_budget_usd`,
  `internal/cli` (`skill_eval_budget_cmd.go`) fails closed on a malformed
  budget. It tightens the cap to the remaining epic budget and refuses an
  over-budget run without a run journal or an admin `"approve"` answer.

### Warn and continue

- **Scheduler pane messages.** A message that cannot reach a run, because
  its pane went away or its steer file could not be written (a
  scheduler-family error), becomes a report error and never fails the tick;
  review feedback is retried next tick. A failed steer write never falls back
  to typing, since keystrokes would land in the ACP worker's stream pane and
  not reach the agent.
- **Hub connection.** `internal/hubclient` costs one warning per outage and
  reconnects with capped exponential backoff. Mirror write errors warn once and
  continue. It never blocks ticks and never changes their exit code.
- **Telemetry.** `internal/telemetry` is never fatal, in the CLI and in
  `lotan-server serve`. Without an OTLP endpoint it touches no network. A
  failure prints at most one stderr line and leaves disabled providers. The
  server bounds its final flush to 5 seconds on exit. `MeterDevOpsMetrics`
  records the bounded-cardinality `lotan.devops.*` metrics and never fails.
  `internal/telemetry/fleet.go` records bounded-cardinality `lotan.fleet.*`
  metrics with closed-set attribute normalization, ignores nil meters, and never
  panics.
- **Fleet audit log.** `internal/audit` scrubs every string and nested field
  through `internal/redact`, strips control and line-separator runes, and bounds
  field counts and sizes before emission. `Logger.Record` is best-effort: it
  recovers panics, drops sink errors, and never aborts a fleet operation. The
  library `OpenFileSink` (not yet wired by the scheduler) refuses symlinks and
  non-regular files, writes mode `0600` files in `0700` directories, and rotates
  once to `<path>.1` at `DefaultFileMaxBytes` (4 MiB).
- **DevOps polling.** `HubForgeDevOpsSource` treats a low GitHub Actions quota
  (`forge.ErrActionsQuotaLow`) as an empty poll, not a failure. A run whose
  jobs did not fit the call budget is still recorded without jobs, so a later
  `304` loses no run.
- **Notifications.** `internal/notify` never returns an error to the caller.
- **Incident engine.** `WatcherCoordinator.Tick` runs every pass (deadline
  sweep, expired-remediation and decided-card reconcile, patrols,
  self-monitor, notification flush, open-incident gauge, which returns a
  `(repo, severity, status)` series to 0 once it has no active incident) and
  joins their errors; one failing part never skips the others. A
  Tier 2 or postmortem bead that cannot be filed is logged and the incident
  still escalates, notifies and wakes. `NotifierHub` records a failed or
  unregistered-plugin delivery as a `failed` `hub_notification_log` row and
  logs it, and never fails the incident transition that raised it.
  `Host.IngestAlertWebhook` joins a failed incident write with subscriber
  errors and still hands the alert to its owner. A failed incident-ledger
  prune or escalation notification is logged and retried on the next tick.
- **Watcher runner connection.** `watcher.RunnerClient` logs a scrubbed warning
  on register failure or stream drop and reconnects with capped jittered
  exponential backoff (1s to 60s by default) until canceled. A stream loss
  cancels in-flight jobs before reconnecting.
- **Supervisor launch environment.** A missing launch-env file, for example
  after a pane respawn, costs one warning. The supervisor command then starts
  without the caller's environment. The stale-file sweep in
  `lotan supervisor start` reports refused entries as warnings and leaves them
  in place.
- **Supervisor hub credential fallback.** When no supervisor token file is
  configured inside the supervisor runtime, `internal/cli` falls back to the
  admin token order. It prints one warning per process to stderr.
- **Supervisor denied reads.** Inside the supervisor runtime, a hub `GET`
  refused with `403` fails that read and records a deduplicated
  `hub-read-denied` escalation per route and repository, with item ids
  collapsed (`internal/cli/supervisor_denied_read.go`). This covers both the
  supervisor verbs and the runtime's flow-tick reads.
  A failed escalation write is a warning. `internal/supervisor` remembers a
  token the hub refused the supervisor list for the process lifetime. It warns
  and does not ask the hub again with that token.
- **Worktree sweep.** `internal/worktreesweep` failures become report errors
  and never fail the tick.
- **Disk hygiene.** A disk pass that cannot measure becomes a report error and
  never fails the tick. It keeps the previous disk hold, because an unmeasured
  disk is no evidence that it recovered. Each tick bounds its
  `scheduler.DiskHygiene` pass to 30 seconds, below the hub lease ack timeout.
  `internal/disk` enforces per-command deadlines on external cache tools and
  stops remaining reclaim steps when that deadline expires. A failed
  `disk.hold_entered` or `disk.hold_cleared` journal write is also a report
  error; the hold lives in `disk-state.json`, not in the journal.
- **Vault token refresh.** `internal/hubdispatch` rotates an active lease's
  Vault token outside its lock during `LeaseRenew`, deduplicating concurrent
  refreshes and applying a reconnect cooldown to prevent mint storms. A failed
  refresh logs a warning and keeps the lease valid so the next renewal retries.
  If the lease ends, leaves `active`, or fails persistence mid-mint, the hub
  revokes the unrecorded accessor under a detached 5-second timeout. On the
  worker, `HubWorker.Renewed` refuses non-regular targets, cleans up failed temp
  files, and strips token bytes from errors.
- **Vault revocation.** `internal/hubdispatch` revokes every unrevoked Vault
  accessor recorded for a lease on every terminal path: report, abort, refusal,
  ack timeout, and expiry. `hubvault.RevokeLease` stamps `revoked_at` per
  accessor (`MarkVaultLeaseAccessorRevoked`), so one failed revocation never
  skips or stamps sibling accessors. Revocation and the sweep run after the
  dispatcher releases its lock, so a Vault outage never stalls worker streams.
  The hub logs failed revocations, and `SweepOrphanedAccessors` retries every
  remaining unrevoked accessor on later ticks. The token TTL bounds any token
  the hub never recorded.
- **Worker Vault token guard and offline diagnostics.** If `worker.Run` cannot
  create the per-run Vault guard, it writes one diagnostic line to stderr and
  starts the child anyway (fail-open). `lotan doctor`
  (`internal/cli/doctor_cmd.go`) inspects `~/.vault-token`, any distinct
  `[supervisor.vault] token_file`, and `[worker.sandbox]` offline and
  read-only. It opens token files with `O_NOFOLLOW` and a 4 KiB cap, and echoes
  no token bytes. It warns on malformed shapes or `backend = "none"`, exiting 0
  on warnings and 2 on usage or I/O errors. `lotan verify`
  (`internal/cli/verify_cmd.go`) appends the same token-shape warnings and
  ignores token-file I/O errors so asset verification continues.
- **Branch sync.** `BranchSyncer` in `internal/hubsupervisor` only watches
  held PRs for conflicts and never calls update-branch: a `BEHIND` branch
  without a conflict is left alone, since GitHub squash-merges it directly. A
  `CONFLICTING` or `DIRTY` PR is recorded in `hub_pr_sync_state` for its
  (head, base) pair and wakes `branch-sync-conflict` once per pair; once the PR
  is `MERGEABLE` again (`CLEAN` or `BEHIND`) the record is cleared. A failing
  repository does not stop the others. A forge rate limit
  (`supervisorforge.RateLimitError`) ends the tick and pauses the syncer until
  the forge's retry time. The manual update-branch route still calls the forge
  and maps a conflict, a rate limit, and any other forge error to `409`, `429`
  with `Retry-After`, and `502`.
- **Alerts flow.** `AlertsFlow` in `internal/supervisorflows` raises
  level-triggered, deduplicated `alert-source-unavailable` wakes for
  `poll-failed`, `no-target-repo`, and local-only `stale-watermark` conditions.
  It marks unroutable polled or webhook alerts processed so poll cursors
  advance, and persists dropped channels until routing or exclusion clears them.
  Hub-hosted `AlertsFlow` prefixes those dedup keys with `alerts@hub|`
  (`AlertsHubDedupPrefix`) so hub level pruning targets only hub-emitted
  escalations. At `lotan supervisor run` startup under `agy`, `internal/cli`
  warns and records a deduplicated `alert-source-unavailable` escalation for any
  enabled `mcp` source missing from `mcp_servers`.
- **Defects flow.** On the local supervisor, a repository whose
  `defects.sqlite` cannot be opened is skipped for that tick while the others
  run. On the hub, a failure to hand a failed deploy or a rollback to the flow
  is logged; the holds and the soak row already record it. A failed bead
  filing wakes `defect-unfiled` and the defect stays without a bead. Without a
  wired rollback capability, the standalone case, a soak breach wakes `defect-soak-breach`
  for a human instead of acting. Storm, cap, and oscillation breakers hold
  drains and wake the model, and never drop a defect. Origin correlation never
  guesses and never blocks filing: a failed or ambiguous lookup is logged and
  a deployed defect falls back to `origin_commit` plus `legacy-unattributed`; a
  failed retro origin backfill is logged while the retro still lands.
- **Release PRs.** `ReleasePRManager` in `internal/hubsupervisor` never
  updates a branch: a `BEHIND` Release Please PR goes straight on to the CI
  nudge and merge. It persists `nudge_sha` in `hub_release_prs` before closing a PR for its
  single CI nudge so restarts never loop (a failed reopen retries once, then
  marks `failed`). It records a `merging` row durably before it calls merge,
  and never merges when that write fails. Directly before a merge under a
  release plan it reads the release train's hold, the plan and the release
  owner again; an admin owner, a changed plan or run, a hold, or a lost plan
  authorization holds the row (`held`), and an unreadable record merges
  nothing. Each merge passes the release-train
  gate (`hubcloseout.CheckMerge`); a gate refusal holds the row (`held`)
  without a wake. A repository allows one `merging` or `verifying_release` row
  at a time; a `merging` row older than five minutes counts as a dead call and
  frees the slot. Red CI, a refused merge, or a failed or timed-out release
  workflow marks the row `failed`, audits it and wakes once
  (`release-pr-failed`); a merge conflict marks it `failed` and wakes
  `release-pr-conflict` once per (head, base) pair. A forge rate limit ends the
  tick and pauses the manager until the retry time, and a failing repository
  does not stop the others.
- **Release transition table.** `internal/releaseplan` holds the one table of
  allowed release plan and promotion state changes (`PlanTransitions`,
  `PromoTransitions`): from state, event, to state, the actors that may cause
  it (`supervisor`, `admin`, `hub`), whether the release owner gates it, and
  the guards it needs (a person past a required approval, the approved card's
  head, the current Ring 1 promotion, a rollback that ran). Every
  `release_pipeline.go` route, both release approval kinds and every
  `ReleasePipelineManager` step call `CheckPlan`/`CheckPromo` before they
  write. A route answers a refusal with `409` and the table's code; the manager
  skips the step and audits `release_pipeline.transition_skipped`. Nothing
  leads out of `cancelled` or `released`. The hub leads a plan out of
  `frozen` (`EventUnfreeze`) only for plans a release run's failure froze
  and that still carry that run's freeze reason, back to the state each had,
  before that run records `released` or when an admin unfreezes the
  cancelled or released run. The one other way out is an admin's
  `EventAdminUnfreeze` (owner-gated, release control only), to a state a
  failed soak freezes or to `needs_human`. The hub-only
  `EventRetry` and `EventCarryPromote` events serve release control alone. A `promoting` or
  `soaking` plan that requires promote approval never changes its head. An
  admin waiver stays the effective qualification of its head
  (`LatestQualificationForSHA`, the manager's current qualification) until an
  admin changes the waived row; a later non-admin row for that head is
  recorded and moves nothing.
  Release-pipeline routes answer storage failures with `internal error`, never
  with database error text.
- **Release pipeline.** `ReleasePipelineManager` reconciles each enabled
  repository's live plans oldest first, and a failing repository does not stop
  the others; its errors are joined. While an admin owns the release, the
  manager suppresses automatic forward steps and records `waitingReason` on the
  plan instead of failing or waking. It clears `waitingReason` when ownership
  returns, the plan advances, or the plan freezes. A plan transition writes
  conditionally with `UpdateReleasePlanIfState` and skips on
  `ErrReleasePlanConflict`, so the next tick sees the new state. A plan that requires staging without a staging adapter or
  deploy runner wakes `release-staging-blocked`, and an RC failure with no bug
  bead filed wakes `rc-qualification-failed`. A head move withdraws the plan's
  pending `release-promote` cards for the old head.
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
- **DevOps flow.** The standalone `devops` flow logs and skips a repository
  whose lifecycle config, layout, or local store fails to resolve, and polls
  the others. A source that fails several polls in a row raises a level wake
  (`devops-source-unavailable`) that repeats every tick until the source
  recovers.
- **Hub mirror first clone.** `hubcloseout.Mirrors` runs a missing mirror's
  first `git clone --bare` in the background under `DefaultCloneTimeout`
  (30 minutes), at most one per mirror, into a side directory renamed into
  place, holding no mirror mutex. A failed clone backs off per mirror
  (exponential, capped) and is logged once per failure episode, plus one
  recovery log. Periodic passes (the closeout runner `Tick` and the
  `hubsupervisor.Host` periodic flows) mark their context `NoCloneWait`, so
  a not-ready repository fails fast with `ErrMirrorNotReady` and is skipped
  quietly while the others run; explicit triggers still wait for the clone.
  When a clone completes, `Mirrors.OnReady` (wired in `internal/hubcmd`)
  calls `Host.MirrorReady`, which makes every periodic flow due again.
- **Supervisor budgets.** A governed action spends its budget unit only
  after it succeeds. A budget entry that cannot be recorded is logged and the
  action stands, so a store failure may under-count by one.
- **Supervisor wakes.** `SendSupervisorWake` returns `ErrSupervisorOffline`
  when no permitted supervisor is connected, so the caller can buffer the
  wake. An approval-decided wake that is not delivered is only logged. That
  wake is actionable: it never opens an escalation, and the supervisor closes
  the open escalations about the decided card, its target or its bead. A
  worker-question wake is pushed off the client's receive loop; an
  undelivered one is logged at warn level and left to the supervisor's
  question polling. In `internal/supervisorrun`, question wakes jump ahead of
  non-question wakes in the pending queue, and owner-decision wakes
  (`supervisorflows.IsOwnerDecisionKind`) are never queued to the supervisor
  LLM. `release-owner-changed` and `release-plan-frozen` wakes are
  best effort and log delivery errors at debug level. Refreshing `lastActiveAt`
  (`TouchReleaseOwner`) after an owner's own action is also best effort.
- **Supervisor session recycles.** `[supervisor.runtime]`
  (`internal/config/supervisor.go`) and
  `.lotan/harness/lotan/src/supervisor-context.ts` default trim thresholds to
  200000 high and 140000 target tokens. `Runner` (`internal/supervisorrun`)
  records each session's post-bootstrap token count
  (`ContextMeter.BaselineTokens`) and raises the effective high watermark above
  it, preventing immediate start-up recycles. Watermark recycles wait until the
  session finishes a wake when wakes are pending, while the hard ceiling still
  forces a recycle on an active turn. Three unproductive recycles or harness
  restarts in 10 minutes (`DefaultRecycleLoopThreshold`,
  `DefaultRecycleLoopWindow`) mark `RuntimeState.Degraded` and raise a sev1
  `session-recycle-loop` escalation (`EscalationKindRecycleLoop`). Completing a
  wake or restarting the supervisor clears `RuntimeState.Degraded` and closes
  the escalation.
- **Supervisor triage.** `internal/supervisorrun` opens the escalation for a
  judgeable server wake (`JudgeableWakeKinds`) as `triaging`, hidden from the
  operator while the LLM verifies it. Owner-decision wakes skip `triaging` and
  open `needs_decision` directly without waking the LLM. A judgeable wake's
  default deadline is a queue backstop (600 s) until delivery, then 240 s from
  delivery, extendable once by 180 s. A passed deadline, an undelivered wake,
  or a harness that is down promotes it to `needs_decision`, so triage always
  fails open to the operator. Worker-question triage caps undelivered queue
  wait at `DefaultQuestionTriageMaxQueueWait` (60 s), and an `AdminOnly`
  question skips triage to fail open immediately. Handing a question to the
  operator always opens one `needs_decision` escalation (and also launches a
  prompt pane when a launcher is configured). When `PendingQuestions` returns a
  `PartialPendingQuestionsError` (or fails completely), the runner keeps
  tracked question records and escalations for unreadable repositories and
  falls back to Hub-pushed `worker-question` payloads.
- **Escalation severity and the needs-you check.** Severity fails safe: an
  escalation with no severity (from an older runner) counts as sev1, and an
  actionable wake whose facts classify as sev1 or as an owner-only decision
  still opens an escalation. A
  legacy `needs_decision` record with no stored facts that is not Renovate's
  stays sev1 until a write classifies it again. A storage or backup fault
  (failing disk or pool, scrub errors, a stale, missed or failed backup) is
  sev1 whatever severity word the alert carries. So are the conditions only a
  person can clear: Vault `reauth-required`, a closeout `release-failed`, a
  `release-soak-freeze`, a `defect-rollback-failed`, a release run's
  `release-needs-human`, the `release-step-failed` of a run that froze
  the train, and a local `hub-lost-during-rollout`. Each failure of a release run carries the next `condition_rank`,
  so a later failure, after a resume or in a new attempt, is worse and
  reopens an escalation a person answered. With the defects
  flow hosting webhook alerts, `supervisorflows.AlertSev1Wake` still raises a
  sev1 alert wake for a critical alert, and its resolve closes that
  escalation. Silence is not a fix: an alert that goes quiet past its window
  reports a `supervisorflows.QuietCleared` cause, which
  `supervisorflows.ClosesOnClear` lets close only a non-sev1, runner- and
  hub-side. The
  hub holds a new or worsened needs-you candidate (`sev1` or an owner-only
  decision under `supervisorflows.IsOwnerDecisionKind`, such as
  `suggested_action = "owner-decision"`, `worker-question`,
  `parked-needs-human`, or `blocker-held`) out of needs-you until
  `StaleReconciler.CheckOne` confirms its cause still holds (30-second
  timeout). The check fails open: after `hubserver.EscalationCheckGrace`
  (15 seconds) the candidate counts as needs-you anyway, and a failed read
  leaves it open and stamped checked. The registry sweep runs at least four times
  per grace and publishes that flip without a push. A cause-gone close needs
  positive evidence: a flow clears only a cause it saw disappear, and a
  `workflow:<name>` cause closes only when the latest default-branch run of
  that workflow succeeded and started after the escalation was created. An
  unreadable run list, a run with no workflow ID, or two workflows sharing
  the name is not sure and closes nothing. A pending approval card on a PR
  never closes a sev1 or owner-only decision, and no open bead (one naming the
  PR or a closeout's epic, or a child of that epic) parks one. A quiet clear that leaves a sev1
  open keeps the operator's answer to it. A storage fault is judged on the
  alert's title and body, never its channel's name. A cause-gone close
  also forgets the subject's answer, so a recurrence is a new episode; a
  duplicate close for a pending approval card keeps it. Answer memory expires
  after 30 days. An answer over 1 KiB is refused (`413` on the hub,
  `ErrInvalidEscalation` in the runner), never truncated.
- **Chores flow.** A repository whose chore beads cannot be listed is logged
  and skipped while the others run. The flow records the `chore-overdue`
  counter (`hub_reset_counters` on the hub) before it raises the wake, so a
  chore wakes at most once. A counter that cannot be recorded reads as spent
  and suppresses that wake rather than risk repeating it.
- **Stale reconciliation.** `StaleReconciler` in `internal/hubsupervisor`
  runs once a minute by default. A failed read (beads, forge, repo list) leaves the
  affected escalations and cards untouched until the next pass; a failed
  withdrawal or supervisor command is logged and retried on the next pass. It
  undoes only the parks it made itself. It closes an open, in-progress or
  blocked `renovate-fix` bead as obsolete only when a complete open-PR list
  (shorter than `hubforge.OpenPRListCap`) omits its PR, and audits each close
  as `bead.close`. A failed close is audited as `failed` and leaves the drain
  and lease for the next pass; a failed drain removal or lease abort is logged
  and fails the tick. The same complete-list rule decides whether
  `ServerUnblockSource` reports a named PR as gone. Level pruning skips what a run could
  not observe (`FlowReport.Unobserved`: an unread repository, or the whole
  flow during a rate-limit backoff). For `alerts`, `PruneLevel` resolves only
  escalations whose dedup key starts with `supervisorflows.AlertsHubDedupPrefix`,
  leaving local supervisor escalations intact.
- **Failing ticks.** `internal/health` records one failure and one recovery
  event per episode, so a persistent failure does not grow the journal.
- **Release-watch start reconcile.** When a release build's loop starts,
  `internal/update` reconciles the user scope if its record is behind that
  release. A failed user-layout migration (`BeforeReconcile`), user-scope
  reconcile, consumer re-render, or checkout retirement (`AfterReconcile`)
  prints a warning and never stops the loop. An explicit `lotan update`
  returns the same failures as an error.
- **Hub human-action audit.** Token mint and revoke, terminal start and
  attach, and the `api.request` row for an OIDC change are audited best
  effort after the action: a failed write is logged, never turned into a
  lost token secret or an undone action. Sign-out clears the session cookies
  even when revoking the stored session fails, and logs that failure.
- **Skill-eval evidence publishing and budget settle.** Publishing verified
  evidence to `<git-common-dir>/lotan/eval-evidence` and settling a held epic
  budget warn on failure and never fail the run. An unsettled hold remains in
  the ledger and reduces remaining budget until resolved.

### Durability and concurrency

- **Journals.** Appends take an exclusive `flock` and seek to the end. A torn
  final line is skipped on read. Journals are Unix-only.
- **Conductor election.** A held `flock` file descriptor is the lease. The
  kernel releases it on any exit. A hung conductor keeps the lock by design.
- **Hub leases.** `internal/hubstore` enforces one live lease per bead and
  increments the fencing token in the inserting statement. Migrations are
  numbered and forward-only, with shared DDL plus per-dialect statements in one
  transaction. Migration v11 adds the three `hub_security_*` tables, v12
  adds `hub_deploy_auth`, v13 adds `hub_release_runs`, `hub_release_steps` and
  `hub_release_train.hold_run_id`, v14 adds `hub_sessions`, and v15 adds the
  incident ledger tables. The runner
  applies every version absent from `schema_migrations`, so a number skipped
  for another branch still applies when it lands: a store already at v12, v13
  or v14 still gains v11. On Postgres a session-level advisory lock serializes
  migrations across hub replicas that start together. A standalone
  `devops.sqlite` that recorded the DevOps schema as the legacy v5 is
  re-recorded as v10 without re-running its DDL. A decided approval never
  reopens: the first decision wins. Both `renovate-merge` and
  `release-pr-merge` card IDs derive from repo, PR number, and head SHA, so
  a rejected card never reappears for the same head.
  `hub_release_qualifications` enforces one row per
  `(hub_repo_id, head_sha, component, cycle)`, so
  `UpsertReleaseQualification` is idempotent, preserves `qual_id` and
  `started_at`, and never overwrites a waived row; admin waivers and admin
  re-records use `UpsertReleaseQualificationAdmin`. The hub assumes one active
  writer per store.
- **Release ownership.** `SetReleaseOwner` (`internal/hubstore/release_owner.go`)
  updates `hub_flow_state` in one transaction with an optional
  `expectedGeneration` check (`ErrReleaseOwnerConflict`) and compare-and-swap on
  `state_json`. `SetReleaseOwner` and `DeleteReleaseOwner` keep the highest
  generation issued in the `release-owner-generation` flow of `hub_flow_state`.
  Generations therefore stay monotonic across deletion and corrupted-record repair.
- **Release plans.** `ReleasePipelineStore` exposes only conditional plan writes
  (`UpdateReleasePlanIfState`), never an unconditional overwrite. A stale state
  returns `ErrReleasePlanConflict`. Manual plan freeze retries up to five times
  on conflict so a freeze wins over concurrent transitions.
  `SupersedeOldQualifications` never supersedes a waived qualification row or
  a row of the head a `promoting` or `soaking` plan is pinned to.
  `LatestQualificationForSHA` returns an admin waiver of the head ahead of any
  later non-admin row.
- **Release runs.** `CreateReleaseRunForPlan` inserts a run only while its
  plan has no live run. SQLite runs the conditional insert under its single
  writer; Postgres takes a transaction-scoped advisory lock on the plan.
  `ReplaceReleaseRunControl` replaces a run's contents only while its state is
  unchanged and no approval digest is bound (`ErrReleaseRunConflict`).
  `UpdateReleaseRunIfState` writes only while both the state and the
  `updated_at` the writer read are unchanged, so a soak action that keeps the
  state is never overwritten; every writer moves `updated_at` past the value
  it read.
- **Incident ledger.** `UpsertIncident` folds a repeat observation into the
  existing `(hub_repo_id, fingerprint)` row, so concurrent observers never
  lose an occurrence. `EnqueueNotification` returns the existing row for a
  notifier and dedup key inside the dedup window instead of queueing a second
  send. `ReconcileExpiredActions` marks a remediation still `dispatched` past
  its deadline as `aborted` and never retries it.
- **Watch jobs.** A watch job is never re-dispatched blind, because a
  remediation must not run twice. `WatchDispatcher` keeps in-flight jobs in
  memory only. A job past its deadline is aborted (`AbortWatchJob`) and
  reported `timeout`, a refusal `refused`, and a job whose runner disconnects
  or reconnects ends as `error`. A job a runner reports holding that the hub
  does not know, one issued before a hub restart, is aborted, and a result
  for an unknown or stale attempt is dropped. An `incident-remediate` card's
  `target_ref` is `<incident_id>:<playbook>:<attempt>`, so a restart reuses
  the pending card instead of opening a second one. A notification held for
  quiet hours, or left `pending` by a restart mid-delivery, is stored and
  delivered by the next `NotifierHub.Flush`.
- **Hub dispatch.** `internal/hubdispatch` serializes every store and tracker
  operation under one mutex. It expires unacknowledged and unrenewed leases and
  releases the bead with a handoff note.
- **Lease reports.** The dispatcher saves a worker's `LeaseReport` on its
  lease, now `completing`, before it writes to Dolt, so a tracker outage or a
  hub restart never loses a report. Every dispatch tick re-applies each saved
  report until the tracker accepts it; every tracker write is safe to repeat.
  The first saved report wins. A `completing` lease never expires and its bead
  is not dispatched again. A report for a bead that no longer exists is
  dropped and the lease released. An operator abort discards the saved report.
- **Acceptance leases.** The dispatcher leases a finished epic drain's epic
  bead itself with `workflow = "acceptance"`, at most one live lease per
  epic. It writes `running` at the `epic/<id>` tip into `acceptance_json`
  after the claim and before the push, and gives the lease back if that write
  fails. A refused, expired or aborted acceptance lease turns `running` back
  to `pending` so the epic is leased again. A report the hub cannot apply
  stays saved on the `completing` lease and is retried; remediation child beads
  carry an `acceptance-dedup:` line, so the retry files no duplicates. The
  epic branch tip comes from a cache refreshed in the background from the
  bare mirror, so no Git call runs under the dispatcher's lock, and
  escalation wakes are sent after the lock is released.
- **Bead close ownership.** The hub claims a leased bead in Dolt as
  `lotan-hub`, and `internal/worker` exports `LOTAN_HUB_LEASE` and
  `BEADS_ACTOR=lotan-hub` to a hub-leased agent, so the agent's `bd` and
  `.lotan/scripts/bead_tracker.py` close or release the bead under the hub's
  actor. A standalone run never inherits `LOTAN_HUB_LEASE`. The hub stays the
  backstop: on a `completed` lease report it closes a non-research bead that
  is still open and leaves a closed bead alone, so a close from both sides is
  idempotent. If the tracker write fails, the hub logs it and retries the
  saved report on the next tick (see **Lease reports**).
- **Bead create and drain.** A supervisor bead create with a drain writes the
  bead to Dolt and then the drain to the hub store, with no transaction across
  the two stores. If the drain write fails, the bead remains and the request
  fails with an error that names it.
- **Security rotations.** `internal/hubserver` detaches manual and
  card-approved rotation execution and persistence from the HTTP request
  context under bounded timeouts. A client disconnect never aborts verification
  or strands a `hub_security_rotations` row in `pending_approval`. On each
  tick, `SecurityFlow` reconciles stale non-terminal rotation rows: `running`
  rows older than 30 minutes fail, and `pending_approval` rows reconcile from
  their approval card. Rejected cards mark the row `rejected`, withdrawn cards
  mark it `failed` immediately, and approved or missing cards mark it `failed`
  after 30 minutes. Rows recovered without executing never start
  `rotation_cooldown`.
- **Tracker commits.** `internal/tracker` makes tracker state durable at commit
  points and never pushes. `config.ReadTrackerIdentity` locates the tracker
  through `config.TrackerDir` and reads the tracker shape, `server_host`, and `server_port` only from the user configuration
  layers (default `local`) and the Dolt database from bd's `.beads/metadata.json`.
  Inside a worker pane of the same repository (`LOTAN_RUN` set, `LOTAN_REPO`
  matching), it takes them from `LOTAN_TRACKER_IDENTITY` and opens no user
  layer. A value other than the exact JSON form fails as a configuration
  error, and the message never echoes the value.
  Committed `[tracker]` identity keys and `server_database` in any layer are
  warned about and ignored, so a repository cannot redirect its own tracker.
  An invalid identity fails closed as `identity-invalid` before any `bd`
  command runs. Without a usable `lotan`, `.lotan/scripts/bead_tracker.py`
  fails closed as `identity-unavailable` and probes nothing.
- **Supervisor pending wakes.** `Runner` (`internal/supervisorrun`) persists
  undelivered wakes in `RuntimeState.PendingWakes` (`runtime-state.json`) across
  session recycles and runner restarts. It removes them only after wake delivery
  succeeds. The persisted queue caps at 32 entries, prefers release wakes during
  eviction, and excludes transient question-triage wakes.
- **Epic eval budget and evidence store.** `internal/evalbudget` appends
  `lotan.skill.eval.spend/v1` comments to the epic bead, so concurrent runs
  never overwrite each other's spend. A crashed run's hold stays held until
  settled. `internal/skilleval` writes each evidence-store entry to a sibling
  temporary directory and renames it atomically into place, keeping a passing
  entry over any non-passing one.

## 5. Architectural invariants and non-goals

### Invariants

- The journal is the only durable scheduler state. No package caches a board or
  run state across calls.
- Re-running a tick against unchanged state emits no new events.
- The scheduler owns each run's worktree. The agent starts inside it.
- The scheduler never merges a pull request, and it opens only the epic
  integration pull request. `internal/scheduler` never imports
  `internal/supervisorforge`, directly or transitively (`NO MERGE BY DESIGN`).
- Every hub merge passes the release-train gate in `internal/hubcloseout` and
  names the reviewed head SHA; repositories default to `patch-only`,
  `ReleaseTrainWatcher` returns a repo to `patch-only` silently on a `.0` tag
  (audit + SSE, no approval card), and only an admin `override` merges a green,
  clean held PR past the gate while keeping `patch-only`. The override never
  passes the epic acceptance gate; only an admin waiver pinned to the head does.
  `CloseoutFlow` neither drives nor escalates a PR the train holds (any PR
  under a release hold, or a PR in `patch-only` whose normalized title
  classifies as a capability).
- `renovate-fix` beads end at green checks (`gate:ready-pr`) and never merge.
  Only `RenovateFlow` or an approved `renovate-merge` card merges a Renovate
  pull request, and neither merges while a rollout, soak, or hold is active.
- With `[server] enabled = true`, the thin supervisor runs no local flow and
  holds no Vault token. `lotan-server serve` with `--supervisor-config` wires
  the deploy action backend, the flow host, and, when declared, the Vault
  diagnostics, seeding, and deploy pre-flight service (`Options.Vault`,
  `Options.RepoPreflightVault`), the rotation executor, and the security ingest
  webhooks. A configured server forge wires
  the pull-request merge and closeout backends. The flow host,
  `internal/hubsupervisor`, runs only the flows that `[flows.*]` enables, plus
  the release-train watcher, the branch syncer, the stale reconciler, and (when a server forge and at
  least one `release-please`-mode repository are configured) `ReleasePRManager`.
  When `[release_pipeline]` or any `[repos."<id>".release_pipeline]` is
  enabled, `internal/hubcmd` wires `ReleasePipelineManager` into
  `Options.ReleasePipeline` and into `ReleasePRManager.Attestation`. It also
  wires `hubserver.Options.ReleasePipelineEnabled` for repository opt-in,
  `hubserver.Options.ReleasePipelineRequireAttestation` for the Release Please
  merge attestation gate, and `hubserver.Options.OnReleaseSoakFailure` to
  `Host.HandleSoakFailure`. Without an enabled pipeline policy,
  `ReleasePipelineManager` stays off.
  When any `[repos."<id>".release_control]` is enabled, `internal/hubcmd`
  builds `ReleaseController` into `Options.ReleaseControl`, makes it the plan
  source of the closeout flow, the branch syncer, `ReleasePRManager` and
  `ReleasePipelineManager.Control`, and binds it, through a late-bound link
  (`releaseControlLink`), to the hub server's `ReleaseRuns`, `ReleasePlans`,
  `ReleaseControlEnabled`, `ReleaseOperatorTargets` and a GitHub JWKS
  `ReleaseOIDC` verifier before the server accepts a request. The hub's own
  process feeds the controller's rollout check and the soak signals
  (`internal/hubcmd/release_soak_sources.go`): a boot ID and a loopback
  `/healthz` probe, a `LogCounter` around the hub's log handler for the
  WARN/ERROR rate, live clients, drains, stuck work and active defects
  from the client registry and the store, and configured URL or GitHub Actions
  workflow probes (`probeReader`, using `internal/hubforge` for workflows). A
  reader that cannot read returns an error, and an empty probe slice counts as
  missing data, so rollout waits and the soak never passes. A
  reported operator step triggers one background controller run.
  `internal/hubcmd` passes the dispatcher to the controller as
  `ReleaseControllerOptions.ClientVersions`, so a plan's minimum client
  version reaches leasing.
  `lotan-server` refuses to start when release control is enabled without a
  server forge, the release pipeline manager, a bead tracker to file fix
  beads, or the dispatcher.
  Every flow except `vault` defaults to off, and the server refuses an unknown
  flow name.
- No package under `cmd/` passes a `hubcmd.Option` or `cli.Option`. No flag,
  environment variable or configuration key of a released binary sets one; only
  the test mains under `internal/itest/` reach these seams.
- The hosted `devops` flow reads a repository's SLOs only as data from its
  bare mirror and never executes repository code. It wakes the supervisor only
  for a confirmed regression within the open-bead cap and the per-fingerprint
  cooldown, and it never creates a bead itself.
- The branch syncer never touches drafts, Release Please pull requests, or
  dependency-update pull requests, and it never merges or updates a branch.
- Per-repository release policy (`[repos."<id>".release]`) comes only from
  `--supervisor-config`; `ReleasePRManager` merges at most one Release Please
  PR per repository at a time, never auto-merges a major bump, and ignores
  legacy `release-bump/*` branches.
- With `[server] enabled = false`, `lotan supervisor run` runs the closeout,
  renovate, unblock, self_release, alerts, deploy, defects, devops, and
  security flows locally, and it renews its own Vault token.
- A push alert claimed by an `IncidentSubscriber` (every alert while the hub
  hosts the `defects` flow) never raises `AlertsFlow`'s new-alert wake, so one
  alert never gets two beads.
- A `watcher-runner` client is never leased a bead.
- Lotan never reverts a commit on `main`, with one exception below. The
  `defects` flow only reads revert commits from history and answers a soak
  breach with a runtime rollback or a forward-fix bead. The exception is
  release control's rollback: it opens one revert pull request of the
  rollout merge in the rollout (GitOps) repository, merged through the
  normal merge gate behind the run's hold.
- A server deploy runs only an adapter from the server's own
  `--supervisor-config`. A server credential rotation runs only a rule and
  adapter from that same file.
- A blanket deploy grant authorizes deploys only. A credential rotation or a
  CVE fast-track merge never runs under it, and `deploy_hold` always
  overrides it.
- A `RoleSupervisor` token never reaches an admin-only route.
- An admin token that does not cover every repository never reads or changes
  another repository's data, and never administers tokens.
- When a supervisor token file is configured, the supervisor runtime never falls
  back to an admin token.
- A supervisor token never runs a guarded mutation covered by an admin's release
  ownership.
- `X-Lotan-Actor` is an audit hint only and never grants authorization.
- A state change authenticated by the browser session cookie never runs
  without a same-host or `--allowed-origins` `Origin`.
- A supervisor unparks a gated bead (deploy or `never_unattended`) only with
  a person's approved decision targeting that bead, and never removes a
  guardrail or `deploy` label itself; the unblock flow only surfaces
  `park-resolved` and `parked-needs-human` wakes and never unparks a bead.
- An automatic flow never drains a bead carrying the consent label `no-auto`:
  draining counts as consent to work it, which only a person gives.
- A supervisor branch reset is capped at `MaxBranchResets`. Only an admin
  override passes the cap.
- Only `lotan-server` holds the Vault server token that mints lease tokens.
  `internal/hubdispatch` revokes every recorded accessor for a lease, including
  rotated tokens, when the lease ends.
- Vault diagnostics, mechanical seeding, and deploy pre-flight are
  server-mediated and zero-echo: no HTTP route, gRPC message, CLI verb, or audit
  row accepts or returns a secret value, human-managed secrets
  (`source = "human"`) are never seeded, and worker panes reach only the
  read-only, lease-fenced `lotan vault probe`.
- `bd` is the only work queue. The scheduler keeps no second backlog.
- Every shell-out to `bd`, `git`, `gh`, or a multiplexer goes through
  `internal/process`, except the two bypasses named in `Runner`'s doc comment.
- `internal/multiplexer` imports only `internal/errs`, `internal/term`, and the
  standard library.
- `internal/defects` imports only `internal/redact`, `internal/term`, and the
  standard library, and does no IO and reads no clock; callers inject time and
  delivery identifiers.
- The hub stores bearer tokens and browser session secrets only as SHA-256
  hashes.
- A person signed in through OIDC reaches a route only when `tiers.go` lists
  it for their role; every other route is admin-only.
- Every browser sign-in is audited; an OIDC sign-in that cannot be audited
  creates no usable session. The admin-token sign-in, the fallback when
  everything else is down, is the one exception: its failed audit write is
  logged and the sign-in proceeds.
- A conductor dials the hub. The hub never dials a conductor.
- Generated artifacts (`payload.tar.gz`, `*.pb.go`, `internal/hubui/dist/`)
  never enter Git.
- Telemetry failure never changes scheduler or server behavior or exit codes.
- In-pane review subagents run read-only unless `review_shell` permits shell
  access, and `agy` subagent prompts travel on stdin rather than argv.
- An over-budget skill eval run never self-approves; only an admin's `"approve"`
  answer to its `worker.AskAdminOnly` journal question raises the epic spend
  allowance.

### Non-goals

- Lotan does not replace `bd`, Git, or the forge. It drives them.
- Lotan does not provide a per-repository web server. The hub is the only
  dashboard.
- Lotan does not terminate TLS or run an identity provider in the hub.
- Lotan does not provide a leader-election protocol with heartbeats.
- Lotan does not support non-Unix platforms. Journal locking uses `syscall.Flock`.
- Lotan does not restart a live worker pane when the conductor reloads.
