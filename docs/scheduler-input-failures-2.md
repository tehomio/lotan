# Scheduler: Input Failures (part 2)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-input-failures-1.md) · [Overview](./scheduler.md) · [Next →](./scheduler-input-failures-3.md)

## Stalled panes

`[NEEDS INPUT]`, `[BLOCKED]` and `[EXHAUSTED]` are all *reported*: the pane's
own agent calls `lotan ask` / `blocked` / `exhausted`, or `bd` says a
dependency is open. That channel needs the agent to be running. An agent frozen
at a harness prompt — waiting on a permission grant it cannot get, or a question
it has no way to answer — is not running anything, which is exactly the one
case that channel cannot see. Nothing that reads only what a pane *reports* can
close that gap: to the reporting channel, a pane stuck at a prompt looks
identical to one quietly working. Closing it takes reading the pane's own
screen.

A **stall** is the scheduler's own inference, made from outside the pane, and
it needs two independent signals to agree before it commits to anything:

- nothing has been journalled by the pane's own agent for `stall.grace_seconds`,
  or for the shorter `stall.first_report_grace_seconds` before its first report
  (see below). A long-running shell command with no output looks the same for
  a while, so this alone proves nothing; and
- the pane's screen is byte-identical across a `stall.settle_seconds` gap (any
  screen is briefly still between repaints, so this alone proves nothing
  either).

A confirmed-static screen that shows a harness `Error: 429` also holds the
run's provider, so new panes start elsewhere (see
[Provider holds from a frozen 429](./scheduler-usage-throttle.md#provider-holds-from-a-frozen-429)).

### Before the first report

A pane whose agent has reported nothing since its spawn or revive is judged on
the shorter `stall.first_report_grace_seconds` (default 180s) instead, so an
agent stuck at a harness prompt such as project trust is marked in minutes. Any
`actor=worker` event counts as the agent reporting, except the wrapper's own
`worker.started`, `worker.limits`, `worker.sandbox`, `worker.usage`, `worker.finished` and
`worker.failed`. The same screen confirmation applies, and the `run.stalled`
reason says the agent has reported nothing and may be waiting at a harness
prompt. An adopted pane is judged on `grace_seconds`, since its history is
unknown; a pane whose wrapper has already exited is judged on `grace_seconds`
as well (dead workers are a separate phase). `0`, a negative value, or one at
least `grace_seconds` turns the shorter grace off. The first report retracts the
marker on the next tick.

### The spawn-budget backstop

A stall needs a screen to read; a pane that is quiet for a whole spawn budget
needs only the clock. Every spawned or revived pane is handed a budget
(`[spawn_budget]`, see [Configuration](./scheduler-configuration-zellij-1.md#spawn_budget-and-top_tier))
and the scheduler judges the pane against it, after the memory-wedge check:

1. **One re-dispatch.** Quiet for a whole budget: the scheduler journals
   `run.respawned` (`by: scheduler`) and ends the pane (SIGTERM to the wrapper's
   process group when the wrapper leads its own group, else the wrapper alone or
   closing the pane, never both). It spawns nothing itself: reconcile marks the
   run lost once the pane is gone and the normal revive re-dispatches it with a
   new spawn token.
2. **Then park.** Quiet for a whole budget again (measured from the
   `run.respawned`) journals `run.exhausted` with reason `spawn-budget`, and the
   next tick parks the run `needs-human` and culls its pane. `off-workflow` is a
   separate park reason that this ladder never produces; see the
   [off-workflow park](./scheduler.md#off-workflow-park).
3. **No re-dispatch at a merge or deploy step.** A run silent at `build.merge`,
   `build.deploy`, `build-direct.finish` or any `deploy.*` step, a run its own
   pane already re-spawned (`run.respawned`, `by: pane`), and a run with revive
   disabled go straight to step 2.

A pane whose spawn record carries no budget (adopted or spawned by an older
scheduler) is not judged.

**Off-screen work counts as activity.** A quiet journal is not proof of an idle
pane: a subagent resolving a merge conflict, or a long edit-and-test loop,
reports nothing. Before either step above, the scheduler looks for signs of
work it can read without the screen, and any sign newer than the budget holds
the pane for this tick exactly as a journal record would (a `budget-held`
report action names it; nothing is journalled):

- **a new commit** in the run's worktree: the newest entry of the worktree's
  `HEAD` reflog (a commit, merge, checkout or reset). The scheduler's own
  targeted-refresh sync commits (reflog message `lotan refresh: ...`) are
  skipped;
- **changed files** in the run's worktree: the newest modification time among
  the paths `git --no-optional-locks status` lists (modified, staged or
  untracked; ignored files are not listed, and the probe never rewrites the
  index);
- **a growing session file or a running subagent**: the newest modification
  time of any file in the agent's session directory for the worktree, Pi's
  `$PI_CODING_AGENT_DIR/sessions/--<worktree>--/` (default `~/.pi/agent`),
  where subagent sessions and artifacts are written too, and Claude Code's
  `~/.claude/projects/<worktree>/`.

The ladder is unchanged otherwise: once the newest sign is itself a whole
budget old, the run is judged again, so a really dead pane is still
re-dispatched and then parked. Every probe is best-effort: a run without a
worktree on record, a worktree git cannot read or a missing session directory
gives no sign, never an error. A long command that writes no file, no commit
and no session line is still invisible to it.

### The worker-health watchdog

Phase 9 handles a worker that *reported* its exit, revive handles a pane that
is gone, and the spawn budget handles a pane silent for a whole budget. The
watchdog (`internal/watchdog`, phase 8.6, straight after the spawn budgets)
covers the worker that fails without saying so while its pane stays on screen,
and does not wait for the budget:

- **Crashed.** The wrapper pid its `worker.started` recorded no longer exists
  (`ESRCH`), yet no `worker.finished` or `worker.failed` ever came — a SIGKILL
  or the OOM killer — and the agent has been quiet for
  `guardrails.dead_worker_grace_seconds`. A pid that cannot be probed, or that
  now belongs to another process, counts as alive.
- **Unresponsive.** An ACP worker (`lotan worker --harness agy`) whose
  `<run dir>/worker-heartbeat.json`, stamped with the run's *current* spawn
  token, has not advanced for `stall.grace_seconds`, with nothing journalled
  in that time. Both thresholds follow the existing knobs: stall detection off
  (`stall.enabled = false` or `grace_seconds = 0`) turns the unresponsive
  check off, and `dead_worker_grace_seconds = 0` turns the crash check off.
  A heartbeat with `rate_limited` set is a worker waiting on its provider, not
  an unresponsive one. A run with no matching heartbeat (a non-ACP worker, or
  one that has not written yet) is not judged on staleness.

A failed worker is **replaced**: the scheduler journals `run.respawned`
(`by: watchdog`, with `state`, `reason`, `quiet_seconds`, `replacement` and
`max_replacements`) and ends the pane exactly as the spawn-budget backstop
does, so revive re-dispatches it with a new spawn token — which is also why the
replaced worker's lingering heartbeat file is never read for its successor.
Replacements are **bounded**: two per episode (since the last `run.claimed` or
`run.resumed`), counted from the journal. The next failure journals
`run.exhausted` (reason `worker-watchdog`) and park takes the run to a person.
A run at a merge or deploy step, or with revive off, is parked at once instead,
as under the spawn budget. A stale heartbeat does not condemn a worker that
still shows off-screen work inside the limit (a commit, a changed file or a
growing session, as above): such a run is held for the tick (`watchdog-held`).

### What this can and cannot tell apart

Read the guarantee narrowly, because it is an inference and not a measurement.
**Nothing here detects "busy".** A pane sitting on a long shell command that
prints nothing presents exactly the two signals above — a quiet journal and a
static screen — and there is no third signal that would separate it from an
agent that has genuinely stopped.

What actually keeps a working pane unflagged is, in order:

1. **`stall.grace_seconds`, and it is the primary defence.** At the 900s
   default, a working agent will almost always have journalled a phase, a PR
   update or a report inside the window, and one line is enough to reset the
   clock. Shortening it is what turns this from a conservative marker into a
   noisy one. The 180s first-report window is weaker on this count: an agent
   that spends its first minutes reading the goal and the code before its
   first phase report can legitimately stay silent past it. There the screen
   sample (item 2) carries more of the weight. That is acceptable only
   because the marker does nothing to the run, and the first report retracts
   it.
2. **The screen sample, which is a second signal and depends on the harness.**
   In practice a real agent harness repaints its footer — a spinner, a token
   counter, an elapsed timer — well inside `settle_seconds`, so a busy pane
   fails the byte-identical test even mid-command. That is an *observation
   about the harness*, not something the scheduler enforces or the test suite
   proves: the suite proves only that a screen which does change is never
   flagged. A harness that renders a genuinely static screen for longer than
   the grace would be flagged, and the answer there is to raise
   `stall.grace_seconds` or turn the check off.

This is why the marker deliberately does nothing to the run (see below) and why
the grace is set as generously as it is: a marker that is occasionally late
costs nothing, while one that is occasionally wrong on a working pane teaches
whoever reads the tab bar to ignore it.

The quiet clock counts only what the pane's own agent wrote. The scheduler's
routine bookkeeping — a PR-state refresh, for instance — is not the pane
proving itself alive, and a clock that counted it would be reset on every tick,
so the detector would never fire.

Only when both hold does the scheduler write `run.stalled` and stamp
`[STALLED]` on the pane and both tab names. It reads the pane with
`zellij action dump-screen -p <id>` and **never focuses a pane and never types
into one** — the whole of its interaction with a stalled agent is looking at
what is already on its screen.

A stall is never judged for a run that is already exhausted, blocked, awaiting
an answer, or done — those are quiescent *by design* and each already carries
its own reason for the silence; a stall exists to explain silence that nothing
else has.

Nor is a stall judged for a run reconcile keeps and reports while its agent may
still be running: its pane sits outside this fleet's worker tabs (when this fleet has
no worker tabs at all, only a pane in a worker-named tab). Its screen is not read, and a stall it already
carried is retracted (`run.unstalled`, "its pane is outside this fleet's worker
tabs"): asserting one would retitle a pane in a tab this fleet does not hold
and stamp `[STALLED]` on this fleet's tab names, which do not hold the pane. The kept-pane report is what tells you to go and look.

Unlike a block or an exhaustion, a stall does **not** stop revive or reap and
does not hand the bead back: the pane is alive and holding real work in
progress, so this makes the stall *visible* and does nothing else to the run.
If the pane's process dies, the ordinary lost/revive path takes over — the run
resumes and the stall clears with it.

**It clears itself.** The moment the screen moves again, the scheduler writes
`run.unstalled` on the very next tick — no restart, no human action. That is
also why there is deliberately no `stalled --clear` command: a stall is
*inferred*, not reported, so it re-derives (and retracts) itself every tick.
Turning detection off is the one exception, and it retracts too: setting
`stall.enabled = false`, or `stall.grace_seconds = 0`, clears any `[STALLED]`
marker already recorded on the very next tick, the same way disabling any other
inferred fact would have to. Since a stall is inferred, the check being off is
the one thing that would otherwise strand that inference forever — stuck on the
pane and both tab names, with no command able to clear it.

