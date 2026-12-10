# Scheduler: Conductor

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler.md) · [Overview](./scheduler.md) · [Next →](./scheduler.md)

## One conductor, one fleet

A scheduler used to *be* a fleet: launched in a tab, `$ZELLIJ_PANE_ID` named
its home pane and the pane named the tab. A tab now names nothing. A repository
has **one fleet**, and one process, the **conductor**, serves it, anchored to a
zellij session or a herdr workspace rather than to a pane. It runs fully
headless (on zellij, against a detached session with zero clients attached)
while any number of tabs attach to and detach from the fleet. What the fleet
works is the drain list; see [Drains](scheduler-drains.md).

**Registration.** The fleet's registration is a small JSON file,
`<state_dir>/fleets/<name>.json`, where `<name>` is the fleet's name, the
program name `shachar`: `{domain, tab_base, home_pane_id, source, registered_at,
updated_at}` (the `domain` key holds that name) plus three optional keys, each
written only when set: `max_priority` (0–4), written by
`attach --max-priority` and preserved by every other `shachar` writer (see [Priority
stack-ranks the queue](scheduler-lifecycle-selection.md#priority-stack-ranks-the-queue)),
`home_pane_session`, the zellij session `home_pane_id` was stamped in, and
`loop_pid`, the pid of the `loop` that wrote a `source = "loop"` registration.
`loop_pid` is written only by that loop from its own pane, cleared by `serve`
and `attach`, preserved by pane stamps and clears, and dropped by older
writers. A conductor bound to a different session serves a `home_pane_session`
registration headless (see *The headless anchor* below). An absent or null
session means unknown, which keeps the membership-only checks, and a conductor
bound to a zellij session notes such a registration once per episode, since its
pane is then verified by membership only; the session is stamped from
`$ZELLIJ_SESSION_NAME` alone, so a pane taken with it unset carries none. The
file is written atomically (tmp file + `os.replace`, no lock; one writer in
practice, and last-writer-wins is an acceptable race on a supervisor stamp). A
registration comes from one of three places: `shachar serve` (`source =
"serve"`, no pane, the headless case), `shachar attach` (`source = "attach"`,
which stamps the pane supervising the fleet) or a plain `loop` from inside a
multiplexer (`source = "loop"`, which stamps its own pane). The registry is
rescanned every rotation, so attaching or detaching needs no restart and no file
watcher. There is deliberately no CLI to deregister; delete the JSON file by
hand. A `loop` from a pane's tab records that tab's name as `tab_base`, only
where the fleet's pane lives: the tab never names the fleet, and a tab name a
registration cannot carry falls back to the default: the repository root's
directory name (so two repositories on one host never share a fleet), else
`Shachar`. A tab name read from the home terminal replaces a stale stored
`tab_base` on the next `loop`; a defaulted one never overwrites it. `serve --tab
TAB` sets the base the fleet's worker tabs are named from.

**Registrations an earlier release wrote.** The conductor honours the
registration named for the fleet and reaps any other: one an earlier release
wrote under a tab or domain name belongs to no fleet this conductor serves, so
`Startup` and every rotation remove its file and say so once, `fleet registry:
reaped "<name>" as stale: it was registered by an earlier binary under a name
other than this repository's one fleet "shachar" (removed <path>).` A file that
cannot be removed is still not served and is noted once per episode, with the
instruction to delete it by hand. A `source = "config"` stamp an earlier release
wrote is still read, and nothing writes it now.

A `source = "loop"` registration whose `loop_pid` no longer exists (`kill(pid, 0)`
answers ESRCH) is not served. The conductor leaves its file untouched and says
so once per episode on stderr, in full: `fleet registry: not serving "<name>":
the loop that registered it (pid N) is no longer running. Delete <path> to retire
the fleet, or start a loop in its tab to re-register it.` (`<path>` is the
registration file.) A registration without `loop_pid`, or whose check answers
anything but ESRCH, is served as before. The conductor's own registration is
never dropped: when a sibling loop in the same tab re-stamped it and exited, the
conductor re-registers its own pid. A follower does the same: on each poll it
checks its own registration and, only when that stamp is stale, re-registers its
own pid, so the conductor keeps serving a fleet whose loop is still running.

A `loop` on a host that cannot write `<state_dir>/fleets` **fails loudly, exit
`2`**, instead of reconciling with no registry at all: the registry is
load-bearing, not optional bookkeeping. A `loop` outside any multiplexer serves
an existing registration headless and is refused when there is none.

**A second `attach` silently takes over supervision** of the fleet's home pane
from the first: last-writer-wins, the same contract `stamp_pane` documents
everywhere else. `serve` deliberately never stamps a pane, so it can never be
clobbered this way. It also restates the fleet's priority cutoff: an `attach`
without `--max-priority` clears a stored one.

**Election.** Every `loop` / `serve` / `attach` invocation registers, then
races a non-blocking `flock` on `<state_dir>/loop.lock`. The winner
*conducts*, ticking the fleet in a loop; every loser becomes a **follower**
that tails the fleet's report file (`<state_dir>/fleets/<name>/reports.jsonl`,
rotated to `.1` past 5 MiB) and prints it, so a tab watching the fleet sees
byte-identical output whether it is producing that stream or consuming it.
Promotion is **zero-handoff**: the lease is the held file descriptor, so a conductor that dies — clean exit,
crash, or `kill -9` — releases it instantly and a follower is promoted within
one poll, with nothing to hand over, because all state already lives in
journals and registry files. The election has no lease renewal and no heartbeat — a
*hung* (not dead) conductor keeps the lock indefinitely, and a fleet that has
stopped reconciling is already visible through the tick-health episode, a
separate channel that exists to report exactly that. A `loop` registration is the
one liveness signal outside the lock: its `loop_pid` is checked each rotation (see
*Registration*), and that check fails open. `flock`
semantics on NFS are unreliable; the state directory is local to the machine
(`~/.shachar/repos/<repo key>/state` unless overridden), so this is
out of support on a network-mounted one. Linked worktrees and subdirectories of
one clone share that state directory and therefore one election; an independent
clone has its own.

**The usage role of a conductor.** Only a conductor that has won the election
takes a usage role, in this order: it is *prepared* before it conducts (the
home layout is resolved and the conductor tries the user-wide lease
`~/.shachar/usage.lock` once, without blocking; a holder writes its repository
key to the usage-writer record and is the writer, and a conductor that does not
get the lease follows; it never refuses to run over the lease), *started* after
it begins conducting (one disk validation of the rotations and the snapshot,
then one background worker: the lease holder samples and publishes at once and
every `poll_seconds`; a follower retries the lease at the start of every pass
and takes over in that pass once the holder has gone), *restarted* on a reload
(the worker drains, including an in-flight publication, then the process
re-execs and keeps the lease until the exec itself; the new image contends for
the lease afresh like any conductor and may come back as a follower; if the
exec fails the worker resumes under the same lease) and *stopped* when the
conductor ends (the worker drains, then the lease is released). The transition
lines, the usage-writer record and the `usage:` line of `shachar status` are
the same as in [Reading the usage snapshot](scheduler-usage-throttle.md#reading-the-usage-snapshot),
and so is the private-home prerequisite: `~/.shachar` must be a 0700 directory
owned by the user. A follower, a one-shot `tick`, an election spectator and a
conductor in API billing mode (`[usage] mode = "api"`) never sample, never
write and never take the lease. The lease is a lock on the user-wide file, not
on a repository, so two repositories never write the snapshot at once.

**Cadence.** A rotation is one pass of the conductor: it rescans the registry,
serves the fleet once and sleeps one `interval`. `guardrails.max_spawns_per_tick`
is enforced per service, inside the spawn phase of the tick itself.

**The ceiling.** The fleet's pane cap is `[zellij] max_panes`. Under the usage
throttle, the ceiling the conductor hands the scheduler is the **sum of the
per-provider caps** (see
[Several providers](scheduler-usage-throttle.md#several-providers)), and a
ceiling below `max_panes` makes the conductor hand the tick a spawn budget of the
free room under it. A ceiling at least `max_panes` hands the tick no budget at
all, so a saturated fleet refills a slot the reap just freed in the same tick.
On the `shachar-fleet` dashboard the "Tokens & cache" row reads per provider to
match: the "Subscription usage by provider" panel plots each provider's pooled
windows, and the per-account panels carry the `tevel_usage_provider` label on
every account series. The fleet-wide memory slice keys are retired (see
[Turning drains mode on](scheduler-drains.md#turning-drains-mode-on)): loading
ignores them, so the conductor sets no fleet-wide memory slice and journals no
`fleet.limits`. With `worker.limits.cgroup` on, each pane's scope still nests
under the default slice `tevel-fleet`, and when that slice's cgroup directory is
resolvable the L3
admission brake ([Resource limits](scheduler-safety-resources-2.md#resource-limits))
reads the slice's own `memory.pressure` instead of the host's
`/proc/pressure/memory`, so pressure admission answers "is the *fleet* under
pressure," excluding the desktop.

**The headless anchor.** `shachar serve` registers the fleet with no home pane
at all and conducts or follows it — nothing is retitled, no focus is restored,
no supervisor pane is ever reset or typed into with a human-gate alert, and its
questions surface through `status` / `questions` exactly as an unattended
fleet's do. `shachar attach`, run from inside a pane, additionally stamps that
pane as the fleet's supervisor, so whichever process ends up conducting retitles
that pane's tab and (if configured) resets it and types its human-gate alerts
into it; if this process is not the conductor it becomes a follower, tailing the
same stream the conductor is producing. A registration whose `home_pane_session`
names another zellij session is served headless the same way, so this conductor
never acts on that session's pane ids. On zellij both need a session to act
against: `--session <name>`, `[zellij] session` in config, or (for `attach`
only, since it needs a pane to stamp) being run from inside the session itself.
On herdr `serve` needs no session: it finds the workspace named by the fleet's
tab base, and creates it only on the first tick that places a worker. A plain
`loop` inside zellij still self-registers from its own home tab — that
registration's `source` is `"loop"`.

**The human-gate alert goes to the fleet's home pane only.** The conductor keeps
one compactor, bound to the registration's liveness-checked `home_pane_id`. After
the reset step of the service it hands that compactor the tick report, so a park
is typed into only the registered home pane, never the pane the conductor was
launched from; it is never attempted on a tick whose reset was attempted. A
headless fleet's human-gated parks are never typed into any pane. The conductor
still emits the per-tick WARN notice, headless included, before that step. See
[the alert](scheduler-context-maintenance-1.md#resetting-the-supervisors-pane).

On herdr-core, a headless `serve` needs no session and no herdr-app workspace.
It runs only when the backend is herdr-core: `--multiplexer herdr-core` or
`[multiplexer] backend` pins it, since `auto` picks herdr-core only when
`HC_TERMINAL_ID` is set. With no `HC_TERMINAL_ID` no `herdr.space` label is
written, and the fleet is the group the scheduler passes. Its workers are hc
terminals in `<base>-slaves-N` tabs. See
[Multiplexer backends: herdr-core](scheduler-multiplexer-herdr-core.md).

On herdr, headless `serve` looks the workspace up by its tab base (markers
removed), uses the proven one (else the lowest-positioned) when several share
the label (only a workspace this board's journal proves it created has its
orphan panes adopted; see
[Headless serve on herdr](scheduler-multiplexer-herdr.md#headless-serve-on-herdr)),
and creates the workspace lazily, on the first tick that spawns a worker, when
none exists. Its workers go in `<base>-slaves-N` tabs inside that workspace. See
[Multiplexer backends: herdr](scheduler-multiplexer-herdr.md) for the full
herdr layout.

**Reaping goes headless too.** `close-pane` is a silent no-op with zero
clients attached (it closes the *requesting client's* focused pane, and with
nobody attached that is nothing) — see [Zellij specifics](scheduler-configuration-zellij-2.md#zellij-specifics).
Every scheduler-spawned pane is now created with `--close-on-exit`, so the
pane's lifetime is tied to the wrapper process instead of to a focus-and-close
dance; the wrapper *lingers* after the agent exits (still journalling
`worker.finished`) until it is terminated, which is what keeps the agent's
last output on screen exactly as a not-yet-closed pane does today. Because
the wrapper's `worker.usage` and `worker.finished` are written after its agent
exits, they can arrive after reap has already archived `runs/<id>`; those two
appends never recreate the run directory (`journal.AppendExisting`), so a late
event for an archived run is dropped with one stderr line rather than leaving a
ghost `runs/<id>/journal.jsonl` behind. Reaping —
ordinary reap and dead-worker release alike — is therefore "terminate the
wrapper" (`SIGTERM`), which works with zero clients and works attached too;
the pane's disappearance is asserted from the *next* snapshot, never from the
terminate call's own result, for the same reason `close-pane`'s exit code
cannot be trusted. The scheduler signals a recorded wrapper pid only when that
process's environment (`/proc/<pid>/environ`, Linux) names the run's pane
through the active backend's pane variable (`ZELLIJ_PANE_ID`, with
`ZELLIJ_SESSION_NAME` equal to the bound session, `HERDR_PANE_ID`, or
`HC_TERMINAL_ID` on herdr-core); the pid
is opened as a pidfd before that check and signalled through it, so on a
pidfd-capable kernel a reused pid is never hit. Where `pidfd_open` fails with
`ENOSYS` (kernel older than 5.3) or `EPERM` (a seccomp/LSM filter), the signal
falls back to an unpinned pid-addressed kill after the check, and that reuse
window reopens; the reap report's reason then ends "(unpinned: pidfd_open:
<error>)" so the weaker path is visible. When the pid is not tied or cannot be
opened, the scheduler takes the close-pane fallback, reported as "wrapper N is already
gone" when no such process exists, as "could not open wrapper N: <error>" when
the open fails for any other reason, and as "wrapper pid N is not tied to pane
P" otherwise. On zellij, with zero
clients attached that fallback does nothing, so in a headless session such a
pane stays open even though the tick reports it as closed directly. A run with
no known wrapper pid — a pane
that predates this change, or one adopted from its title alone — falls back to
the old focus-and-close dance, which still works whenever a client is attached;
that fallback is the **only** remaining path that steals focus.

On herdr-core a worker is released by `hc kill` (skipped once its terminal has
finished) followed by `hc rm`, retried while hc still reports the terminal
live. A terminal already gone counts as released, and a terminal without both
`shachar.fleet` and `shachar.bead` is refused. The wrapper-pid tie check
above also applies on herdr-core, through `HC_TERMINAL_ID`: the pid is signalled
only when its `/proc/<pid>/environ` carries `HC_TERMINAL_ID` equal to the run's
terminal and `HC_TERMINAL_SOCKET` equal to the scheduler's own socket value (both
unset count as equal). See
[Multiplexer backends: herdr-core](scheduler-multiplexer-herdr-core.md#release-adoption-and-server-identity).

**Known hazard, mid-upgrade.** A pane-anchored `loop` from an earlier release
still running against the same state directory races the conductor for the same
board. **Stop the old loops before starting a conductor** — the operator
instruction this hazard exists to teach, not something the code can enforce for
you.
