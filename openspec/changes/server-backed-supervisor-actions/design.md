# Design: Server-Backed Supervisor Actions (`server-backed-supervisor-actions`)

## 1. Architectural Route Comparison & Load-Bearing Assumptions

### Route trade-offs
- **Route A (Chosen — Server-owned deterministic plane + thin CLI/LLM shell):** `lotan-server` hosts the deterministic flow loops (`internal/hubsupervisor`), persists approvals/audit/release-train/reset-counters in `hubstore`, directly executes Git/GitHub, Dolt SQL, trusted deploy adapters, and Vault lease brokering, and exposes authenticated HTTP/gRPC endpoints consumed by thin `lotan supervisor <verb>` CLI subcommands and `lotan supervisor run` (LLM brain + attach/UI shell).
- **Route B (Rejected — Remote worker executes merges/deploys via special "ops-worker" leases):** Keeps `lotan-server` free of Git/GitHub/deploy credentials by dispatching deterministic merges and deploys as leases to a privileged worker. Rejected because it still requires standing credentials on a worker host, adds lease-scheduling latency and failure modes to simple deterministic state machines, and splits approval/hold enforcement from execution.
- **Route C (Rejected — Keep flows in `lotan supervisor run` hosted as a daemon beside `lotan-server`):** Avoids moving flows into `lotan-server`, but duplicates Dolt/mirror/auth plumbing, splits `ApprovalStore` and `hub_drains` across two processes, and leaves two credential planes to manage. *Would only be preferable if `lotan-server` were deployed in a zero-egress DMZ unable to reach GitHub/Vault/deploy targets.*

### Load-bearing assumptions
1. `lotan-server` has network reachability to the shared Dolt SQL server(s), GitHub (`git`/`gh` or API), Vault (when enabled), and configured deploy targets, using server-held credentials.
2. Single active `lotan-server` writer per `hubstore` database (unchanged from `internal/hubstore/store.go:19` V1 invariant).
3. Every thin-supervisor target repository runs in `worker` mode against a shared Dolt tracker registered in `hub_repos` (`internal/hubdispatch/repos.go`).
4. `lotan-server` runs on a trusted network (TLS termination handled by reverse proxy/mesh as today; `ARCHITECTURE.md` §2).

---

## 2. Component & Trust Boundary Changes

### Updated `ARCHITECTURE.md` invariants
- **Merge & deploy authority:** Update `ARCHITECTURE.md` §2 & §5 ("No code path in the scheduler or hub merges a pull request"): `internal/scheduler` and `internal/forge.Forge` remain strictly `NO MERGE BY DESIGN` (enforced by `internal/supervisorforge/boundary_test.go`). `lotan-server` (`internal/hubcloseout`, `internal/hubsupervisor`, `internal/hubserver`) is now an authorized deterministic merge and deploy actor, guarded by server-side `ApprovalStore`, release-train gates, manual holds, `--match-head-commit`, and `hub_action_audit`.
- **Untrusted-repo isolation (`lotan-ffta.1`/`.2` alignment):** `lotan-server` **never** executes scripts, hooks, Makefile targets, or deploy commands from a checked-out PR branch or bare mirror (`git -c core.hooksPath=/dev/null`).
  - OpenSpec archiving runs Go-native (`internal/openspecarchive`).
  - Blast-radius analysis runs Go-native (`internal/blastradius`) over changed-file paths and trusted server/embedded rules.
  - Deploy execution runs exclusively adapters declared in trusted server-side `--supervisor-config` (never repo-tracked `.agents/lifecycle.toml` or branch files).

### Trust & process topology
```mermaid
flowchart LR
  laptop["Laptop: lotan supervisor run (LLM + attach)"] -->|gRPC SupervisorConnect + HTTP Bearer RoleSupervisor| hub["lotan-server"]
  browser["Operator Browser (Hub UI)"] -->|HTTP/SSE RoleAdmin| hub
  hub -->|SQL: Read/Create/Update/AddDep/Close| dolt[(Shared Dolt)]
  hub -->|Git mirror + gh merge/PR/release| gh[GitHub]
  hub -->|Trusted config deploy adapters| targets[Deploy Targets]
  hub -->|Renew self + mint/revoke lease tokens| vault[Vault]
  hub -->|gRPC Connect: DispatchLease + LeaseVaultToken + ResetBranch| worker["Worker host: lotan loop (worker mode)"]
```

---

## 3. Auth (`RoleSupervisor`), Approvals, Audit & `hubstore` Schema

### Dedicated `RoleSupervisor` (`internal/hubserver/auth.go`, `internal/hubserver/tokens.go`, `internal/hubstore/store.go`)
- Add `hubstore.RoleSupervisor = "supervisor"` and `hubserver.RoleSupervisor = "supervisor"`.
- **Permission matrix:**
  - `RoleWorker`: gRPC `Register` and `Connect` for its `Repos` only. Refused `403` on all `/api/*` and `SupervisorConnect`.
  - `RoleSupervisor`: gRPC `SupervisorConnect` + `/api/v1/supervisors/heartbeat` + repo-scoped read/action routes (`/api/v1/repos`, `/api/v1/repos/{repoId}/drains*`, `/api/v1/repos/{repoId}/beads*`, `/api/v1/repos/{repoId}/prs*`, `/api/v1/repos/{repoId}/release-train*`, `/api/v1/repos/{repoId}/deploy*`, `/api/v1/clients*`, `/api/v1/leases`, `/api/v1/approvals*`, `/api/v1/audit`). **Denied** (`403`): `/api/v1/tokens*` (token admin), `DELETE /api/v1/clients/*`, `POST /api/v1/approvals/{id}/decide` for human-only gates (unless policy allows auto-resolve), and `POST /api/v1/repos/{repoId}/release-train/open` (human-only). Every repo-scoped call checks `Principal.AllowsRepo(repo.RepoName)` (fail-closed).
  - `RoleAdmin`: Full access including token admin, human approval resolution, release-train window opening, and manual hold overrides.
- `lotan-server token mint --role supervisor --name <name> --repos <owner/repo|*>` mints `RoleSupervisor` tokens; `--auth-config` accepts `role = "supervisor"`.

### `hubstore` Migration v2 (`internal/hubstore/migrations.go`)
All statements are valid on both SQLite and Postgres:
1. **Expand `hub_tokens.role`:** Allow `'supervisor'` alongside `'worker'` and `'admin'`. (Because SQLite cannot `ALTER TABLE ... DROP CONSTRAINT`, migration v2 uses dialect-aware DDL or recreates `hub_tokens` cleanly inside the migration transaction on SQLite and `ALTER TABLE hub_tokens DROP CONSTRAINT ... / ADD CONSTRAINT ...` on Postgres.)
2. **`hub_approvals`:**
   ```sql
   CREATE TABLE hub_approvals (
     approval_id  TEXT PRIMARY KEY,
     hub_repo_id  TEXT NOT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
     kind         TEXT NOT NULL, -- 'deploy', 'release-train', 'release-pr'
     target_ref   TEXT NOT NULL DEFAULT '', -- bead_id, pr_number, or tag
     summary      TEXT NOT NULL,
     details_json TEXT NOT NULL DEFAULT '{}',
     status       TEXT NOT NULL CHECK (status IN ('pending','approved','rejected','withdrawn')),
     decided_by   TEXT NOT NULL DEFAULT '',
     decision_note TEXT NOT NULL DEFAULT '',
     created_at   TEXT NOT NULL,
     resolved_at  TEXT
   );
   CREATE INDEX idx_hub_approvals_pending ON hub_approvals (hub_repo_id, status);
   ```
3. **`hub_action_audit`:**
   ```sql
   CREATE TABLE hub_action_audit (
     audit_id      TEXT PRIMARY KEY,
     at            TEXT NOT NULL,
     actor_role    TEXT NOT NULL,
     actor_name    TEXT NOT NULL,
     actor_token_id TEXT NOT NULL DEFAULT '',
     hub_repo_id   TEXT NOT NULL DEFAULT '',
     action        TEXT NOT NULL, -- e.g. 'bead.create_drain', 'pr.merge', 'deploy.exec', 'branch.reset', 'release_train.open'
     target        TEXT NOT NULL DEFAULT '',
     outcome       TEXT NOT NULL CHECK (outcome IN ('ok','denied','failed')),
     reason        TEXT NOT NULL DEFAULT '',
     detail_json   TEXT NOT NULL DEFAULT '{}'
   );
   CREATE INDEX idx_hub_action_audit_repo_at ON hub_action_audit (hub_repo_id, at);
   ```
4. **`hub_release_train`:**
   ```sql
   CREATE TABLE hub_release_train (
     hub_repo_id    TEXT PRIMARY KEY REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
     mode           TEXT NOT NULL CHECK (mode IN ('patch-only','accepting-capabilities')) DEFAULT 'accepting-capabilities',
     last_major_tag TEXT NOT NULL DEFAULT '',
     deploy_hold    INTEGER NOT NULL DEFAULT 0,
     release_hold   INTEGER NOT NULL DEFAULT 0,
     hold_reason    TEXT NOT NULL DEFAULT '',
     prompt_approval_id TEXT NOT NULL DEFAULT '',
     updated_by     TEXT NOT NULL DEFAULT '',
     updated_at     TEXT NOT NULL
   );
   ```
5. **`hub_reset_counters`:**
   ```sql
   CREATE TABLE hub_reset_counters (
     scope_key   TEXT PRIMARY KEY, -- e.g. 'clear:<client>:<run>' or 'reset:<repo>:<branch>'
     count       INTEGER NOT NULL DEFAULT 0,
     updated_at  TEXT NOT NULL
   );
   ```
6. **`hub_vault_leases`:**
   ```sql
   CREATE TABLE hub_vault_leases (
     lease_id       TEXT PRIMARY KEY REFERENCES hub_leases(lease_id) ON DELETE CASCADE,
     token_accessor TEXT NOT NULL, -- Vault accessor only; raw token is NEVER persisted
     policy_name    TEXT NOT NULL,
     minted_at      TEXT NOT NULL,
     expires_at     TEXT NOT NULL,
     revoked_at     TEXT
   );
   ```

---

## 4. Protobuf & HTTP/gRPC API Surface

### `proto/lotan/hub/v1/hub.proto` additions (strictly additive)
1. **Remote `ResetBranch` on `Request` / `Reply`:**
   - `Request.kind` field `17`: `ResetBranch reset_branch = 17;` (`string branch = 1; string base_ref = 2; string reason = 3;`).
   - `Reply.result` field `18`: `ResetBranchResult reset_branch = 18;` (`bool reset = 1; string head_sha = 2;`).
2. **Per-lease Vault token delivery on `DispatchLease`:**
   - `DispatchLease` field `11`: `LeaseVaultToken vault_token = 11;` (`string token = 1; string address = 2; string namespace = 3; string expires_at = 4;`).
   - Delivered only over authenticated `Connect` stream; never logged, never stored in `hub_leases` or worker journals.
3. **Server-to-supervisor structured wake on `SupervisorCommand`:**
   - `SupervisorCommand.kind` field `5`: `SupervisorWake wake = 5;` (`string flow = 1; string kind = 2; string hub_repo_id = 3; string target = 4; string summary = 5; string details_json = 6;`).
   - Allows `internal/hubsupervisor` to push deterministic flow exceptions directly to the connected thin laptop supervisor LLM.

### Server HTTP API surface (`internal/hubserver/supervisor_actions.go`, `http.go`)
All mutating routes enforce RBAC (`RoleSupervisor` or `RoleAdmin`), check `AllowsRepo`, enforce holds/approvals, and append a `hub_action_audit` row:

| Method & Path | Role | Behavior |
|---|---|---|
| `POST /api/v1/repos/{repoId}/beads` | `supervisor`, `admin` | Atomic create bead in Dolt + optional `host:<hostname>` / `worker-tag:<tag>` labels + optional `parent`/`blocks` deps + optional `drain: true` (`PutDrain` + `Dispatcher.Wake()`). |
| `PATCH /api/v1/repos/{repoId}/beads/{beadId}` | `supervisor`, `admin` | Update status/labels/notes/deps in Dolt (`AddLabel`, `RemoveLabel`, `Note`, `Block`, `Release`, `AddDep`). |
| `POST /api/v1/repos/{repoId}/beads/{beadId}/close` | `supervisor`, `admin` | Close bead in Dolt with reason. |
| `GET /api/v1/repos/{repoId}/prs` | `supervisor`, `admin` | List open PRs via server Forge + release-train classification (`patch-safe` / `capability` / `unknown-held`). |
| `POST /api/v1/repos/{repoId}/prs/{number}/merge` | `supervisor`, `admin` | Server-side merge (`--match-head-commit`, squash/merge/rebase). Enforces release-train gate & `release_hold` (fail-closed with `409 Conflict`). |
| `POST /api/v1/repos/{repoId}/prs/{number}/closeout` | `supervisor`, `admin` | Trigger deterministic archive + rebase + merge/release pass for a PR/epic. |
| `POST /api/v1/clients/{clientId}/reset-branch` | `supervisor`, `admin` | Relay `ResetBranch` to worker; enforces `hub_reset_counters` cap unless overridden by `admin`. |
| `GET /api/v1/repos/{repoId}/release-train` | `supervisor`, `admin` | Current mode (`patch-only` / `accepting-capabilities`), `last_major_tag`, `deploy_hold`, `release_hold`, held capability PRs. |
| `POST /api/v1/repos/{repoId}/release-train/open` | `admin` (human) | Transition `patch-only` → `accepting-capabilities` (and resolve any pending release-train approval card). |
| `POST /api/v1/repos/{repoId}/release-train/holds` | `admin` (human) | Set/clear `deploy_hold`, `release_hold`, or manually enter `patch-only` with `hold_reason`. |
| `POST /api/v1/repos/{repoId}/deploy` | `supervisor`, `admin` | Execute a trusted server-config deploy adapter. Refuses `409` if `deploy_hold=true` or if approval is required and `hub_approvals` lacks an `approved` record. |
| `GET /api/v1/approvals` | `supervisor`, `admin` | List pending/resolved server-held approval cards. |
| `POST /api/v1/approvals/{approvalId}/decide` | `admin` (human) | Approve or reject a server-held approval card; wakes relevant server flow (`deploy` or `release-train`). |
| `GET /api/v1/audit` | `supervisor`, `admin` | Query `hub_action_audit` filtered by `hub_repo_id`, `action`, `since`, `limit`. |

---

## 5. `doltbeads` Write Extensions & `hubdispatch` Host Targeting

### `doltbeads` (`internal/doltbeads/client.go`, `queries.go`)
- Add `Create(req CreateBeadRequest) (beads.Record, error)`:
  - Generates deterministic prefixed bead ID (`<dolt_prefix>-<rand4>`, retrying on PK collision within the transaction).
  - Inserts into `issues(id, title, description, notes, status, priority, issue_type, created_at, updated_at, is_blocked)` with `status='open'`.
  - Inserts initial `labels` rows and optional `parent-child` / `blocks` rows in `dependencies`.
  - Runs `sqlRecomputeBlocked` and `CALL DOLT_COMMIT('-Am', 'lotan-hub: create <id>')` in one SQL transaction.
- Add `AddDep(issueID, dependsOnID, depType string) error`:
  - Validates both IDs exist and `depType` ∈ `{"blocks", "parent-child"}`.
  - Inserts into `dependencies` (idempotent if edge exists), runs `sqlRecomputeBlocked`, and commits via `DOLT_COMMIT`.

### `hubdispatch` `host:<hostname>` routing (`internal/hubdispatch/router.go`, `dispatcher.go`)
- Add `Host string` to `hubdispatch.Worker` (populated from `s.reg` client record in `internal/hubserver/service.go:attachDispatch`).
- Add `LabelHost = "host:"` to `hubdispatch/router.go` and `Hosts []string` to `Requirements`.
- In `Requirements.SatisfiedBy(c *hubpb.WorkerCapabilities, host string)` (or `SatisfiesWorker(w *workerState)`): if `len(r.Hosts) > 0`, require case-insensitive match against `w.Host` (any-of when multiple `host:` labels are present).
- **Atomic create + target + drain (`POST /api/v1/repos/{repoId}/beads`):**
  1. Validate `target_host` / `target_tags` / `drain`.
  2. Append `host:<target_host>` and `worker-tag:<tag>` to `CreateBeadRequest.Labels`.
  3. Call `doltbeads.Create(...)` (committed in Dolt).
  4. If `drain == true`, call `store.PutDrain(...)` and `dispatcher.Wake()`.
  5. Return created bead + drain status; record `hub_action_audit`.

---

## 6. Server-Side Forge/Git Closeout, Go-Native Archive/Blast-Radius & Trusted Deploy Executor

### Go-native OpenSpec Archive (`internal/openspecarchive`)
- Replaces shelling out to `<repo>/.lotan/scripts/openspec_archive.py` on `lotan-server`.
- Operates on a temporary detached worktree created from `hubcloseout.Mirrors` with `git -c core.hooksPath=/dev/null`:
  - Verifies `openspec/changes/<change>/` exists and all `specs/<domain>/<cap>/spec.md` deltas are synced against `openspec/specs/` (otherwise returns typed `*ArchiveRefusal{Reason: "delta-spec-unsynced"}`).
  - Moves `openspec/changes/<change>/` to `openspec/changes/archive/YYYY-MM-DD-<change>/` and commits.

### Go-native Blast Radius (`internal/blastradius`)
- Replaces shelling out to `<repo>/.lotan/scripts/blast_radius.py` on `lotan-server`.
- Evaluates changed file paths against trusted server-configured `never_unattended` / high-risk glob rules (plus built-in defaults: `infra/`, `terraform/`, `.github/workflows/`, `migrations/`, `Dockerfile`, etc.) and returns `supervisorflows.DeployBlastRadius{Dangerous, Matches, Callout}`.

### Server-side Closeout & Merge (`internal/hubcloseout/merge.go`, `archive.go`)
- Extends `hubcloseout.Mirrors` (bare blobless mirrors) with detached ephemeral worktrees (`git worktree add --detach`) for archive + rebase onto `origin/<default_branch>` + `--force-with-lease` push.
- Uses `supervisorforge.Client` (server-held `GH_TOKEN`) for `MergePR(..., headSHA, method)` with mandatory `--match-head-commit`, `EditPRTitle`, `ClosePR`/`ReopenPR` (Release Please CI nudge), and `ViewRelease`.
- Checks `releasetrain` gate and `release_hold` before any merge.

### Trusted Server-Config Deploy Executor (`internal/hubdeploy`)
- Configured exclusively in `--supervisor-config` (never read from repo checkouts):
  ```toml
  [deploy.adapters.homelab-k8s]
  command = ["/usr/local/bin/lotan-deploy-k8s", "--env", "prod"]
  timeout = "10m"
  require_approval = true
  vault_policy = "lotan-deploy-homelab"
  ```
- Before execution:
  1. Checks `hub_release_train.deploy_hold == false`.
  2. Checks `hub_approvals` has an `approved` record for this deploy (unless `require_approval = false` AND `blastradius.Dangerous == false`).
  3. Runs `command` directly via `exec.CommandContext` (no `sh -c`) with scrubbed environment + server-minted short-lived Vault token (if `vault_policy` set), capturing bounded output.
  4. Records outcome in `hub_action_audit` and closes/notes the deploy bead in Dolt on success.

---

## 7. Release-Train Capability Gate & Build PR Plumbing

### State Machine (`internal/releasetrain`)
- **States:** `accepting-capabilities` (default) and `patch-only`.
- **Automatic transition (`accepting-capabilities` → `patch-only`):** When `hubcloseout` / `hubsupervisor` observes a newly published `.0` semver release tag (`vX.Y.0`, `X.Y.0`, or `shachar/vX.Y.0` where patch == 0 and `tag != last_major_tag`), it atomically:
  1. Sets `mode = 'patch-only'`, `last_major_tag = tag`.
  2. Creates a pending `hub_approvals` card (`kind = 'release-train'`, summary: `"Release <tag> cut — open next capability window?"`).
  3. Publishes an SSE update (surfacing the prompt in Hub UI) and emits a `SupervisorWake{flow: "release-train", kind: "capability-window-prompt"}` to connected supervisors.
- **Human transition (`patch-only` → `accepting-capabilities`):** Human approves the `release-train` card in Hub UI or runs `lotan supervisor release-train open --repo <id>` (requires `RoleAdmin`).
- **Fail-closed classifier (`Classify(prTitle string, prLabels []string, beadType string, beadLabels []string) Classification`):**
  - **Held (`capability` / `unknown`):** Any PR/bead with title prefix `feat`, `feat!`, breaking-change `!:` suffix, label `capability` / `breaking` / `feature`, bead type `feature`, or an unrecognized/missing Conventional Commit prefix (**fail-closed**).
  - **Allowed in `patch-only` (`patch-safe`):** PR title starting with `fix`, `hotfix`, `chore`, `docs`, `ci`, `refactor`, `test`, `build`, `perf` (without `!`) AND no `capability`/`breaking` label (or explicit `patch-only`/`bug` label when no `feat` prefix).
- **Manual holds:** `deploy_hold` blocks all server deploys (`409`); `release_hold` blocks all PR merges and release PR merges (`409`).

### Build Workflow PR Title & Label Alignment
- Update `.lotan/skills/lotan-pull-request.md` and `.lotan/personas/release-mechanic.md`:
  - Require Conventional Commit PR titles (`feat`, `fix`, `hotfix`, `chore`, `docs`, `ci`, `refactor`, `test`, `build`, `perf`).
  - Automatically apply `--label capability` on `feat`/`feat!`/breaking PRs and `--label patch-only` on `fix`/`hotfix`/`chore`/`docs`/`ci`/`refactor`/`test`/`build`/`perf` PRs (ensuring labels exist or creating/applying gracefully via `gh pr edit --add-label`).

---

## 8. Server-Hosted Flows & Vault Per-Lease Token Brokering

### Server-Hosted Flow Host (`internal/hubsupervisor`)
- Runs inside `lotan-server serve` when `--supervisor-config` is set.
- Reuses `internal/supervisorflows` (`CloseoutFlow`, `RenovateFlow`, `AlertsFlow`, `UnblockFlow`, `DeployFlow`) wired to server-native adapters:
  - `Counters`: backed by `hub_reset_counters`.
  - `Approvals`: backed by `hub_approvals`.
  - `Relay`: direct in-process calls to `hubserver.Service.Call(...)` (`ClearExhausted`, `DrainAdd`, `KillPane`, `PaneDigest`, `ResetBranch`).
  - `Beads`: `doltbeads.Client`.
  - `Forge`/`Git`: `supervisorforge` + `hubcloseout.Mirrors` + `openspecarchive` + `blastradius`.
  - `WakeSink`: delivers `SupervisorCommand{Wake: ...}` over `SupervisorConnect` to connected thin supervisors (and logs/buffers latest wakes for reconnect).

### Vault Renewal & Per-Lease Worker Brokering (`internal/hubvault`)
- **Server-side renewal:** Moves the pure-Go `HTTPVaultRenewer` pattern (`internal/supervisorrun/vault.go`) into `internal/hubvault`, renewing `lotan-server`'s own Vault token on a background ticker. Emits `SupervisorWake{flow: "vault", kind: "reauth-required"}` on `ErrVaultReauth`.
- **Per-lease minting (`hubdispatch.Dispatcher.leaseLocked`):**
  1. When a repo/workflow has a configured `worker_vault_policy` in `--supervisor-config`, `hubvault.Broker.MintLeaseToken(ctx, policy, ttl)` calls `POST /v1/auth/token/create` with `policies: [policy]`, `ttl: leaseTTL + 2m`, `renewable: false`, `no_parent: false`, `display_name: "lotan-lease-<leaseID>"`.
  2. Stores **only** `(lease_id, token_accessor, policy_name, minted_at, expires_at)` in `hub_vault_leases`. The raw client token is NEVER written to SQLite/Postgres or logged.
  3. Attaches `LeaseVaultToken{Token, Address, Namespace, ExpiresAt}` to `DispatchLease` sent over `Connect`.
  4. On worker (`internal/scheduler/hub_worker.go`), injects `VAULT_ADDR`, `VAULT_NAMESPACE`, and `VAULT_TOKEN` (or ephemeral `0600` tmpfile deleted on exit) solely into the spawned run's process environment, never into the run journal.
- **Revocation:** On `LeaseReport`, `AbortLease`, `sweepLocked` expiry, or `LeaseAck{Accepted: false}`, `hubdispatch` calls `hubvault.Broker.RevokeLeaseToken(ctx, leaseID)` (`POST /v1/auth/token/revoke-accessor`) and marks `hub_vault_leases.revoked_at`. On server restart, any unrevoked `hub_vault_leases` row whose lease is terminal is swept and revoked by accessor.

---

## 9. Thin Laptop Supervisor Shell & Server-Backed CLI

- **Thin `lotan supervisor run` (`internal/cli/supervisor_run_cmd.go`, `internal/supervisorrun/`):**
  - When `[server] address` is configured (required for thin-supervisor targets), `lotan supervisor run` does **not** instantiate local `closeout`, `renovate`, `alerts`, `unblock`, `deploy`, or `vault` flow runners, does **not** touch local git checkouts, `bd`, `gh`, or `~/.vault-token`, and does **not** run local `ApprovalStore`.
  - Connects to `lotan-server` via `SupervisorConnect` (authenticating with `RoleSupervisor` token), receives `SupervisorWake` exceptions, drives the Pi RPC LLM session, and relays attach/chat UI.
- **Server-backed `lotan supervisor` CLI subcommands (`internal/cli/supervisor_server_actions.go`):**
  - `lotan supervisor bead create --repo <id> --title <t> [--host <h>] [--tag <t>...] [--drain] [--json]`
  - `lotan supervisor bead update --repo <id> <bead> [--add-label ...] [--note ...] [--block ...] [--json]`
  - `lotan supervisor bead close --repo <id> <bead> --reason <r> [--json]`
  - `lotan supervisor pr list|merge|closeout --repo <id> [--pr <n>] [--sha <sha>] [--method squash] [--json]`
  - `lotan supervisor deploy run --repo <id> --adapter <name> [--bead <id>] [--json]`
  - `lotan supervisor release-train status|open|hold --repo <id> [--deploy-hold] [--release-hold] [--clear] [--reason <r>] [--json]`
  - `lotan supervisor branch reset --client <id> --branch <b> --reason <r> [--json]`
  - `lotan supervisor audit [--repo <id>] [--action <a>] [--limit <n>] [--json]`
- **Supervisor skills (`.lotan/skills/lotan-supervisor*.md`):** Updated so the supervisor LLM uses these server-backed `lotan supervisor ...` subcommands exclusively and never invokes local `gh`, `bd`, `vault`, or `ssh`.

---

## 10. Failure Modes, Security Invariants & Testing Strategy

### Security invariants
1. No raw Vault token or hub bearer token is ever persisted in `hubstore`, run journals, or logs (`hub_vault_leases` stores `token_accessor` only; `hub_tokens` stores SHA-256 hash only).
2. `RoleSupervisor` cannot mint/revoke tokens, open a `patch-only` capability window, or override human-only approvals/holds.
3. `lotan-server` never executes code/scripts from untrusted PR branches (`core.hooksPath=/dev/null`, Go-native archive/blast-radius, trusted `--supervisor-config` deploy adapters only).
4. `internal/scheduler` never imports `internal/supervisorforge` or `internal/hubdeploy` (`boundary_test.go`).
5. Every mutating server action records an audit row in `hub_action_audit`, including denied attempts (`outcome='denied'`).

### Testing strategy (per `docs/testing.md`)
All tests verify observable contracts at the lowest-cost boundary (no prose/config-inventory tests):
- `internal/hubstore`: Migration v1→v2 idempotency on SQLite (and Postgres query rebinding), CRUD for approvals/audit/release-train/reset-counters/vault-leases, `RoleSupervisor` token lookup.
- `internal/doltbeads`: `Create` and `AddDep` SQL transaction + `DOLT_COMMIT` + `is_blocked` recomputation against the existing `fakedriver_test.go` harness.
- `internal/releasetrain`: Table-driven fail-closed classification (all Conventional Commit types, breaking `!`, missing/unrecognized prefixes, label precedence) and `.0` transition behavior.
- `internal/openspecarchive` & `internal/blastradius`: Real temp git repo tests verifying synced archive commit, `delta-spec-unsynced` refusal, and dangerous-path matching.
- `internal/hubdispatch`: `host:<hostname>` routing (exact/case-insensitive match, combined with `worker-tag:`), Vault broker mint on `leaseLocked`, revoke on `LeaseReport`/`AbortLease`/expiry.
- `internal/hubvault`: `httptest.Server` Vault fake testing `lookup-self`/`renew-self`, `token/create` mint, `token/revoke-accessor`, and verifying raw token never appears in errors/logs.
- `internal/hubserver`: End-to-end HTTP + gRPC tests verifying `RoleSupervisor` RBAC (allowed vs 403 denied), atomic create+target+drain, release-train 409 block & admin open, deploy hold/approval enforcement, audit log emission, and `ResetBranch` relay.
- `internal/cli`: Server-backed `lotan supervisor` subcommands against an `httptest` hub stub + thin `lotan supervisor run` contract test confirming zero local flow/repo/vault dependencies.
- `internal/hubui`: Vitest behavioral tests for release-train prompt/hold actions and audit log rendering.
