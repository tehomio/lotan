# Scheduler: Checkout Refresh

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler.md) · [Overview](./scheduler.md) · [Next →](./scheduler.md)

## Fresh creation is not interval refresh

Fresh scheduler creation requires a successful fetch of the remote derived from
`[worktree] base_ref` before adding a worktree, copying files or running setup.
The default is `origin/main`; explicit custom bases remain honored. A failed
fetch refuses creation rather than spawning from warm stale refs. Primary
cleanliness, branch and divergence do not gate creation. Existing-run adoption
returns the retained checkout without fetching or changing its base.

Build and Research likewise require checked fetches for fresh top-level runs;
resumed runs and nested package, documentation and review checkouts keep their
run or snapshot bases. This admission policy does not relax the conservative
interval guards below.

Build admission (the direct lane's `admission` step, the fleet lane's
`worktree` step) then brings a run branch up to `origin/main` by running
`.lotan/scripts/sync_run_branch.py --run-worktree <run worktree>` from the
primary checkout. Formulas are rendered from the primary checkout while their
helpers run from the run worktree, and interval refresh allows pushed branches but syncs only watched paths,
so a retained run could otherwise lack a helper its formula needs. The helper
fetches origin, leaves a branch already containing `origin/main` untouched, and
otherwise merges `origin/main` into a clean, idle run branch: a merge, never a
rebase, force-push or push.

## Refresh holds

A hold prevents interval refresh from moving a run checkout; a finished run is
not a refresh target, so it never pins a dead worktree. Maintenance
`accept-package` on an evidence route sets one; see the [maintenance evidence
route](./agent-tooling.md) for its route and merge exit. Scheduled Direct Build
also holds the checkout during hygiene review: it captures `HEAD`, sets the
hold before review, and confirms the same SHA again afterward before recording
`REVIEWED HEAD`. If review fixes change the branch, the inspected post-fix SHA
is what must be confirmed. Manual Direct Build runs check that `HEAD` is the
exact reviewed SHA but do not set a scheduler hold.

For pinned consolidation documentation, `build_consolidation_docs.py` requests
a refresh hold for scheduled runs before reading or checking `HEAD` on both the
`base` and `merged` actions. This protects the pinned base and no-ff docs merge
from interval sync. If the hold cannot be recorded, the action fails closed;
a refresh that completed before the hold is subject to the subsequent clean
HEAD, ancestry and merge checks, which refuse a mismatched pin. Outside a
scheduler pane, no hold is requested and those checks still apply.

The Direct Build publication helper also covers retained compatible runs whose
already-rendered preflight did not set a hold: it sets the hold during
publication preflight and again immediately before the first push, always
against the recorded reviewed SHA. A mismatch refuses; it never substitutes a
new `HEAD` for the recorded SHA. The hold operation waits for an in-flight
refresh and rechecks `HEAD`, so a refresh that moved the branch causes refusal.

Nothing clears a hold automatically. Operators see it in the tick report and
in `lotan status` (text marker and JSON key `refresh_held`). Lift it with
`lotan refresh-hold --clear --run <id> --reason <text>`; the reason is
journaled. A later maintenance accept-package may hold the run again. There is
no fleet-wide hold off switch.

The installed CLI must provide `lotan refresh-hold`, and the running loop
must be hold-aware for holds to protect against interval refresh. Verify
`lotan refresh-hold --help` exits 0 in the installed CLI and the loop's
latest `scheduler.started` or `scheduler.reloaded` journal entry is
hold-aware. No release or loop restart is needed if the hold-aware binary is
already deployed and running; after deploying a binary without hold support,
let `[reload]` re-exec (or restart) each loop before relying on scheduled
holds.

## Postmerge advisory synchronization

Build (both lanes) and Research confirm remote merge to `main` and record its
SHA before invoking `.lotan/scripts/sync_primary.py --repo <run worktree>`.
The run checkout still exists when the helper resolves primary through Git's
common directory. It fetches origin first, then only pulls on clean, idle
primary `main`, protecting ignored contents that collide with incoming tracked
paths as well as tracked and untracked changes. The pull is ff-only with
rebase and autostash disabled; no switch, stash, reset, clean or force repair.
A successful pull is verified against `origin/main`; a local-ahead no-op is
not reported as synchronized.

Operational failures return advisory JSON (`status`, `reason`, `primary`,
`fetch`, `pull`, `detail`) with exit 0 and fixed redacted diagnostics, never raw
Git output. Workflows record it as `LOCAL SYNC`; an unavailable helper is also
a warning, not a remote-merge failure. Local state cannot veto protected remote
merge, bookkeeping, valid Research handoff or safe run-scoped cleanup. Refused
cleanup retains the checkout and is reported separately. No postmerge helper
runs for an unmerged or superseded exit; reports do not synchronize again.
Research still requires independent fresh remote publication proof. Already-poured
molecules retain their stored step descriptions; updating sources does not
rewrite an existing run's policy.

## Refreshing live checkouts

The reload and prompt-notice mechanisms stop at the same wall. `[reload]` restarts the
loop into edited code; `[prompts]` tells the agents their instructions moved.
**Neither changes a single file on disk** — and a worker pane reads its skills,
its workflow and the formulas it pours out of a worktree cut from `origin/main`
at spawn, where nothing has moved since. An hour into a run, the notice
"re-read the workflow files" points a pane at files that are, *in its
checkout*, exactly as old as they were when it started.

`[refresh]` is the third leg: on an interval the loop fetches, and brings the
agent-facing files of each live checkout up to the base ref, so the notice and
the files agree. It never rebases. A worker branch receives a **targeted sync
commit** that carries only the watched paths that changed on the base ref; the
primary checkout is advanced by a fast-forward or a clean merge. It is the last
phase of a tick, and a worktree the spawn phase has just cut is at the base ref
already.

Each worker is compared against the base ref its own `run.worktree_ready`
recorded (`base_ref`, for example `origin/epic/<id>`), not unconditionally
`[worktree] base_ref`; a run that recorded none, and the primary checkout, use
`[worktree] base_ref`.

**Agent-facing paths decide whether a branch is touched, and bound what moves.**
`refresh.paths` is a list of git pathspecs. The effective pathspec adds
`.agents/overlay` (legacy pathspec; committed overlays are no longer read at
runtime, since overlays live under `~/.lotan/overlay/`) and
`.agents/lifecycle.toml` whenever `.lotan` (or its legacy
`.shachar` spelling) is watched; a custom list that omits `.lotan` is kept as
written. A base ref carrying no commit that touches the effective pathspec
moves nothing. Because only the watched paths are written, an unrelated commit
that landed beside a skill edit is not dragged onto the branch. An empty list is
refused at config load rather than read as "watch nothing". The off switches are
`enabled = false` and `interval_seconds = 0`.

### Targeted sync commits (worker branches)

A worker sync is an append-only commit on the worker branch, built without
touching the worker's index or working tree:

1. The base ref's version of each effective path that differs between `HEAD`
   and the base ref is staged into an isolated temporary `GIT_INDEX_FILE`
   (`read-tree`, `update-index`, `write-tree`, `commit-tree`), so unrelated
   staged, unstaged or untracked files of the agent are never swept into the
   commit.
2. The new commit is advanced with `update-ref` as a compare-and-swap against the
   old `HEAD`. A push or commit that lands in between makes the CAS fail, and the
   sync is reported as a failure, not forced.
3. Only the updated paths are checked out into the worktree (added, modified or
   removed; a path the base ref deleted is removed). Nothing else in the tree is
   written.

The commit carries the trailer `Lotan-Sync: targeted-refresh`. Commits bearing
that trailer are not counted as the worker's own edits, so a watched file synced
once is synced again when the base ref changes it a second time. Diffs use
`--no-renames`, so a rename on the base ref is seen as a delete plus an add of
the watched paths.

**Skip rules.** A path is skipped, and reported as skipped rather than synced,
when the worker has modified it on its branch since `merge-base(HEAD, base)`, or
when it is dirty in the working tree. Only watched paths are judged: unrelated
dirt never blocks a sync. A branch with no watched path behind the base ref is
not reported at all. The skipped paths are carried in the pane notice below.

**Allowed states.** Unlike the earlier rebase-based refresh, a pushed branch and
a dirty worktree are both allowed: the sync adds one fast-forward commit that
never rewrites history, so an agent's next push is an ordinary fast-forward.
These are still left alone:

| Left alone | Why |
|---|---|
| a **detached HEAD** | a commit there is reachable from nothing |
| a worktree with a **merge, rebase, cherry-pick or revert in progress** | the agent is in the middle of that operation right now. Checked by looking in the git dir, not by trusting `status --porcelain` |
| a run with a **refresh hold** | left in place and reported skipped; see [Refresh holds](#refresh-holds) |
| the **primary checkout** | handled by the primary checkout refresh below, under its own rules |

The branch each row is judged against is the one **git says is checked out**,
not the one the scheduler cut at spawn.

**Retired-run state is gone.** A sync commit cannot conflict with the agent's
work by construction (watched paths modified on the branch are skipped, never
merged), so the old `run.rebase_conflicted` retirement no longer happens for
refresh. The `Targets` pass no longer excludes runs by that marker. Historical
`run.rebased` and `run.rebase_conflicted` entries stay readable in replay.

**The journal and the pane.** A sync that moved files is journalled on the run as
`run.synced`, with the base ref, the commit it created, the paths updated and
the paths skipped. A sync that moved nothing is not journalled. The pane whose
checkout moved receives one `SyncNotice` line in its live session listing the
updated paths and any skipped paths: its commits are unchanged and it should
re-read the listed files. The notice is
sent on the tick the sync commit lands, which is the whole of its idempotency. A
pane that reconcile keeps that tick (see [Adopt and
revive](scheduler-pane-state-1.md#adopt-and-revive)) is not synced that
interval; it is reconsidered on the first interval its pane is back in place.
Nothing is reported for the deferral.

**A failed sync is reported, and changes nothing.** Every failure path (a lock
held by the agent, a CAS that lost a race, a process timeout, an unreadable ref)
leaves the branch and worktree as they were, is reported in the tick, and is
retried on the next interval like any other error. There is no retirement.

**A zero exit is not taken as proof the branch moved.** The move reads `HEAD`
before and after: an unchanged `HEAD` after a commit attempt is reported as a
failure, not as a sync that did nothing. When git cannot report `HEAD` on either
side the exit code stands.

**Staleness is decided first, before any refusal.** A busy pane's worktree is
dirty for hours at a time, and reporting "skipped, uncommitted changes" every
interval for a checkout that needed nothing would bury the one that did. Only a
branch with a watched path actually behind the base ref is ever reported as
skipped.

**One refusal is of a different kind, and deliberately not another row.** The
rows above refuse a *checkout's state*; this one refuses a *setting's value*. A
`[worktree] base_ref` whose relevant word begins with `-` is not handed to git
at all: the fetch tests the remote derived from it, the per-target pass tests the
whole ref ahead of the staleness read, and both refuse with one wording naming
the offending value. `internal/refresh`'s doc comments carry the full argument.

## Primary checkout refresh

The reload and prompt-notice mechanisms read their files out of the repo the
scheduler itself runs from, so a fleet that never updates its primary checkout
is one whose own instructions can never change. The primary checkout is refreshed
toward the base ref's branch, in this order:

1. **Untracked runtime noise is ignored.** Untracked files under `.beads/` and
   `.pi/` never block a refresh; they are tool state, not work.
2. **Another branch is checked out.** `refs/heads/<baseBranch>` is
   fast-forwarded **ref-only**: the ref moves, the working tree and index are not
   touched. The fast-forward is only taken when the ref is an ancestor of the
   base ref. A repository sitting on somebody's feature branch is a standing
   choice about their own checkout, so nothing is reported when the ref cannot
   move for that reason.
3. **On `<baseBranch>` itself.** Refresh compares dirty working-tree paths
   (excluding untracked `.beads/` and `.pi/`) against paths touched by incoming
   commits (`HEAD...<baseRef>`). When no dirty path overlaps the incoming paths,
   a deterministic `git merge --ff-only <baseRef>` still advances the branch
   while leaving disjoint dirty files untouched; if `<baseBranch>` has diverged
   and carries disjoint tracked dirty files, refresh skips silently rather than
   running a 3-way merge or spawning `main-sync`. On a clean (or untracked-only
   disjoint) diverged branch, refresh tries a clean three-way
   `git merge --no-edit <baseRef>`. A local commit on the base branch is a
   *choice*, and a merge keeps it rather than discarding it.
4. **Blocking state.** If the merge conflicts, or tracked/untracked dirty files
   overlap incoming paths (or git refuses the fast-forward), the merge is
   aborted and the outcome is `NeedsMainSync`. Nothing is forced, reset,
   stashed or cleaned.

`NeedsMainSync` is the only way the primary checkout reaches an LLM. It starts
the short-lived `main-sync` pane described in [docs/scheduler.md](./scheduler.md)
(at most one at a time). Its lifecycle:

- **Success** (the base SHA is an ancestor of `HEAD` and no `MERGE_HEAD` is
  present) closes the pane, resets consecutive failures, and journals
  `main_sync.completed`.
- **Failure** (the agent exits without merging) or a **timeout** keeps the pane
  open for a human and journals `main_sync.failed`. The timeout is
  `[refresh] main_sync_timeout_seconds`, default `600`, and a non-positive value
  disables the pane so the need is reported only.
- **Backoff and circuit breaker.** After a failure or timeout, the same
  `(HEAD, base)` SHA pair is backed off silently until either SHA moves. In
  addition, a journal-backed circuit breaker opens after 3 consecutive failures
  on the same `HEAD` (preventing unbounded spawns as `origin/main` advances) and
  caps total spawns at 3 per sliding hour across any SHA changes, alerting via
  tick errors until `main-sync` succeeds or `HEAD` advances outside the rate
  window. Restarts read the state back from the `_scheduler` journal, so a
  restarted scheduler enforces the same active guard, backoff, and circuit
  breaker.
- The need and any alert are reported in the tick output and journalled.

Journal events are `main_sync.started`, `main_sync.completed` and
`main_sync.failed`, folded into `Board.MainSync`.

Interval refresh keeps the no-local-commits guard for fast-forward of a ref it
does not own; postmerge advisory sync remains a separate, report-only step
(below). Neither policy makes primary eligibility a prerequisite for fresh
creation.

**Scheduler reload follows the source.** A fast-forward or merge that lands
changes the source `reload` is watching, so the restart follows on the far side
of the same tick.

**One fetch per fleet, not one per worktree.** Worktrees share their
repository's object store and its `refs/remotes`, so a single `git fetch` is
what every one of that fleet's worktrees then compares itself against.

**The interval clock is journalled, and kept per fleet.** `worktrees.fetched`
is written against the shared `_scheduler` run and its `ts` *is* the clock — so
a loop `reload` re-execs does not fetch again the moment it comes up. It is
keyed by fleet rather than kept as one value, and that is not a detail: the
clock gates not just the fetch but the per-fleet comparison behind it, so with
one shared clock two fleets ticking a few hundred milliseconds apart would race
every interval, the same one would win every time, and the loser's worktrees
would never be refreshed at all — silently, for the life of the session. The
cost of separating them is one extra fetch per fleet per interval.

The clock is stamped whether the fetch succeeded or not, carrying the error
when it did not: a remote that is down costs one failed fetch per interval
rather than one per tick, and nothing is compared against refs that could not
be updated. A stamp that cannot be parsed is *replaced* with a readable one
and that interval given up: declining alone would leave the same unreadable
value in place, so the phase would be dead for the life of the fleet and would
say so every 30 seconds. Resetting costs one stale interval, once.

The `run.synced` journal entry, the `SyncNotice` and the `main_sync.*` events are
the record of what the refresh did; a refused or skipped check is journalled
nowhere, since it moved nothing.
