# Scheduler: Input Failures (part 3)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-input-failures-2.md) · [Overview](./scheduler.md) · [Next →](./scheduler-usage-throttle.md)

## Wedged panes

The check is `internal/limits.ScopeMemory` and
`internal/scheduler.checkMemoryWedges` (see also
[`internal/limits`](./scheduler-package-notes.md#internallimits)).

A stall is an *inference* and its own section says so at length. This is the
one pane failure the scheduler can **measure**, and it is the reason a pane can
be `[STALLED]` while being neither stopped nor busy.

`MemoryHigh` is safe to cross because the kernel reclaims the excess and lets
the pane keep working. That guarantee has a precondition: **the excess has to
be reclaimable.** Under `MemorySwapMax=0` it need not be. Anonymous pages and
tmpfs pages both have exactly one place to go — swap — so forbidding swap pins
both, and only file-backed page cache stays droppable. When what cannot be
reclaimed already meets `MemoryHigh` on its own, no reclaim can bring
`memory.current` under the ceiling. The kernel then parks the task in
`__mem_cgroup_handle_over_high` **indefinitely**, every allocation on the host
queues behind it in direct reclaim, and nothing ever resolves it: `memory.high`
does not kill, so with `memory_max` empty the pane never dies. `memory.events`
reads a climbing `high` against `oom_kill 0`.

That is not hypothetical — it is bead `tevel-pv6gr`, where a pane sat wedged for
14 hours holding 7.8 GB and the beads lock while the host ran at 55% memory
pressure and `pgscan_direct`/`pgsteal_direct` sat at 3096:1.

Each tick, for every active run, the scheduler reads that run's own scope —
named deterministically from its run id and spawn token — and writes
`run.memory_wedged` when the arithmetic is unsatisfiable:

```
swap forbidden for the scope  AND  (anon + shmem) >= MemoryHigh
```

**Anonymous memory counts, and that is the part that decides real cases.**
"Unreclaimable *shared* memory" reads as `shmem >= MemoryHigh`, and that test
would have stayed quiet through the entire incident above: the pane held
7993 MB of shmem against an 8192 MB ceiling. Adding its 557 MB of `anon` gives
8550 MB, which is over — and which is why it could never come back down.

Deliberately **not** "is currently over the ceiling". Being over `MemoryHigh`
with pages left to shed is ordinary throttling and is exactly what the knob is
for; flagging that would fire on every busy pane.

Three things it does not do:

- **It does not infer.** No grace, no settle gap, no screen sample — the
  arithmetic settles it, so there is no equivalent of the stall check's
  "cannot tell a stopped agent from a quiet one" caveat.
- **It does not act.** No kill, no raised ceiling, no deleted scratchpad. What
  to do about a wedged pane is a judgement about work in flight; this makes the
  fact legible so somebody can make it.
- **It does not conclude anything from an unreadable scope.** A collected
  scope, or a host with no delegation, is *unknown* — never "recovered".
  Retracting on an unreadable scope would clear the latch on precisely the pane
  whose cgroup is in the worst shape, then re-arm it next tick.

Written once per episode rather than once per tick, on the same reasoning
as `scheduler.tick_failed`: each append re-reads the journal under a lock to
compute the next `seq`, and a wedge lasts until somebody intervenes.
`run.memory_recovered` retracts it, and a respawn clears it outright — the fact
describes a *scope*, and a new pane gets a new one.

The check is off, not degraded, on any fleet without `[worker.limits] cgroup`:
no scope means no ceiling, so nothing can become unsatisfiable. The cure for
the common cause is
[Keep worker scratch off tmpfs](scheduler-safety-resources-3.md#keep-worker-scratch-off-tmpfs).

