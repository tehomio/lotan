# Operations

## Usage throttle

`shachar` lowers the fleet's pane count as the subscription usage rate climbs
(75/80/90% soft caps) and, at 95%, asks every pane to hand off and stops
admitting work until the window resets. Full policy:
[`docs/scheduler-usage-throttle.md`](../../../../docs/scheduler-usage-throttle.md).

What you will see in the tick report:

- `handoff-requested` — a pane was asked, in one typed line, to write its
  handoff into its bead's notes and exit. It is closed after
  `handoff_grace_seconds` regardless.
- `handoff-forced` — the bead was read and, if workable, handed back to
  `open` once with a note saying its pane is being closed (another status is
  left as is and noted after the close); the close was confirmed, then the run
  released and archived. A failed status read or hand-back, or a pane close
  that could not be confirmed, is reported as a tick error and the handoff
  retried next tick without re-noting the bead. The worktree is kept; the next
  worker adopts it.
- `HANDOFF STUCK` block (Go only, in `--json` as `stuck_handoffs`) — a forced
  handoff whose pane is present but that the scheduler never closes (not a
  worker pane in the fleet's worker tabs, or the supervisor's home pane). Each entry has a machine `kind`
  beside the prose `reason`: `not-worker-pane` or `home-pane`. It is not a tick
  error; the handoff stays pending. The remedy follows the kind:
  - `not-worker-pane`: once the agent has exited, close the pane; the next tick
    finishes the handoff.
  - `home-pane` (and any unknown kind): a person must end the run's agent and
    resolve the run by hand. Do not close the pane and do not use
    `shachar release` for it: that would signal or close a home pane that sits
    in a worker tab.
  While a handoff is stuck its bead is not handed back: it keeps its status
  (normally `in_progress`) until the tick that finishes the handoff. A pane
  outside the fleet's worker tabs (while the fleet has worker tabs), the
  home pane included, is listed until the pane is gone or its worker reports
  exiting, because reconcile keeps that run while its agent may still be
  running. Once its worker has exited it is not listed at all: the same
  tick's reconcile marks the run lost, and the next tick finishes the
  handoff untouched.
  The same fact persists in `shachar status` ("handoff stuck:" /
  `stuck_handoffs`) until the handoff can proceed, so check status instead of
  waiting for a tick report.
- `handoff-dropped` — the bead had already closed, or the run was gone (and
  was owned by this fleet); nothing to resume. Also reported when a
  bead owed a resume is found closed or claimed elsewhere: it leaves the
  resume-first set.

A halted fleet (no panes, no spawns) is **not broken**: do not restart, reset
or release beads by hand. Resumption is automatic: when a poll shows the
window reset, handed-off beads go first, at the level the windows set. With no
readable rate the fleet runs unthrottled, except that a recorded halt holds
until its reset passes or a good poll shows it.

Usage comes from `~/.shachar/usage.json`, written by the lease holder (missing or aged keeps the last level); `shachar status` shows its `usage:` role line. Read the state in the ledger `<state_dir>/usage/journal.jsonl` (one
JSON event per line: `throttle.level`, `throttle.halted`, `handoff.*`,
`usage.undetected`; the last `throttle.level` is the current level).

## Pausing admission

To stop a fleet starting new work while its runs in flight finish — before a
maintenance window, a release, or a reboot — pause it rather than stopping the
loop or releasing beads:

```sh
shachar pause [--note TEXT]                   # the fleet admits nothing new
shachar pause --status                        # read-only: what is paused, how many runs still hold a pane
shachar pause --clear                         # lift the pause
```

A paused fleet claims nothing, resumes no handed-off bead and picks nothing
from a drain, but revive, reap and every other phase keep running, so the
panes drain on their own; drains stay set. The tick report and `shachar status`
show a `PAUSED` block (`PAUSED, DRAINED` once no run in its scope holds a
pane). A paused fleet is **not broken**: do not restart it. The running loop
resumes admission on its next tick after `shachar pause --clear`. Pause is
fleet-wide. Full semantics:
[`docs/scheduler-pause.md`](../../../../docs/scheduler-pause.md).

## Configuration

`.agents/scheduler.toml` holds the committed policy — pane cap, label rules,
worktree conventions, and the `[stall]` section that governs
[stalled-pane detection](../../shachar-scheduler.md#stalled-panes)
(`enabled`, `grace_seconds`, `first_report_grace_seconds`, `settle_seconds`).
Set the [Pi Build and Research commands](../../../../docs/scheduler-configuration-zellij-1.md#scheduler-worker-command-binding)
in the home-local config (`shachar config --paths`). Only the Build command
can be overridden by `$TEVEL_SCHEDULER_WORKER_CMD`.

Those subagents follow the delegation rule
([`docs/agent-tooling.md`](../../../../docs/agent-tooling.md#15-persona-sdlc-roster)).
Every persona dispatch is a direct subagent spawn of the named persona, so its
pinned model, effort and tools apply, and it carries a context brief.
Background execution is only for waiting on non-agent work (long scripts,
compiles, test suites, CI polling); a persona is never run as a background or
read-only delegate. The loop you start as a background process is exactly
that kind of non-agent work; a worker pane is not, and neither is any persona
it dispatches.

`[prompts]` names the instruction files the fleet watches — one list for yours,
one for the panes'. A change to yours can reset this pane when `[compact]` permits a reset; a change to theirs briefs
them. A brief precedes and does not prove a successful checkout refresh. Both are documented in
[`docs/scheduler.md`](../../../../docs/scheduler.md); the only thing it asks of you is
that you not be surprised by a reset you did not cause.

`[compact]` is the other section whose working parts are harness bindings, and it
ships **off** for that reason: it governs whether the loop may reset *your* pane
(see
[You may be a supervisor that was just reset](../../shachar-scheduler.md#you-may-be-a-supervisor-that-was-just-reset)),
and the line that resets an agent, the way an agent loads this runbook, and the
command that measures a context are all properties of whichever agent is in the
pane. They belong in the home-local config beside the worker command. Nothing
in it is yours to switch on mid-run: if a human asks for the fleet to recycle
your context, that is a config change and a `loop` restart, not something you
arrange from here. Full reference:
[`docs/scheduler.md`](../../../../docs/scheduler.md).

`[worker.limits]` caps what a pane may consume — CPU affinity/`nice` is
unprivileged and on by default, plus an off-by-default memory cgroup layer.
The memory layer needs a one-time, per-host root action before it can be
flipped on; that host prerequisite, and everything else about the three
layers, is documented at
[`docs/scheduler.md`](../../../../docs/scheduler-safety-resources-3.md#the-host-prerequisite-for-l2).
A spawn's `worker.limits` journal event reports what was actually applied —
that is where to look if a pane seems to be starving the desktop or getting
killed unexpectedly.
