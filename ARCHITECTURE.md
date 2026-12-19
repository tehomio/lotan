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
| Git and GitHub | Worktrees, branches, pull requests, CI state, releases | `internal/worktrees`, `internal/forge`, `internal/github`, `internal/update` |
| Pi, Claude, Codex, Agy | Agent harnesses that run inside worker panes | `internal/harness` |
| zellij, herdr, herdr-core, tmux | Terminal multiplexers that host panes | `internal/multiplexer` and its adapters |
| OpenTelemetry (OTLP) collector | Optional trace, metric, and log sink | `internal/telemetry`, `internal/journalotel` |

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
  hub -->|git, gh| gh
```

## 2. Containers and boundaries

### Processes

| Container | Entry point | Owns |
|---|---|---|
| `lotan` conductor | `cmd/lotan` calling `internal/cli` | Reconcile loop for one repository's fleet |
| `lotan worker` wrapper | `internal/worker`, started by the conductor in each pane | One agent process, its signals, and its resource limits |
| Agent harness | Command from `[worker]` config | The agent's own session |
| `lotan-server` hub | `cmd/lotan-server` calling `internal/hubcmd` | Client registry, bead dispatch, leases, dashboard |

The conductor never starts the agent directly. It starts the worker wrapper,
which journals the agent's lifetime and forwards signals.

### State

- **Journals.** Each run has an append-only JSONL journal. The scheduler and
  the worker both write it. The journal is the only scheduler state.
  `internal/store` replays journals to rebuild the board on every call.
- **Home layout.** Per-repository state lives under `~/.lotan/repos/<repo key>/`.
  Registries and user-wide configuration live under `~/.lotan/`.
- **Tracker.** `bd` owns bead state. The scheduler keeps no second queue.
- **Hub store.** `internal/hubstore` persists repositories, drains, leases, and
  token hashes in SQLite (default) or Postgres. The hub keeps registered
  clients and their last pushed state in memory only.

### Protocols

- **Conductor to hub.** One gRPC `HubService` (`proto/lotan/hub/v1/hub.proto`).
  The conductor dials the hub, registers, and holds a bidirectional `Connect`
  stream. The hub never dials the conductor.
- **Browser to hub.** HTTP JSON, a server-sent event stream, and a WebSocket
  for terminal attach. The hub relays each browser action over the client's
  `Connect` stream.
- **Hub listener.** One port carries gRPC (HTTP/2 without TLS) and the HTTP mux.
  `internal/hubserver` routes by content type.
- **Hub to Dolt.** `internal/doltbeads` speaks the MySQL wire protocol.
  Worker-mode hubs select and claim beads there without the `bd` binary.
- **Conductor to herdr-core.** `internal/hcrpc` speaks JSON-RPC 2.0 over a
  unix socket for terminal list, start, attach, and kill.

### Trust boundaries

- **Hub credentials.** `internal/hubserver` authenticates gRPC and HTTP
  callers with a bearer token from a private token file or with per-worker
  tokens. `internal/hubstore` stores token hashes only. The
  `--insecure-no-auth` flag disables authentication, and the hub serves no TLS.
  Run it on a trusted network.
- **Agent sandbox.** `internal/sandbox` optionally wraps the agent in macOS
  Seatbelt, Linux bubblewrap, or an operator command prefix. It denies the
  private `~/.lotan` roots and masks credential locations.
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
- **Merge authority.** The scheduler never merges a pull request.
  `internal/github` has no merge method. The pane that wrote a change lands it.
  The one exception is `internal/update`, which requests auto-squash-merge
  only on its own asset-update pull request. The forge's branch rules decide
  when it lands.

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
  pull request with `gh`, and requests auto-squash-merge. Materialized overlay
  formulas are untracked by contract and are refreshed in place
  (`install.ReconcileOverlayFormulas`). The user scope, and a root outside Git
  or whose base ref holds no install, are reconciled in place — the latter only
  while the checkout tracks none of the payload's files; otherwise nothing is
  modified or recorded.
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
| `internal/throttle`, `internal/usage`, `internal/budget`, `internal/pressure` | Fleet sizing from subscription usage, API spend caps, and memory pressure |
| `internal/worker`, `internal/worktrees` | The pane wrapper and the worktree it runs in |
| `internal/health`, `internal/reload`, `internal/notify` | Failing-tick records, restart on binary change, operator notification |
| `internal/closeout` | The epic closeout gate, shared with the hub |

### Hub

| Package | Owns |
|---|---|
| `internal/hubserver` | The gRPC service, HTTP mux, authentication, and relay of requests and terminal bytes |
| `internal/hubclient` | The conductor's best-effort connection to the hub |
| `internal/hubdispatch` | Lease broker: sweep, route, lease, claim, and push |
| `internal/hubstore` | Persistent store with database-enforced lease invariants |
| `internal/hubcloseout` | Server-side epic closeout over bare Git mirrors |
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

- A requested sandbox that cannot be provided is an error.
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
  forward-only. The hub assumes one active writer per store.
- **Hub dispatch.** `internal/hubdispatch` serializes every store and tracker
  operation under one mutex. It expires unacknowledged and unrenewed leases and
  releases the bead with a handoff note.
- **Tracker commits.** `internal/tracker` makes tracker state durable at commit
  points and never pushes.

## 5. Architectural invariants and non-goals

### Invariants

- The journal is the only durable scheduler state. No package caches a board or
  run state across calls.
- Re-running a tick against unchanged state emits no new events.
- The scheduler owns each run's worktree. The agent starts inside it.
- No code path in the scheduler or hub merges a pull request. The scheduler
  opens only the epic integration pull request. The only automatic merge
  request is `internal/update` asking auto-squash-merge on its own
  asset-update pull request.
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
