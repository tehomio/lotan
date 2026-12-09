# Scheduler: Safety Resources (part 2)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-safety-resources-1.md) · [Overview](./scheduler.md) · [Next →](./scheduler-safety-resources-3.md)

## Permissions: the drain list is the grant

Worker panes run with their harness's permission prompts **bypassed** — an agent
that stops to ask about every file write cannot run unattended. The scheduler
session itself does **not** run that way.

There is deliberately **no launch-approval gate**. Adding an epic or a bead to
the [drain list](scheduler-drains.md) is the permission: a human decided, once,
with the work in front of them, that it may be worked unattended, and nothing
enters the list automatically. A spawn-time prompt would be that same decision
asked a second time with less context — and a prompt that fires on every bead is
a prompt that gets waved through, which is worse than no prompt at all. The
authorization lives where the decision was actually made.

There are no per-run grants either, and no `[permissions]` config section. The
[`shachar-build`](../.shachar/workflows/shachar-build.md) workflow a pane runs is autonomous by
construction: it merges its own pull request, closes its own bead, tears down its
worktree, performs whatever deploy its change requires, and spawns, each as a
direct subagent, the personas its steps name. Those are properties
of the workflow, not switches set here — a knob build no longer reads would be a
lie in a config file. The `{grants}` placeholder a worker command may use is a
fixed sentence stating that contract, not configuration.

**Deploys are in scope for the fleet**, for the same reason the drain list is
the grant: a bead admitted by a drain is already scoped and accepted, and that
acceptance covers the rollout the bead implies. Refusing every deploy would
only mean the fleet ships code that never takes effect. (A `deploy`-labelled bead
is a runbook for the shachar-deploy skill. Selection judges it by the ordinary
gates alone, and the Build command a pane runs hands it to that skill. A deploy
bead whose `deploy_run` metadata names an active run is skipped as owned by that
run; that skip only sees this scheduler's own board (a human-filed deploy bead
is never owned, and another host's run is invisible), so Build files every
deploy bead it is about to run itself `no-auto` until its deploy run ends; and a `deploy`-labelled epic admits no children — see
[selection](scheduler-lifecycle-selection.md#selection-the-drain-list-then-veto).) Work that must wait for a
maintenance window, or that wants a person at the console, is kept **out of the
drain list** — a `no-auto` bead under an epic drain stays withheld until
[`shachar drain allow`](scheduler-drains.md#shachar-drain-allow) names it —
rather than admitted and then blocked. An unattended deploy still halts at every
destructive or irreversible checklist item, so the riskiest step is gated by the
thing that would actually perform it rather than by a label.

### Guardrails

These are backstops, not a second opinion on a drain: they veto drain work. They
bound what may be handed to a prompt-free agent at all, whatever the drain list
names:

| Guardrail | Default | What it prevents |
|---|---|---|
| `require_worktree` | on | pointing a bypass-permission agent at the primary checkout. With worktrees disabled, the scheduler refuses to spawn at all |
| `never_unattended` | `destructive`, `secrets` | beads whose blast radius wants a person at the keyboard — refused under an epic drain or a one-bead drain alike; matched as a bare label or a `dimension:value` value (a `persona:` data label is never matched). A new run on such a bead is refused, and a dashboard Research request for one is accepted by the hub but held pending, never dispatched (see [Hub dashboard](scheduler-web.md)); a person works the bead from their own session. A run that already exists is not culled, and `exhausted --clear` still revives it |
| `max_spawns_per_tick` | 1 | a mistaken config launching a whole fleet at once — it ramps instead |
| `silent_pane_seconds` | 120 | a pane looking busy when its command never ran. zellij keeps a pane open after the command inside it exits, so a broken worker command reads as a working run; the wrapper journals `worker.started` immediately, and silence past this becomes a tick error naming the pane. `0` disables it |
| `dead_worker_attempts` | 3 | a bead that fails the same way every time being re-claimed and re-killed forever. See [Dead workers](scheduler-safety-resources-1.md#dead-workers). Must be **at least 1**; unlike every other key here it has no off switch, and the loader refuses `0` rather than reinterpreting it |
| `dead_worker_grace_seconds` | 120.0 | a run mid-completion (bead close a tick or two behind) being mistaken for a dead one. See [Dead workers](scheduler-safety-resources-1.md#dead-workers). `0` disables the phase entirely, same as `silent_pane_seconds` |
| `min_memory_available_mb` | `1024.0` in committed policy, `0.0` built-in | spawning a new pane while the machine is already low on memory. See [Resource limits](scheduler-safety-resources-2.md#resource-limits). `0` disables it, same convention as `silent_pane_seconds` — and the built-in code default really is `0`: the test suite builds `Config` from these dataclass defaults and must not depend on the free memory of whatever host happens to run it, so the real number lives only in `.agents/scheduler.toml` |
| `max_memory_pressure` | `20.0` in committed policy, `0.0` built-in | spawning a new pane while the machine is already under memory pressure. See [Resource limits](scheduler-safety-resources-2.md#resource-limits). Same `0`-disables/`0`-built-in split as `min_memory_available_mb`, for the same reason |

A guardrail refusal is reported, never silently retried.

## Resource limits

Before this, the fleet had no ceiling on what a pane could consume, and the
failure mode was not a clean OOM kill — it was a lockup. The desktop this runs
on has 30 GB of RAM but only 2 GB of swap, and neither `earlyoom` nor
`systemd-oomd` is running, so memory exhaustion does not resolve itself by the
kernel picking a victim; it resolves itself by the whole machine thrashing
until a person walks over and power-cycles it. The dominant consumer is not
the agent CLI itself — it is what [`shachar-build`](../.shachar/workflows/shachar-build.md) runs
*inside* the pane. `cargo` and `rustc` default their parallelism to `nproc`
with no per-invocation opt-out most callers remember to set, so an unconfined
pane compiles 32-wide, and three or four panes doing that at once is the whole
machine's core count several times over.

Three layers answer this, at different altitudes and different privilege
requirements. All three ship; only the first two need a host to have done
anything:

**L1 — CPU (`sched_setaffinity` + `nice`), unprivileged.** Applied to the
wrapper process itself (`shachar worker`), never as a prefix on the
agent's own argv — a restriction on the wrapper is inherited by every child it
forks, so the agent and its whole descendant tree (including the `cargo`
invocations `shachar-build` runs) pick it up for free, with nothing in the pane's own
command needing to know limits exist. The pool is **shared**, not sliced one
disjoint range per pane: the low-numbered `reserve_cores` CPUs stay off-limits
to every pane (reserved for the desktop and the supervisor), and everything
above that is offered whole to every pane at once, so an idle pane costs
nothing and a lone busy pane can use the entire shared pool. The reserve is
clamped to `min(reserve_cores, len(available) - 1)` so the pool can never come
out empty — `sched_setaffinity` on an empty set is `EINVAL`, which would kill
every spawn on a small machine or a reserve set too high — and the clamp is
reported in the journal rather than silently applied, because a reserve that
could not be honoured has to be visible to whoever set it. The payoff that
makes this worth doing at all: `nproc` inside a restricted pane reports the
*restricted* count, not the machine's true core count, so `cargo`'s default
`-j` follows the affinity mask with no cargo config, no wrapper script, and no
change to `shachar-build` itself. That is the point of doing this at the process
level instead of trying to cap `cargo` specifically.

Unlike L2, this needs no host setup and no probe recipe to *become* verifiable
— it always applies — but it is still worth seeing inheritance actually work,
since inheritance is the entire mechanism L1 depends on:

```
taskset -c 0-3 nproc
```

On a 32-core desktop this prints `4`, not `32` — a child process (`nproc`)
reporting the restricted count its parent's affinity mask imposed, the same
inheritance the wrapper relies on when it restricts itself before forking the
agent.

**L2 — memory (cgroup v2), needs a delegated host.** The wrapper runs the
agent inside `systemd-run --user --scope`, with `MemoryHigh=` as the working
knob and `MemorySwapMax=0` alongside it. `MemoryHigh` throttles via reclaim
pressure — a pane that briefly spikes keeps working, just slower — while
`MemoryMax` is wired up only as a far backstop, because crossing it SIGKILLs
the pane outright and destroys whatever build was mid-flight; `MemoryHigh` is
what you tune day to day, `MemoryMax` is what you set once and forget.
`MemorySwapMax=0` keeps an over-`high` pane from paging out into the 2 GB of
swap this host has and dragging everything down with it: the pane is reclaimed
in place instead. **That holds for anonymous memory only** — see
[Keep worker scratch off tmpfs](scheduler-safety-resources-3.md#keep-worker-scratch-off-tmpfs) for the shared-memory
case, where this same setting is what turns a soft ceiling into a permanent
wedge.

The reason to trust this layer at all is the **read-back**. `systemd-run
--user --scope` can exit `0`, print "Running as unit: …", and create a scope
with **no `memory.max` file in it whatsoever** — because the memory controller
was never delegated to this user session — and from the command's exit code
alone that is indistinguishable from a limit that took. So the wrapper does
not trust the exit code: after the spawn, it reads the child's own
`/proc/<pid>/cgroup` and the control files under it, and reports what it
actually found there as the `worker.limits` journal event on that run. A
request is one of three things in that event, never just two: **`applied`**
(the control file exists and is no longer the kernel default `max` — the
value itself is deliberately *not* compared byte-for-byte against what was
requested, since `8G` against `8589934592` would mean reimplementing
systemd's size grammar for no extra detection power on the one failure this
exists to catch; a request of `max`/`infinity` is also reported `applied`
even when the control file is absent entirely, since "unlimited" is the
kernel default), **`dropped`** (everything else a request can resolve to
short of a trustworthy positive read: the control file is confirmed absent or
still at the kernel default in this spawn's own cgroup, but also — and this
is the likely case on a host nobody has configured — a preflight-probe
failure before the child was even spawned, one entry per requested key, most
commonly `systemd-run` not being on `PATH`; cgroup limits enabled with no
memory value actually configured; any CPU-layer failure; or the wrapper's own
`limits: <exc>` catch-all when confirming the read-back itself raised), or
**`unknown`** (the read-back could not prove which cgroup the process was
even in — it exited before the read, or the poll never matched — so nothing
trustworthy could be read either way). `unknown` is
deliberately not folded into `dropped`: a failure to *observe* is a different
fact from an observed *absence*, and a layer that reports "dropped" for both
is a layer that cries wolf on every short-lived or slow-starting pane — a
warning that fires that often gets ignored, which defeats the one thing this
event exists to be trusted for.

**L3 — admission control, needs nothing from the host.** Once per tick, the
scheduler reads `MemAvailable` from `/proc/meminfo` and the `some avg10`
figure from `/proc/pressure/memory`, and holds new spawns when either crosses
the `min_memory_available_mb` / `max_memory_pressure` guardrail (see
[Guardrails](scheduler-safety-resources-2.md#guardrails)), surfacing the hold as a rejection in the tick
report. Say plainly what this does **not** do: it never kills, releases, or
throttles a pane that is already running — a pane owns its bead to the end,
the same rule [dead workers](scheduler-safety-resources-1.md#dead-workers) and [reaping](scheduler-safety-resources-4.md#reaping) both
honour — and a bead held this way is never claimed, so it stays exactly where
it was in the queue for a later tick to pick up once pressure eases. Because it
reads `/proc` directly and asks nothing of systemd or cgroup delegation, this
is the layer that protects the machine regardless of whether L2 is even
switched on — the last line of defense on a host nobody has configured for
cgroup delegation at all.

With `worker.limits.cgroup` on, each pane's scope nests under the default slice
`tevel-fleet`. When that slice's cgroup directory is resolvable, L3 reads the
slice's own `memory.pressure` instead of the host's, so admission answers "is the
*fleet* under pressure," excluding the desktop and anything else on the machine.
It falls back to the host file when the slice does not resolve. The fleet-wide
memory slice keys are retired (see
[Turning drains mode on](scheduler-drains.md#turning-drains-mode-on)), so no
fleet-wide ceiling is set and the only cap on pane count is `zellij.max_panes`.
