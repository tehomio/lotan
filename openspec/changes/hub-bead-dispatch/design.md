# Design: Hub-Dispatched Multi-Worker Bead Scheduling (`hub-bead-dispatch`)

## 1. Architecture & Component Boundaries

`lotan-server` evolves from an in-memory observer/relay (`internal/hubserver/http.go:86`) into a stateful control plane for shared-Dolt repositories, while preserving 100% compatibility with standalone `lotan loop` clients.

```text
                      ┌───────────────────────────────────────────────────────────┐
                      │                       lotan-server                        │
                      │                                                           │
  Operators / hubui ──┼─► HTTP+SSE API (internal/hubserver)                       │
  (admin token/cookie)│     ├─ /api/v1/tokens          (admin RBAC)               │
                      │     ├─ /api/v1/repos/{repoId}/drains                      │
                      │     ├─ /api/v1/leases, /api/v1/workers                    │
                      │     └─ /api/v1/events (SSE: clients, drains, leases)      │
                      │                                                           │
                      │   HubStore (internal/hubstore: SQLite | Postgres)         │
                      │     └─ hub_repos, hub_drains, hub_leases, hub_tokens      │
                      │                                                           │
                      │   Dispatch Engine (internal/hubdispatch)                  │
                      │     ├─ DoltTracker (internal/doltbeads: MySQL-wire SQL)───┼──► Remote Dolt Server
                      │     ├─ Capability Router + Selection (internal/selection) │
                      │     └─ Lease Broker + Expiry Sweeper                      │
                      │                                                           │
                      │   Epic Closeout (internal/hubcloseout)                    │
                      │     └─ Bare Git Mirrors + internal/forge.Forge ───────────┼──► Git Remote / GitHub
                      │                                                           │
                      │   gRPC HubService (internal/hubserver/service.go)         │
                      └───────────────────────────▲───────────────────────────────┘
                                                  │ Connect (bidirectional gRPC stream)
                                                  │ per-worker bearer token (repo RBAC)
                      ┌───────────────────────────┴───────────────────────────────┐
                      │          lotan loop (mode = "worker", per host)           │
                      │  - Advertises capabilities, free slots, Dolt repo info    │
                      │  - Receives DispatchLease -> local gates -> worktree/pane │
                      │  - Renews leases; aborts fenced/expired panes on command  │
                      │  - Never selects/claims locally when hub is unreachable   │
                      └───────────────────────────────────────────────────────────┘
```

### Package boundaries
- `internal/hubstore/` (new): Persistence interface `Store`, SQLite + Postgres implementations, forward-only migrations.
- `internal/doltbeads/` (new): Direct Dolt SQL client implementing `beads.Client` (`internal/beads/beads.go:240`).
- `internal/hubdispatch/` (new): Dispatch loop, capability matcher, lease state machine, expiry sweeper, repo-to-Dolt resolver.
- `internal/hubcloseout/` (new): Bare/shallow git mirror manager and server-side epic closeout runner sharing closeout logic with `internal/scheduler/epiccloseout.go`.
- `internal/hubserver/` (extended): Multi-principal `authenticator` + repo RBAC (`auth.go:202`), token admin handlers, gRPC `Connect` dispatch hooks (`service.go:92`), HTTP/SSE dispatch routes (`http.go:207`, `api.go:266`).
- `internal/hubcmd/` (extended): Server flags/env vars and `lotan-server token mint|list|revoke` subcommands (`hubcmd.go:76`).
- `internal/hubclient/` & `internal/scheduler/` & `internal/cli/` (extended): Worker-mode registration, capacity/lease protocol, hub-leased spawn path, and `lotan drain` hub proxy.

---

## 2. Route Trade-Offs

### 2.1 Tracker access from `lotan-server`: Direct Dolt SQL vs. `bd` CLI subprocesses
- **Route A — Direct Dolt SQL (`internal/doltbeads` via `go-sql-driver/mysql`) [Recommended]:**
  - Connects directly to the shared remote Dolt server over MySQL wire protocol using `database/sql` connection pools.
  - Performs atomic conditional claim (`UPDATE issues SET status='in_progress', assignee=?, updated_at=? WHERE id=? AND status='open'`) followed by `CALL DOLT_COMMIT('-Am', ...)` in one session, eliminating claim races.
  - Keeps `lotan-server` a single static Go binary suitable for distroless k3s containers with zero `bd` binary or `.beads/` filesystem dependencies.
  - Guards against schema drift via a startup/first-connect schema probe (`SHOW COLUMNS FROM issues`, `dependencies`, `labels`, `comments`).
- **Route B — Shell out to `bd` CLI with synthetic `.beads/metadata.json` per repo:**
  - Reuses `internal/beads.CLI` verbatim, avoiding SQL schema coupling.
  - Rejected because it requires bundling `bd` in the `lotan-server` image, spawns subprocesses per poll across all repos, cannot pool connections, and lacks native SQL CAS for claiming.
  - *When Route B would be preferable:* If `bd` underwent frequent unversioned SQL schema rewrites or `lotan-server` only managed 1–2 local repos with `bd` already co-installed.

### 2.2 Hub lease coordination: DB unique partial index + monotonic fencing token vs. in-memory locks
- **Route A — Durable DB leases with unique active-bead index + monotonic `fencing_token` [Recommended]:**
  - Lease state survives `lotan-server` restarts (crucial for k3s pod restarts); workers reconnecting after a hub restart reconcile active leases without duplicate dispatches.
  - The database itself enforces at most one active lease per `(repo_key, bead_id)`.
- **Route B — In-memory lease table (like existing `Registry`):**
  - Rejected because a `lotan-server` restart would forget in-flight leases and immediately double-dispatch or orphan running worker panes.

---

## 3. Hub Persistence & DB Schema (`internal/hubstore`)

### Storage abstraction
- `hubstore.Open(ctx, Config{Driver, DSN})` supports:
  - **SQLite** (default: `--db-driver=sqlite`, default DSN `~/.lotan/hub.sqlite`, using existing `modernc.org/sqlite` in `go.mod:42`): sets `PRAGMA journal_mode=WAL; PRAGMA foreign_keys=ON; PRAGMA busy_timeout=5000;`, `SetMaxOpenConns(1)` for serialized writes.
  - **Postgres** (`--db-driver=postgres` or `postgres://`/`postgresql://` DSN, using `github.com/jackc/pgx/v5/stdlib`, registered in `.agents/docs/decisions/` per `go.mod:5-10`).
- Query layer uses a small dialect helper (`rebind` converting `?` to `$1, $2, ...` on Postgres) and forward-only numbered DDL migrations tracked in `schema_migrations (version INT PRIMARY KEY, applied_at TEXT NOT NULL)`.

### Schema (v1)
All timestamps are RFC 3339 UTC strings (`TEXT`) to match `lotan.hub.v1` and avoid SQLite/Postgres timestamp-zone divergence.

**Canonical cross-host `hub_repo_id`:** Because client-local `repo_key` (`sha256(git_common_dir)`) differs per checkout path and host, all hub-shared tables (`hub_repos`, `hub_drains`, `hub_leases`), git mirrors, and `/api/v1/repos/{repoId}/...` routes are keyed by a canonical cross-host `hub_repo_id` — normalized lowercase `repo_name` (`owner/repo`, or explicit static `--repos-config` ID), falling back to canonicalized `dolt_host:dolt_port/dolt_database` when `repo_name` is empty. Client-local `repo_key` is retained only for `ClientID` derivation and standalone backwards compatibility.

```sql
CREATE TABLE hub_repos (
  hub_repo_id     TEXT PRIMARY KEY,           -- canonical cross-host ID (e.g. "org/repo")
  repo_name       TEXT NOT NULL DEFAULT '',
  dolt_host       TEXT NOT NULL,
  dolt_port       INTEGER NOT NULL,
  dolt_database   TEXT NOT NULL,
  dolt_prefix     TEXT NOT NULL DEFAULT '',
  git_remote_url  TEXT NOT NULL DEFAULT '',
  default_branch  TEXT NOT NULL DEFAULT 'main',
  config_override INTEGER NOT NULL DEFAULT 0, -- 1 when pinned by static server config
  updated_at      TEXT NOT NULL
);

CREATE TABLE hub_drains (
  hub_repo_id     TEXT NOT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  bead_id         TEXT NOT NULL,
  kind            TEXT NOT NULL CHECK (kind IN ('epic', 'bead')),
  rank            INTEGER NOT NULL,
  max_priority    INTEGER,
  note            TEXT NOT NULL DEFAULT '',
  set_by          TEXT NOT NULL DEFAULT '',
  set_at          TEXT NOT NULL,
  allowed_json    TEXT NOT NULL DEFAULT '[]', -- JSON array of no-auto override bead IDs
  closeout_json   TEXT,                       -- JSON model.EpicCloseout, NULL when none
  closeout_fails  INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (hub_repo_id, bead_id)
);

CREATE TABLE hub_leases (
  lease_id          TEXT PRIMARY KEY,
  hub_repo_id       TEXT NOT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  bead_id           TEXT NOT NULL,
  worker_client_id  TEXT NOT NULL,
  worker_session_id TEXT NOT NULL,
  fencing_token     INTEGER NOT NULL,
  state             TEXT NOT NULL CHECK (state IN ('pending_ack','active','completing','released','expired','aborted')),
  workflow          TEXT NOT NULL DEFAULT 'build',
  target_branch     TEXT NOT NULL DEFAULT '',
  drain_epic        TEXT NOT NULL DEFAULT '',
  claimed_at        TEXT NOT NULL,
  expires_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL,
  release_reason    TEXT NOT NULL DEFAULT ''
);

-- Enforces single active lease per bead across all hosts at the database layer (SQLite >= 3.8 and Postgres).
CREATE UNIQUE INDEX idx_hub_leases_one_active
  ON hub_leases (hub_repo_id, bead_id)
  WHERE state IN ('pending_ack', 'active', 'completing');

CREATE INDEX idx_hub_leases_expiry
  ON hub_leases (expires_at)
  WHERE state IN ('pending_ack', 'active');

CREATE TABLE hub_tokens (
  token_id      TEXT PRIMARY KEY,
  name          TEXT NOT NULL UNIQUE,
  token_hash    TEXT NOT NULL UNIQUE, -- lowercase hex SHA-256 of raw bearer secret
  role          TEXT NOT NULL CHECK (role IN ('worker', 'admin')),
  repos_json    TEXT NOT NULL,        -- JSON array of "owner/repo" or ["*"]
  source        TEXT NOT NULL CHECK (source IN ('db', 'config')),
  created_at    TEXT NOT NULL,
  revoked_at    TEXT,
  last_used_at  TEXT
);
```

---

## 4. Direct Dolt Tracker Client (`internal/doltbeads`)

- Implements `beads.Client` (`internal/beads/beads.go:240`) over `*sql.DB` (`mysql` driver) scoped to `(host, port, database)` with credentials from `LOTAN_SERVER_DOLT_USER` / `LOTAN_SERVER_DOLT_PASSWORD` (or per-repo server config override) and optional TLS (`--dolt-tls`).
- **Schema compatibility probe:** On first connection to a database, verifies required tables/columns (`issues`, `labels`, `dependencies`, `comments`). Failure returns a clear diagnostic error and marks that repo's tracker unhealthy in `TrackerView` without crashing `lotan-server`.
- **Read queries:**
  - `Ready()`: Selects `issues` where `status = 'open'`, `deleted_at IS NULL`, not deferred (`defer_until IS NULL OR defer_until <= UTC_TIMESTAMP()`), and no unsatisfied `blocks` dependency (`dependencies.type = 'blocks'` pointing to an unfinished issue). Joins `labels` and `dependencies` into `[]beads.Record` (populating both `Dependency` field shapes expected by `Unfinished()` vs `Show()` in `internal/beads/beads.go:123-129,177-188`).
  - `Unfinished()`, `Show()`, `ShowBounded()`, `Children()`, `Subtree()`, `FocusTree()`, `Blockers()`, `ClosedSince()`, `ResearchGoals()` (JSON metadata/label filtering), `StatusOf()`: Direct SQL equivalents implementing the complete 20-method `beads.Client` interface so `internal/selection` and `internal/closeout` run unmodified.
- **Write queries (with Dolt commit):**
  - `Claim(beadID)`: Executes `UPDATE issues SET status = 'in_progress', assignee = ?, updated_at = UTC_TIMESTAMP() WHERE id = ? AND status = 'open'` inside a transaction; if `RowsAffected() == 0`, returns `ErrAlreadyClaimed`; otherwise runs `CALL DOLT_COMMIT('-Am', ?)`.
  - `Release(beadID, reason)`: Sets `status = 'open', assignee = ''` only when `status IN ('open', 'in_progress')` (preserving `beads.WorkableStatuses` invariant at `internal/beads/beads.go:98`), appends a handoff comment/note, and runs `CALL DOLT_COMMIT(...)`.
  - `Close(beadID, reason)`, `Block(beadID, reason)`, `AddLabel`, `RemoveLabel`, `Comment`, `Note`, `SetMetadata`: Corresponding SQL updates + `CALL DOLT_COMMIT(...)`.
- **Repo-to-Dolt mapping & allowlist:**
  - Workers advertise `RepoTrackerInfo` (parsed from `.agents/lotan.toml` `[tracker]` and `.beads/metadata.json`) on `Register`.
  - `lotan-server` accepts worker-advertised mapping for repos permitted by the worker's RBAC unless overridden or restricted by optional server-side `--repos-config` (`[[repos]]` static overrides and optional `allow_worker_advertised = false` allowlist mode). Static config overrides always win (`config_override = 1`) and cannot be overwritten by workers.

---

## 5. `lotan.hub.v1` Protobuf Delta

All changes in `proto/lotan/hub/v1/hub.proto` and `proto/lotan/hub/v1/http.proto` are strictly additive and obey the existing convention (`hub.proto:8-10`: RFC 3339 UTC strings, Go duration strings, no 64-bit integer types).

### `hub.proto` additions
- **`RegisterRequest`** (after field 7 `repo_name`):
  - `string mode = 8;` (`""` or `"standalone"` | `"worker"`)
  - `WorkerCapabilities capabilities = 9;` (`repeated string harnesses`, `repeated string providers`, `repeated string models`, `string os`, `string arch`, `repeated string tags`, `int32 max_slots`)
  - `RepoTrackerInfo tracker = 10;` (`string dolt_host`, `int32 dolt_port`, `string dolt_database`, `string dolt_prefix`, `string git_remote_url`, `string default_branch`)
- **`RegisterResponse`** (after field 6 `stale_after`):
  - `string dispatch_mode = 7;` (`"standalone"` | `"hub"`)
  - `string lease_ttl = 8;` (e.g. `"5m0s"`)
  - `string lease_renew_interval = 9;` (e.g. `"1m0s"`)
  - `string hub_repo_id = 10;` (canonical cross-host hub repo ID resolved by `lotan-server`)
- **`ConnectRequest.body` oneof** (after field 7 `terminals_changed`):
  - `WorkerCapacity capacity = 8;` (`int32 free_slots`, `repeated ActiveLeaseStatus active_leases`, `WorkerCapabilities capabilities`, `string hold_reason`)
  - `LeaseAck lease_ack = 9;` (`string lease_id`, `uint32 fencing_token`, `bool accepted`, `string reason`, `string run_id`)
  - `LeaseRenew lease_renew = 10;` (`repeated string lease_ids`)
  - `LeaseReport lease_report = 11;` (`string lease_id`, `uint32 fencing_token`, `string outcome`, `string reason`, `string pr_url`, `string branch`)
- **`ConnectResponse.body` oneof** (after field 4 `terminal_closed`):
  - `DispatchLease dispatch_lease = 5;` (`string lease_id`, `uint32 fencing_token`, `string hub_repo_id`, `string bead_id`, `string workflow`, `string target_branch`, `string drain_epic`, `string expires_at`, `string bead_title`, `repeated string bead_labels`)
  - `LeaseRenewed lease_renewed = 6;` (`string lease_id`, `uint32 fencing_token`, `string expires_at`, `bool valid`, `string abort_reason`)
  - `AbortLease abort_lease = 7;` (`string lease_id`, `uint32 fencing_token`, `string reason`)

### `http.proto` additions
- `ClientInfo`: additive `string mode = 10`, `WorkerCapabilities capabilities = 11`, `int32 free_slots = 12`, `int32 active_leases = 13`.
- New messages: `HubRepoInfo`, `HubRepoList`, `HubDrainEntry`, `HubDrainList`, `HubDrainAddRequest`, `LeaseInfo`, `LeaseList`, `HubTokenInfo`, `HubTokenList`, `MintTokenRequest`, `MintTokenResponse`.

---

## 6. Capability-Aware Routing & Dispatch Loop (`internal/hubdispatch`)

1. **Triggering:** Runs every `dispatch_interval` (default `5s`), plus immediate wake on `WorkerCapacity` change, `LeaseReport`, or drain add/remove.
2. **Candidate selection per repo:**
   - Loads `hub_drains` ordered by `rank`.
   - Fetches `Unfinished()` and `Ready()` from `internal/doltbeads`.
   - Applies existing `internal/selection` rules (focus scopes, `max_priority`, blocker pull-in, `no-auto` + `allowed` overrides, `needs-spec`/`needs-human` vetoes, prose blockers), excluding any bead with an active row in `hub_leases`.
3. **Capability matching:**
   - Bead capability requirements are extracted from labels (if present): `harness:<name>`, `provider:<name>`, `model:<name>`, `os:<goos>`, `arch:<goarch>`, `worker-tag:<tag>`. Unspecified dimensions match any worker.
   - A worker is eligible if:
     - `mode == "worker"`, live, has an open `Connect` stream,
     - its authenticated principal is authorized for the repo (`AllowsRepo`),
     - `free_slots > 0` and `hold_reason == ""` (no local throttle/pressure halt),
     - its advertised `WorkerCapabilities` satisfy all required dimensions.
4. **Worker ranking:** Highest `free_slots` descending, then fewest active leases ascending, then `client_id` ascending (deterministic tie-break).
5. **Atomic dispatch transaction:**
   - Insert `hub_leases` row with `state = 'pending_ack'`, `fencing_token = COALESCE(MAX(fencing_token), 0) + 1` (for that `(repo_key, bead_id)`), `expires_at = now + leaseTTL`. The partial unique index guarantees exclusivity.
   - Execute `doltbeads.Claim(beadID)`. If claim fails (already claimed externally or transport error), delete/release the `pending_ack` row and continue.
   - Decrement in-memory tentative `free_slots` and push `DispatchLease` over `Connect`.
   - If the worker replies `LeaseAck{accepted: false}` (e.g. local memory/worktree gate refused) or fails to ack within `ack_timeout` (default `15s`), mark lease `released`, release bead in Dolt (no handoff penalty), and mark that worker temporarily ineligible for that bead on the current cycle.

---

## 7. Lease Lifecycle & Crash/Reconnect Fencing

| Transition | Trigger | Hub DB Action | Dolt Action | Worker Action |
|---|---|---|---|---|
| `pending_ack` → `active` | `LeaseAck{accepted: true}` | Set `state='active'`, refresh `expires_at` | None (already claimed) | Pane running |
| `pending_ack` → `released` | `LeaseAck{accepted: false}` or 15s ack timeout | Set `state='released'` | `Release(bead, "worker refused/ack timeout")` | No pane started |
| `active` → `active` | `LeaseRenew` from owning worker/session | Extend `expires_at = now + TTL` | None | Reply `LeaseRenewed{valid:true}` |
| `active` → `released` | `LeaseReport{outcome: completed\|parked\|failed}` | Set `state='released'`, store `release_reason` | None if worker/PR closed bead; `Release`/`Block` if failed/parked | Pane reaped |
| `pending_ack\|active` → `expired` | Sweeper (`expires_at < now`) | Set `state='expired'` | `Release(bead, "[hub-lease-expired] worker=... fencing=...")` | Eligible for re-dispatch (`fencing_token + 1`) |
| Stale worker reconnects | `WorkerCapacity` or `LeaseRenew` for expired/reassigned lease | No state change | None | Hub sends `AbortLease` + `LeaseRenewed{valid:false}`; worker kills local pane without touching Dolt |

**Fencing invariant:** A worker never mutates Dolt status for a lease after receiving `AbortLease` or `LeaseRenewed{valid:false}`. Every `LeaseReport` carries `(lease_id, fencing_token)`; the hub ignores any report whose `fencing_token` does not match the current active lease row.

---

## 8. Explicit Hub-Worker Mode in `lotan loop`

- **Config (`internal/config/server.go:36`):** Local-only `[server]` keys (refused in committed `.agents/lotan.toml`):
  - `mode = "standalone"` (default) | `"worker"`
  - `worker_tags = []` (optional list of `[a-z0-9._-]+` tags)
  - `lease_renew_interval = ""` (optional override; defaults to hub-announced `lease_renew_interval`)
- **CLI flag:** `lotan loop --hub-mode standalone|worker` (overrides config).
- **Startup validation:** In `worker` mode, `[server] enabled = true` is required (fail fast with config error if false) and `[tracker]` must be `server` shape (fail fast for `local` shape).
- **Tick behavior (`internal/scheduler/tick.go:370-450`):**
  - Phases 0–10 (attribute, throttle, reconcilePanes, blockers, API budget, revive, park, stale/memory-wedge, spawn budgets, dead workers, reap, worktree sweep) run normally on locally leased active runs.
  - **Skipped in worker mode:** `closeDrainEpics`, `resolveTickScopes`, `closeBacklogEpics`, and local `s.Beads.Ready()` / `s.Beads.Claim()` in `spawn.go:111`.
  - **Hub-leased spawn:** `hubclient` delivers incoming `DispatchLease` messages to a worker-mode lease queue consumed by `Scheduler`. For each lease, `Scheduler` checks local guardrails (`RequireWorkerCommand`, `RequireWorktree`, memory gate, provider/usage throttle, `paneRoom > 0`), prepares worktree (branching off `target_branch` when set) and mux pane, journals `run.claimed` (with `lease_id` and `fencing_token`), and sends `LeaseAck{accepted: true}` — **without** calling `bd claim`.
  - **Abort handling:** On `AbortLease`, worker closes the local mux pane, marks the run aborted in its local journal, and never calls `bd release`.
  - **Hub unreachable:** Worker logs a warning, continues supervising active leased panes, buffers `LeaseReport`s in its local journal for delivery on reconnect, and **never** falls back to local bead selection or claiming.
  - **`lotan drain` in worker mode:** `lotan drain add|remove|list|status|allow` calls the hub's `/api/v1/repos/{repoId}/drains` API (using the canonical `hub_repo_id`) with the configured `[server] address` and token (or operator flag `--hub-token-file` / `LOTAN_HUB_ADMIN_TOKEN_FILE`). If the hub returns `403 Forbidden` (e.g., when `[server] token_file` holds a per-worker token), the CLI prints an actionable error directing the operator to supply the admin token via `--hub-token-file`.

---

## 9. Server-Side Epic Closeout (`internal/hubcloseout`)

- Runs inside `lotan-server` on a configurable interval (default `30s`) for all repos with active `kind = 'epic'` drains in `hub_drains`.
- **Git workspace management:** Under `--workspace-dir` (default `~/.lotan/hub-workspaces`), maintains one bare blobless mirror per `hub_repo_id` (`<workspace-dir>/<sha256(hub_repo_id)[:16]>.git`), refreshed via `git fetch --prune origin` under a per-repo mutex. Uses `GIT_TERMINAL_PROMPT=0` and configured GitHub/git credentials (`GH_TOKEN`/`GITHUB_TOKEN` or `--git-credentials-helper`).
- **Shared closeout state machine:** Extracts the pure closeout gate logic from `internal/scheduler/epiccloseout.go` (branch ahead check, integration PR creation/tracking via `internal/forge.Forge`, release-mode confirmation, OpenSpec active-change check via `git show origin/<branch>:openspec/changes/...`) into a shared `internal/closeout` package used by both standalone `Scheduler` and `hubcloseout`.
- **Durability & visibility:** Persists `model.EpicCloseout` JSON and `closeout_fails` in `hub_drains`, closes finished epics bottom-up via `internal/doltbeads`, removes completed drains, and broadcasts SSE `drains` events to `hubui`.

---

## 10. Per-Worker Credentials & Repo RBAC

### Principal model & auth precedence (`internal/hubserver/auth.go`)
1. `--insecure-no-auth`: synthetic `Principal{Role: "admin", Repos: ["*"]}`.
2. Admin `--token-file` (and HMAC `lotan_session` browser cookie derived from it):
   - HTTP `/api/*`: `Role: "admin", Repos: ["*"]`.
   - gRPC `SupervisorConnect`: `Role: "admin", Repos: ["*"]`.
   - gRPC `Register`/`Connect`:
     - When `--strict-worker-auth=false` (default): accepted as `Role: "legacy", Repos: ["*"]` (100% backwards-compatible).
     - When `--strict-worker-auth=true`: rejected with `codes.PermissionDenied` ("strict worker auth enabled: use a per-worker token").
3. Per-worker DB/config token (`SHA-256` hex lookup in `hub_tokens` where `revoked_at IS NULL`):
   - HTTP `/api/*`: rejected with `403 Forbidden` (worker tokens cannot access admin/UI HTTP APIs; exception: none in v1, operator uses admin token).
   - gRPC `Register`/`Connect`: accepted with `Role: "worker"` and `Repos` from `repos_json`.
   - `Register` validates `req.GetRepoName()` (or static `repo_key` -> `repo_name`) against `principal.AllowsRepo(repoName)`. Unauthorized repo returns `codes.PermissionDenied`.

### Hybrid provisioning
- **Admin CLI & HTTP API:**
  - `lotan-server token mint --name <name> --repos owner/a,owner/b [--role worker] [--db-driver ...] [--db-dsn ...]` generates 32 random bytes (`crypto/rand`, 64 hex chars), stores only `SHA-256(token)` in `hub_tokens`, and prints the raw token once to stdout.
  - `lotan-server token list` and `lotan-server token revoke <name-or-id>`.
  - Equivalent admin HTTP endpoints: `POST /api/v1/tokens`, `GET /api/v1/tokens`, `DELETE /api/v1/tokens/{tokenId}`.
- **Declarative GitOps/k3s bootstrap (`--auth-config` / `LOTAN_SERVER_AUTH_CONFIG`):**
  - TOML file with `[[workers]]` entries: `name`, `repos = ["owner/repo"]`, and exactly one of `token_hash` (pre-hashed SHA-256) or `token_env` (env var name holding raw secret, hashed in memory). The loader permits Kubernetes/k3s mounted Secret symlinks (`..data/`) and read-only root-owned mounts (unlike `openToken`'s `O_NOFOLLOW` check).
  - Reconciled idempotently on startup: upserts `source = 'config'` rows and marks any previously `source = 'config'` row absent from the file as `revoked_at = now`. Never touches `source = 'db'` rows.

---

## 11. CLI, HTTP API & `hubui` Integration

- **New `lotan-server` flags/env vars (`internal/hubcmd/hubcmd.go`):**
  - `--db-driver` (`LOTAN_SERVER_DB_DRIVER`, default `sqlite`)
  - `--db-dsn` (`LOTAN_SERVER_DB_DSN`, default `~/.lotan/hub.sqlite`)
  - `--lease-ttl` (`LOTAN_SERVER_LEASE_TTL`, default `5m`)
  - `--dispatch-interval` (`LOTAN_SERVER_DISPATCH_INTERVAL`, default `5s`)
  - `--strict-worker-auth` (`LOTAN_SERVER_STRICT_WORKER_AUTH`, default `false`)
  - `--auth-config` (`LOTAN_SERVER_AUTH_CONFIG`, optional)
  - `--repos-config` (`LOTAN_SERVER_REPOS_CONFIG`, optional static Dolt/repo overrides & allowlist)
  - `--workspace-dir` (`LOTAN_SERVER_WORKSPACE_DIR`, default `~/.lotan/hub-workspaces`)
- **New HTTP+SSE endpoints (all behind admin `requireAuth`):**
  - `GET /api/v1/repos` — hub-managed repos (keyed by `hub_repo_id`) + Dolt tracker health.
  - `GET /api/v1/repos/{repoId}/drains`, `POST /api/v1/repos/{repoId}/drains`, `DELETE /api/v1/repos/{repoId}/drains/{beadId}`, `POST /api/v1/repos/{repoId}/drains/{beadId}/allow`.
  - `GET /api/v1/leases` (filterable by `hub_repo_id`, `state`), `POST /api/v1/leases/{leaseId}/abort`.
  - `GET /api/v1/tokens`, `POST /api/v1/tokens`, `DELETE /api/v1/tokens/{tokenId}`.
  - SSE `/api/v1/events`: adds `drains` and `leases` event types alongside `clients`, `state`, `supervisors`, `terminals`.
- **`hubui` (`internal/hubui/web/src/`):**
  - Extends `Overview.tsx` with a repo-grouped panel keyed by canonical `hub_repo_id` showing shared hub drains (add/remove), active leases (with manual Abort action), and attached workers with capabilities/tags and free/total slots; `RepoPage.tsx` displays the worker's capabilities/leases and links to its shared `hub_repo_id` drain view.
  - Adds `/tokens` admin screen to list, mint (one-time copy modal), and revoke worker tokens.

---

## 12. Load-Bearing Assumptions & Failure Modes

### Load-bearing assumptions
1. **Single active `lotan-server` writer:** V1 runs one active `lotan-server` instance per store. (If HA active-active is later needed, `hub_leases` and `hub_drains` already use Postgres-compatible transactions and unique indexes, needing only a leader lease for the dispatch/closeout loops.)
2. **Dolt SQL schema stability:** `bd`'s Dolt server schema retains `issues`, `labels`, `dependencies`, and `comments` tables with standard columns; the startup schema probe fails fast rather than silently misreading.
3. **Worker reachability to Git/Dolt:** Workers in `worker` mode still need Git push/PR access and read access to Dolt (or `bd` read-only) for agent panes to inspect bead details and close beads on completion.

### Failure modes & invariants
- **Hub crashes mid-dispatch (after DB insert, before Dolt claim):** Row stays `pending_ack` and expires after `ack_timeout` (15s) or `lease_ttl`, sweeper releases safely.
- **Hub crashes after Dolt claim, before `Connect` send:** Same—sweeper expires `pending_ack`, releases in Dolt with handoff note, and re-dispatches.
- **Worker network partition:** Worker keeps running active panes, stops receiving new leases, never claims locally. Hub expires lease after `lease_ttl`, releases in Dolt, re-dispatches with `fencing_token + 1`. When old worker reconnects, hub sends `AbortLease` and worker kills its stale pane without touching Dolt.
- **DB unavailable on hub:** Dispatch loop pauses and logs error; active gRPC streams stay alive; no leases are minted without a durable DB commit.

---

## 13. Testing Strategy (`docs/testing.md`)

All tests target observable behavior through public contracts, never prose, static configs, or private internals:
- **`internal/hubstore`:** Contract test suite exercising SQLite in-memory/temp DB: migration idempotency, unique active-lease constraint (second concurrent active lease for same `(repo_key, bead_id)` fails), monotonic `fencing_token`, expiry query, token hash uniqueness/revocation, and Postgres SQL placeholder rebind tests.
- **`internal/doltbeads`:** Behavior tests against a fake `database/sql/driver` verifying SQL queries, atomic conditional claim (`RowsAffected == 0` -> `ErrAlreadyClaimed`), `DOLT_COMMIT` invocation, `WorkableStatuses` guard on release, and schema-probe failure handling.
- **`internal/hubserver`:** End-to-end gRPC + HTTP tests verifying `--strict-worker-auth` refusal of `--token-file` on `Register`, per-worker token repo RBAC (`PermissionDenied` for unauthorized repo, success for authorized repo and `"*"`), worker token rejection (`403`) on HTTP `/api/`, declarative `--auth-config` sync/revocation, and token mint/revoke API.
- **`internal/hubdispatch`:** Deterministic fake-clock + fake-`beads.Client` + in-memory SQLite tests covering: capability-matched routing, load-spreading tie-break, NACK/ack-timeout immediate release, lease renewal extension, TTL expiry -> Dolt release with handoff note -> re-dispatch with `fencing_token + 1`, and stale-worker reconnect receiving `AbortLease`.
- **`internal/hubcloseout`:** Tests with real local bare git repos + fake `forge.Forge` + fake `beads.Client` verifying integration PR opening, release-gate hold, bottom-up epic close in Dolt, and persistent closeout state across restarts.
- **`internal/scheduler` & `internal/hubclient`:** Worker-mode tests proving zero local `Beads.Ready()`/`Beads.Claim()` calls when connected or disconnected, local guardrail refusal producing `LeaseAck{accepted:false}`, `AbortLease` killing the local pane without calling `Beads.Release`, and standalone mode remaining unchanged.
- **`internal/hubui`:** Vitest component tests verifying worker capabilities/leases rendering, drain add/remove, and token mint/revoke API calls.
- **Static validation:** `buf lint`, `mise run go:generate`, `mise run go:test:race`, `mise run go:lint`, `mise run hubui:build`, `mise run hubui:test`.
