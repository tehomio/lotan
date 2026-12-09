# Recovery procedures

## Exhausted runs — the first thing you must act on

**Never run a manual tick while a loop is running.**

An `[EXHAUSTED]` run gave up. A bounded loop inside `shachar-build` ran out of
rounds — the verifier refuted three times, CI stayed red five times — or it hit
a fork it had no grant to resolve. A top-level poured workflow's VAR GATE refusal
(`shachar-build` `worktree`, `shachar-research` `claim`, `shachar-deploy` `issue`)
also arrives here: it refused a var its pattern does not admit. A nested pour
refuses silently and reports nothing; its enclosing step owns the pane's end. The
scheduler has culled its pane and parked it: it holds a claim and a worktree, and
(once the cull succeeds) no slot. Unlike a block, **nothing will ever
clear it but you**. These lead the tick report, above even the blocked runs.

The scheduler cannot detect one on its own, so it only ever knows what the pane
told it. Two ways it arrives: the agent's own
`shachar exhausted --reason "…" --at <node>` on its way out, or the net
under an agent that forgot — a `done` whose bead is not closed. The second
carries a thin reason, so expect to read the journal for it. An exhausted run is
**not revived** while it stands; the tick reports `revive-skipped`. Its bead carries
the `needs-human` label and a comment naming the reason and the resume command.

When one shows up:

1. **Read what it said.** `shachar status` for the reason and the node
   it died at, then the run's journal and the pane's own scrollback. The
   worktree is still there on purpose — that is where the evidence is.
2. **Decide whether the bound was the problem or the code was.** A verifier that
   refuted three times usually found something real. Treat its evidence as a
   finding, not as an obstacle: the answer is normally a bead for what it found,
   not another attempt at the same node.
3. **Decide the bead.** If the work needs a person,
   `shachar release --run <bead> --reason "…"` hands the bead back to `open` and
   archives the run; the pane is already gone. Keep the worktree (the default)
   whenever the run got real work done that a retry should not repeat. The
   `needs-human` label the scheduler added is removed by that release too (unless
   you pass `--keep-bead`), so the bead is selectable again once it is back in
   `open`. If the removal is refused, release prints a warning and the label stays
   until a person removes it.
4. **Only retry when something changed.** `shachar exhausted --clear`
   lets the run be revived, and is the right move when *you* fixed the thing it
   ran out on. Clearing it because the fleet has a free slot just spends another
   pane reaching the same bound.

Never `--force` the failed node's bead closed to unstick the run. It stays open
deliberately: that is what holds the gates behind it shut.

## Blocked runs — the other thing you must act on

**Never run a manual tick while a loop is running.**

A `[BLOCKED]` run is not a question you can answer. Its bead needs **another
bead** to land first. The scheduler has culled its pane and parked it: it holds a
claim and a worktree, and (once the cull succeeds) no slot, while having nothing it may legally do. The
tick report leads with these, unsummarised, and they do not clear themselves except in the one case where `bd` says the blocker
went away.

They arrive two ways: the pane's own agent reports one
(`shachar blocked --by <bead> --reason "…"`), or the scheduler notices
it while asking `bd` about each live run every tick. The second is the safety
net — `bd ready` filters blocked beads only at spawn, so a dependency added
after the claim is invisible to everything else the scheduler polls. A blocked
run is **not revived** while the block stands; the tick reports `revive-skipped`.
Inside a worker pane (`$TEVEL_SCHEDULER_RUN` set), `shachar blocked`, `shachar exhausted`
and `done --bead-status <not closed>` refuse (exit 2) a `--run` other than the pane's own, and on a token-spawned
run also refuse without the pane's `$TEVEL_SCHEDULER_SPAWN`. `--clear` and `release` may name any run, so a
pane-hosted supervisor can still clear and release. A person reports another run from a human terminal
(`$TEVEL_SCHEDULER_RUN` unset) with `--human`, journalled as actor `human`; `--human` is refused (exit 2) inside
a pane. This is a guardrail, not authentication: every agent runs as the same OS user, and the token is readable
from the journal, `ps` and `/proc/<pid>/environ`.

When one shows up, investigate before doing anything else:

1. `bd show <blocking-bead>` — what is it, and is it actually open? Read the
   blocked run's journal (`shachar status`) for what the pane said.
2. **Is the blocker workable by the fleet?** If it sits under a drain,
   it is already in the queue and the block resolves itself — say so and
   move on. If it is *not* under a drain (a `needs-human` deploy, say),
   the block will not clear on its own: that is the human's call, so surface it.
3. **Is the block real?** A dependency that is already closed, or an edge added
   by mistake, is a tracker error. Report it; do not edit the graph to unstick
   the fleet — that is the same decision as adding a drain entry, and it is not yours.
4. **Decide the bead.** If the blocker is nowhere near ready, the useful move is
   usually `shachar release --run <bead> --reason "blocked by <id>"`:
   the bead goes back to the backlog, the journal is archived, and the work is
   picked up again when it can actually proceed. The `needs-human` label the
   scheduler added is removed by the release too (unless you pass `--keep-bead`).
   If the removal is refused, release prints a warning and a person removes the
   label. Say why in the
   reason — it lands in the journal and on the bead. The **worktree stays**
   unless you add `--remove-worktree`; leave it when the pane got real work done
   that a later run should not repeat, and remove it when it did not.

You do not need to clear a block that names beads — the scheduler retracts those
itself once `bd` stops seeing them, however they were reported. A block naming
**nothing** is a claim the tracker cannot check, so it stands until the pane's
own `blocked --clear` or a human: an agent knows about blocks nobody wrote down,
and your not finding an edge in `bd` is not evidence against it. Do not retract
one on the agent's behalf.

## Dead workers

**Never run a manual tick while a loop is running.**

Zellij keeps a pane open after the command inside it exits. When that command
was the agent, the pane looks occupied while nothing is happening: the bead
stays `in_progress`, the slot stays held, and — before this existed — nobody
was ever told. The scheduler now detects this itself, on its own evidence (the
worker wrote `worker.finished` / `worker.failed`, its pane is still there, and
its bead is still open), self-heals once, and only escalates to you on repeat.

**A release is the normal case and usually needs nothing from you.** The tick
report carries a `released-dead-worker` action naming the run: its pane was
closed, its journal archived, and its bead handed back to `open` for the fleet
to retry. This can legitimately show up alongside a fresh `spawned` action for
the *same* bead in one report — that is the retry landing immediately, not a
bug.

**Dragging a pane around does not confuse it.** Nothing kills the process
behind a pane you drag out of the slaves tab, so that wrapper keeps running and
eventually writes its own exit into the same journal — after the scheduler has
already respawned a replacement. Each spawn carries a **spawn token** into its
wrapper, which stamps it on everything it writes, so an exit is matched to the
wrapper that made it rather than to whatever came last: the abandoned wrapper
cannot cull the fresh agent. If you drag the original pane back in (having
closed the duplicate), the scheduler re-adopts it and picks its identity back
up from the pane, so that agent's own death is still noticed and released
normally. See [`docs/scheduler.md`](../../../../docs/scheduler-safety-resources-1.md#dead-workers).

**If `bd` itself is down when the release would happen, nothing strands.**
The pane still gets culled, but the journal is only archived and the death
only tallied *after* `bd` confirms the handback — so a `bd` call that fails
leaves the run's journal in place and the bead however `bd` last had it,
normally still claimed. No `released-dead-worker` action shows up for that
run this tick; instead you will see it marked `lost` next tick, with a fresh
agent revived onto the very same bead. That is deliberate: retrying a bead
`bd` would not let go of beats stranding it.

**A refused *block* is the exception — it does not get retried.** Retrying is
the very thing the circuit breaker exists to stop, and it would run forever
with the attempt count frozen (the tally is written after the `bd` call that
failed). So when `bd update --status blocked` fails, the scheduler marks the
**run** blocked instead — a `blocked` action naming the failed call and the
command that ends it. Nothing respawns onto it and nothing releases it; it
keeps its claim, its worktree and its journal until you deal with it. The
question is still raised, so `[NEEDS INPUT]` still appears.

`bd` writes a block's note *before* its status change, so the bead is left
carrying a note for a block that never happened — naming a journal this path
never archives, and prescribing `bd update <id> --status open`. **Do not follow
that note.** The scheduler leaves a correction directly beneath it saying so:
the stranded run still holds the claim, so an `open` bead is selected by
nothing while reading `open` to `bd ready` and to you. To put the bead back in
play, fix the cause, run `shachar release --run <id>` (it hands the
bead back *and* archives the run, and removes the `needs-human` label the park
phase added; a label that was already on the bead before parking stays, and you remove it).
If that removal is refused, release warns on stderr and you run
`bd label remove <id> needs-human` yourself; `--keep-bead` would keep the label.
Do not rely on that label to exclude the bead from drain selection. To keep it out of the queue, set it blocked
by hand. The strand is loud on the tick it happens and quiet after that: the
lasting signals are the `BLOCKED —` section, the `[BLOCKED] [NEEDS INPUT]`
markers, and the unanswered question.

**A bead somebody else parked is never handed back.** A release *is*
`bd update --status open`, so if the decision-time re-read finds the bead in
any status other than `open`/`in_progress` — a person set it `blocked` or
`in_review` while the pane was running — the phase reports it and skips. You
will see a tick error naming the run, the status, and
`shachar release --run <id> --keep-bead`, which is how you end the run
without touching the bead. Expect it every tick until you do.

**On the Nth death (default 3, under `[guardrails] dead_worker_attempts`) the
bead is blocked instead of released.** This is a `bd` status change
(`bd update <id> --status blocked`) — a different fact from the `[BLOCKED]` run
marker described above, which is a pane reporting a dependency. A
status-blocked bead has no run behind it at all; it simply leaves the queue,
because `allowed_statuses = ["open"]` already excludes anything not `open` —
no new selection rule was added for this. The `bd note` the scheduler leaves on
it names the exit code, the attempt count, and where every failed run's
journal was archived to, and **that is also the scheduler's `[NEEDS INPUT]`
question** (see [Human input](../../shachar-scheduler.md#human-input)): read the archived journals the
note points at, then either fix the cause and `bd update <id> --status open`,
or leave it blocked.

`dead_worker_grace_seconds` (default 120.0) is how long a worker may sit exited
before this trips — `0` disables the whole phase. `dead_worker_attempts`
works differently: it has **no** "off" value, and the config loader refuses
anything below `1` outright (`guardrails.dead_worker_attempts must be at least
1`) rather than quietly reading `0` as "block on the first death". If you want
dead workers released indefinitely without ever blocking, raise the attempts
threshold high; `0` will not load.

## Stalled panes

**Never run a manual tick while a loop is running.**

Something to act on, deliberately without an ordinal: `[NEEDS INPUT]` (see
[Human input](../../shachar-scheduler.md#human-input)) calls for you just as directly, so numbering only
some of the markers would claim a queue that does not exist.

A `[STALLED]` marker means the agent in that pane is not doing anything: it has
not journalled anything for a while, and its screen has stopped changing. Unlike
`[NEEDS INPUT]` and `[BLOCKED]`, nobody reported it — the scheduler worked it
out from the outside by reading the pane's screen, never focusing it and never
typing into it. That also makes it the one attention marker that can be
**wrong**: it is an inference, not a fact somebody attested to, so treat it as
"go and look," not as a guaranteed diagnosis. In particular it cannot tell a
frozen agent apart from a pane sitting on a long shell command that prints
nothing — both are quiet with a still screen. What normally keeps a working
pane unmarked is the generous grace, plus the fact that a real harness repaints
its footer; neither is a guarantee the scheduler enforces.

What to do: go look at the pane. If its agent really is frozen — waiting on a
permission prompt, or a question with nowhere to send the answer — decide
whether to nudge it, kill it, or leave it; the scheduler will not do any of
those for you. If it turns out to be fine (mid-repaint, or the marker is stale
for a reason you can see), interacting with the pane is enough — the scheduler
clears the marker itself on its next tick once the screen moves.

What **not** to assume:

- it is not a failure — the run still holds its claim, its bead, and its
  worktree, exactly as it did the tick before;
- there is no `stalled --clear` command, and you do not need one — a stall
  re-derives itself every tick, so it also retracts itself every tick, the
  moment the evidence for it goes away;
- the scheduler will still revive that pane if its process actually dies; a
  stall does not park the run the way a block or an exhaustion does, so revive
  and reap go on as usual.

## When the loop's own ticks are failing

Something to go and look at, deliberately without an ordinal, for the same
reason [Stalled panes](#stalled-panes) has none: a `TICK FAILED` line on the
loop's own output is not a run you can triage, it is the supervisor itself.

`TICK FAILED` means an exception is coming out of the reconcile loop's own
phases, not out of any agent's work — the fleet's panes are untouched and still
hold their claims exactly as before, but nothing is being culled, spawned, or
retitled until it stops. `shachar status` names when the failing episode started
and with what (its *first* error, not necessarily the current one); the full
traceback is on the loop's own stderr, printed once when the episode opened
rather than once per tick, and never in `status`. A successful `shachar tick` by
hand clears the block, but **never run a manual tick while a loop is running**. The fix is to fix the scheduler, not to restart the pane
fleet — a running `loop` runs a bug fix only once a release carrying it is
installed and the loop re-execs onto that binary between ticks (see [Reloading
its own code](../../../../docs/scheduler-recovery-reload-2.md#reloading-its-own-code)). Nothing here
needs a manual restart once the cause is addressed and released.

## When something is lost

Panes outlive the process that made them, so recovery is a first-class flow
rather than an error path:

- `shachar status` — what the journals say, with no side effects;
- `shachar adopt --pane terminal_12` — re-marry a pane to its run
  (the bead id is read from the pane title; `--run` overrides);
- `shachar release --run <bead> --reason "…"` — give up on a run: close
  its pane, hand the bead back to the backlog, archive the journal.

Only when no loop is running, a tick with `--no-revive` diagnoses without
reviving lost panes. It can still admit new work and perform other tick mutations.

