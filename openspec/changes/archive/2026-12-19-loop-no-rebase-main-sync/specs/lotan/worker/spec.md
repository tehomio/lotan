# lotan/worker Specification Delta

## ADDED Requirements

### Requirement: Phase 13 updates worker worktrees via targeted skill sync commits

Phase 13 SHALL NOT rebase worker branches. Instead, when watched paths under `[refresh] paths` (plus `.agents/overlay` and `.agents/lifecycle.toml` when `.lotan` is included) change on `<baseRef>`, Phase 13 SHALL create an append-only sync commit on the worker branch (carrying trailer `Lotan-Sync: targeted-refresh`) updating only those changed watched paths, using an isolated temporary git index so unrelated staged, modified, or untracked files are never swept into the commit. Any watched path modified by non-sync commits on the worker branch since `merge-base(HEAD, <baseRef>)` or dirty in the working tree SHALL be skipped. Pushed branches and dirty worktrees SHALL be eligible for sync commits; detached HEAD, in-progress git operations, and `lotan refresh-hold` SHALL still skip. After a sync commit succeeds, the scheduler SHALL send a pane message listing the updated files and any skipped paths.

#### Scenario: Pushed dirty worker worktree receives targeted sync without sweeping unrelated files
- **WHEN** a worker branch has already been pushed to `origin`, has staged and unstaged edits in `internal/foo.go`, and `origin/main` updates `.lotan/skills/a.md` and deletes `.lotan/skills/old.md`
- **THEN** Phase 13 appends a sync commit touching only `.lotan/skills/a.md` and `.lotan/skills/old.md`, leaves `internal/foo.go` staged/unstaged state untouched, and sends a pane message listing the updated paths

#### Scenario: Worker-modified or dirty watched paths are skipped while other watched paths sync
- **WHEN** `origin/main` updates `.lotan/skills/a.md` and `.lotan/skills/b.md`, and the worker committed an edit to `.lotan/skills/b.md` (or left it dirty in the working tree)
- **THEN** Phase 13 syncs `.lotan/skills/a.md`, skips `.lotan/skills/b.md` without overwriting it, and sends a pane message naming `.lotan/skills/a.md` as updated and `.lotan/skills/b.md` as skipped

#### Scenario: Sequential syncs update the same watched file again
- **WHEN** Phase 13 synced `.lotan/skills/a.md` to version V1 in an earlier sync commit (`Lotan-Sync: targeted-refresh`), and `origin/main` later updates `.lotan/skills/a.md` to V2 without any worker edit
- **THEN** Phase 13 syncs `.lotan/skills/a.md` to V2 rather than skipping it as branch-modified

#### Scenario: `lotan refresh-hold` freezes targeted sync commits
- **WHEN** a run is held via `lotan refresh-hold`
- **THEN** Phase 13 skips the run with `refresh hold` and creates no sync commit until the hold is cleared

### Requirement: Phase 13 keeps local `main` up to date and spawns a bounded `main-sync` pane only on conflicts or blocking dirty files

For the primary checkout (`[refresh] include_repo_root = true`), Phase 13 SHALL ignore untracked runtime noise under `.beads/` and `.pi/`. When another branch is checked out on the primary checkout, Phase 13 SHALL fast-forward `refs/heads/<baseBranch>` ref-only without touching the working tree (when fast-forwardable and not checked out in another linked worktree). When `<baseBranch>` is checked out, Phase 13 SHALL attempt `git merge --ff-only <baseRef>`, then clean 3-way `git merge --no-edit <baseRef>` (aborting via `git merge --abort` on conflict). Only when actual merge conflicts or blocking tracked dirty files prevent deterministic sync SHALL the scheduler spawn at most one short-lived LLM `main-sync` pane (`closeOnExit: false`): auto-closing the pane on success, keeping the pane open on failure or timeout (`[refresh] main_sync_timeout_seconds`, default 10m), backing off per `(HEAD, origin/main)` SHA pair on failure/timeout, and alerting via tick output and `_scheduler` journal.

#### Scenario: Untracked `.beads/` and `.pi/` files do not block primary fast-forward
- **WHEN** the primary checkout is on `main` behind `origin/main` and contains untracked files under `.beads/` and `.pi/`
- **THEN** Phase 13 fast-forwards `main` deterministically without spawning a `main-sync` pane

#### Scenario: Non-main branch checked out on primary fast-forwards `refs/heads/main` ref-only
- **WHEN** the primary checkout has `feature/wip` checked out with dirty files and local `main` is an ancestor of `origin/main`
- **THEN** Phase 13 updates `refs/heads/main` to `origin/main` ref-only without modifying `HEAD`, `feature/wip`, or the working tree

#### Scenario: `main-sync` pane auto-closes on success and stays open with backoff on failure or timeout
- **WHEN** deterministic merge on `main` hits a conflict at `(H, B)`
- **THEN** the scheduler aborts the conflict, spawns one `main-sync` pane (`closeOnExit: false`), and journals `main_sync.started`
- **AND** if a subsequent tick observes `B` is an ancestor of `HEAD` with no merge in progress, the scheduler closes the pane and journals `main_sync.completed`
- **AND** if the pane times out past `main_sync_timeout_seconds` or exits without completing the merge, the pane stays open, `main_sync.failed` is journaled, tick errors alert the operator, and no new `main-sync` pane is spawned while `(HEAD, origin/main)` remains `(H, B)`

### Requirement: Build `merged-pr` and epic closeout squash-merge directly when mergeable and use merge-only sync when required

Build `merged-pr` (`.beads/formulas/lotan-build*.formula.toml`) and epic closeout (`internal/supervisorflows/closeout.go`) SHALL NOT require rebasing onto `origin/main` or force-pushing (`--force-with-lease`). When GitHub reports the PR mergeable and not `BEHIND`, they SHALL squash-merge directly. Only when GitHub reports `CONFLICTING`, `DIRTY`, or `BEHIND` SHALL they sync via `git merge` (never `git rebase`) and push normally.

#### Scenario: Mergeable PR behind `main` without up-to-date branch protection squash-merges directly
- **WHEN** a PR has green CI and GitHub reports `mergeable == "MERGEABLE"` and `mergeStateStatus == "CLEAN"` even though `main` has newer commits
- **THEN** Build `merged-pr` and epic closeout squash-merge directly without syncing or force-pushing

#### Scenario: Conflicting or `BEHIND` PR syncs with `merge` and escalates merge conflicts
- **WHEN** GitHub reports `CONFLICTING`, `DIRTY`, or `BEHIND` on an epic closeout PR
- **THEN** epic closeout runs `git merge --no-edit <base>` (aborting via `git merge --abort` and emitting `merge-conflict` on conflict) and pushes with a normal fast-forward push on clean merge

## MODIFIED Requirements

### Requirement: The settings swap is undone around refresh and at pane end

The scheduler SHALL restore the committed `.pi/settings.json` before refreshing a run worktree whenever `.pi` is included in `[refresh] paths`, and when that restore found the swap applied, re-apply the swap after the refresh whether it succeeded or failed; the worker wrapper SHALL restore `.pi/settings.json` when the agent exits. Under default `[refresh] paths` (which exclude `.pi`), targeted skill sync does not touch `.pi/settings.json`. A missing `.pi/settings.same-family.json` SHALL mean no swap and SHALL never fail a spawn. Interactive sessions and Research runs started outside a scheduler pane SHALL never be swapped. No third-party harness patch and no environment variable SHALL select the reviewer family.

#### Scenario: Refresh survives a settings change on main

- **WHEN** a swapped run worktree is refreshed onto a commit that changes `.pi/settings.json` (when `.pi` is in `[refresh] paths`)
- **THEN** the refresh succeeds and the swap is re-applied afterwards

#### Scenario: No variant yet

- **WHEN** `.pi/settings.same-family.json` does not exist and a Build pane spawns with `cross_family` false
- **THEN** the pane starts with the committed settings and no error

#### Scenario: Default targeted skill sync leaves swapped `.pi/settings.json` untouched

- **WHEN** a swapped run worktree receives a Phase 13 targeted skill sync under default `[refresh] paths`
- **THEN** the sync commit updates only watched paths and `.pi/settings.json` remains intact
