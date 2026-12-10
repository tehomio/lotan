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
`.shachar/scripts/sync_run_branch.py --run-worktree <run worktree>` from the
primary checkout. Formulas are rendered from the primary checkout while their
helpers run from the run worktree, and interval refresh skips pushed branches,
so a retained run could otherwise lack a helper its formula needs. The helper
fetches origin, leaves a branch already containing `origin/main` untouched, and
otherwise merges `origin/main` into a clean, idle run branch: a merge, never a
rebase, force-push or push. The pushed-branch rule below is unchanged.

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
from interval rebase. If the hold cannot be recorded, the action fails closed;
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
in `shachar status` (text marker and JSON key `refresh_held`). Lift it with
`shachar refresh-hold --clear --run <id> --reason <text>`; the reason is
journaled. A later maintenance accept-package may hold the run again. There is
no fleet-wide hold off switch.

The installed CLI must provide `shachar refresh-hold`, and the running loop
must be hold-aware for holds to protect against interval refresh. Verify
`shachar refresh-hold --help` exits 0 in the installed CLI and the loop's
latest `scheduler.started` or `scheduler.reloaded` journal entry is
hold-aware. No release or loop restart is needed if the hold-aware binary is
already deployed and running; after deploying a binary without hold support,
let `[reload]` re-exec (or restart) each loop before relying on scheduled
holds.

## Postmerge advisory synchronization

Build (both lanes) and Research confirm remote merge to `main` and record its
SHA before invoking `.shachar/scripts/sync_primary.py --repo <run worktree>`.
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

`[refresh]` is the third leg: on an interval the loop fetches, and rebases the
branches that have fallen behind onto the base ref, so the notice and the files
agree. It is the last phase of a tick — nothing else depends on it, and a
worktree the spawn phase has just cut is at the base ref already.

Each worker is compared against and rebased onto the base ref its own
`run.worktree_ready` recorded (`base_ref`, for example `origin/epic/<id>`), not
unconditionally `[worktree] base_ref`; a run that recorded none, and the primary
checkout, use `[worktree] base_ref`.

**Agent-facing paths decide whether a branch moves, not how far it moves.**
`refresh.paths` is a list of git pathspecs, and a base ref carrying no commit
that touches one of them moves nothing. But the rebase that follows replays the
branch onto the *whole* base ref — git cannot rebase onto a subset of one — so
a branch moved for a skill edit also picks up every unrelated commit that
landed beside it. The pathspec is a rate limiter on how often a run is
disturbed, not a bound on what it can conflict with, which is why widening it
to the whole repo is the wrong instinct. An empty list is refused at config
load rather than read as "watch nothing": with no pathspec every commit
matches, so the setting that looks like the off switch is the widest one there
is. The off switches are `enabled = false` and `interval_seconds = 0`.

**Six refusals, none of them configurable**, each one a way this could
otherwise eat a run's work:

| Left alone | Why |
|---|---|
| a **detached HEAD** | a rebase there produces commits reachable from nothing, which is a worse gift to the agent working in it than stale skills |
| a worktree with **uncommitted changes** | a rebase there fails halfway, on work no journal holds and no pull request has seen. Untracked files count; gitignored ones do not, which is what keeps the credentials `worktree.copy_paths` puts in every worktree from refusing every run |
| one with a **rebase, merge, cherry-pick or revert in progress** | the agent is in the middle of that operation right now. Checked by looking in the git dir, not by trusting `status --porcelain`: a rebase stopped between two clean patches reports nothing modified |
| a run's branch that has **already been pushed** | rewriting history under it turns the pane's next push into a rejection the agent has to reason its way out of — a worse problem than the stale skills this fixes. Detected as `<remote>/<branch>` existing, which is broader than "has a pull request": a pane that pushed without opening one has the same problem. Asked of a run's worktree only — the primary checkout is always published, since the row below requires it to be on the base ref's own branch |
| a run with a **refresh hold** | left in place and reported skipped with its behind count; a pushed held run reports the pushed-branch reason instead |
| the **primary checkout**, unless it is on the base ref's own branch with nothing of its own on top | a commit there belongs to a human. A local commit is a *choice*, not a fault, so it is skipped quietly rather than reported as a failed fast-forward every interval |

The branch each of those is judged against is the one **git says is checked
out**, not the one the scheduler cut at spawn: an agent that checked something
else out in its own worktree would otherwise have one branch tested for
publication and a different one rewritten.

**A conflict is aborted, and then remembered — but only a real one.** `git
rebase` also exits non-zero when it never started: the agent held `index.lock`,
a file changed between the dirty check and the rebase, the process hit its
timeout. Nothing was touched, nothing will still be true next interval, and
those are reported and retried like any other error. A rebase that *did* start
and could not finish is aborted rather than left conflicted — a half-rebased
worktree is a far worse place for an agent to wake up in than a stale one — and
the run is then *retired from this phase* (`run.rebase_conflicted`). Which of
the two happened is read from whether a rebase is in progress afterwards, which
is the only honest signal there is. That second half
matters as much as the first: the same rebase would conflict the same way next
interval, and every attempt checks the base ref out over a working agent's tree
before it aborts. Retrying on a schedule would do that to a live pane once per
interval for the rest of the run. If the abort itself fails, the worktree
really is left mid-rebase, and the tick says so in as many words — that is the
one promise here that can be broken, so it is reported rather than assumed.
Nothing clears the retirement: a human who wants that branch moved rebases it
in the worktree by hand, and the run is transient anyway.

**A zero exit is not taken as proof the branch moved.** git can exit 0 having
done nothing: with a dangling `rebase-merge` symlink in the git dir (one whose
target's parent does not exist), the in-progress check follows the link and
sees no marker, and `git rebase` then reports `could not create temporary
.git/rebase-merge: File exists` on stderr only, moves nothing, and — on some
git versions (2.53 and 2.56 measured; others exit 1) — exits 0. So
the move reads `HEAD` before and after: a branch that was behind cannot have
taken the base ref's commits without `HEAD` changing, and an unchanged `HEAD`
is reported as a failure (no `run.rebased`, no notice to the pane) rather than
as a rebase that never happened. `HEAD` is compared rather than the behind
count re-read, because a base ref that advanced in between would make an
honest move look like a no-op; stderr is not the signal, since git writes to
it on success too. When git cannot report `HEAD` on either side the exit code
stands. Pinned against real git by
`TestRealDanglingRebaseMergeLinkIsNotReportedAsRebased`
(`internal/refresh/realgit_test.go`).

**Staleness is decided first, before any refusal.** A busy pane's worktree is
dirty for hours at a time, and reporting "skipped, uncommitted changes" every
interval for a checkout that needed nothing would bury the one that did. Only a
branch that is *actually behind* is ever reported as skipped, and the report
says how far behind it is. The configured-value refusal below is the one
exception, and has to be: a dash-led base ref fails inside the staleness read
only *by accident*, because `"HEAD.." + base_ref` happens to be an unparseable
rev range — a property of string concatenation that is one refactor away from
no longer holding, and the move that would follow hands that same ref to
`git rebase`.

**One refusal is of a different kind, and deliberately not another row.** The
six above refuse a *checkout's state* — this one refuses a *setting's value*,
and tallying them together would erase the distinction that makes that table
true. A `[worktree] base_ref` whose relevant word begins with `-` is not handed
to git at all: the fetch tests the remote derived from it (the head of the
split at the first `/`), the per-target pass tests the whole ref ahead of the
staleness read, and both refuse with one wording naming the offending value.
`internal/refresh`'s doc comments carry the full argument; this page does
not restate it. This is the refresh phase's guard and nothing wider: worktree
*creation* still hands the same derived remote to `git fetch` and the same
base ref to `git worktree add` as bare words, which
is filed as `tevel-frux3` rather than fixed here.

**The published check is not atomic, and cannot be.** It reads a remote ref
this tick's fetch updated, while the agent in that pane may push at any moment;
a push landing in the milliseconds between the check and the rebase is not
seen. The window is small and the consequence is a rejected push the agent has
been told to expect rather than silent damage — the only true fix is a lock the
agent does not participate in.

**The pane is told.** A rebase is the only thing in this document that changes
a file underneath a live agent, so the pane whose checkout moved gets one line
saying what happened: which base it was moved onto, that its tree was clean and
its branch unpushed so nothing uncommitted was touched, that its commits were
replayed on top except any git dropped as already present upstream, and to
re-read the workflow and skill files its task named. There is no fingerprint
behind this notice, unlike the two in [When the instructions
change](scheduler-context-maintenance-2.md#when-the-instructions-change): it is sent on the tick a rebase
actually happened, and that is the whole of its idempotency. The reassurance is
part of the message on purpose — an agent that finds its base commit changed
cannot otherwise tell a rebase from somebody reaching into its worktree. A pane that
reconcile keeps that tick (outside this fleet's worker tabs; see [Adopt and
revive](scheduler-pane-state-1.md#adopt-and-revive)) is not rebased that
interval: a rebase it could not be told about would move the tree under an agent
unaware of it. It is reconsidered at the first interval its pane is back in place,
and rebased and told then if still behind. Nothing is reported for the deferral;
reconcile's kept report already names the pane.

**The primary checkout is a target too**, and for the same fact seen from the
other end: `[reload]` and `[prompts]` read their files out of the repo the
scheduler itself runs from, so a fleet that never pulls it is one whose own
instructions can never change. It is held to the stricter rule in the table
above — fast-forward only, on the base ref's branch, no local commits — and a
fast-forward that lands changes the source `reload` is watching, so the restart
follows on the far side of the same tick. When it is passed over, nothing is
reported: a repository sitting on somebody's feature branch is a standing
choice about their own checkout, true for days, and saying so every interval
would be the fleet nagging a human about their own work. Interval refresh keeps
this conservative no-local-commits guard. Postmerge advisory sync is separate:
it reports a failed pull or local-ahead inequality rather than repairing it.
Neither policy makes primary eligibility a prerequisite for fresh creation.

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

A rebase that actually happened is recorded on the run it moved as
`run.rebased`, with the base ref, how many agent-facing commits it was behind,
and the head it landed on. A refusal is reported in the tick and journalled
nowhere — it moved nothing, and next interval may find the worktree clean.

