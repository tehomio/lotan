# Proposal: Server-Backed Supervisor Actions (`server-backed-supervisor-actions`)

**Target release:** `0.14.0`

## Problem

Today, `lotan supervisor run` executes deterministic operational flows (`closeout`, `renovate`, `alerts`, `unblock`, `deploy`, `vault`) and persists runtime state (`ApprovalStore`, reset counters) on the operator's laptop (`internal/cli/supervisor_run_cmd.go`, `internal/supervisorrun/approvals.go`, `internal/supervisorflows/`). That architecture creates four structural problems:

1. **Laptop coupling & tool sprawl:** The supervisor laptop must hold local Git checkouts, `gh`, `bd`, standing Vault tokens, and SSH/deploy credentials to merge PRs, archive OpenSpec changes, unblock runs, or execute deploys. Closing the laptop halts deterministic operations.
2. **Split-brain state & weak guardrails:** Pending approvals, reset counters, and flow decisions live in local `~/.lotan/supervisor/runtime-state.json` rather than `lotan-server`'s `hubstore`, with no dedicated `RoleSupervisor` auth boundary and no durable server-side action audit log.
3. **Untrusted-repo execution risk:** Running Python scripts (`openspec_archive.py`, `blast_radius.py`) or deploy commands from checked-out PR branches conflicts with the `lotan-ffta` untrusted-repo trust boundary.
4. **No release-train pacing or host-targeted dispatch:** Post-`.0` patch-only stabilization windows and manual deploy/release holds are enforced only informally in LLM prompts, `hubdispatch/router.go` cannot target a specific worker host (`host:<hostname>`), and workers still require standing Vault tokens rather than short-lived lease-scoped credentials.

## Scope

### In scope (`0.14.0`)
- **Server-hosted deterministic flows & persistent state (`internal/hubstore`, `internal/hubsupervisor`):** Move `closeout`, `renovate`, `alerts`, `unblock`, `deploy` orchestration, and `vault` renewal into `lotan-server`, backed by SQLite/Postgres `hubstore` tables for approvals, reset counters, durable `action_audit`, release-train state, and Vault lease handles.
- **Dedicated `RoleSupervisor` auth & server-side guardrails (`internal/hubserver`, `internal/hubcmd`):** Add `RoleSupervisor` (distinct from `RoleAdmin` and `RoleWorker`), enforce `ApprovalStore` and release/deploy holds server-side, and record every mutating supervisor/server action in `hub_action_audit`.
- **Server-executed deterministic actions (`internal/doltbeads`, `internal/hubcloseout`, `internal/hubdeploy`, `internal/openspecarchive`, `internal/blastradius`):**
  - Direct Dolt SQL bead writes (`Create`, `AddDep`) and atomic create + target (`host:<hostname>` / `worker-tag:<tag>`) + drain API.
  - Server-side PR/stack merge (`--match-head-commit`), rebase, release tracking, Go-native OpenSpec archive & blast-radius evaluation, and trusted server-config deploy adapters (zero execution of untrusted PR-branch scripts).
  - Update `ARCHITECTURE.md` to reflect server-side merge authority (scheduler remains `NO MERGE BY DESIGN`).
- **Release-train capability gate & holds (`internal/releasetrain`, `internal/hubserver`, `internal/hubui`, `.lotan/skills/lotan-pull-request.md`, `.lotan/personas/release-mechanic.md`):** Fail-closed `patch-only` ↔ `accepting-capabilities` state machine triggered after each `.0` release, human prompt in Hub UI and supervisor, manual per-repo deploy/release hold overrides, and automatic Conventional Commit PR title + capability/patch label alignment in Build PR creation.
- **Host targeting & remote `ResetBranch` (`proto/lotan/hub/v1/hub.proto`, `internal/hubdispatch`, `internal/hubclient`):** Explicit `host:<hostname>` routing in `hubdispatch/router.go`, additive `ResetBranch` RPC/relay command, and worker-mode + shared-Dolt cutover for thin-supervisor targets.
- **Server-side Vault renewal & per-lease worker token brokering (`internal/hubvault`, `internal/hubdispatch`, `internal/scheduler/hub_worker.go`):** Server renews its own Vault token and mints short-lived, policy-scoped tokens per `DispatchLease`, revoking them on `LeaseReport`, abort, or expiry.
- **Thin laptop supervisor shell & server-backed CLI (`internal/cli`, `internal/supervisorrun`, `.lotan/skills/lotan-supervisor*.md`):** Thin `lotan supervisor run` (LLM brain + UI/attach shell only) and server-backed `lotan` CLI subcommands requiring zero local git checkouts, `gh`, `bd`, `vault`, or SSH on the supervisor laptop.

### Out of scope (`0.14.0`)
- `host_hygiene` flow (stays per-worker host).
- `self-release` and `custom_plugin` flows (deferred/optional).
- Native Pi/MCP tool bindings (supervisor LLM invokes server-backed `lotan` CLI subcommands).
- Adding merge capability to `internal/scheduler` or `internal/forge.Forge` (scheduler remains `NO MERGE BY DESIGN`).

## Settled decisions

1. **Server-hosted deterministic flows + thin LLM shell:** Move deterministic supervisor flows (`closeout`, `renovate`, `alerts`, `unblock`, `deploy` orchestration, `vault` renewal) and persistent runtime state (`ApprovalStore`, reset counters, action audit log, release-train state) into `lotan-server` (`hubstore`). Laptop `lotan supervisor` becomes purely an LLM brain + UI/attach shell.
2. **Server executes all deterministic actions including deploys:** `lotan-server` directly executes Git/GitHub (PR/stack merge, rebase, archive, release tracking — updating the `ARCHITECTURE.md` "hub never merges" invariant), Dolt bead mutations, and deterministic deploy adapters (using server-held credentials). Only LLM/agentic fixes (merge conflicts, red CI, complex agentic tasks) dispatch as beads/leases to capable workers.
3. **Server-backed `lotan` CLI subcommands (zero local repos/tools):** Supervisor LLM invokes server actions exclusively via thin server-backed `lotan` CLI subcommands talking to `lotan-server` (no local git checkouts, `gh`, `bd`, `vault`, or SSH required on the supervisor laptop).
4. **Target scope for `0.14.0`:** Full thin-supervisor cutover for core actions (bead create/update/close + host targeting + drain, PR/stack merge & closeout, remote `ResetBranch`, server-side deploy execution, server-held approvals & audit, Renovate/Alerts/Vault, release-train capability gate). Out of scope for `0.14.0`: `host_hygiene` (stays per-worker), `self-release` and `custom_plugin` flows (deferred/optional), native Pi/MCP tool bindings.
5. **Auth, guardrails & auditability:** Introduce dedicated `RoleSupervisor` token role (distinct from `RoleAdmin` and `RoleWorker`), enforce `ApprovalStore` and release/deploy holds server-side, and record a durable action audit log in `hubstore`.
6. **Release-train capability gate & deploy/release holds:** After each `.0` release, a repo enters a `patch-only` hold window and prompts the human (via Hub UI or supervisor) whether to accept new capabilities. During `patch-only`, patch-safe changes (`fix:`, `chore:`, `docs:`, `ci:`, `refactor:` or `bug`/`patch-only` beads/labels) continue merging with patch releases; new capabilities (`feat:`, `feat!:`, breaking, feature epics, or unrecognized — fail-closed) are held until the human opens the capability window, merges pending capabilities, and cuts the next `.0`. Also support manual per-repo deploy/release hold overrides. Update the Build workflow / PR creation plumbing (`lotan-pull-request` / `release-mechanic`) to ensure PR titles use Conventional Commit prefixes and apply matching capability/patch labels automatically.
7. **Host targeting & worker-mode cutover:** Add explicit `host:<hostname>` routing in `hubdispatch/router.go` alongside `worker-tag:<tag>`, expose atomic create + target host/tag + drain API, and require server-backed `worker` mode + shared Dolt for thin-supervisor targets (drop legacy local repo/`bd`/`gh` fallbacks in thin-supervisor mode).
8. **Trusted server config + Go-native/embedded scripts only:** Aligning with `lotan-ffta.1`/`.2`, `lotan-server` never executes arbitrary scripts from checked-out PR branches. Deploy adapters come solely from trusted server config; OpenSpec archive and blast-radius logic execute Go-native or from `lotan-server`'s own embedded payload.
9. **Vault renewal + per-lease worker token brokering:** `lotan-server` owns server-side Vault token renewal for server-executed actions AND brokers/mints short-lived, policy-scoped Vault tokens to worker hosts per dispatched lease (revoked/expired on lease end), eliminating standing Vault tokens on laptops and workers.

## Blast-radius & rollback summary

- **Blast radius:**
  - `lotan-server`: Forward-only `hubstore` migration v2 (additive tables + `hub_tokens.role` expansion to include `supervisor`), new HTTP `/api/v1/repos/{repoId}/...`, `/api/v1/approvals*`, `/api/v1/audit`, and `/api/v1/supervisors/*` routes, server-hosted flow loops, and Vault lease brokering.
  - `lotan` worker loops: Additive `ResetBranch` request and optional `vault_token` field on `DispatchLease`. Older workers ignore unknown fields and return `ERROR_CODE_UNSUPPORTED` for `ResetBranch`.
  - `lotan` supervisor CLI: Thin-supervisor mode drops local repo/`bd`/`gh`/`vault` fallbacks and requires `lotan-server` + worker-mode shared-Dolt repos.
  - `hubui`: Additive release-train gate controls, server-backed approval cards, and audit log view.
- **Rollout sequence (expand-then-contract):**
  1. Upgrade `lotan-server` (applies additive migration v2; existing `admin`/`worker` tokens and worker loops continue working unchanged).
  2. Configure trusted `--supervisor-config` (deploy adapters, Vault broker policies, enabled flows) and mint a `RoleSupervisor` token (`lotan-server token mint --role supervisor ...`).
  3. Upgrade worker-mode `lotan` loops so `ResetBranch` and lease-scoped Vault tokens are active, then remove standing worker Vault tokens.
  4. Cut over laptop `lotan supervisor` to thin mode with the `RoleSupervisor` token.
- **Reversibility & rollback:**
  - Migration v2 is strictly additive (new tables + table rebuild/constraint relaxation for `hub_tokens.role`); rolling back `lotan-server` to `0.13.x` leaves new tables unused.
  - Any server-hosted flow or Vault brokering can be disabled independently in `--supervisor-config` without data loss.
  - Irreversible side effects (merged PRs, Dolt commits, executed deploys) are protected by server-side `ApprovalStore`, release-train gates, manual holds, `--match-head-commit`, and recorded in `hub_action_audit`.

## Affected Public Surfaces

- `lotan/supervisor-server-actions` (new capability spec) — server-backed supervisor action plane, `RoleSupervisor`, server-enforced approvals & audit, release-train gate, trusted server deploy executor, host-targeted dispatch, and Vault per-lease brokering.
- `lotan/cli` — server-backed `lotan supervisor` action subcommands and thin `lotan supervisor run` cutover.
- `lotan/web` — Hub UI release-train prompt/holds, server-backed approvals, and action audit log.
- `lotan/worker` — `ResetBranch` relay handling and per-lease Vault token injection/cleanup.
- `lotan/payload` — updated `.lotan/skills/lotan-pull-request.md`, `.lotan/personas/release-mechanic.md`, and `.lotan/skills/lotan-supervisor*.md`.
