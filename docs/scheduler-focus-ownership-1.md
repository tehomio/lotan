# Scheduler: The Drain List at Tick Time (part 1)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler.md) · [Overview](./scheduler.md) · [Next →](./scheduler-focus-ownership-2.md)

## The drain list at tick time

The drain list is the only source of work for the fleet, apart from a pending
dashboard Research request a human requested for that one bead. This page is what
the scheduler does with the list on every tick: how a bead is admitted under a
drain, how a ceiling narrows an epic drain, the journal events and their fold,
and how a drain ends. [`scheduler-drains.md`](./scheduler-drains.md) is the
operator reference for the drain list, ordering, one-bead drains and the
`lotan drain` commands; it is not restated here. Drains are changed only
through those commands, driven by the [`lotan-drain`](../.lotan/skills/lotan-drain.md)
skill. Nothing enters the list automatically except an accepted `planning-pr`
Research epic, enrolled on completion unless the requester opted out.

Each tick resolves every entry once, against one tracker listing (see [the
subtree comes from the tracker](#the-subtree-comes-from-the-tracker-not-from-bd-ready)),
before any bead is selected. Resolution closes the epics the drains finished,
ends the drains that are done, and prints the tick's `drains:` block. It runs
outside the free-slot and pause checks, because closing a finished epic or
ending a drain admits no work. Each entry is ranked by its own `bd` priority read
fresh, strictly and work-conserving, with equal priorities splitting the fleet
fairly (see [Ordering](./scheduler-drains.md#ordering)); a restart loses
nothing, because the order is derived from the board and the tracker each tick.

### The journal and the fold

Drain entries are journal events on the shared `_scheduler` run. The event names
keep the `focus` vocabulary so that a journal written by any release of this
change folds on any other. As the folding code reads them:

| Record | Data | Folded as |
|---|---|---|
| `focus.set` | `{epic, set_by, note, trace_id, mode:"add", max_priority?}` | add an epic drain, with ceiling `max_priority` when it is an integer 0–4 (absent, null, out of range, non-integer or a string: no ceiling); no-op if already a drain |
| `focus.set` one-bead | the same plus `drain_kind:"bead"` | add a one-bead drain; `max_priority` is not read. A missing or unknown `drain_kind` folds as an epic drain |
| `focus.set` update | `{epic, set_by, mode:"add", update:true, max_priority?}` | replace only that epic drain's ceiling (absent `max_priority` removes it), keeping its place, setter, note and allowances; no-op for an entry that is not an epic drain |
| `focus.set` (legacy, no `mode`) | `{epic, set_by, note, trace_id?}` | an epic drain that replaces the whole list and drops every allowance |
| `focus.bead_allowed` | `{bead, epic, set_by, note}` | attach to the entry `epic` if active, else ignored |
| `focus.bead_allowed` (legacy, no `epic`) | `{bead, set_by, note}` | attach iff exactly one entry is active |
| `focus.cleared` named | `{epic, reason, kind, above_ceiling?}` | end that entry (ignored if not active); a ceiling drain's retirement carries the integer `above_ceiling` |
| `focus.cleared` bare | `{reason, kind}` (no `epic` key) | end every entry |

So every `focus.set` written before one-bead drains existed, legacy replace
events included, folds as an epic drain with its ceiling and allowances
unchanged. The ceiling keys are safe to roll back over: a binary that predates
them folds an update for an active drain as a no-op and ignores `max_priority`,
so it reads a ceiling drain as a ceiling-less one. The one residual window: a
`focus.cleared` for that epic landing between an update's locked re-read and its
append (the clear paths do not take the admission lock) leaves an update that
such a binary folds as a plain add, reviving the drain without a ceiling.

Adding an entry takes an exclusive blocking `flock` on `<state_dir>/focus.lock`
(under `default_state_dir` unless overridden), so concurrent adds serialize:
the board is re-read under the lock, and that re-read decides whether the add is
an addition, a ceiling update of a drain the epic already is, or a refusal. An
overlap is decided through the `bd` parent chain in both directions, for up to
16 ancestors; past that it is decided by unfinished-subtree membership, the
resolver the scheduler uses. The tracker work (`bd show`, overlap checks, the
member listing) runs before the lock, and a command that still sees new drains
after its rounds re-checks them under the lock once, so the lock is held only for
a board re-read and an append. If it cannot be acquired the command fails with
`lotan: store: focus lock <path>: <err>` and journals nothing; binaries
predating the lock do not honour it. Removing an epic drain and `drain allow`
take no lock.

### A drain with a priority ceiling

`lotan drain add <epic> --max-priority N` (an integer 0–4; there is no `pN`
form) gives an epic drain a ceiling: it works the epic's high-priority work and
leaves the rest. A drain without a ceiling is unchanged by everything below — it
works every priority, pulls nothing in, and retires and reads as usual. A
one-bead drain takes no ceiling.

A ceiling drain owns two kinds of bead:

- **Within the ceiling** — the unfinished, non-epic beads of the epic's
  subtree whose **own** priority is N or better. A sub-epic's priority is
  ignored: a P1 task beneath a P4 sub-epic is within a P2 ceiling. A bead with
  no priority is above every ceiling.
- **Pulled in** — every unfinished bead that blocks a within-ceiling bead,
  directly or through a chain of blocking dependencies, inside or outside the
  epic. A blocker missing from the unfinished listing counts as satisfied, and
  the walk is cycle-safe. A pulled-in bead ranks at the better of its own
  priority and the best priority of the within-ceiling work it transitively
  unblocks, so a P3 blocker of a P1 bead ranks P1.

The rest of the subtree — non-epic beads above the ceiling that block nothing
within it — is refused with `above drain <epic>'s ceiling P<N>`, never as
outside the epic. The tick's `drains:` block shows each ceiling drain's ceiling,
how many beads it leaves above it and each blocker pulled in from outside.

**Pull-in never crosses into another drain.** A bead in another active drain's
own epic subtree is never pulled in: the walk stops there and does not traverse
through it, so that bead stays with its own drain. This is decided by natural
subtree membership, whatever order the drains were added in. A blocker outside
every drain's subtree that two ceiling drains both pull in is worked by the
earliest-added of them.

Every floor in the table below holds for a pulled-in bead exactly as for a
subtree bead: a `no-auto` blocker is withheld until allowed, a held or `blocked`
bead is refused, and so on. `lotan drain allow` accepts a pulled-in bead that
is a member of exactly one active drain and attaches the allowance to it; a bead
pulled in by more than one drain is refused with exit 2 and nothing written.

**Re-adding is an update.** Adding an active epic drain again journals the update
event above: it replaces only that drain's ceiling, and keeps its place, setter,
note and allowances (`drain add` documents the refusals).

**Retirement.** A ceiling drain ends when nothing within its ceiling is left
unfinished under its epic, even with beads above the ceiling remaining. The tick
journals `focus.cleared{epic, kind:drained, above_ceiling}` — the count of
non-epic subtree beads above the ceiling that are not pulled in — and reports
`focus-cleared` with the reason `nothing unfinished at or above P<N> is left
under it; <k> bead(s) above the ceiling left untouched`. Other drains stay
active. A ceiling drain leaves its epic open while work above the ceiling
remains beneath it, and closes it once none does (see [Finished epics are
closed](./scheduler-lifecycle-selection.md#finished-epics-are-closed)).

### Membership is the whole opt-in

A bead is admitted when it is a member of a drain: the epic's subtree, for a
ceiling drain the within-ceiling beads and the blockers they pull in, or the
named bead of a one-bead drain. Naming it is the override of the ordinary label
policy, made once, deliberately, with the epic in front of the person making it.
`auto` is inert and `domain:*` labels are data, so neither is read. The rest of
the ready beads are not merely outranked, they are not selected at all: a fleet
told to drain an epic that kept picking up unrelated beads would not be draining
anything.

Under a drain, "no candidates this tick" therefore usually means *the epic's
remaining work is waiting on its own blockers*, not *there is nothing to do*, and
the tick's `drains:` block (one line per entry) distinguishes the two so an idle
drain is not read as a stalled fleet. Its workable count comes from selection, so
a tick that never reaches selection (every pane in use, no spawn slot granted,
the worker command unset, a guardrail refusing every spawn, or a pause) prints
`workable not evaluated (<reason>)` in place of the count, rather than a
`0 workable now` that would read as the idle drain above.

What a drain does and does not waive:

| Refusal                                    | Under a drain | Why                                                        |
|--------------------------------------------|---------------|------------------------------------------------------------|
| `waiting`, `needs-human`, `paused`, …; `[selection] exclude_labels` | waived | statements about the ordinary queue, overridden by naming the drain |
| A priority cutoff                           | none exists   | priority only ranks the drain, oldest-first within a priority |
| The drain's own ceiling, when set           | **applied**   | admits only beads at or better than it, plus their pulled-in blockers |
| Subtree depth                               | any depth     | the whole subtree is in scope, with no expansion pass       |
| `no-auto`                                   | **held**      | see below                                                  |
| `needs-spec`                                | **held**      | no published contract until Research merges its plan        |
| Molecule membership                         | **held**      | the run that poured it owns its steps                      |
| A bead another run already holds            | **held**      | two agents, one worktree, one branch                       |
| The epic itself, and any sub-epic           | **held**      | a container is not work; the drain is what is beneath it   |
| `blocked` or `closed` status                | **held**      | see below                                                  |
| `never_unattended`; `require_worktree`     | **held**      | guardrails are not selection policy                        |
| An unsatisfied blocking dependency, including one written only in the description's dependency section | **held** | candidates still come from `bd ready`; a prose-only one is refused by selection |

### `no-auto` still needs a human, per bead

The one asymmetry, and it is deliberate. Every other exclusion says "not this,
for now" about the ordinary queue. `no-auto` is somebody having looked at **that bead**
and said *not without me* — a narrower statement than "work this epic". So adding
the epic does not overturn it.

Those beads are not refused; they are **withheld**, reported every tick under
`AWAITING YOUR WORD` with the exact command that releases each one, and released
only by name:

```sh
lotan drain allow tevel-4rr.9
```

`drain allow` attaches the allowance to the entry whose unfinished subtree
contains the bead and refuses, with exit 2 and nothing written, a bead inside no
drain. A bead beneath more than one drain belongs to the earliest-added one; that
is the drain an allowance attaches to, and the scheduler applies the same rule.
A blocker a ceiling drain pulls in from outside every subtree is allowed under
that drain when exactly one drain pulls it in (see [A drain with a priority
ceiling](#a-drain-with-a-priority-ceiling)). An allowance ends with its own
drain and is unaffected by another drain being added or removed — given for this
drain, not for that bead forever. Naming a bead as a one-bead drain is its own
consent and needs no allowance.

### `blocked` and dependencies are not waivable

Two of the held rows above are worth the reasoning rather than the rule:

- **`blocked` is the dead-worker circuit breaker's whole mechanism.** After
  `guardrails.dead_worker_attempts` deaths the scheduler sets exactly that
  status and then *clears the tally*, so the block is the only durable trace
  that the bead is hopeless. Waiving it under a drain would hand the bead back,
  burn another N panes, block it again, clear the tally again, and repeat
  forever — the precise runaway the breaker exists to stop. Reopening it
  (`bd update <id> --status open`) is a decision with the failures in front of
  you, which is the point.
- **Dependencies are never waived, and that is the feature.** Candidates come
  from `bd ready`, so a child waiting on its blocker waits. An epic's phases
  usually depend on each other, and a mode that handed out phase 5 while
  phase 4 was unwritten would not be draining anything. The drain therefore
  proceeds in dependency order, picking up each phase as the one before it
  lands.

### The subtree comes from the tracker, not from `bd ready`

Membership is resolved against `bd`, not by reading `parent` off the ready
batch. That is load-bearing: an epic with unfinished children is not itself
ready, so a **grandchild** whose intermediate sub-epic is absent from the batch
could never be recognised as a member from the batch alone. Resolving it out of
band is also what makes a drain recurse to any depth for free — there is no
expansion pass, only membership.

The shape of that query matters. It is **one** `bd list --json --limit 0` — the
whole unfinished list, each bead carrying its `parent` — followed by a
breadth-first walk in memory, rather than one `bd list --parent` per node. (The
hub dashboard's drain view and `lotan drain status` read every drained tree with
a fixed two `bd list` calls, however many drains; see
[Hub dashboard](scheduler-web.md#running-it). The tick keeps this single unfinished
listing.)
A tick resolves membership for every active drain from that one listing, shared by
all of them (`beads.Listing`; `lotan drain add` likewise lists once per
command, shared by its overlap checks, the admission re-checks and member count),
and a per-node query costs ~1.4s against this database: a twenty-bead epic would
have spent an entire poll interval deciding what it was allowed to work.
`--limit 0` is equally load-bearing, because `bd list` defaults to 50 and the
beads past that cut would simply be invisible — a drain would call itself
complete with work still under its epic. The walk carries a seen-set, so a parent
cycle terminates instead of hanging the tick. A one-bead drain needs no listing:
its scope is the one bead, read with `bd show`.

### It ends itself

A drain is durable journal state, so nothing but a tick could retire it — and a
fleet left pointed at a finished epic would refuse every other bead until
somebody noticed. Each drain ends on its own while the others carry on. Every
ending is journalled and reported as a `focus-cleared` action rather than applied
quietly:

- the epic itself closed, by the scheduler or by a person, or its status is
  `blocked` or `closed`;
- nothing unfinished is left beneath it — for a ceiling drain, nothing
  unfinished within its ceiling, reported with the count of beads above it
  left untouched (see [A drain with a priority ceiling](#a-drain-with-a-priority-ceiling));
- only held epics left (`no-auto`, `needs-human` or an active OpenSpec
  change; the reason names them, as
  `only held epics are left under it: <ids>; <epic>: <cause>`), so a drain
  held by an active OpenSpec change ends here too;
- closing an epic in it failed three ticks running (the epic is labelled
  `needs-human`);
- for a one-bead drain, the bead closed (`bead closed`) or no longer exists
  (`bead not found`).

Before it ends, an epic drain closes its finished sub-epics bottom-up and then its
epic if finished, each journalled `epic.closed` with `focus_epic` and reported as
the tick action `epic-closed`; a ceiling drain leaves its epic open while work
above the ceiling remains. The retry and `needs-human` rule is in [Finished epics
are closed](./scheduler-lifecycle-selection.md#finished-epics-are-closed). Once the
last entry has ended, the report says the drain list is empty and nothing will be
admitted.

A pause (`lotan pause`, see [Pause](./scheduler-pause.md)) freezes a drain's
picks without ending it: while the fleet is paused nothing is picked from the
drain, the drain stays on the list with its allowances, and it still ends itself
here when its epic finishes.

A `bd` failure is deliberately **not** one of them. An epic that cannot be read
right now is not an epic that is done, and ending a drain on a transient tracker
error would silently drop its work from the list. The tick reports the error,
keeps that drain, and selects nothing for it that round. If the tracker listing
was read, the drain still claims the beads it shows beneath the epic, so a later
drain overlapping that subtree does not take them that round. A failed `bd show`
leaves the other drains resolving normally, apart from the beads the unreadable
drain keeps; the listing is shared, so a failed listing selects nothing for any
drain that round.

### Scope and ownership

The drain list is folded out of the shared `_scheduler` journal, alongside the
ignore list and the per-bead attempt tallies: it is a decision about the
**fleet**, not about one run. The repository has one fleet, which owns every run
(see [Run ownership](scheduler-focus-ownership-2.md#run-ownership)), and
`exclude_ids` sees the full board, so a bead a run already holds is refused as
"already has a run" rather than double-claimed.
