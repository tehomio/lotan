# Scheduler: Pause

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-focus-ownership-2.md) · [Overview](./scheduler.md) · [Next →](./scheduler.md)

## Pause: stop admitting new work while runs in flight drain

`shachar pause` is an operator switch over admission. A paused fleet starts no
new work — it claims no bead, re-admits no usage-handoff bead and picks nothing
from the [drain list](./scheduler-drains.md) — while everything already running
carries on to its end.
It is how a fleet is wound down on purpose (before a maintenance window, a
release, or a host reboot) without killing a pane or releasing a bead by hand,
and how it is wound back up again without a restart.

The exact grammar, every message and exit code, and the JSON shapes are in the
[CLI reference](../.agents/docs/reference/scheduler-cli.md#pause--stop-admitting-new-work-while-runs-in-flight-drain-shachar-only).
This page is what a pause means.

### What stops

Only admission. A paused fleet's tick:

- claims no bead from the ready queue, and does not read the ready queue at all;
- does not re-admit a bead the [usage throttle](./scheduler-usage-throttle.md)
  owes a resume (resume-first waits; no `handoff.resumed` is journalled);
- picks nothing from any active drain, and starts no pending dashboard Research
  request (its dispatch is part of spawning);
- prepares no worker tab, since there is nothing to put in one;
- reports `paused — no new work is admitted` as the reason selection did not run.

### What keeps running

Every other tick phase, exactly as it runs unpaused: panes are reconciled,
**lost runs are still revived**, blocked and exhausted runs are parked, briefs
are typed, pull requests and completion are refreshed, stalls, wedges and dead
workers are checked, and finished runs are reaped. Finished epics are still
closed on a paused tick, because closing one admits no work (see
[Finished epics are closed](./scheduler-lifecycle-selection.md#finished-epics-are-closed)).
The runs in flight therefore
drain; a pause is not a halt. That is the deliberate difference from the usage
throttle's halt, which also suppresses revive: a pause is the operator saying
"start nothing new", not "stop".

A hand-run `shachar tick` honours a pause exactly as the loop does, and so does
the conductor rotation — they all reach the same admission gate.

### Drains are frozen, not ended

While a fleet is paused, **drains stay set**: a drain keeps its allowances, is
still reported, and simply has nothing picked from it. A drain still ends
itself while paused on every ending it has when unpaused: when its epic is
closed or blocked, when nothing unfinished is left beneath it (for a drain
with a ceiling, nothing unfinished at or above its ceiling), when only held
epics are left beneath it, or when closing an epic in it failed three ticks
running (see [It ends itself](./scheduler-focus-ownership-1.md#it-ends-itself))
— because that ending is a fact about the epic, not a pick. Nor does the
pause stop the scheduler closing a drain's finished epics: it is the paused tick itself that closes them (see
[Finished epics are closed](./scheduler-lifecycle-selection.md#finished-epics-are-closed)).
When the pause clears, the fleet picks from the drains it
finds as it did before.

### Scope

A repository has one fleet and a pause is fleet-wide: `shachar pause` pauses it
and `shachar pause --clear` resumes it. `pause` takes no scope option: a flag
naming one is refused as unknown, with the usage code and nothing written.

- **A scoped pause an earlier release recorded is honoured, then cleared.** A
  `pause.set` carrying a `domain` stops the one fleet exactly as a fleet-wide
  pause does, until it is cleared. `pause --status` lists it as
  `legacy scoped pause <scope> (cleared by pause --clear)`.
- `pause --clear` lifts every pause, the fleet-wide one and any leftover scoped
  one, journalling one `pause.cleared` per scope.
- Setting a pause that already stands writes nothing: the first record wins and
  keeps its time, actor and note.

### Where it shows

- The tick report: one `PAUSED — no new work is admitted (…)` line per pause in
  effect for the fleet, then one trailer — how many runs are in flight, or
  `drained — no run holds a pane` — ending in `shachar pause --clear resumes
  admission`. The tick JSON (`--json` and `reports.jsonl`) carries `pauses`
  directly after `focuses` (the drain entries): one `{scope, domain, set_by,
  set_at, note}` per pause in effect, `scope` `global` (or `domain` for a leftover
  scoped pause, whose `domain` names it), `[]` when the fleet is not paused.
- `shachar status`: one `PAUSED` block per pause, reading `PAUSED, DRAINED` when
  no run holds a pane; `status --json` always carries a `pauses` list.
- `shachar pause --status`: every pause, read-only.

"In flight" counts the runs that hold a pane; a parked run does not.

### Journal records

A pause is a pair of events in the never-archived `_scheduler` journal, folded
into the board in journal order, exactly as the drain list is (see the decision record
[session switches are journal events](../.agents/docs/decisions/scheduler-session-switches-are-journal-events.md)).
Both are appended by the scheduler actor under the `_scheduler` run.

- `pause.set` — data `{domain?: string, set_by: string, note: string}`. The
  command writes no `domain`; an absent or empty `domain` is the fleet-wide
  pause, and a named `domain` is a scoped pause an earlier release wrote.
  `set_by` is the actor that ran the command.
- `pause.cleared` — data `{domain?: string, reason: string}`. An absent or empty
  `domain` lifts every pause; a named `domain` lifts that scope's pause only
  (written once per leftover scope by `pause --clear`). `reason` is the
  `--note`, or `cleared by hand`.

There is no lock: `pause.set` is idempotent in the fold, so two racing `pause`
commands produce two records and one effect.

### Mixed binaries and rollback

- **An older `shachar` ignores `pause.*`.** A loop still running a binary from
  before this change keeps spawning while a newer binary's `status` shows the
  pause. Bring every loop on a state directory onto a release that knows pause
  (`shachar update`, or the release watch) before relying on one.
- **Rollback is a resume.** Rolling back to a binary without pause turns the
  records into no-ops, which lifts every pause. Run `shachar pause --clear`
  before rolling back, or know that the rollback lifts it.
