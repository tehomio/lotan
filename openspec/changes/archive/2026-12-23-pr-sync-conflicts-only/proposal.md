# Proposal: Sync PR Branches Only on Merge Conflicts (`pr-sync-conflicts-only`)

## Problem

Lotan currently treats GitHub's `BEHIND` branch status (and any non-ancestor `HEAD` in server PR closeout) as a merge blocker and proactively updates branches across seven separate layers:

1. **`releasetrain.CheckMergeReadiness*`** (`internal/releasetrain/gate.go:314-315`) rejects `MergeStateStatus == "BEHIND"` with `pr-behind`, disabling Hub UI `Merge`, refusing admin `override` merges, refusing `renovate-merge` / `release-pr-merge` approval merges, and blocking `ReleasePRManager` auto-merges.
2. **`BranchSyncer`** (`internal/hubsupervisor/branch_sync.go:234-243, 336-383`) calls `PUT /pulls/{n}/update-branch` on every `BEHIND` held PR every 5 minutes.
3. **`ReleasePRManager`** (`internal/hubsupervisor/release_prs.go:777-783, 833-876`) calls `PUT /pulls/{n}/update-branch` on every `BEHIND` Release Please PR.
4. **`PRCloseoutWorker`** (`internal/hubcloseout/pr_closeout.go:228-241`) unconditionally merges `origin/<default>` whenever `!isAncestor(wt, base)` — even on a `CLEAN`, conflict-free PR.
5. **`CloseoutFlow`** (`internal/supervisorflows/closeout.go:572, 594, 742`) runs `git merge` + `git push` on `BEHIND` PRs and refuses to merge unless `MergeStateStatus == "CLEAN"`.
6. **`RenovateFlow`** (`internal/supervisorflows/renovate.go:409, 417`) ticks the Renovate rebase checkbox on `BEHIND` PRs and refuses to merge unless `MergeStateStatus == "CLEAN"`.
7. **Build formulas & agent prompts** (`.beads/formulas/lotan-build*.formula.toml`, `.lotan/workflows/lotan-build.md`, `.lotan/personas/release-mechanic.md`) instruct `merged-pr` to merge-sync `BEHIND` PRs instead of squash-merging directly.

Because repositories squash-merge into `main` (keeping `main` linear) and a `MERGEABLE` + `BEHIND` PR with green CI is safe to merge without conflicts, proactive branch updates generate unnecessary merge commits, re-trigger full CI suites, invalidate head-pinned approvals, and waste API quota. Branches should only be brought up to date when there are actual merge conflicts (`CONFLICTING` / `DIRTY`).

## Scope

### In scope
- **Merge readiness gate (`internal/releasetrain`):** Remove the `BEHIND` refusal (`pr-behind`) from `CheckMergeReadiness` / `CheckMergeReadinessWithOptions`, treating `MERGEABLE` + `BEHIND` with passing CI (and not draft/conflicting/blocked) as merge-ready across all five server/manager call sites.
- **Conflict-only server watchers (`internal/hubsupervisor`):**
  - Repurpose `BranchSyncer` (`[release_train] sync_held_prs`) into a conflict-only watcher: never call `UpdateBranch` on `BEHIND`; persist `conflict` in `hub_pr_sync_state`, emit one `branch-sync-conflict` wake per `(headSha, baseSha)` pair on `CONFLICTING`/`DIRTY`, and clear resolved conflicts when `Mergeable == "MERGEABLE"` (including `CLEAN` and `BEHIND`).
  - Remove the `BEHIND` branch-update step (`behind()`) from `ReleasePRManager`: never call `UpdateBranch` on `BEHIND` Release Please PRs; let `BEHIND` PRs proceed directly through CI nudge and merge readiness to approval card or sequential auto-merge, while keeping `CONFLICTING`/`DIRTY` → `failed` + `release-pr-conflict` wake.
- **Conflict-only PR closeout (`internal/hubcloseout`):** `PRCloseoutWorker` skips merging `origin/<default>` unless GitHub reports `pr.Mergeable == "CONFLICTING"` or `pr.MergeStateStatus == "DIRTY"` (and `!isAncestor`). Clean behind PRs only archive active OpenSpec changes (if any) and push if a commit was created.
- **Conflict-only supervisor flows (`internal/supervisorflows`):**
  - `CloseoutFlow` syncs via `git merge` only on `CONFLICTING` or `DIRTY` (not `BEHIND`), and allows `MERGEABLE` + (`CLEAN` or `BEHIND`) at both epic (`drivePR`) and Release Please (`mergeReleasePR`) merge gates.
  - `RenovateFlow` ticks the rebase checkbox only on `CONFLICTING` or `DIRTY` (not `BEHIND`), escalates `DIRTY` as well as `CONFLICTING` when no checkbox exists, and treats `MERGEABLE` + (`CLEAN` or `BEHIND`) + passing/empty checks as green.
- **Build formulas & agent assets (`.beads/formulas/`, `.lotan/`):** Update `merged-pr` in `lotan-build.formula.toml` and `lotan-build-direct.formula.toml`, `.lotan/workflows/lotan-build.md`, and `.lotan/personas/release-mechanic.md` so `MERGEABLE` PRs (including `BEHIND`) squash-merge directly and only `CONFLICTING`/`DIRTY` PRs merge-sync.
- **Hub UI (`internal/hubui/web/`):** Enable `Merge` on `BEHIND` PRs (via server `readyToMerge`), downgrade the `"Behind <base>"` badge tone from `warn` to `neutral` in `Dependencies.tsx` and `RepoPage.tsx`, and keep the manual `"Update branch"` button intact.
- **Integration tests, spec waivers, and docs (`internal/itest/seam_hub_test.go`, `.agents/spec-waivers.toml`, `docs/scheduler-web.md`).**

### Out of scope
- Removing the manual `POST /api/v1/repos/{repoId}/prs/{number}/update-branch` endpoint, `lotan supervisor pr update-branch` CLI subcommand, or Hub UI `"Update branch"` button (retained as an explicit operator escape hatch).
- Reactive HTTP `405` out-of-date merge retry logic in `hubforge` (repos that enable GitHub's strict "Require branches to be up to date before merging" rule surface GitHub's `405` normally; operators can disable strict branch protection or invoke manual `Update branch`).
- Changing conflict escalation mechanisms per PR class (Renovate still ticks the rebase checkbox; `BranchSyncer`, `ReleasePRManager`, `CloseoutFlow`, and `PRCloseoutWorker` still emit their existing conflict wakes; Build agents still resolve conflicts in their run worktree).
- Dropping config keys `[release_train] sync_held_prs` or `[release_prs] sync_cooldown`, or removing `hubstore.ReleasePRSyncing` from accepted stored/filterable states (retained for backwards compatibility with existing configs and DB rows).

## Settled decisions

1. **BEHIND is merge-ready; never proactively sync BEHIND:** Lotan treats `MergeStateStatus == "BEHIND"` as merge-ready (when `Mergeable == "MERGEABLE"` and CI passes) and never proactively triggers branch updates solely because a PR is behind its base. If a repository enables GitHub's strict "Require branches to be up to date before merging" rule, GitHub's HTTP `405` merge refusal surfaces normally; operators can still use the manual `Update branch` endpoint/CLI/UI button as an escape hatch.
2. **BranchSyncer becomes a conflict-only watcher:** `BranchSyncer` (`[release_train] sync_held_prs`, kept for config backwards compatibility) stops calling `UpdateBranch` on `BEHIND` PRs. It continues polling held/human-gated PRs to detect `CONFLICTING`/`DIRTY`, persist `status = "conflict"` in `hub_pr_sync_state`, clear resolved conflicts (including when a PR becomes `MERGEABLE` and `CLEAN` or `BEHIND`), and emit one `branch-sync-conflict` wake per `(headSha, baseSha)` pair.
3. **PRCloseoutWorker trusts GitHub conflict status:** `PRCloseoutWorker` (`POST /api/v1/repos/{repoId}/prs/{number}/closeout`) skips merging `origin/<default>` unless GitHub reports `pr.Mergeable == "CONFLICTING"` or `pr.MergeStateStatus == "DIRTY"` (and `!isAncestor`). Clean behind PRs only archive active OpenSpec changes (if any) and push if a commit was created. When `CONFLICTING` or `DIRTY`, it runs `wt.Merge(ctx, base)` to surface conflicting files via `merge-conflict` wake (or pushes if GitHub's status was stale and the merge succeeded cleanly).
4. **Full cross-surface consistency (including Hub UI and Build formulas):** Adopt the conflict-only rule across `internal/releasetrain.CheckMergeReadiness*`, `BranchSyncer`, `ReleasePRManager`, `PRCloseoutWorker`, `CloseoutFlow`, `RenovateFlow`, Build formulas / `.lotan/workflows/lotan-build.md` / `.lotan/personas/release-mechanic.md`, and Hub UI (`internal/hubui/web/`).
5. **Existing conflict handling per PR class is preserved:** Renovate PRs tick the rebase checkbox on `CONFLICTING`/`DIRTY` (waking `renovate-conflict` if no checkbox); `BranchSyncer`, `ReleasePRManager`, `CloseoutFlow`, and `PRCloseoutWorker` emit their existing conflict wakes; Build agents resolve conflicts in their run worktree via `lotan worktrees sync --strategy merge`.

## Overlap with In-Flight Changes

- **`openspec/changes/supervisor-release-control/specs/lotan/supervisor-server-actions/spec.md:203-208`:** Modifies `Server-side Release Please PR lifecycle manager` and currently carries forward the pre-change text `"It SHALL call UpdateBranch when a matched PR is BEHIND (bounded per (head, base))"`. Whichever change archives second MUST reconcile that requirement block so the conflict-only behavior (`CONFLICTING`/`DIRTY` wakes without `BEHIND` `UpdateBranch`) is preserved alongside `supervisor-release-control`'s `release_hold` soak exception.
- **`openspec/changes/supervisor-identity-and-release-ownership/specs/lotan/supervisor-server-actions/spec.md:33`:** References `update-branch` under release ownership lock; fully compatible because manual `POST /api/v1/repos/{repoId}/prs/{number}/update-branch` is retained.

## Blast-radius & rollback summary

- **Blast radius:** Pure behavioral tightening in Go server/supervisor logic, React UI badges/tests, and Build formulas/prompts. Zero schema migrations, zero proto/wire changes, zero removed config keys or HTTP endpoints.
- **Rollback:** Fully reversible via revert with no state or DB cleanup; existing `hub_pr_sync_state` and `hub_release_prs` tables and config files remain compatible in both directions.

## Affected Public Surfaces

- `lotan/supervisor-server-actions` — `Release-train capability gate and PR classification`, `Server-side async PR closeout worker over detached mirror worktrees`, `Server-side continuous branch sync for held pull requests`, and `Server-side Release Please PR lifecycle manager`.
- `lotan/worker` — `Build merged-pr and epic closeout squash-merge directly when mergeable and use merge-only sync when required`.
- `lotan/web` — `Inverted per-repository release-train controls and actionable held PR list` and `Per-repository Dependencies tab for pending dependency updates`.
