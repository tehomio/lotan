# Proposal: Hub-Dispatched Multi-Worker Bead Scheduling (`hub-bead-dispatch`)

## Problem

Today each `lotan loop` runs an independent local scheduler (`internal/scheduler/tick.go:64`) that maintains its own local journal-backed drain list (`internal/drains/drains.go:51`), polls `bd` directly, claims beads locally, and runs epic closeout locally (`internal/scheduler/epicclose.go:171`). `lotan-server` is a passive in-memory observer and command relay (`internal/hubserver/registry.go:113`, `internal/hubserver/service.go:38`) secured by a single shared bearer token (`internal/hubserver/auth.go:202`).

When multiple machines or worker pools share a repository backed by a remote Dolt server, this topology breaks down:
- Operators must duplicate and manually synchronize drain lists across hosts.
- Multiple loops race on `bd ready` / `bd claim` and on epic integration PRs / closeout (`internal/scheduler/epiccloseout.go:1`), risking duplicate work or conflicting closeout state.
- Heterogeneous workers (different harnesses, providers, models, OS/arch, or specialized host tags) cannot receive capability-matched work from a shared queue.
- A single shared `--token-file` grants every connected client full hub and cross-repo authority with no per-worker revocation or repository scoping.

## Scope

### In scope
- **Centralized Hub dispatcher & lease broker (`internal/hubdispatch`, `internal/hubstore`):** Persistent store on `lotan-server` (SQLite default via existing `modernc.org/sqlite`; Postgres supported via `pgx/v5/stdlib`) storing shared repo registrations, shared drain lists, active/historical leases with monotonic fencing tokens, and hashed worker credentials.
- **Direct remote Dolt tracker access (`internal/doltbeads`):** `lotan-server` connects directly to shared remote Dolt servers over MySQL-wire SQL (`go-sql-driver/mysql`), implementing `beads.Client` with atomic conditional claim + `DOLT_COMMIT` and schema-compatibility probing.
- **Wire-compatible `lotan.hub.v1` protobuf delta (`proto/lotan/hub/v1/`):** Additive fields and stream messages for worker capability/tracker advertisement, capacity updates, `DispatchLease`, `LeaseAck`, `LeaseRenew`/`LeaseRenewed`, `AbortLease`, and `LeaseReport`.
- **Capability-aware routing & lease expiry fencing:** Route drained ready beads to eligible live workers matching harness/provider/model/OS/arch/tag constraints; enforce configurable lease TTL (default `5m`) with automatic expiry, Dolt release with handoff note, re-dispatch, and stale-worker abort on reconnect.
- **Explicit hub-worker mode (`internal/config`, `internal/scheduler`, `internal/hubclient`, `internal/cli`):** Local-only `[server] mode = "worker"` (default `"standalone"`). Worker mode executes hub-leased beads locally (worktree, mux pane, stall/reap, local memory/provider gates) and never falls back to local selection/claiming when the hub is unreachable. Standalone loops remain unchanged.
- **Server-side epic closeout (`internal/hubcloseout`):** `lotan-server` maintains per-repo bare/shallow git mirrors and GitHub/forge credentials to open integration PRs, track release gates, and close finished epics in Dolt without multi-worker races.
- **Per-worker credentials & repo RBAC (`internal/hubserver`, `internal/hubcmd`):** SHA-256 hashed bearer tokens in `hub_tokens` (admin CLI `lotan-server token mint|list|revoke` + HTTP API + declarative `--auth-config` bootstrap for k3s Secrets), per-repo RBAC (`["owner/repo", ...]` or `["*"]`), and `--strict-worker-auth` opt-in while keeping `--token-file` backwards-compatible for admin/UI and legacy workers.
- **Hub HTTP+SSE API & `hubui` integration (`internal/hubserver`, `internal/hubui`):** Endpoints and dashboard views for shared drains, active leases, worker capabilities/slots, and worker token management.

### Out of scope
- Embedded/local-only Dolt repositories (hub dispatch applies only to shared remote Dolt repos).
- Replacing local worker execution mechanics (worktrees, multiplexers, stall/memory-wedge detection, provider/usage throttles, or run journals on workers).
- Multi-hub active-active clustering or Raft consensus across multiple `lotan-server` replicas (a single active `lotan-server` instance per Postgres/SQLite store is assumed in v1).
- Non-GitHub forge implementations beyond the existing `internal/forge.Forge` GitHub/GHES adapter.

## Settled decisions

1. **Hub/client split:** Hub is the centralized bead dispatcher and lease broker (shared drains, bead selection, leased push over `Connect`); attached clients remain local execution agents (worktrees, mux panes, stall/reap, local memory/provider gates).
2. **Tracker access:** `lotan-server` connects directly to the shared remote Dolt server to read/claim/release beads (shared Dolt repos only).
3. **Hub persistence:** Configurable persistent store on `lotan-server` — **SQLite** by default, **Postgres** supported for k3s deployments.
4. **Routing:** Capability-aware routing — workers advertise free slots plus capabilities (available harnesses/providers/models, OS/arch, optional worker tags/labels) and the hub routes beads to eligible workers.
5. **Disconnect / crash recovery:** Lease TTL (configurable, e.g. 5m) with auto-reassignment — if a worker fails to renew before expiry, the hub expires the lease, releases the bead in Dolt with a handoff note, and re-dispatches to another eligible worker (instructing the old worker to abort if it later reconnects).
6. **Hub unreachable behavior:** Explicit hub-worker mode (no split-brain) — when attached in hub-dispatched mode, workers never fall back to local selection/claiming (they finish active leased panes and wait to reconnect); standalone local loops are unchanged.
7. **Repo-to-Dolt-DB mapping:** Worker-advertised (`repo_name` + Dolt DB name/prefix from `.beads/`) with optional server-side static config overrides/allowlist.
8. **Epic closeout:** Server-side — `lotan-server` maintains git checkouts/bare clones and `gh`/GitHub credentials to execute epic closeout directly (eliminating multi-worker closeout races).
9. **Auth & RBAC:** Per-worker credentials with repo-level RBAC (`["owner/repo", ...]` or `"*"`) enforced on `lotan-server`.
10. **Token provisioning:** Hybrid — admin-managed hashed bearer tokens stored in the hub DB (mint/revoke via admin CLI/API) plus declarative config/secret bootstrap for GitOps/k3s Secrets.
11. **Backwards compatibility for `--token-file`:** Keep existing `--token-file` as the admin/operator/UI token (and legacy wildcard worker token until `--strict-worker-auth` is enabled).

## Blast-radius & rollback summary

- **Expand-then-contract rollout:**
  1. Deploy upgraded `lotan-server` with SQLite (or Postgres) persistence enabled and `--strict-worker-auth=false` (default). All existing standalone `lotan loop` clients, `hubui`, and `--token-file` callers continue working identically.
  2. Provision per-worker tokens (via `lotan-server token mint` or `--auth-config`) and migrate repos to `[server] mode = "worker"` one repository at a time, importing their drain list into the hub.
  3. Enable `--strict-worker-auth` once all workers use per-worker tokens.
- **Mixed-version compatibility:** All `lotan.hub.v1` protobuf additions are strictly additive (new field numbers and `oneof` arms only). Old clients omit `mode` (treated as `"standalone"`) and never receive `DispatchLease`. A new worker-mode client connecting to an older hub that returns empty `dispatch_mode` refuses to fall back to local claiming, logs one warning, and waits for hub upgrade.
- **Reversible vs. irreversible:** DB schema migrations are forward-only; rolling back `lotan-server` to a prior binary leaves the SQLite/Postgres DB unused without corrupting Dolt. Dolt claims/releases are standard bead status transitions and handoff comments.
- **Rollback path:** Switch affected workers back to `[server] mode = "standalone"`, re-add active epics via local `lotan drain add`, and stop/downgrade `lotan-server`. In-flight worker panes finish normally without data loss.
