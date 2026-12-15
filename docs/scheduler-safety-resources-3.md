# Scheduler: Safety Resources (part 3)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-safety-resources-2.md) · [Overview](./scheduler.md) · [Next →](./scheduler-safety-resources-4.md)


## Resource limits continuation

**Reserve grows with attached supervisors.** L1's `reserve_cores` — CPUs kept
off-limits to every pane, for the desktop and the supervisor — gets `+1` for
each *additional* attached fleet beyond the first: a single attached
supervisor (today's shape) still reserves exactly `reserve_cores`; a headless
(`serve`) fleet reserves `reserve_cores` too, documented as "the desktop and
the first supervisor," since it has no pane of its own competing for a core.
This reaches the worker as `worker --reserve-extra N`, folded into
`limits.reserve_cores` before L1 applies — omitted from the argv entirely when
`N` is `0`, so a single-fleet spawn's command line is unchanged.

### The host prerequisite for L2

Nothing here is automated — delegation is a one-time, per-host action a person
takes as root, and the scheduler never attempts it. All three steps matter,
including the one that is not `sudo`:

```
sudo systemctl set-property "user-$(id -u).slice" MemoryAccounting=yes
sudo systemctl set-property "user@$(id -u).service" MemoryAccounting=yes
systemctl --user daemon-reexec
```

Use your own uid — don't hardcode `1000`. `systemctl set-property` against a
slice that isn't currently loaded still **succeeds**, writing a persistent
override with no error, so running this under the wrong uid produces a
silent wrong-target write: it roots-writes a unit that may belong to nobody,
while the reader's *own* `user@<uid>.service` never gets the property. The
third command then correctly re-execs the reader's own user manager, which
never had `MemoryAccounting` set — the probe below fails with "delegation has
not taken," and nothing in that failure points back at the uid mismatch.

The third step is load-bearing, not cosmetic, and this was hit for real
setting this up: the user manager (`systemd --user`) caches which controllers
are delegated to it **at its own startup**, so until it re-execs, a freshly
created scope still comes up with no `memory.max` — even though
`user-$(id -u).slice` **already lists `memory` in its own
`cgroup.subtree_control`** by that point, because the first two commands took
effect immediately. That combination reads exactly like the `set-property`
calls having silently failed — the slice says memory is delegated, the scope
says it is not — and the fix is not re-running `set-property` again, it is the
daemon re-exec that makes the user manager notice.

Separately: `CPUAccounting` has been **deprecated since systemd 258** (261 is
merely the version installed on this host) — `man 5 systemd.resource-control`
gives the reason as "it is always available on the unified cgroup hierarchy
and such setting has no effect," i.e. CPU *accounting* is unconditionally on,
which says nothing about *delegating the cpu controller*. On this host,
`user.slice`'s `cgroup.subtree_control` in fact reads `memory pids` with no
`cpu`, and `user@1000.service` has `Delegate=yes` but an empty
`DelegateControllers` — nothing above ever asked to delegate cpu, which is why
it isn't. `CPUAccounting`'s deprecation actually removed the knob a reader
might otherwise reach for here; it is not the cause of anything above. Either
way the conclusion holds: the cpu cap is L1, and L1 needs no privileges at
all.

Verify delegation actually worked with a disposable probe scope, independent
of anything this scheduler does:

```
systemd-run --user --scope --collect -p MemoryHigh=300M --unit=probe -- sh -c 'cat /sys/fs/cgroup$(cut -d: -f3 /proc/self/cgroup)/memory.high'
```

`--collect` matters here, not just as a good habit: without it, a fixed
`--unit=probe` re-run in quick succession can race systemd's async cleanup of
the previous transient scope and fail with "Unit probe.scope was already
loaded or has a fragment file" even though delegation is fine — the wrapper's
own `scope_argv` always passes `--collect` for the same reason. If you'd
rather not depend on that, give each run a fresh unit name instead.

`memory.high` is a cgroup v2 control file, so it reports the kernel's raw
byte count, not the systemd size string you passed in — expect `314572800`
(300 × 1024 × 1024), not `300M`. If it prints `max` or errors, delegation has
not taken — recheck the three steps above.

### Keep worker scratch off tmpfs

**This is a second host prerequisite for L2, and skipping it turns the memory
ceiling from a throttle into a deadlock.** It cost 14 hours of a wedged pane
and most of a workstation before it was understood (bead `tevel-pv6gr`).

`MemoryHigh` is safe to cross because the kernel reclaims the excess and lets
the pane keep working. That guarantee has a precondition nobody states: the
excess has to be *reclaimable*. Shared memory is not, unless it can be
swapped — tmpfs pages have no backing store other than swap, so they cannot
simply be dropped the way page cache can. Set `MemorySwapMax=0` and shmem
becomes unreclaimable outright.

Now add the fact that on a systemd host `/tmp` is usually tmpfs — `tmp.mount`
ships `size=50%`, so on a 31 GB box it is a 15.8 GB RAM-backed filesystem —
and that agents put their scratchpads under the system temp directory. A pane
that copies a repo into its scratchpad, or runs a build there, is writing
**RAM**, charged to its own cgroup as `shmem`. Once that exceeds
`MemoryHigh`:

- `memory.current` can never come back under the ceiling, because the overage
  is 100% unreclaimable;
- the kernel parks the task in `__mem_cgroup_handle_over_high` **indefinitely**;
- every allocation on the host falls into direct reclaim behind it, which is
  synchronous — measured at 318 billion pages scanned for 102 million freed, a
  3096:1 ratio against a healthy 1–2;
- and it never resolves itself, because with `memory_max` empty nothing kills
  it. `memory.events` reads a climbing `high` and `oom_kill 0`.

The fix is to point the agent's temp directory at real disk, so the same
files become ordinary reclaimable page cache. Host-specific, so it goes in
the home-local layer (the `local_config` path `shachar config --paths` prints):

```toml
[worker.env]
TMPDIR = "/home/<you>/.cache/agent-tmp"
```

Create it first (`mkdir -p`), on a filesystem with room — a scratchpad holding
a cargo `target/` wants tens of GB, and the whole point is that this one is
not RAM. Verify a running pane with:

```
CG=$(cut -d: -f3 /proc/<pane-pid>/cgroup)
grep -E '^(shmem|anon) ' /sys/fs/cgroup$CG/memory.stat
```

`shmem` should stay small. If it is the larger of the two, the scratchpad is
still on tmpfs and this is armed again.

Two corollaries worth keeping:

- **`free` misreports on such a host.** tmpfs counts inside `Cached` and
  therefore inside `MemAvailable`, but it is not droppable — only swappable.
  With swap 80% full, `free` advertised 15 GB available where the honest
  figure was 6.4 GB. Compute it as
  `MemAvailable - (Shmem - min(SwapFree, Shmem))`.
- **The scratchpad outlives the pane.** Those pages stay resident after the
  agent exits, so a dead session's scratch keeps costing RAM until something
  deletes it. Sweeping stale session directories out of the agent temp
  directory is real memory reclaimed, not housekeeping.

### Why L2 ships off by default

`[worker.limits] cgroup` defaults to `false`, and `[worker.limits]` is
local-only (a committed `.agents/scheduler.toml` that sets it is refused at
load), for the same reason as `[worker] command`:
whether a given host has delegated cgroup controllers to its user session is a
property of *that host*, not of this repository, and the neutral, shared
config cannot assert a fact about a machine it has never seen. Flip it on
locally, once a host is verified with the probe above, in
the home-local layer (the `local_config` path `shachar config --paths` prints; it lives outside the checkout):

```toml
[worker.limits]
cgroup = true
```

L1 needs none of this — it is unprivileged and cannot silently fail, which is
exactly why it defaults **on**.

The full feature is **Linux-only, by accepted decision** — CPU affinity and
cgroup v2 are Linux concepts with no cross-platform equivalent this module tries
to shim. On macOS (`darwin`) only `nice` is applied, through `setpriority`, and
CPU affinity is journaled as a `cpu.affinity` drop; the memory admission brake
reads `sysctl`/`vm_stat` and maps `kern.memorystatus_vm_pressure_level`
(normal/warn/critical) onto 0/50/90 for the pressure ceiling. On any other host
every syscall seam this relies on reports itself absent and the wrapper logs a
drop instead of crashing: the feature goes **inert**, never fatal, and the fleet
runs unconfined and says so in the journal.
