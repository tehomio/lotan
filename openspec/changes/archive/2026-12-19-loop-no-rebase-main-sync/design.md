# Design: No-Rebase Loop & Safe Main Sync

## Architecture Overview

This change eliminates history-rewriting rebases across Lotan's automated loops and replaces them with append-only, conflict-safe git operations:

1. **Worker worktree targeted skill sync (`internal/refresh/sync.go`, `internal/scheduler/refreshphase.go`):** Phase 13 computes the exact watched-path diff between `HEAD` and `<baseRef>`, filters out paths edited by non-sync commits on the worker branch or dirty in the working tree, builds a new commit using an isolated temporary `GIT_INDEX_FILE` + git plumbing (`read-tree` / `update-index` / `write-tree` / `commit-tree` / `update-ref`), and checks out only the synced paths into the worktree. Pushed branches and dirty worktrees are supported; unrelated dirty/staged files are never touched.
2. **Primary checkout refresh & `main-sync` LLM pane (`internal/refresh/primary.go`, `internal/scheduler/mainsync.go`):** Phase 13 ignores untracked `.beads/` and `.pi/` runtime noise, fast-forwards `refs/heads/<baseBranch>` ref-only when another branch is checked out, and on `<baseBranch>` tries `git merge --ff-only <baseRef>` then clean `git merge --no-edit <baseRef>`. Only actual merge conflicts or blocking tracked dirty files spawn a bounded short-lived LLM `main-sync` pane (max 1 active, `closeOnExit: false`, auto-closed by scheduler on success, kept open on failure/timeout, backed off per `(head_sha, base_sha)` pair in `_scheduler` journal).
3. **Repo-scoped `lotan update` asset PRs (`internal/update/publish.go`, `internal/cli/update_cmd.go`, `internal/update/watch.go`):** Reconciles repo-scoped payload updates inside a temporary detached worktree branched from `<baseRef>`, commits onto `lotan/update-assets-<ver>`, pushes, opens/reuses a PR, and enables auto-squash-merge (`gh pr merge --auto --squash`) without ever modifying the primary checkout. Falls back cleanly when offline, `gh` is unavailable, or the repo root is not a git repository.
4. **Merge-only PR sync in Build & epic closeout (`internal/supervisorflows/closeout.go`, `internal/cli/supervisor_closeout_adapter.go`, `.beads/formulas/lotan-build*.formula.toml`, `.lotan/personas/release-mechanic.md`, `.lotan/skills/lotan-supervisor-closeout.md`):** Squash-merge directly when GitHub reports mergeable; sync via `git merge` (never `rebase`, never `--force-with-lease`) only when GitHub reports `CONFLICTING`, `DIRTY`, or `BEHIND`.

## Interfaces & Components

### 1. Configuration, Events & Model Fold

#### a. `[refresh]` configuration (`internal/config/types.go`, `internal/config/load.go`, `internal/config/enterprise.go`, `internal/cli/config_cmd.go`)
Add `MainSyncTimeoutSeconds float64` (`toml:"main_sync_timeout_seconds"`) to `config.Refresh`:
- Default: `600.0` (10 minutes).
- `0` (or negative, per `RequireComparableSeconds`) disables spawning the LLM `main-sync` pane while keeping deterministic ref-only fast-forward, `--ff-only`, and clean 3-way merge active.
- Add `"refresh.main_sync_timeout_seconds"` to `committableKeys` in `internal/config/enterprise.go` and project `main_sync_timeout_seconds` in `configRefreshDocument` (`internal/cli/config_cmd.go`).
- `[refresh] paths` retains its default `[".lotan", ".beads/formulas", "AGENTS.md"]` (automatically expanding `.agents/overlay` and `.agents/lifecycle.toml` when `.lotan` is included), now governing the exact scope of targeted sync commits rather than a rebase trigger.

#### b. Journal events (`internal/events/vocabulary.go`)
Retain `RunRebased` and `RunRebaseConflicted` for historical journal replay. Add:
- `RunSynced = "run.synced"` (run-scoped, scheduler actor): `{base, base_sha, head, updated, skipped?}`.
- `MainSyncStarted = "main_sync.started"` (`_scheduler`, scheduler actor): `{pane_id, head_sha, base_sha, base_ref, reason}`.
- `MainSyncCompleted = "main_sync.completed"` (`_scheduler`, scheduler actor): `{pane_id, head_sha, base_sha, new_head_sha}`.
- `MainSyncFailed = "main_sync.failed"` (`_scheduler`, scheduler actor): `{pane_id, head_sha, base_sha, reason, outcome}` where `outcome` is `"failed"` or `"timeout"`.

#### c. Model fold (`internal/model/runstate.go`, `internal/model/board.go`, `internal/model/fold.go`, `internal/store/store.go`)
Add `MainSyncState` folded from `_scheduler` events and exposed on `Board.MainSync *MainSyncState` (carried through `ForDomain` unnarrowed, matching `Fetches` and `Focuses`):
```go
type MainSyncState struct {
	Active        bool
	PaneID        string
	StartedAt     string // RFC3339 timestamp of MainSyncStarted
	HeadSHA       string
	BaseSHA       string
	BaseRef       string
	Reason        string
	BackedOffHead string // HeadSHA of last failed/timed-out attempt
	BackedOffBase string // BaseSHA of last failed/timed-out attempt
	LastOutcome   string // "completed", "failed", or "timeout"
	LastReason    string
}
```
Fold rules:
- `main_sync.started`: sets `Active = true`, `PaneID`, `StartedAt = record.TS`, `HeadSHA`, `BaseSHA`, `BaseRef`, `Reason`.
- `main_sync.completed`: sets `Active = false`, clears `PaneID`, clears `BackedOffHead`/`BackedOffBase`, sets `LastOutcome = "completed"`.
- `main_sync.failed`: sets `Active = false`, clears `PaneID`, sets `BackedOffHead = head_sha`, `BackedOffBase = base_sha`, `LastOutcome = outcome`, `LastReason = reason`.
- `run.synced`: history-only on `RunState` (like `run.rebased`), does not mutate state.

### 2. Worker Worktree Targeted Skill Sync (`internal/refresh/refresh.go`, `internal/refresh/sync.go`)

#### Outcomes & constants
Add `Synced = "synced"` and `NeedsMainSync = "needs-main-sync"` to `internal/refresh`. Extend `Outcome`:
```go
type Outcome struct {
	Target        Target
	Action        string   // Synced, Current, Skipped, NeedsMainSync, Failed
	Detail        string
	JournalDetail string
	Commits       int
	Head          string
	BaseSHA       string   // resolved SHA of baseRef
	HeadSHA       string   // resolved SHA of HEAD before move
	UpdatedPaths  []string // sorted paths written/deleted by targeted sync
	SkippedPaths  []string // sorted paths skipped (branch-modified or dirty)
}
```
`Targets(cfg, board)` no longer filters out `run.RebaseConflicted` (targeted sync never rebases and has no terminal conflict retirement).

#### Refusals for worker targets
- Keep: detached HEAD, `InProgressMarkers` (`rebase-merge`, `rebase-apply`, `MERGE_HEAD`, `CHERRY_PICK_HEAD`, `REVERT_HEAD`), and `t.Held` (`lotan refresh-hold`).
- Remove: `isPublished` (pushed branches are allowed because sync appends a normal commit) and `isDirty` (dirty worktrees are allowed; only individual dirty watched paths are skipped).

#### Path selection & multi-sync safety
1. Compute `effectivePaths`: `cfg.Refresh.Paths`, plus `.agents/overlay` and `.agents/lifecycle.toml` whenever `.lotan` (or `.lotan/`, `.shachar`, `.shachar/`) is present.
2. Resolve `oldHead := rev-parse HEAD`, `baseSHA := rev-parse <baseRef>`, and `mergeBase := merge-base HEAD <baseRef>`. If any fails, return `Failed`.
3. Compute `baseChanged`: paths from `git diff --name-only --no-renames -z <mergeBase> <baseRef> -- <effectivePaths>`. If empty → `Current`.
4. Compute `headDiffers`: map `path -> status` (`A`, `M`, `D`, `T`) from `git diff --name-status --no-renames -z HEAD <baseRef> -- <effectivePaths>`. Using `--no-renames` decomposes every rename on `<baseRef>` into `D <old>` + `A <new>`, avoiding partial-rename ambiguity when one side was edited.
5. `pending := baseChanged ∩ keys(headDiffers)`. If empty (e.g., an earlier sync commit already applied `<baseRef>`'s versions) → `Current`.
6. Compute `workerChanged` (paths modified by the worker since `mergeBase`, **excluding** prior scheduler sync commits so a second sync of the same file still applies):
   - Run `git rev-list --first-parent <mergeBase>..HEAD -- <effectivePaths>`.
   - For each commit SHA, check its commit message (`git log -1 --format=%B <sha>`); skip commits carrying the trailer `Lotan-Sync: targeted-refresh`.
   - For non-sync commits, collect paths via `git diff-tree --no-commit-id --name-only --no-renames -r -m --first-parent -z <sha> -- <effectivePaths>`.
7. Compute `dirtyPaths`: parse `git status --porcelain -z --untracked-files=all -- <effectivePaths>` (both staged and unstaged entries, plus both sides of renames). Also mark any path colliding as an ancestor/descendant of a dirty path (file/directory conflict).
8. Partition `pending` (sorted):
   - If `p ∈ workerChanged` or `p ∈ dirtyPaths` → add to `SkippedPaths`.
   - Else → add to `UpdatedPaths`.
9. If `len(UpdatedPaths) == 0` → return `Skipped` with `SkippedPaths` and detail listing the skipped paths.

#### Isolated commit & targeted checkout (never sweeping unrelated dirty files)
1. Create a temporary index path (`tmpIndex := filepath.Join(os.TempDir(), ...)` — path must not exist yet so git initializes a clean index; `defer os.Remove(tmpIndex)`). Because `process.Options.Env` replaces the child environment and `internal/process/options_env_guard_test.go` (RULE 1) forbids copying `os.Environ()`, build a minimal explicit `Env` map from `os.Getenv` (`PATH`, `HOME`, `TMPDIR`, plus `GIT_INDEX_FILE: tmpIndex`) for the temporary-index plumbing commands.
2. Seed `tmpIndex` from `HEAD`: `git read-tree HEAD`.
3. For each `p` in `UpdatedPaths`:
   - If `headDiffers[p]` is `D` (deleted on `<baseRef>`): `git update-index --force-remove -- <p>`.
   - Otherwise (`A`, `M`, `T`): read `<mode> <type> <oid>` from `git ls-tree -z <baseRef> -- <p>` and run `git update-index --add --cacheinfo <mode>,<oid>,<p>`.
4. Write tree: `newTree := git write-tree`. If `newTree == rev-parse HEAD^{tree}` → `Current`.
5. Create commit via `git -C <path> [-c user.name=lotan -c user.email=lotan@local] commit-tree <newTree> -p <oldHead> -m <message>` (passing `-c user.name=lotan -c user.email=lotan@local` only when repo/global git config lacks `user.name`/`user.email`; using `-m` rather than `-F -` because `process.Options` has no `Stdin`):
   ```text
   chore(lotan): sync agent files from <baseRef> (<shortBaseSHA>)

   Synced paths:
   - <p1>
   ...

   Lotan-Sync: targeted-refresh
   ```
6. Atomically advance the branch ref with compare-and-swap on `<oldHead>`:
   `git update-ref -m "lotan refresh: sync agent files from <baseRef>" refs/heads/<branch> <newCommit> <oldHead>`.
   If CAS fails (agent committed concurrently), return `Failed` (transient, retried next interval without touching the working tree).
7. Update ONLY `UpdatedPaths` in the real worktree index and working tree (deletions FIRST to avoid file-to-directory replacement collisions):
   - For deleted paths: `git rm --ignore-unmatch -f --quiet -- <deleted...>`.
   - For added/modified/type-changed paths: `git checkout <newCommit> -- <addedOrModified...>` (updates only those index entries and working tree files; unrelated staged/modified/untracked files are untouched).
8. Return `Outcome{Action: Synced, Head: newCommit, BaseSHA: baseSHA, UpdatedPaths: ..., SkippedPaths: ...}`.

Note on `.pi/settings.json` swap: `.pi/settings.json` is not in default `[refresh] paths`, so targeted sync never touches it; if an operator explicitly adds `.pi`, the existing restore/re-apply guard continues to protect it.

#### Pane notification (`internal/scheduler/types.go`, `internal/scheduler/refreshphase.go`)
On `Synced` for a worker run:
1. Journal `events.RunSynced` (`{base, base_sha, head, updated, skipped?}`).
2. Type `SyncNotice` into the pane via `s.Mux.WriteChars`:
   ```text
   [scheduler] Synced agent files from {base} ({short_head}): updated {updated}[; skipped {skipped}]. Re-read any updated skills or formulas you rely on.
   ```
3. Emit `report.Add(SyncedKind, target.RunID, ...)`.

### 3. Primary Checkout Refresh & `main-sync` LLM Pane (`internal/refresh/primary.go`, `internal/scheduler/mainsync.go`)

#### Deterministic primary refresh (`internal/refresh/primary.go`)
1. Check `inProgress(t, r)`: if any marker exists, return `Skipped` (`"a <marker> is in progress"`).
2. Read `branch := currentBranch(t, r)` and `expected := BranchOf(cfg.Worktree.BaseRef)`.
3. **Detached HEAD (`branch == ""`):** return `Skipped` (`"a detached HEAD"`).
4. **Another branch checked out (`branch != expected`):**
   - Verify `refs/heads/<expected>` exists and is not checked out in another linked worktree (`git worktree list --porcelain`). If checked out elsewhere, return `Skipped`.
   - Resolve `localSHA := rev-parse refs/heads/<expected>` and `baseSHA := rev-parse <baseRef>`. If `localSHA == baseSHA`, return `Current`.
   - If `git merge-base --is-ancestor <localSHA> <baseSHA>` succeeds:
     - Count commits `rev-list --count <localSHA>..<baseSHA>`.
     - Atomically fast-forward ref-only without touching the working tree:
       `git update-ref -m "lotan refresh: fast-forward <expected> to <baseRef>" refs/heads/<expected> <baseSHA> <localSHA>`.
     - Return `Outcome{Action: Synced, Head: baseSHA, Commits: n, Detail: "fast-forwarded <expected> ref onto <baseRef> (...)"}`.
   - Else (diverged local `main` while on another branch): return `Skipped` silently (cannot 3-way merge without a working tree on `<expected>`).
5. **On `<expected>` (`branch == expected`):**
   - Resolve `headSHA := rev-parse HEAD`, `baseSHA := rev-parse <baseRef>`, `behind := rev-list --count HEAD..<baseRef>`.
   - If `behind == 0`: return `Current`.
   - Classify working-tree dirtiness via `primaryDirty(t, r)`:
     - Parse `git status --porcelain -z --untracked-files=all`.
     - **Ignore** untracked runtime noise: entries `?? .beads/...`, `?? .beads`, `?? .pi/...`, `?? .pi`, and byte-identical generated overlay formulas.
     - Any tracked change (staged or unstaged) or untracked file outside `.beads/` and `.pi/` sets `blockingDirty = true`.
   - If `blockingDirty`:
     - Return `Outcome{Action: NeedsMainSync, HeadSHA: headSHA, BaseSHA: baseSHA, Commits: behind, Detail: "tracked dirty files blocking merge"}`.
   - If `git merge-base --is-ancestor HEAD <baseRef>` succeeds (fast-forwardable):
     - Run `git merge --ff-only <baseRef>`.
     - If OK and `HEAD` moved → return `Outcome{Action: Synced, Head: after, Commits: behind, Detail: "fast-forwarded onto <baseRef> (...)"}`.
     - If failed (e.g., untracked file collision outside `.beads/`/`.pi/`) → return `Outcome{Action: NeedsMainSync, HeadSHA: headSHA, BaseSHA: baseSHA, Commits: behind, Detail: "fast-forward blocked by working tree"}`.
   - Otherwise (local commits diverged from `<baseRef>`):
     - Run `git merge --no-edit <baseRef>`.
     - If OK and `HEAD` moved → return `Outcome{Action: Synced, Head: after, Commits: behind, Detail: "merged <baseRef> into <expected> (...)"}`.
     - If failed: if `inProgress(t, r) == "MERGE_HEAD"`, abort cleanly via `git merge --abort` (if abort fails, return `Failed` with loud warning). Return `Outcome{Action: NeedsMainSync, HeadSHA: headSHA, BaseSHA: baseSHA, Commits: behind, Detail: "merge conflicts with <baseRef>"}`.

#### Short-lived LLM `main-sync` pane lifecycle (`internal/scheduler/mainsync.go`)
1. **Every tick (`reconcileMainSync(full, snapshot, homePaneID, &report)`):** runs before Phase 13 so completion and timeout are detected promptly without waiting for the next fetch interval.
   - If `full.MainSync == nil || !full.MainSync.Active` → return.
   - Check primary checkout git state:
     - `merged := git merge-base --is-ancestor <ms.BaseSHA> HEAD` succeeds AND `inProgress` is empty.
     - If `merged`:
       - Auto-close pane: `s.Mux.ClosePane(ms.PaneID, homePaneID)` (ignore gone-pane scheduler error).
       - Journal `events.MainSyncCompleted` (`{pane_id, head_sha, base_sha, new_head_sha}`).
       - Emit `report.Add(MainSyncCompletedKind, "", fmt.Sprintf("(repo root): main-sync completed (%s -> %s)", shortSHA(ms.HeadSHA), shortSHA(newHead)))`.
       - Return.
   - Check timeout:
     - `timeout := time.Duration(s.Config.Refresh.MainSyncTimeoutSeconds * float64(time.Second))`.
     - If `timeout > 0 && s.Clock().Sub(startedAt) >= timeout`:
       - **Do NOT close the pane** (keep open for human inspection).
       - Journal `events.MainSyncFailed` (`{pane_id, head_sha, base_sha, reason: "timed out", outcome: "timeout"}`).
       - Alert via `report.Errors`: `fmt.Sprintf("(repo root): main-sync pane %s timed out after %s (%s..%s); pane kept open for inspection", ms.PaneID, timeout, shortSHA(ms.HeadSHA), shortSHA(ms.BaseSHA))`.
       - Return.
   - Check pane liveness in `snapshot`:
     - If `_, ok := snapshot.Pane(ms.PaneID); !ok` (pane closed/exited without completing merge):
       - Journal `events.MainSyncFailed` (`{pane_id, head_sha, base_sha, reason: "pane exited before merge completed", outcome: "failed"}`).
       - Alert via `report.Errors`: `fmt.Sprintf("(repo root): main-sync pane %s exited without completing merge (%s..%s)", ms.PaneID, shortSHA(ms.HeadSHA), shortSHA(ms.BaseSHA))`.
       - Return.
2. **Spawning on `NeedsMainSync` (`startMainSync(outcome, full, p, &report)`):**
   - If `full.MainSync != nil && full.MainSync.Active` → return (enforce at most 1 active `main-sync` pane).
   - If `full.MainSync != nil && full.MainSync.BackedOffHead == outcome.HeadSHA && full.MainSync.BackedOffBase == outcome.BaseSHA` → return silently (backed off for this exact `(HEAD, origin/main)` SHA pair; automatically retries once either SHA changes).
   - If `s.Config.Refresh.MainSyncTimeoutSeconds <= 0` → append advisory error to `report.Errors` and return.
   - Build agent argv using the repo's configured worker command / default tier model with a focused prompt:
     - Inspect `git status` and `git log HEAD..<baseRef>` in `s.Config.RepoRoot`.
     - Preserve human local edits safely (never `git reset --hard`, never `git rebase`, never `git push --force`), merge `<baseRef>` with `git merge --no-edit <baseRef>`, resolve conflicts, verify `git merge-base --is-ancestor <baseSHA> HEAD` and no `MERGE_HEAD`, and exit 0; if unable to resolve safely, explain why in the pane and exit non-zero.
   - Place pane via `p.place(&report)` and spawn with `s.Mux.NewPane(tabID, "main-sync", argv, s.Config.RepoRoot, false)` (`closeOnExit = false` so failures stay open for human inspection!).
   - Journal `events.MainSyncStarted` (`{pane_id, head_sha, base_sha, base_ref, reason}`).
   - Emit `report.Add(MainSyncStartedKind, "", fmt.Sprintf("(repo root): spawned main-sync pane %s (%s)", paneID, outcome.Detail))`.

### 4. Repo-Scoped `lotan update` Asset Publishing (`internal/update/publish.go`, `internal/cli/update_cmd.go`, `internal/update/watch.go`)

Add `PublishRepoAssets(req PublishRequest) (PublishResult, error)` in `internal/update/publish.go`:
```go
type PublishRequest struct {
	Target  install.Target // must have Scope == ScopeRepo
	Version string         // running/new binary version (e.g. "0.42.0")
	BaseRef string         // e.g. "origin/main" (resolved if empty)
	Runner  process.Runner
}

type PublishResult struct {
	Reconcile install.ReconcileReport
	Branch    string // e.g. "lotan/update-assets-0.42.0"
	PRURL     string // opened or existing PR URL
	AutoMerge bool   // true if `gh pr merge --auto --squash` succeeded
	Fallback  string // "" | "in-place-non-git" | "local-branch"
	Warning   string // non-fatal warning (e.g., offline, gh unavailable, auto-merge unsupported)
}
```
Flow when `target.Scope == install.ScopeRepo`:
1. **Non-git check:** Run `git -C <root> rev-parse --git-dir`. If it fails (not a git repo), fall back to in-place `ReconcileRecorded` (`Fallback: "in-place-non-git"`).
2. **Base ref resolution:** Resolve remote (`origin` or remote of `BaseRef`), best-effort `git -C <root> fetch <remote> --quiet` (record `offline = true` if fetch fails, continue using local `<baseRef>` or `HEAD` so we can still commit to a local branch if needed).
3. **Temp detached worktree:** Create `tmpDir` via `os.MkdirTemp("", "lotan-update-assets-*")` and run `git -C <root> worktree add --detach <tmpDir> <resolvedBaseRef>`. Always clean up via `defer` (`git -C <root> worktree remove --force <tmpDir>` + `os.RemoveAll(tmpDir)`). Primary checkout `t.Root` is never modified.
4. **Reconcile in temp worktree:** Compute `install.ExpectedEntries` and run `install.Reconcile` against `install.Target{Scope: install.ScopeRepo, Root: tmpDir}`.
   - If `len(rep.Written) == 0 && len(rep.Removed) == 0`: nothing changed — record version under `t.Root`'s reconcile lock and return (no branch, no PR).
5. **Commit on detached HEAD for `lotan/update-assets-<sanitizedVersion>`:**
   - Stage only `rep.Written` and `rep.Removed` (`git add -A -- <paths>`).
   - If `git diff --cached --quiet` exits 0 (no actual git diff): record version and return.
   - Commit `chore(lotan): update repo assets to v<version>` directly on the detached `HEAD` (never running `git checkout -B <branch>`, which fails if `<branch>` is already checked out in another worktree).
6. **Push, PR & auto-squash-merge (with clean fallback):**
   - If `offline`, or `git push <remote> HEAD:refs/heads/<branch>` fails, or `gh` is unavailable/unauthenticated:
     - Record the commit locally via `git update-ref refs/heads/<branch> HEAD` (primary checkout stays 100% clean!), remove the temp worktree, set `Fallback: "local-branch"` and `Warning` with exact manual `git push` + `gh pr create` commands.
     - Do **not** record the release version in `ReleaseWatch` when publish fell back offline so a subsequent online watch cycle can publish the PR automatically.
   - If push (`git push <remote> HEAD:refs/heads/<branch>`) succeeds:
     - Check for an existing open PR on `<branch>` (`gh pr list --head <branch> --state open --json number,url`).
     - If none exists, run `gh pr create --base <baseBranch> --head <branch> --title "chore(lotan): update repo assets to v<version>" --body "..."`.
     - Best-effort `gh pr merge <pr-number> --auto --squash` (if repo forbids auto-merge, set `AutoMerge: false` and populate `Warning` while keeping the PR open).
     - Record the release version under `t.Root`'s reconcile lock so `ReleaseWatch` does not re-run for the same release.
7. **CLI & Watch integration:**
   - `internal/cli/update_cmd.go`: extend `updateAssetsDocument` with `PRURL string` (`json:"pr_url,omitempty"`), `PRBranch string` (`json:"pr_branch,omitempty"`), `AutoMerge bool` (`json:"auto_merge,omitempty"`), `Fallback string` (`json:"fallback,omitempty"`), `Warning string` (`json:"warning,omitempty"`). User-scope (`--user`) remains completely unchanged.
   - `internal/update/watch.go`: `reconcileOwn` routes `install.ScopeRepo` targets through `PublishRepoAssets` (instead of in-place `install.Reconcile`) and emits the PR URL or fallback warning via `w.emit`.

### 5. Rebase Removal in Build & Epic Closeout

- **Build formulas (`.beads/formulas/lotan-build.formula.toml`, `.beads/formulas/lotan-build-direct.formula.toml`):**
  - In `merged-pr`: check `gh pr view <n> --json mergeable,mergeStateStatus`. If `mergeable == "CONFLICTING"` or `mergeStateStatus` is `"DIRTY"` or `"BEHIND"`, sync via `lotan worktrees sync --worktree {{run_worktree}} --base "origin/${LOTAN_PR_BASE_BRANCH:-main}" --strategy merge` (never `rebase`, never `--force-with-lease`), run `review_carry_forward.py` if conflicts were resolved, push normally, and wait for green CI. Otherwise squash-merge directly without syncing.
- **Epic closeout (`internal/supervisorflows/closeout.go`, `internal/cli/supervisor_closeout_adapter.go`, `internal/supervisorflows/fake_closeout.go`):**
  - Replace `CloseoutTree.Rebase` with `CloseoutTree.Merge(ctx context.Context, onto string) (MergeResult, error)` executing `git merge --no-edit <onto>` (collecting conflicted files via `git diff --name-only --diff-filter=U` and aborting cleanly via `git merge --abort` on conflict).
  - Replace `PushLease` with ordinary fast-forward `Push(ctx context.Context, branch string) error` (`git push <remote> HEAD:refs/heads/<branch>`).
  - In `drivePR`: only call `r.syncBranch(ctx, pr)` when `pr.Mergeable == "CONFLICTING" || pr.MergeStateStatus == "BEHIND" || pr.MergeStateStatus == "DIRTY"`; when GitHub reports `CLEAN`, proceed directly to CI verification and squash-merge.
  - Keep `MaxRebaseRounds` (`max_rebase_rounds`) as the existing config/JSON cap for merge-sync rounds; emit `WakeMergeConflict = "merge-conflict"` on conflict or exhausted rounds.
  - Update `.lotan/personas/release-mechanic.md` and `.lotan/skills/lotan-supervisor-closeout.md` accordingly.

## Failure Modes

| Failure | Behavior |
|---|---|
| Worker targeted sync: agent commits concurrently during plumbing | `git update-ref` CAS against `oldHead` fails cleanly without touching working tree; reported as transient `Failed` and retried next interval. |
| Worker targeted sync: watched path modified on branch or dirty in working tree | Path is skipped and listed in `SkippedPaths` (and pane notice if other paths synced); agent's edits are never overwritten. |
| Worker targeted sync: worktree has unrelated dirty/staged files | Isolated `GIT_INDEX_FILE` + targeted `git checkout <commit> -- <updated>` / `git rm` never stages or alters unrelated files. |
| Worker targeted sync: run is under `lotan refresh-hold` | Skipped with `HoldRefusal`; no sync commit is created until hold is cleared. |
| Primary refresh: another branch checked out, `main` has diverged | Skipped silently; working tree and checked-out branch untouched. |
| Primary refresh: `merge --no-edit` hits conflicts | `git merge --abort` restores clean tree; returns `NeedsMainSync` to spawn bounded `main-sync` pane. |
| `main-sync` pane: timeout or exits without completing merge | Pane is kept open (`closeOnExit: false`, no `ClosePane`), `main_sync.failed` is journaled with `(head_sha, base_sha)`, tick reports error, and subsequent ticks back off until either SHA changes. |
| `main-sync` pane: scheduler restarts while pane is running | `_scheduler` journal folds `Board.MainSync.Active = true` with `PaneID` and `StartedAt`; restarted scheduler resumes monitoring the same pane without spawning a duplicate. |
| `lotan update`: offline or `gh` unavailable | Commits updated assets to local branch `lotan/update-assets-<ver>`, removes temp worktree, leaves primary checkout clean, emits warning with manual push/PR command. |
| `lotan update`: GitHub repo has auto-merge disabled | PR stays open, `auto_merge: false`, warning emitted; update still succeeds. |
| `lotan update`: target is not a git repo | Clean fallback to existing in-place `install.Reconcile`. |
| Epic closeout: `git merge` conflicts | `git merge --abort` cleans worktree; emits `merge-conflict` wake capped by `max_rebase_rounds`. |

## Testing Strategy (`docs/testing.md`)

All tests verify observable behavior through real git repositories (`realgit_test.go`), package interfaces, CLI commands, and scheduler ticks (never testing prose or static config inventories):
- **`internal/config`, `internal/model`, `internal/cli`:** Config load/validation/JSON projection of `refresh.main_sync_timeout_seconds` (default `600`, `0`/negative valid as disabled, `NaN`/`Inf` refused); journal replay of `run.synced` and `main_sync.{started,completed,failed}` including legacy corpus goldens.
- **`internal/refresh` (`realgit_test.go`, `refresh_test.go`):** Real-git tests proving:
  - Worker targeted sync updates only changed watched paths (add, modify, delete, rename-as-D+A) on pushed branches and dirty worktrees without sweeping unrelated staged/unstaged/untracked files.
  - Sequential syncs update the same watched file a second time (trailer exclusion), while worker-authored commits and dirty watched paths are skipped and reported in `SkippedPaths`.
  - `lotan refresh-hold`, detached HEAD, and in-progress markers still skip.
  - Primary checkout ignores untracked `.beads/` and `.pi/`, fast-forwards `refs/heads/main` ref-only when on another branch, runs `--ff-only` and clean 3-way `merge --no-edit` on `main`, and aborts + returns `NeedsMainSync` on conflict or blocking tracked dirty files.
- **`internal/scheduler` (`mainsync_test.go`, `refreshphase_test.go`):** Tick-level tests verifying:
  - Worker `Synced` journals `run.synced` and types updated/skipped paths into the pane.
  - `NeedsMainSync` spawns at most one `main-sync` pane (`closeOnExit: false`), auto-closes it when `BaseSHA` becomes ancestor of `HEAD`, keeps it open on failure or timeout, backs off on the same `(head_sha, base_sha)` pair, and retries when either SHA changes.
- **`internal/update` & `internal/cli` (`publish_test.go`, `watch_reconcile_test.go`, `update_cmd_test.go`):** Real-git + fake `gh` tests verifying:
  - Temp worktree creation & cleanup, primary checkout untouched, branch `lotan/update-assets-<ver>` committed/pushed, PR opened/reused, `--auto --squash` enabled, no-op when assets already match.
  - Fallbacks: non-git repo in-place, offline/missing-`gh` local-branch fallback with clean primary checkout, auto-merge-disabled warning.
- **`internal/supervisorflows` & `internal/cli` (`closeout_test.go`):** Verify squash-merge skips sync when `CLEAN`, runs `Merge` + fast-forward `Push` (never `Rebase` / `--force-with-lease`) on `BEHIND`/`CONFLICTING`/`DIRTY`, and emits `merge-conflict` wake on conflict or exhausted rounds.
- **Static & adapter gates:** `mise run go:test`, `mise run go:lint`, `mise run go:adapters:check`, `mise run go:skills:lint`, `mise run go:context:lint`.
