# Scheduler: Recovery Reload (part 2)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-recovery-reload-1.md) · [Overview](./scheduler.md) · [Next →](./scheduler.md)

## Reloading its own code

lotan's loop watches its own binary, not its source. The watched file is the
running binary, and what changes it is a release: on a release build with
reloading on, the **release watch** checks hourly for a newer release on
the fleet's `[update]` channel and swaps it over the binary through the same
primitive as `lotan update`. The binary watch then notices the new bytes and
re-execs the loop at the next service boundary. A fix merged to the source tree
therefore reaches a running loop only once a release carrying it is installed;
see [scheduler.md](./scheduler.md#installing-and-checking-the-asset-suite).

The watched set is the running binary plus every configuration layer that exists (`config.LayerPaths`: `~/.lotan/overlay/config.toml`, `~/.lotan/config.toml`, the committed `.agents/lotan.toml`, `~/.lotan/overlay/repos/<key>/config.toml`, the home-local layer, `$LOTAN_CONFIG` and `--config`, exactly the layers `config.Load` reads). A loop resolves its config once, before its first tick, so a config edit is exactly as stale as a binary edit and triggers the same restart. Changes are detected by content hash between ticks, so a no-op save or a byte-identical rewrite does not restart.

A changed candidate must pass preflight before the loop execs into it: it is run with `--help` and then with `[--repo <root>] [--config <path>] config`, each under a 30-second timeout, and both must exit 0. Running the candidate's own `config` subcommand (rather than loading config in-process) lets a newer binary validate new config keys or provider values that the old running binary's parser does not recognise. A candidate that fails is never exec'd into. The loop keeps running the old code, journals one `scheduler.reload_refused` with the reason (once per broken version), and re-checks on every poll until the change is fixed, at which point it restarts normally. A half-written save therefore cannot take down every loop in the session.

The probe keeps at most 1 MiB of each of the candidate's output streams. A candidate that writes more than that is killed and refused (`wrote more than … bytes to <stream> answering <probe>`) whatever its exit status, because the probe never saw all of its output. Separately, the refusal reason is cut to 2,048 code points, with its original byte length noted, before it is printed or journalled. Without these caps one runaway candidate grew the probe's memory without limit, and a single multi-megabyte output line went whole into the append-only `_scheduler` journal.

A worker pane never reloads: re-execing a `lotan worker` would kill a live agent
mid-run and lose work that is in no journal, so only the loop restarts —
[briefing](#briefing-panes-that-outlived-an-update) is what pays that cost.

### What a reload does to the usage writer

A reload can hand the usage writer role to another process: the lease is
released at the exec, a waiting follower may take it, and the new image then
follows. The conductor that holds the user-wide lease `~/.lotan/usage.lock`
finishes any in-flight snapshot publication, keeps the lease until the exec and
restarts into the same repository. The lease is close-on-exec, so it is held until the exec itself;
the new image then contends for the lease afresh like any conductor, and a
follower may take it in the moment it is free and the new image then follows.
If the exec fails, the old process carries on under the same lease. A follower
takes the lease at its next poll once the writer has stopped, but a writer that
is alive and cannot refresh the snapshot keeps it: the snapshot simply ages, and
a missing or aged snapshot keeps the previously detected level as the
throttle's fail-safe until a valid sample arrives (see
[Reading the usage snapshot](./scheduler-usage-throttle.md#reading-the-usage-snapshot)
and [When no rate is detected](./scheduler-usage-throttle.md#when-no-rate-is-detected)).
An edit to the home-local layer (the `local_config` path of `lotan config
--paths`) is part of the watched set like any other layer and restarts the loop;
the Lotan extension itself is a user-scope asset that Pi sessions load on their
next start, never a reason to restart a loop.

### Telling a restart that took from one that did not

An exec that dies on the way up cannot report itself: the process that would
have done the reporting is the one that was replaced. So every loop records
`scheduler.started`, carrying its pid, before its first tick, and the *pair* is
the signal. The pid and name are unchanged across an exec, so the journal
pairing `scheduler.reloaded` then `scheduler.started` is a handover that
worked, and a `scheduler.reloaded` with nothing after it is one that did not,
with nothing reconciling behind it.

The journal is the thing to ask rather than the process list or the loop's
output: the journal records the restart itself. (stdout is not a hazard
either: `os.Stdout` is not user-space buffered, and each tick document is
written directly with one `fmt.Fprint` (`emitTo`, `internal/cli/emit.go`),
with no `bufio` writer over stdout anywhere in the module.)

### Briefing panes that outlived an update

A worker pane never reloads, and that is the right call — restarting it would
kill a live agent. But it leaves a gap the reload machinery does not close on
its own: **the agent inside read its instructions once, at spawn, and then
worked for hours.** A scheduler that re-execs into new code leaves every running
pane acting on the old contract. A run started before `run.exhausted` existed
has no idea it is meant to report one, and will exit silently exactly as
[tevel-3rr](scheduler-input-failures-1.md#exhausted-runs) did.

So after a reload the new scheduler types one line into each pane older than
itself:

```
[scheduler] The supervisor you report to was updated mid-run. Before your next
`lotan` call, re-read .agents/docs/reference/scheduler-cli.md —
commands may have been added since this pane started. Carry on with your current
work; nothing about it has changed.
```

A run driven by an ACP worker (`lotan worker` under `[worker] harness =
"agy"`) is not typed into: while its `<RunDir>/worker-acp.json` marker names a
live worker process and the run's spawn token, this notice, the sync and rebase
notices, review-loop feedback and the usage-handoff request are written as an
atomic `0600` `<RunDir>/steer-*.json` instead (`kind` `brief`, `refresh`,
`review` or `handoff`), which the worker claims and steers into its session.
The journal records the same events either way; every other pane is typed into
as before.

It is pointedly **generic**. The scheduler compares a content hash, so it knows
*that* its source changed and never *what* changed — any specific wording would
be a guess that goes stale the first time somebody adds a command and forgets to
update the string. Pointing at the reference is self-maintaining: the agent
re-reads the canonical page and learns whatever is actually there now.

Every pane records its scheduler's fingerprint at spawn (`run.spawned` /
`run.revived` carry `source_fingerprint`), and a briefing records the one it was
sent for. A pane is therefore briefed **once per version of the scheduler**, not
once per tick, and a pane the running code spawned itself is never briefed at
all — it already started with everything the notice would say.

**A second, independent notice shares this phase**: the pane's own
*instructions* may have been edited since it started, which is a different fact
from the supervisor being updated and carries a different sentence. See
[When the instructions change](scheduler-context-maintenance-2.md#when-the-instructions-change) for what counts as
an instruction and how the two are stamped apart. When both are stale the pane
gets one line carrying both notices — a pane owed two facts deserves one
interruption.

Typing into a pane is intrusive, so three conditions gate it, and each rules out
a distinct way it could go wrong:

- **the wrapper must have spoken.** `worker.started` is written only by
  `lotan worker`, so it is the one thing that proves an *agent* is
  reading that stdin. A pane adopted from its title alone might be a bare shell,
  where an injected line and a carriage return is a command nobody typed.
- **the pane must predate this scheduler.** An unknown fingerprint counts as
  stale — a pane from before the scheduler recorded this has by definition not
  been told — but a scheduler with *no* fingerprint of its own briefs nothing,
  because not knowing your own version is not evidence about anyone else's.
- **it must not already have been told.** One notice per pane per version.

Failures are never fatal: a pane that vanished between the snapshot and the
write lands in the tick's errors and is about to be marked lost anyway.

To send something *specific* to a running agent — which the automatic notice
cannot, by construction — use `lotan brief --run <bead> "…"`. It takes
the same guards. A hand-pushed brief deliberately records no fingerprint, so it
never satisfies the automatic notice: telling a pane one thing is not telling it
its supervisor changed underneath it.

