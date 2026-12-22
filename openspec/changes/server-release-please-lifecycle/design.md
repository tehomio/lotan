# Design: Server-Side Release Please PR Lifecycle (`server-release-please-lifecycle`)

## Architecture Overview

### Route Comparison

| Route | Shape | Verdict | Trade-off |
| --- | --- | --- | --- |
| **A (Recommended)** | Dedicated `hubsupervisor.ReleasePRManager` periodic loop in `hubsupervisor.Host`, backed by relational `hub_release_prs` (migration v5), emitting `release-pr-merge` cards in `hub_approvals` executed by `hubserver.decideReleasePRMergeApproval`. | **Selected** | Clean ownership boundary: covers both epic-driven and standalone Release Please PRs, supports indexed `GET /api/v1/release-prs` queries and atomic per-repo 1-at-a-time merge serialization, and mirrors `BranchSyncer` + `decideRenovateMergeApproval`. |
| **B (Rejected)** | Extend `supervisorflows.CloseoutFlow` to scan all Release Please PRs. | Rejected | `CloseoutFlow` is scoped to `hub_drains` epics. Standalone merges to `main` (hotfixes, Renovate, manual PRs) have no drain row, so Release Please PRs would remain stranded. Preferable only if every commit to `main` were guaranteed to originate from a drained epic. |
| **C (Rejected)** | Store Release Please PR state as JSON blobs in `hub_flow_state`. | Rejected | Cannot query/filter by `(repo, state)` cleanly for `GET /api/v1/release-prs`, lacks relational foreign-key cascade on `hub_repos`, and makes per-repo serialization checks brittle. |

### Import-Graph Discipline

`internal/hubserver` does not import `internal/hubsupervisor` or `internal/hubforge` (enforced by existing package boundaries). To keep this invariant intact:
- Shared approval card constants and payload parser (`ReleasePRMergeApprovalKind = "release-pr-merge"`, `ReleasePRApprovalID(...)`, `ReleasePRApprovalDetails`, `ParseReleasePRApprovalDetails`) live in `internal/supervisorflows/release_pr_approval.go` (mirroring `RenovateMergeApprovalKind` in `internal/supervisorflows/renovate.go`).
- `hubserver.Options` accepts an optional `ReleaseAllowNoChecks func(repo hubstore.Repo) bool` wired by `internal/hubcmd/hubcmd.go` from trusted `SupervisorConfig`, so `decideReleasePRMergeApproval` evaluates `allow_no_checks` without importing `hubcmd` or `hubsupervisor`.

## Database Schema (hubstore Migration v5)

Append migration `version: 5` to `internal/hubstore/migrations.go` (shared DDL valid on both SQLite and Postgres; no dialect-specific statements required):

```sql
CREATE TABLE hub_release_prs (
  hub_repo_id        TEXT NOT NULL REFERENCES hub_repos(hub_repo_id) ON DELETE CASCADE,
  pr_number          INTEGER NOT NULL,
  head_ref           TEXT NOT NULL,
  base_ref           TEXT NOT NULL DEFAULT 'main',
  component          TEXT NOT NULL DEFAULT '',
  version            TEXT NOT NULL DEFAULT '',
  bump_kind          TEXT NOT NULL DEFAULT 'major' CHECK (bump_kind IN ('patch','minor','major')),
  title              TEXT NOT NULL DEFAULT '',
  url                TEXT NOT NULL DEFAULT '',
  head_sha           TEXT NOT NULL DEFAULT '',
  base_sha           TEXT NOT NULL DEFAULT '',
  state              TEXT NOT NULL CHECK (state IN (
                       'discovered','syncing','nudged','awaiting_ci',
                       'awaiting_approval','merging','verifying_release',
                       'released','failed','held'
                     )),
  ci_state           TEXT NOT NULL DEFAULT '',
  mergeable          TEXT NOT NULL DEFAULT '',
  merge_state_status TEXT NOT NULL DEFAULT '',
  first_seen_at      TEXT NOT NULL,
  nudge_sha          TEXT NOT NULL DEFAULT '',
  nudged_at          TEXT,
  sync_pair          TEXT NOT NULL DEFAULT '',
  sync_attempts      INTEGER NOT NULL DEFAULT 0,
  last_sync_at       TEXT,
  approval_id        TEXT NOT NULL DEFAULT '',
  merge_sha          TEXT NOT NULL DEFAULT '',
  merged_at          TEXT,
  release_run_id     TEXT NOT NULL DEFAULT '',
  release_run_url    TEXT NOT NULL DEFAULT '',
  release_tag        TEXT NOT NULL DEFAULT '',
  last_error         TEXT NOT NULL DEFAULT '',
  updated_at         TEXT NOT NULL,
  PRIMARY KEY (hub_repo_id, pr_number)
);
CREATE INDEX idx_hub_release_prs_state ON hub_release_prs (state, updated_at);
```

Store methods added to `hubstore.SupervisorStateStore` (`internal/hubstore/supervisor_state.go`):
- `GetReleasePR(ctx, hubRepoID string, prNumber int) (ReleasePR, error)` (`ErrNotFound` when absent)
- `ListReleasePRs(ctx, f ReleasePRFilter) ([]ReleasePR, error)` — filterable by `HubRepoID` and `States []string`, ordered by `hub_repo_id, pr_number`
- `UpsertReleasePR(ctx, pr ReleasePR) error`
- `DeleteReleasePR(ctx, hubRepoID string, prNumber int) error`

## Trusted Per-Repo Policy (`--supervisor-config`)

Parsed strictly (unknown keys rejected, exit code `2` on invalid values) in `internal/hubcmd/supervisor_config.go`. Never read from repository checkouts.

```toml
[release_prs]
poll_interval = "2m"    # default 2m, positive, at most 1h
nudge_after = "60s"     # default 60s, positive, at most 30m
sync_cooldown = "2m"    # default 2m, positive, at most 30m

[repos."owner/repo".release]
mode = "release-please"          # "" | "none" | "release-please" | "workflow"
workflow_name = "release-please" # default "release-please"
release_pr_merge = "human"       # default "human" (fail-closed) | "auto"
allow_no_checks = false          # default false (fail-closed)
merge_method = "squash"          # default "squash" | "merge" | "rebase"
timeout_minutes = 45             # default 45, bounds 1..240

[repos."owner/repo".release.components]
allow = []                       # empty = all components allowed
deny = []                        # takes precedence over allow
release_pr_merge = {}            # optional map[component]("auto"|"human")
```

Policy resolution for a Release Please PR with `component`:
1. Repo must have `mode == "release-please"`.
2. Component filtering: if `component` is in `deny`, skip (leave unmanaged). If `allow` is non-empty and `component` is not in `allow`, skip.
3. Effective merge mode: `components.release_pr_merge[component]` if present, else `release.release_pr_merge` (default `"human"`).
4. Major override: if `releasetrain.ClassifyPR(...) == ClassReleaseMajor`, effective merge mode is unconditionally `"human"`.

## State Machine & 1-at-a-Time Serialization

### PR Matching & Legacy Exclusion

A PR is managed by `ReleasePRManager` if and only if:
- `pr.BaseRef == repo.DefaultBranch` (default `"main"`), AND
- `strings.HasPrefix(pr.HeadRef, "release-please--")` OR `pr.Labels` contains `"autorelease: pending"` (case-insensitive).
- Legacy `release-bump/*` PRs (without `autorelease: pending`) are never matched.
- Component extraction (`releasetrain.ReleasePleaseComponent(headRef)`): parses suffix after `--components--` from `release-please--branches--<base>--components--<component>` (empty string for single-package PRs).

### Lifecycle States

```mermaid
stateDiagram-v2
    [*] --> discovered
    discovered --> syncing: BEHIND
    syncing --> awaiting_ci: UpdateBranch ok
    discovered --> nudged: CI=unknown & >= nudge_after & !allow_no_checks
    nudged --> awaiting_ci: Close+Reopen ok
    discovered --> awaiting_ci: CI=pending
    discovered --> held: release_hold=true
    awaiting_ci --> held: release_hold=true
    awaiting_ci --> awaiting_approval: ready & (human || major)
    awaiting_ci --> merging: ready & auto & patch/minor & repo slot free
    awaiting_approval --> merging: POST /approvals/{id}/decide (approve)
    merging --> verifying_release: MergePR succeeded
    verifying_release --> released: release workflow conclusion=success
    verifying_release --> failed: workflow failed or timeout_minutes exceeded
    syncing --> failed: ErrUpdateBranchConflict
    awaiting_ci --> failed: CI=failure
```

### 1-at-a-Time Merge Serialization per Repo

In multi-component monorepos (e.g., `tehomio/zaphon` with 5 open Release Please PRs), merging multiple PRs simultaneously causes tag/workflow races and immediate `BEHIND` conflicts.
- **Invariant**: At most one `hub_release_prs` row per `hub_repo_id` may be in `merging` or `verifying_release` at a time.
- **Auto-merge ordering**: `ReleasePRManager` sorts eligible open PRs deterministically by `(first_seen_at ASC, pr_number ASC)`. If any row for `hub_repo_id` is in `merging` or `verifying_release`, no other PR in that repo transitions to `merging` until the in-flight PR reaches `released` or `failed`.
- **Approval-triggered merge**: `decideReleasePRMergeApproval` checks `ListReleasePRs(ctx, {HubRepoID, States: ["merging", "verifying_release"]})` before resolving the card; if another PR (`pr_number != details.PRNumber`) is in flight, it refuses with HTTP `409 release-in-flight` and leaves the card `pending` and retryable.

### CI Nudge, `UpdateBranch` Idempotency & Branch Safety

- **Durable 1x close/reopen nudge per `head_sha`**: When `ci_state == CiUnknown`, `allow_no_checks == false`, `now.Sub(first_seen_at) >= nudge_after`, and `row.NudgeSHA != pr.HeadSHA`:
  1. Persist `nudge_sha = pr.HeadSHA`, `nudged_at = now`, `state = "nudged"` in `hub_release_prs` **before** calling the forge.
  2. Call `ClosePR(ctx, repo, pr.Number, "Closing and reopening once to trigger CI (GITHUB_TOKEN pushes start no workflows).")` followed by `ReopenPR(ctx, repo, pr.Number)`.
  3. Record `release_pr.nudge` in `hub_action_audit`.
  Because `nudge_sha` is persisted before the forge call, server restarts or a failed reopen never duplicate nudges for the same `head_sha`. When a new commit updates `head_sha`, `first_seen_at` resets to `now`, enabling one nudge for the new SHA if needed.
- **`UpdateBranch` bounded per `(head, base)`**: When `pr.MergeStateStatus == "BEHIND"`:
  1. Compute `pair = pr.HeadSHA + ":" + baseSHA`.
  2. If `row.SyncPair == pair` and (`row.State == "failed"` or `now.Sub(row.LastSyncAt) < sync_cooldown` or `row.SyncAttempts >= 1`), skip until either SHA moves.
  3. Cap `UpdateBranch` calls to 3 per repo per tick.
  4. Call `UpdateBranch(ctx, repo, pr.Number, pr.HeadSHA)`. On `ErrUpdateBranchConflict`, set `state = "failed"`, `last_error`, emit one `release-pr-conflict` wake per `(head, base)`. On `ErrUpdateBranchHeadMismatch`, wait for next tick. Audit `release_pr.sync`.
- **No stale-branch deletion or force-push**: `hubforge.MergePR` never deletes head branches (`internal/hubforge/client.go:1126`), and `ReleasePRManager` never force-pushes or deletes branches. Release Please manages its own branches on merge.

### `allow_no_checks` Readiness Policy

Add `releasetrain.CheckMergeReadinessWithOptions(draft bool, checksState, mergeable, mergeStateStatus string, allowNoChecks bool) (ready bool, code, reason string)`:
- Existing `CheckMergeReadiness(...)` delegates with `allowNoChecks = false` (100% backward compatible).
- When `allowNoChecks == true` and `checks` is `""` or `"UNKNOWN"`, check state does not block readiness.
- `FAILURE` (`ci-failing`), `PENDING` (`ci-pending`), `draft` (`pr-draft`), `CONFLICTING`/`DIRTY` (`pr-conflicting`), `BEHIND` (`pr-behind`), `merge != "MERGEABLE"` (`pr-mergeability-unknown`), and `BLOCKED` (`pr-blocked`) **always** fail closed even when `allowNoChecks == true`.

### Post-Merge Release Workflow Verification

Once a PR transitions to `merging` and `MergePR` succeeds:
1. Record `state = "verifying_release"`, `merged_at = now`, and `merge_sha` (initially `""` because `PullRequests.MergePR` returns only `error`).
2. Each tick, for rows in `verifying_release`:
   - If `row.MergeSHA == ""`, resolve `merge_sha` via `GetPR(ctx, repo, row.PRNumber)` and persist it before querying workflow runs.
   - Query `WorkflowRunsForSHA(ctx, repo, row.MergeSHA)` and find the newest run matching `policy.WorkflowName`.
   - If `Status == "completed"` and `Conclusion == "success"`: set `state = "released"`, record `release_run_id`, `release_run_url`, and optional `release_tag`, audit `release_pr.released`, publish `ChangeReleasePRs`.
   - If `Status == "completed"` and `Conclusion != "success"`: set `state = "failed"`, record `last_error`, emit `release-pr-failed` wake, audit `release_pr.failed`, publish `ChangeReleasePRs`.
   - If `now.Sub(row.MergedAt) >= timeout_minutes`: set `state = "failed"` (timed out), emit `release-pr-failed` wake, publish `ChangeReleasePRs`.
3. If an open tracked PR disappears from open PRs without `ReleasePRManager` merging it (e.g., merged manually on GitHub or closed):
   - Call `GetPR(ctx, repo, prNumber)` once: if merged, transition to `verifying_release` with its `MergeSHA` and withdraw any pending `release-pr-merge` approval card; if closed unmerged, withdraw any pending approval card and delete/prune the row.

## GitHub API / ETag & Rate-Limit Budget Hygiene

1. **List-first filtering**: `ReleasePRManager` calls `ListOpenPRSummaries(ctx, repo)` (ETag-cached `GET /pulls?state=open`, zero cost on HTTP `304 Not Modified`) and filters locally for `IsReleasePleasePR` before hydrating **only** the matching Release Please PRs via `HydratePRs` (`GET /pulls/{n}`, `/actions/runs`, `/status`). Repos with zero open Release Please PRs spend at most 1 conditional GET per poll interval.
2. **Scoped repos only**: `ReleasePRManager` skips any hub repo without `release.mode == "release-please"` in `--supervisor-config`.
3. **Shared rate-limit backoff**: Respects `*supervisorforge.RateLimitError` identically to `BranchSyncer`, pausing the manager until `RetryAfter` and ending the tick cleanly without hammering `403`/`429`.

## Approval Card & `POST /api/v1/approvals/{approvalId}/decide` Contract

- **Card kind**: `release-pr-merge` (`supervisorflows.ReleasePRMergeApprovalKind`).
- **Deterministic ID**: `ReleasePRApprovalID(repo, prNumber, headSHA)` = `"release-pr-" + sha256(lower(repo) + "|" + prNumber + "|" + lower(headSHA))[:16]`. `PutApproval` treats `ErrApprovalExists` as a no-op so rejected/approved cards are never reopened for the same `head_sha`.
- **Card `DetailsJSON`**:
  ```json
  {
    "repo": "tehomio/lotan",
    "pr_number": 507,
    "head_sha": "abc123...",
    "merge_method": "squash",
    "component": "",
    "version": "0.14.8",
    "bump_kind": "patch",
    "url": "https://github.com/tehomio/lotan/pull/507",
    "gate": "human-policy"
  }
  ```
  (`gate` is `"major-release"` for `ClassReleaseMajor`, `"human-policy"` otherwise).
- **Execution in `handleApprovalDecide`** (`decideReleasePRMergeApproval`, human `RoleAdmin` only):
  1. All pre-checks execute **before** `ResolveApproval` (any refusal returns `409`/`503`/`404` and leaves the card `pending` and retryable):
     - Card is `pending`; `PullRequests != nil`; payload parses and matches `(HubRepoID, TargetRef == "#<n>")`; repo exists.
     - No other `hub_release_prs` row for `HubRepoID` is in `merging` or `verifying_release` (`409 release-in-flight`).
     - `rt.ReleaseHold == false` (`409 release-train-blocked`).
     - Live PR is still open (`404 pr-not-found`) and `pr.HeadSHA == details.HeadSHA` (`409 head-moved`).
     - `CheckMergeReadinessWithOptions(pr.Draft, pr.ChecksState, pr.Mergeable, pr.MergeStateStatus, allowNoChecks)` passes (`409 <readiness-code>`).
     - `hubcloseout.CheckMerge` passes with `HumanOverride: true` (permits `ClassReleaseMajor` while still honoring `ReleaseHold`).
  2. Call `st.ResolveApproval(...)`, audit `approval.decide` (`ok`), publish `ChangeApprovals`.
  3. Update `hub_release_prs` row to `state = "merging"` (if tracked), then execute `PullRequests.MergePR(ctx, repo, req)`.
  4. On merge success: update `hub_release_prs` to `state = "verifying_release"`, `merged_at = now`, publish `ChangeReleaseTrain` and `ChangeReleasePRs`, audit `pr.merge` (`ok`), notify `approvalDecided`, return `200` with `approvalView`.
  5. On merge failure: revert `hub_release_prs` to `failed` with `last_error`, audit `pr.merge` (`failed`), publish `ChangeReleasePRs`, return `502 forge-error` (or `409` on gate refusal).
  6. Rejecting a `release-pr-merge` card resolves it to `rejected` without merging; `ReleasePRManager` leaves the PR unmerged for that `head_sha`.

## API, SSE & Hub UI Contracts

### `GET /api/v1/release-prs`

- **Auth**: `RoleAdmin` or `RoleSupervisor` (same tier as `/api/v1/approvals`). `internal/hubserver/auth.go` allowlists `"release-prs"` in `supervisorRoute`, and `supervisorAdmitted` admits `GET /api/v1/release-prs` when `?repo=` is authorized or omitted (relying on handler-level `p.AllowsRepo` filtering so scoped supervisor tokens only see permitted repos).
- **Query params**:
  - `repo` (optional; filters by `hub_repo_id`)
  - `state` (optional; comma-separated or single state from the `hub_release_prs.state` enum; `400 bad-request` on unknown state)
- **Response (`200 OK`)**:
  ```json
  {
    "releasePrs": [
      {
        "hubRepoId": "tehomio/zaphon",
        "prNumber": 360,
        "headRef": "release-please--branches--main--components--mods/tehomio-link",
        "baseRef": "main",
        "component": "mods/tehomio-link",
        "version": "1.0.1",
        "bumpKind": "patch",
        "title": "chore(main): release mods/tehomio-link 1.0.1",
        "url": "https://github.com/tehomio/zaphon/pull/360",
        "headSha": "...",
        "baseSha": "...",
        "state": "verifying_release",
        "ciState": "unknown",
        "mergeable": "MERGEABLE",
        "mergeStateStatus": "UNSTABLE",
        "approvalId": "",
        "mergeSha": "...",
        "mergedAt": "...",
        "releaseRunUrl": "...",
        "releaseTag": "",
        "lastError": "",
        "firstSeenAt": "...",
        "updatedAt": "..."
      }
    ]
  }
  ```

### SSE Event: `ChangeReleasePRs`

- Add `ChangeReleasePRs ChangeKind = "release-prs"` in `internal/hubserver/registry.go`.
- Emit `event: release-prs\ndata: {"hubRepoId":"..."}\n\n` in `internal/hubserver/api.go`.
- Add `"release-prs"` to `STREAM_EVENTS` and `releasePRsVersion` to `HubState` in `internal/hubui/web/src/hub.ts`.

### Hub UI Surfaces

1. **`RepoPage.tsx` (`ReleasePRsPanel`)**: Rendered below `ReleaseTrainPanel` whenever `hubRepoId` is present and `GET /api/v1/release-prs?repo=<hubRepoId>` returns one or more rows (refreshed on `releasePRsVersion` and `reconnectVersion`). Displays each PR's safe GitHub link, component, version, bump-kind pill (`patch`/`minor`/`major`), lifecycle state badge, CI/mergeability summary, release workflow run link, and error callout.
2. **`Supervisors.tsx` (`ActiveReleasePRs` + enriched `ServerApprovalCard`)**:
   - Fleet-wide `ActiveReleasePRs` panel placed alongside `ServerApprovals`, fetching active Release PRs (`state != released`, or all recent non-terminal + `failed`), refreshed on `releasePRsVersion` and `reconnectVersion`.
   - `ServerApprovalCard` narrows `approval.details` (already parsed JSON `unknown` on `ServerApproval`) for `kind === "release-pr-merge"` to show component, version, bump kind badge, PR link, and head SHA alongside the existing Approve/Reject buttons.

## `hubcloseout` & `closeout.Gate` Multi-Component Epic Matching

1. **Trusted `ReleaseResolver` in `hubcmd.go`**: `closeoutRunner` receives `SupervisorConfig` and checks `c.repoReleasePolicy(repo)` first. When `[repos."<id>".release]` is configured, it converts it to `lifecycleconfig.Release` (`Value: mode`, `WorkflowName`, `Workflows: []string{policy.WorkflowName}` when `mode == "workflow"` and `WorkflowName != ""`, `ReleasePRMerge`, `TimeoutMinutes`) without touching disk or repo files; otherwise it falls back to existing user-global `lifecycleconfig.ResolveReleaseLayered`.
2. **Monorepo component matching in `closeout.Gate.releasePleasePRs`**:
   - Compute the epic's changed file paths from `git diff-tree --no-commit-id --name-only -r -m --first-parent <mergeSHA>` (falling back cleanly to unfiltered matching if git cannot read the commit).
   - If `release-please-config.json` exists at `<mergeSHA>` (`git show <mergeSHA>:release-please-config.json`), parse its `packages` map (`<dir> -> {component}`) to resolve each logical component name (e.g., `asherah/zaphon` -> `rust/crates/zaphon`, `mods/ae2otel` -> `java/ae2-otel-mod`) to its repository directory; fall back to using `<component>` directly as a directory prefix when absent. (Note: this reads only structural path layout in `closeout.Gate`, never trust/policy settings.)
   - Inspect candidate Release Please PRs (`isReleasePleasePR(pr, c.DefaultBranch)`):
     - If a PR's head ref encodes a component (`releasetrain.ReleasePleaseComponent(pr.HeadRefName) != ""`), it matches the epic only when at least one changed path equals the resolved package directory or starts with `<dir>/` (or when `<dir>` is `"."`).
     - Single-package PRs (`component == ""`) always match.
   - If the epic touched multiple components, `releasePlease` checks that every touched component with an active/merged RP PR is covered (returning the first still-open matching PR to wait on until all are merged, then verifying the release run on the covering merge commit).

## Blast Radius & Rollback

- **Schema (v5)**: Purely additive (`CREATE TABLE hub_release_prs` + index). Zero edits to v1–v4 tables. Forward-compatible with running workers and thin supervisors.
- **Behavior**: Opt-in per repository via `[repos."<id>".release] mode = "release-please"`. Unconfigured repositories experience zero behavior change and zero additional GitHub API calls.
- **Rollback**:
  1. Remove or set `release_pr_merge = "human"` (or `mode = "none"`) in `--supervisor-config` to halt unattended Release Please merges immediately without reverting the binary.
  2. Binary rollback to v4-era `lotan-server` is safe: `hub_release_prs` is an unused table ignored by older binaries, and `schema_migrations` skips applied versions.
  3. Only irreversible side effect is an already-merged PR on GitHub, which is guarded by `release_hold`, `releasetrain.AllowsMerge`, `allow_no_checks = false` default, and `release_pr_merge = "human"` default.

## Load-Bearing Assumptions

1. Release Please PRs in target repos always use either `release-please--*` head branches or the `autorelease: pending` label (verified live on both `tehomio/lotan` and `tehomio/zaphon`).
2. `hubforge.Client` installation tokens have `pull_requests: write` and `actions: read` permissions on configured repos (already required for `MergePR`, `UpdateBranch`, `ClosePR`, `ReopenPR`, and `WorkflowRunsForSHA`).
3. Single active `lotan-server` writer per store (existing `hubstore` V1 invariant).

## Testing Strategy

Per `docs/testing.md`:
- **Unit tests (`mise run go:test`)**:
  - `internal/hubstore/store_test.go`: migration v4->v5 upgrade, `hub_release_prs` CRUD/filtering/cascade delete on SQLite (and Postgres via Tier-2 `IT-LIVE-04`).
  - `internal/releasetrain/gate_test.go`: `CheckMergeReadinessWithOptions` (`allowNoChecks` true/false across `UNKNOWN`, `PENDING`, `FAILURE`, `BEHIND`, `CONFLICTING`, `BLOCKED`) and `ReleasePleaseComponent`.
  - `internal/hubforge/client_test.go`: `GetPR`, `HydratePRs`, `WorkflowRunsForSHA`.
  - `internal/closeout/gate_test.go`: multi-component monorepo PR matching by changed paths vs single-package repos.
  - `internal/hubsupervisor/release_prs_test.go`: full state machine (discovery, legacy `release-bump/*` exclusion, `BEHIND` sync + conflict backoff, 1x durable close/reopen nudge surviving restart, `allow_no_checks`, 1-at-a-time repo serialization, auto-merge vs `release-pr-merge` card creation/withdrawal, `release_hold`, post-merge workflow verification & timeout, rate-limit backoff).
  - `internal/hubserver/supervisor_actions_test.go`: `GET /api/v1/release-prs` filtering & auth scoping, `ChangeReleasePRs` SSE, `decideReleasePRMergeApproval` pre-checks (retryable `409` on `head-moved`, `ci-pending`, `release-in-flight`, `release_hold`, then `200` merge + audit + SSE).
  - `internal/hubcmd/supervisor_config_test.go`: `[repos."<id>".release]` and `[release_prs]` parsing, defaults, and fail-closed validation.
- **Hub UI tests**: `mise run hubui:build`, `mise run hubui:test` (Vitest), and `mise run hubui:verify` (Playwright + axe-core WCAG 2.2 AA, zero console errors).

## IT Impact

- **add** `IT-HUB-12` in `internal/itest/seam_hub_test.go` (`Boundary: "hub"`, bound to the new `SpecRefs` in `openspec/specs/lotan/supervisor-server-actions/spec.md`): compiles and runs real `lotan-server` with `[forge]`, `[release_prs]`, and `[repos."owner/repo".release]` over a loopback fake GitHub server + SQLite `hubstore` + poisoned `gh` shim, verifying:
  1. Legacy `release-bump/*` PR is ignored while `release-please--*` PRs are tracked in `GET /api/v1/release-prs`.
  2. `BEHIND` Release Please PR triggers `UpdateBranch`; `CIState == CiUnknown` triggers at most 1 close/reopen nudge persisted across a server restart.
  3. Two ready component PRs serialize 1-at-a-time (second waits until first's post-merge release workflow succeeds and transitions to `released`).
  4. Major (`1.0.0`) or `release_pr_merge = "human"` PR creates a `release-pr-merge` approval card; `POST /api/v1/approvals/{id}/decide` fails closed (`409`, card stays `pending`) on `head-moved` / `release_hold`, then merges (`200`) when clean and audits `approval.decide` + `pr.merge`.
- **update** `internal/itaudit/manifests.go`: register `GET /api/v1/release-prs` (`Auth: AuthAdmin`, bound to `it:IT-HUB-12`).
