# Scheduler: Pane State (part 2)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-pane-state-1.md) · [Overview](./scheduler.md) · [Next →](./scheduler.md)

## When a tick throws

A `loop` is the process that keeps the whole fleet reconciling, so an
unhandled exception inside a tick used to end it — silently, with every pane
left looking healthy while nothing was culled, spawned, or retitled ever
again. A tick that throws now survives: it is reported in place of that
tick's report on stdout, its full traceback goes to stderr once per failure
episode, and the loop retries on the next tick. The report keeps the loop's stdout invariant of
exactly one document per iteration — a normal report, or this in its place.

Under the [conductor](scheduler-conductor.md#one-conductor-one-fleet), the one
fleet has one `TickHealth` instance, one failure episode and one
`scheduler.tick_failed` / `tick_recovered` pair, and `status` reports that
episode. The records carry a `domain` key, written empty.

The one exception is deliberate, and **what decides it is whether the failure
ever heals, not the kind of exception and not how the process was started**: a
loop that has completed a tick survives anything; a loop that has never
completed one is given `health.UnhealedTickLimit` tries (three) and then
gives up. The failures that reach that bound — started outside zellij, an
unusable state dir, `bd` missing from `PATH` — can never heal in-process, so
swallowing them would trade an instant, legible exit for an infinite loop that
never reconciles and never says why. The fatal throw is journalled the same way
as any other, then returned: a fatal error from the
conductor is printed as `shachar: <msg>` on stderr and exits 2 (`conductError`,
`internal/cli/conduct.go`; `exitError` is 2 in `internal/cli/main.go`), and
`config.Program` supplies the `shachar` prefix.

The bound is doing two jobs at once, which is why it replaced a two-term
condition:

- **A first tick that merely stumbles is survived.** An operator relaunching by
  hand after a crash, which is what [adopt and revive](scheduler-pane-state-1.md#adopt-and-revive) exists
  to make safe, meets a full fleet of live panes still holding claims; a
  transient `bd` lock on that loop's first tick must not abandon them. Two
  retries covers a lock or a hiccup. A loop that [re-execs into edited
  source](scheduler-recovery-reload-2.md#reloading-its-own-code) is the same case for the same reason, and
  needs nothing carried across the exec to say so — which matters, because a
  marker set just before an `execv` that then *fails* is a marker the process
  keeps and leaks into every pane it spawns afterwards.
- **A first tick that never heals still dies, promptly.** At the default
  interval three tries bounds an unstartable loop to about a minute, and it is
  loud the whole way: each survivable try prints its failure record.

**The board deliberately does not decide this.** `Board.active` reads as "still
occupying a pane slot", but it is journal-derived lifecycle, not pane liveness:
a fleet killed with the machine leaves its `run.claimed` records unreaped, so
after a reboot a dead fleet reads as a live one. Deciding fatality from it made
a relaunch outside zellij — the crash-recovery move, the exact case the exit is
for — spin forever under the production `--max-ticks 0`. Nor can pane liveness
be asked for instead: outside a zellij session there is nothing to ask. Whether
this process has ever once worked is the one thing it can answer without
trusting anything, so that is what it asks.

A loop that has worked once is never killed by a run of failures, however long:
with an empty drain list the board legitimately holds no active run for hours, and
that idle process is still the supervisor that will spawn the next run and reap
the panes when the outage ends.

A failing episode is journalled once, not once per tick — `scheduler.tick_failed`
on the first failure, `scheduler.tick_recovered` on the tick that completes a
run of `health.RECOVERY_TICK_LIMIT` (three) clean ticks in a row — because
appending to the journal re-reads and re-writes the whole file, and the
`_scheduler` journal is never archived; an event every tick would make it
grow, and every replay of it, without bound. **The stderr traceback is
bounded the same way**, on the same arithmetic: at the default interval an
overnight failure would otherwise print about 2,880 of them. The current
one-line error is still on stdout every single tick. The accepted cost: if
the error changes partway through an episode, the journal and the traceback
both keep the first one.

One good tick used to be enough to close the episode, which meant a tick that
alternates fail, succeed, fail, succeed closed and reopened one every cycle
and wrote about one event pair per tick — the exact growth this bound exists
to prevent, measured at 100 events for 50 alternating cycles. The episode now
closes only after three clean ticks run in a row, so successive
`scheduler.tick_failed` events are at least four ticks apart for any failure
pattern within a single, uninterrupted loop process — the two things that end
an episode without being a failure pattern are listed below, and both happen at
human frequency. Under strict alternation the
whole flapping stretch is one episode. The cost: a genuinely recovered loop
is reported recovered up to three ticks late — **about ninety seconds at the
default 30-second `--interval`**, and three times whatever interval you set —
and `status` keeps showing `SCHEDULER FAILING` for that span. **Expect that
delay after fixing whatever was breaking the ticks; it is not a sign the fix
did not take.** Erring toward "still failing" is the safe
direction, and it is strictly more legible than before, since a flapping
fleet used to read as healthy to anyone who checked `status` just after one
of its good ticks, the last event on record being a recovery. A recovery
written by the loop carries `failures` out of `ticks` — how many of the
episode's ticks failed out of how many it spanned — so a cold reader can tell
a loop that was down solid from one that flapped. A recovery written by a
hand-run `tick` carries neither number honestly and does not pretend to: it
counted nothing, so it records `failures: 0` and no `ticks` field at all, and
the missing field is how a cold reader tells the two emitters apart.

This is deliberately **not** a fifth pane/tab marker alongside `[NEEDS
INPUT]`, `[BLOCKED]`, `[EXHAUSTED]`, and `[STALLED]`. Those four are all
facts about a *run*, stamped onto that run's own pane and tab at the retitle
phase. A failing tick has no run and no pane — it is the phase machinery
itself throwing, before any run-shaped work happens — so it belongs instead
to the family `scheduler.started` / `scheduler.reloaded` /
`scheduler.reload_refused` already recorded against the never-archived
`_scheduler` run.

The durable half surfaces on `shachar status` as a `SCHEDULER
FAILING` block. That block is journal-derived, so it names the episode's
*first* error, not necessarily the current one — the live error only ever
reaches a human via the running loop's own stdout. It stays up through a
flap, not just a solid outage: the episode now spans a flapping loop's good
ticks too, so the block does not clear until the loop has genuinely settled.

Two things other than a recovery end that episode. Both are deliberate, both
exist because `TickHealth` is per-process and a process that dies while failing
never writes `scheduler.tick_recovered`, and — the part that matters for the
bound — both happen at the frequency an operator does things, not at tick
frequency, so neither can make the journal grow per tick:

- **A new loop starting.** A healthy successor would otherwise read as failing
  forever. A second, unrelated loop starting elsewhere clears the marker too —
  but that is not permanent: a loop whose marker was cleared out from under it
  re-opens one on its very next failing tick, because the once-per-episode
  suppression is conditioned on the board still showing the episode, not on
  this process's memory of having opened it. The re-opened episode counts from
  zero, so its `failures`/`ticks` describe the same span its timestamp does.
- **A hand-run `shachar tick` that returns.** This is the runbook's
  next move after a loop dies mid-episode, and without it that move could
  succeed indefinitely while `status` kept insisting nothing was being
  reconciled — false in exactly the recovery path the signal exists to serve.

A board the loop **cannot read** is deliberately not a third. The suppression
is conditioned on the board still showing the episode, and reading a board that
will not load as "no episode" writes a `scheduler.tick_failed` on every failing
tick until it loads again. So the loop distinguishes "no episode" from "cannot
read" and treats the second as *still open*: the episode's first failure is on
record either way, the one-line error still reaches stdout every tick, and a
board nobody can read is not one anybody is reading the marker off.

That window used to have no upper bound. A single line whose number fields were
the wrong shape — a `seq` that is a string or a list, or anything JSON parses as
infinity — made the read throw *forever* while appends kept succeeding, so the
journal grew while nothing could load it. The reads now step over such a line
the way they always stepped over a torn one, so what is left is mostly a
permission or device failure on the state dir: real, but transient.

Repeated failure never stops the loop, and never backs off: the interval is
the operator's own number, and multiplying it silently is the same move as
clamping a bad one, only worse, since the loop's own self-heal
([reloading its own code](scheduler-recovery-reload-2.md#reloading-its-own-code)) runs once per iteration
too. Nothing here is a question either — there is nothing for a human to
answer that would make the phase machinery stop throwing.

