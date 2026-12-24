# Scheduler: Safety Resources (part 1)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler.md) · [Overview](./scheduler.md) · [Next →](./scheduler-safety-resources-2.md)

## Dead workers

Zellij holds a pane open after the command running inside it exits. Before this
existed, a pane whose agent process died — a crash, an OOM, a SIGHUP, a `lotan-build`
early exit on an exhausted bound — looked exactly like one quietly working: the
bead stayed `in_progress`, the pane sat there doing nothing, `_refresh_completion`
polled forever for a bead close that would never come, and the slot was held
against `max_panes` with nothing reported anywhere. This phase closes that gap.

**Detection.** A run trips it when *all* of these hold, checked in a phase
between [stalled-pane detection](scheduler-input-failures-2.md#stalled-panes) and reaping:

- it is **active** (`CLAIMED` or `RUNNING`) and **not lost**, and its pane
  **still exists** in the current zellij snapshot — a pane that vanished is
  reconcile → revive's business, not this phase's, and a run marked `lost` this
  tick is excluded before this phase ever sees it;
- its worker wrote `worker.finished` or `worker.failed` — the command inside
  the pane is over;
- its bead is **not closed**, and neither `exhausted` nor `blocked` (both are
  facts a party already reported, with a policy — hold the claim, hold the
  worktree — this phase must not overturn);
- at least `dead_worker_grace_seconds` has passed since that worker event; and
- a **fresh** `bd` read, taken at the instant of the decision, still says the
  bead is **workable** — `open` or `in_progress` — the last possible check
  before an irreversible act.

**Why "workable" and not just "not closed".** A release *is*
`bd update <bead> --status open`, so it can only ever be right for a bead that
is already the scheduler's to move. Anything else — a human parking a live bead
as `blocked` or `in_review` while its pane runs — is a decision somebody made,
and reverting it silently the moment the wrapper dies is the opposite of the
visibility this phase exists for. So a closed bead takes the normal
already-finished path, a workable one is released, and every other status is
**reported and skipped**: the run keeps its claim, and the tick names it with
the `release --run <id> --keep-bead` that ends it.

**Why a normal completion never trips it, in either event order.** A pane
closes its own bead and then reports finishing; `bd` is the authority either
way. If `worker.finished` arrives *after* the bead closes, the "bead not
closed" clause already excludes it. If it arrives *before* — which genuinely
happens, journalled order is not guaranteed — the grace is what carries the
run through the tick or two `bd` needs to catch up: at the 120s default against
a 30s poll interval, that is several polls of headroom before the predicate can
even become true, and the decision-time re-read closes what is left of the
window. The predicate is a **duration test on state**, deliberately never an
ordering test, because ordering is exactly what is not guaranteed here.

**Why a SIGHUP'd pane awaiting revive is not double-counted as a failure.** A
pane marked `lost` this tick is excluded up front — reconcile → revive already
owns respawning it. Separately, a fresh wrapper process (`run.spawned` /
`run.revived`) now clears any earlier `exit_code` / `failure` it inherited;
without that, a pane that was SIGHUP'd (exit 129), marked lost, and revived
would still read as a dead worker the moment the grace elapsed on its *new*,
healthy run — `run.adopted` deliberately does not clear these, since an
adoption genuinely may be inheriting a wrapper that already exited.

**Why an exit is matched to a wrapper, not to the end of the journal — the
spawn token.** Clearing on respawn handles a wrapper that exits *before* its
replacement; it cannot handle the reverse. Nothing kills the process behind a
pane dragged into another tab, so a run replaced while that wrapper still ran
would leave it running, reaching its child's exit long after a fresh agent was
spawned, and appending its `worker.finished` to the *same* journal. By position
that is the run's latest word; by identity it belongs to a wrapper the run no
longer has, and folding it in would cull a live agent one grace later.
(Reconcile no longer replaces a run whose dragged pane's worker has not
reported exiting — see [Adopt and revive](scheduler-pane-state-1.md#adopt-and-revive)
— so the token is the identity check that keeps a replaced wrapper's late exit
harmless on whichever path replaced it.) So every spawn and revive mints a
short random **spawn token**, passes it to the wrapper on its own argv
(`… worker --run <bead> --spawn <token> -- <agent>`), and records it in the
`run.spawned` / `run.revived` payload; the wrapper stamps it on every `worker.*`
event it writes. `worker.finished` / `worker.failed` are folded in **only** when
the stamp matches the token the run currently holds. The other worker events are
ungated on purpose: a stale wrapper still speaking moves the liveness clocks,
which only ever *delays* a release. Those two events also have to carry the
`worker` **actor**, so a `scheduler`- or `human`-actored line by the same name —
hand-written, replayed, or written by some future scheduler-side code reusing
the event — is not read as a pane's death. The token is an identity, not a
secret, and this is not a claim the journal is unforgeable; it is the cheap half
that costs nothing.

**What an adoption does with it.** An adoption inherits a wrapper this
scheduler did not just launch, so it cannot mint a token — and it must not keep
the one it was wearing, which names the wrapper it was *replaced by* and could
never match again (that would suppress the adopted pane's real exit forever, and
strand the run in exactly the state this phase exists to end). Instead the
adoption reads back the token this journal minted **for the pane being
adopted** — which is the genuine identity of what is running there, and is
exactly what recovers the "dragged out, replaced, duplicate closed, original
dragged back" sequence. A pane no spawn in this journal ever launched into
leaves the run **unnamed** (an empty token). Unnamed is not a wildcard: such a
run accepts any exit *except* one carrying a token this journal minted and has
since replaced, since that is precisely the superseded process whose exit must
not cull the pane that replaced it. Journals written before the token existed
mint nothing and stamp nothing, so they replay exactly as they always did.

**What a release does.** The bead is handed back to `open`, the pane is
culled, and the run's journal is archived — the same three effects as any
other release. The worktree is deliberately **left in place**: a retry reuses
it, and if the run actually failed for a reason worth diagnosing, that is
where the evidence is. It can be reused dirty by the very next tick's spawn
phase if a slot is free — seeing both a `released-dead-worker` action and a
fresh `spawned` action for the same bead in one report is this working as
intended, not a bug.

**A `bd` outage during release strands nothing — it retries instead.** The
pane is culled first, but the `bd` handback (or block) call comes before the
run's journal is archived and before any death is tallied, because the
archive is the point of no return: a bead left `in_progress` behind a journal
that has already moved out of `runs/` would be invisible to every later tick.
So when that `bd` call itself fails, the sequence stops right there — nothing
is archived, no attempt is tallied — leaving the run's journal in place and
the bead however `bd` last had it, ordinarily still claimed. The next tick
finds a run with a claimed bead and no pane, marks it `lost`, and revive puts
a **fresh agent** on the same bead it already held. Retrying a bead `bd`
would not let go of beats stranding it.

**A refused *block* does not retry, though — the two paths differ here.** For
a handback the retry above is the point; for a block it is precisely the loop
the circuit breaker was added to stop, and it would run with the attempt count
**frozen**, because the tally is written after the `bd` call that just failed.
Every death would be attempt 1 forever and every round would burn another pane.
So when `bd update --status blocked` is refused, the scheduler writes the
**run's own** `blocked` state instead, with a reason naming the failed call.
That is a fact this scheduler can always record locally, and both revive and
this phase already honour it: nothing respawns onto the run, nothing releases
it, and it keeps its claim, its worktree and its journal until a person clears
it. The question is raised either way, so `[NEEDS INPUT]` still lands on both
tab names. The `blocked` reason names a command, because this is the one
blocked state nothing in the fleet ever clears on its own.

**A refused block also corrects the note `bd` kept.** `BeadsClient.block`
writes its note before the status update — so that a bead leaving the queue is
never sitting there unexplained — which means a refusal coming from the status
update leaves the note standing on a bead that was never blocked. That note is
wrong twice: it names the journal path this path never archives (the release
returns before the move), and it prescribes `bd update <bead> --status open`,
which **deadlocks** the bead. The stranded run keeps the claim, so an `open`
bead is selected by nothing while reading `open` to `bd ready` and to anyone
looking at the tracker. So the scheduler writes a second note retracting both
halves and naming the remedy that works: fix the cause, then
`lotan release --run <run>`, which hands the bead back to `open` and
archives the run in one step. Release removes the `needs-human` label the park
phase added, as it removes any label parking added when the episode ends (selection
skips that label, so it must go). A label that was already on the bead before parking is left, and a person removes it. If that removal is refused, release prints a warning
and a person removes the label by hand. If release cannot journal `run.unparked`
after handing the bead back, it warns and still archives. Or set
the bead blocked by hand to keep it out of the queue. (The successful-block path has its own, narrower correction for
the case where only the archive fails.)

**The attempt tally survives the release.** Releasing archives the run's own
journal, so the count cannot live there — it is folded from a new event kept
on the shared, never-archived `_scheduler` journal instead, exactly the way
[`molecule.poured`](scheduler-lifecycle-selection.md#selection-the-drain-list-then-veto) already is, and for the
same reason: the fact has to outlive the run it describes. A normal completion
clears a bead's tally, so an intermittent failure never accumulates across
unrelated successes.

**The circuit breaker.** Past `dead_worker_attempts` (default 3) deaths of the
*same bead*, the scheduler stops releasing it and blocks it instead:
`bd update <id> --status blocked`, with a `bd note` naming the exit code, the
attempt count, and where every failed run's journal was archived to. A blocked
bead simply leaves the queue — `allowed_statuses = ["open"]` already vetoes any
non-`open` status, so nothing extra was needed to keep it from being
re-claimed. Blocking also raises the scheduler-side question described in
[Human input](scheduler-input-failures-1.md#human-input), which is what gives `[NEEDS INPUT]` a producer.
Every release and every block is reported, never silent — a block also lands
in the tick's errors, since it is a fault a person must clear.

`dead_worker_grace_seconds` and `dead_worker_attempts` do **not** turn off the
same way, and the config loader is where that is settled rather than at the
decision site. `dead_worker_grace_seconds = 0` disables the whole phase,
matching `silent_pane_seconds`. `dead_worker_attempts` has no off switch at
all: it must be **at least 1**, and the loader refuses anything lower by name.
`1` blocks on the very first death; there is deliberately no number meaning
"never block", because in one `[guardrails]` table `0` cannot mean "off" for
one key and "as aggressive as possible" for its neighbour. To allow more
releases before blocking, raise the threshold.


## Claims that never got a pane

A start is claim, worktree, pane inside one tick, and every failure on the way
hands the bead back. Only a process that ends between `run.claimed` and
`run.spawned` (a `lotan drain restart`, an update's re-exec, a crash) leaves a
run claimed with no pane and no spawn record, and none of the phases above
acts on it: reconcile loses only a run whose pane is gone, revive revives only
a lost run, and the dead-worker check needs a pane. So on every tick, the
first one after a restart included, phase 1.6 hands back each active run that
is still `claimed` (never spawned, adopted or revived) with no pane, right
after reconcile (whose adoption may give it back its pane), once the process
that claimed it is gone. `run.claimed` names its claimer (`claimer_pid`, a
per-process-image `claimer_token` and, on Linux, `claimer_start`), so a claim
another live process is still spawning (the loop while a hand-run `lotan
tick` races it outside the loop lock, or the other way round) is left alone,
while a claim recorded before the stamp existed, or one made by the ticking
process's own pid, counts as stranded. Ticks within one process are serial
and a start never outlives its tick, so a claim of the ticking pid with no
pane at the top of a tick is never in flight: an earlier image left it (a
re-exec), or this one did (a release that failed to journal `run.released`
after `run.claimed`). The bead is
re-read first: a workable bead is handed back with `bd update --status open`
(in hub-worker mode, as a `failed` lease report the hub applies by reopening
the bead), so the next selection places it again, often in the same tick. A
closed or otherwise decided bead is left alone locally; in hub-worker mode the
lease is reported `completed` for a closed bead and `parked` otherwise, and
the hub blocks a bead reported `parked`, so a deferred bead ends up blocked.
A run whose hub lease already has a report queued (`lotan release --run`
while the loop was down) touches no bead: the hub holds it and applies that
report. The run is journalled
`run.released` and the report carries a `released-unspawned` action. A tracker
that cannot answer or refuses the handback is a tick error, and the run stays
claimed for the next tick to retry.
