# Tasks: `hub-bead-dispatch`

> Dependency legend: T0 registers the new Go driver dependencies once so T1–T4 are strictly file-disjoint and can execute in parallel (T1 and T2 depend on T0; T3 and T4 have no dependencies). Each task targets the lowest capable engineer tier and must pass `mise run go:test` (or `hubui:test`) with only its `Depends on` tasks merged.

- [ ] **T0: Register Postgres and MySQL/Dolt Go driver dependencies**
  - **Owner:** `junior-engineer`
  - **Depends on:** none
  - **Files:** `go.mod`, `go.sum`, `.agents/docs/decisions/shachar-go-dependencies.md`
  - **Acceptance:** Adds `github.com/jackc/pgx/v5` and `github.com/go-sql-driver/mysql` to `go.mod`/`go.sum` and records both dependencies in `.agents/docs/decisions/shachar-go-dependencies.md` per `go.mod` policy; `mise run go:lint` and `mise run go:test` pass cleanly.

- [ ] **T1: Persistent hub store (`internal/hubstore`) — SQLite & Postgres**
  - **Owner:** `mid-engineer`
  - **Depends on:** T0
  - **Files:** `internal/hubstore/store.go`, `internal/hubstore/migrations.go`, `internal/hubstore/sqlite.go`, `internal/hubstore/postgres.go`, `internal/hubstore/store_test.go`
  - **Acceptance:** Implements `hubstore.Store` backed by SQLite (default, `modernc.org/sqlite`, WAL + foreign keys) and Postgres (`pgx/v5/stdlib` with `?`→`$N` rebind) with forward-only v1 schema (`hub_repos`, `hub_drains`, `hub_leases`, `hub_tokens`) keyed by canonical cross-host `hub_repo_id`; enforces DB-level single active lease per `(hub_repo_id, bead_id)` via partial unique index and monotonic `fencing_token`; contract tests verify CRUD, active-lease exclusivity, expiry queries, and token revocation/config sync.

- [ ] **T2: Direct remote Dolt SQL tracker client (`internal/doltbeads`)**
  - **Owner:** `mid-engineer`
  - **Depends on:** T0
  - **Files:** `internal/doltbeads/client.go`, `internal/doltbeads/queries.go`, `internal/doltbeads/probe.go`, `internal/doltbeads/client_test.go`
  - **Acceptance:** Implements all 20 methods of `beads.Client` over `database/sql` + `go-sql-driver/mysql` with connection pooling per `(host, port, database)`, startup schema probe, dual-shape `beads.Dependency` decoding, `Ready`/`Unfinished`/`Show`/`ShowBounded`/`Children`/`Subtree`/`FocusTree`/`Blockers`/`ClosedSince`/`ResearchGoals`/`StatusOf`, atomic conditional `Claim` (`WHERE status = 'open'` + `CALL DOLT_COMMIT`), `WorkableStatuses`-guarded `Release` with handoff note, and `Close`/`Block`/`AddLabel`/`RemoveLabel`/`Comment`/`Note`/`SetMetadata`; verified with fake SQL driver tests.

- [ ] **T3: Additive `lotan.hub.v1` protobuf schema & generated `hubpb`**
  - **Owner:** `junior-engineer`
  - **Depends on:** none
  - **Files:** `proto/lotan/hub/v1/hub.proto`, `proto/lotan/hub/v1/http.proto` (verified with `buf lint` and `mise run go:generate`)
  - **Acceptance:** Adds wire-compatible fields/messages for `RegisterRequest` (`mode`, `capabilities`, `tracker`), `RegisterResponse` (`dispatch_mode`, `lease_ttl`, `lease_renew_interval`, `hub_repo_id`), `ConnectRequest` (`capacity`, `lease_ack`, `lease_renew`, `lease_report`), `ConnectResponse` (`dispatch_lease` carrying `hub_repo_id`, `lease_renewed`, `abort_lease`), and HTTP drain/lease/token/repo views with no 64-bit integer types and RFC 3339 UTC / Go duration strings; `buf lint` and `mise run go:generate` succeed cleanly.

- [ ] **T4: Local-only `[server]` worker config & `lotan-server serve` flag parsing**
  - **Owner:** `junior-engineer`
  - **Depends on:** none
  - **Files:** `internal/config/server.go`, `internal/config/server_test.go`, `internal/hubcmd/flags.go`, `internal/hubcmd/flags_test.go`
  - **Acceptance:** Adds local-only `[server]` keys `mode` (`standalone`|`worker`, default `standalone`), `worker_tags`, and `lease_renew_interval` (refused in committed `.agents/lotan.toml`); adds validated `lotan-server serve` config struct and flag/env bindings (`--db-driver`, `--db-dsn`, `--lease-ttl`, `--dispatch-interval`, `--strict-worker-auth`, `--auth-config`, `--repos-config`, `--workspace-dir`) with unit tests.

- [ ] **T5: Per-worker credentials, repo RBAC, `--auth-config` bootstrap & `lotan-server token` CLI**
  - **Owner:** `mid-engineer`
  - **Depends on:** T1, T3, T4
  - **Files:** `internal/hubserver/auth.go`, `internal/hubserver/tokens.go`, `internal/hubserver/service.go`, `internal/hubserver/auth_test.go`, `internal/hubcmd/token_cmd.go`, `internal/hubcmd/token_cmd_test.go`
  - **Acceptance:** Extends `authenticator` with `Principal` (`admin`/`worker`/`legacy`) and SHA-256 lookup in `hubstore`; enforces repo-level RBAC (`["owner/repo", ...]` or `["*"]`) on gRPC `Register`/`Connect` (`codes.PermissionDenied` on mismatch); refuses `--token-file` on worker `Register`/`Connect` when `--strict-worker-auth` is enabled while keeping legacy compatibility when disabled; refuses worker tokens on HTTP `/api/*` (`403`); syncs `--auth-config` declaratively on startup (permitting k3s Secret symlinks); exposes admin `GET|POST /api/v1/tokens`, `DELETE /api/v1/tokens/{tokenId}`, and `lotan-server token mint|list|revoke` subcommands.

- [ ] **T6: Hub dispatch engine, capability router & lease broker (`internal/hubdispatch`)**
  - **Owner:** `senior-engineer`
  - **Depends on:** T1, T2, T3, T5
  - **Files:** `internal/hubdispatch/dispatcher.go`, `internal/hubdispatch/router.go`, `internal/hubdispatch/leases.go`, `internal/hubdispatch/repos.go`, `internal/hubdispatch/dispatcher_test.go`, `internal/hubserver/service.go`, `internal/hubserver/registry.go`
  - **Acceptance:** Resolves canonical cross-host `hub_repo_id` and Dolt DB mapping (worker-advertised + static `--repos-config` overrides/allowlist), runs drain-ordered `internal/selection` over `internal/doltbeads`, matches worker capabilities & spreads load, executes atomic DB lease + Dolt claim + `Connect` `DispatchLease` push, handles `LeaseAck`/`LeaseRenew`/`LeaseReport`, expires stale leases in Dolt with `[hub-lease-expired]` handoff notes and re-dispatches with `fencing_token + 1`, and sends `AbortLease` to reconnecting stale workers.

- [x] **T7: Server-side epic closeout (`internal/closeout`, `internal/hubcloseout`)**
  - **Owner:** `mid-engineer`
  - **Depends on:** T1, T2, T6
  - **Files:** `internal/closeout/gate.go`, `internal/scheduler/epiccloseout.go`, `internal/hubcloseout/runner.go`, `internal/hubcloseout/mirror.go`, `internal/hubcloseout/runner_test.go`
  - **Acceptance:** Extracts shared closeout gate logic so standalone and hub-server share identical integration-PR / release-gate / OpenSpec-guard semantics; `hubcloseout.Runner` manages bare blobless git mirrors keyed by `hub_repo_id` under `--workspace-dir`, runs `internal/forge.Forge` closeout for hub-drained epics, persists `EpicCloseout` in `hub_drains`, closes finished epics in Dolt via `doltbeads`, and publishes SSE updates; verified with local bare git repos and fake forge/beads doubles.

- [ ] **T8: Worker-mode `lotan loop`, lease execution & `lotan drain` hub proxy**
  - **Owner:** `senior-engineer`
  - **Depends on:** T3, T4, T6
  - **Files:** `internal/hubclient/client.go`, `internal/hubclient/worker.go`, `internal/hubclient/worker_test.go`, `internal/scheduler/tick.go`, `internal/scheduler/spawn.go`, `internal/scheduler/hub_worker.go`, `internal/scheduler/hub_worker_test.go`, `internal/cli/hub_client.go`, `internal/cli/drain_cmd.go`, `internal/cli/conduct.go`
  - **Acceptance:** In `[server] mode = "worker"` (or `--hub-mode worker`), `lotan loop` advertises capabilities, free slots, and `.beads/` Dolt metadata; accepts `DispatchLease` into local spawn (verifying local guardrails, skipping local `bd claim`, sending `LeaseAck`); renews active leases; kills local pane without touching Dolt on `AbortLease`; never falls back to local `Beads.Ready()`/`Beads.Claim()` or local epic closeout when hub is unreachable; proxies `lotan drain` commands to `/api/v1/repos/{repoId}/drains` (with `--hub-token-file` support and actionable message on HTTP `403`); standalone mode behavior is unchanged.

- [x] **T9: `lotan-server` serve wiring, HTTP+SSE dispatch API & `hubui` views**
  - **Owner:** `mid-engineer`
  - **Depends on:** T5, T6, T7
  - **Files:** `internal/hubcmd/hubcmd.go`, `internal/hubcmd/hubcmd_test.go`, `internal/hubserver/dispatch_api.go`, `internal/hubserver/http.go`, `internal/hubserver/api.go`, `internal/hubserver/dispatch_api_test.go`, `internal/hubui/web/src/App.tsx`, `internal/hubui/web/src/api.ts`, `internal/hubui/web/src/types.ts`, `internal/hubui/web/src/screens/Tokens.tsx`, `internal/hubui/web/src/screens/RepoPage.tsx`, `internal/hubui/web/src/screens/Overview.tsx`, `internal/hubui/web/src/screens/Tokens.test.tsx`
  - **Acceptance:** Wires `hubstore.Open`, `--auth-config` reconciliation, `hubdispatch`, `hubcloseout`, and `token` subcommand dispatch into `internal/hubcmd/hubcmd.go` (`lotan-server serve`); exposes admin HTTP endpoints (`/api/v1/repos`, `/api/v1/repos/{repoId}/drains`, `/api/v1/leases`, `/api/v1/leases/{leaseId}/abort`) and SSE `drains`/`leases` events; `hubui` displays repo-grouped shared drains/leases by `hub_repo_id` on `Overview.tsx` (linked from `RepoPage.tsx`), worker capabilities/free slots, lease abort control, and `/tokens` mint/list/revoke screen; `mise run go:test`, `mise run hubui:build`, and `mise run hubui:test` pass.
