# Loop, refresh and attachment

**The scheduler picks up its own updates.** A `loop` watches its own binary and
its configuration layers, and — when it is a release build with `[reload]
enabled` — checks GitHub once an hour for a newer release on the fleet's
`[update] channel` and swaps the binary in place (the same step as `shachar
update`). When the binary's bytes or the configuration change, the loop re-execs
itself between ticks. A fix therefore reaches every running scheduler once a
release carrying it is installed, without anyone hunting down panes to restart;
a fix merged to `main` does not reach a running loop on its own. It refuses to
restart into a binary that would not start or a configuration that does not
load, and says so once rather than every tick. Your own `tick` invocations are
already current: each is a fresh process.

Two things follow for you. Do not "helpfully" restart a loop after a new release
lands or someone edits the configuration — it has already done it, and a manual
restart mid-tick is the one way to interrupt a reconcile. And if you see
`scheduler.reload_refused` in a report or journal, the fleet is running **old**
code on purpose: tell the human what the preflight said, because the update is
not live and they probably think it is.

**Do not diagnose a reload from `ps`.** A restart re-execs the same process: the
pid and the name `shachar` do not change, so a process listing cannot tell you
whether it took. The journal settles it: a `scheduler.reloaded` followed by
`scheduler.started` is a restart that took. Only a `scheduler.reloaded` with
nothing after it means nothing is reconciling and a relaunch is warranted.

**Panes that outlived the update are briefed, not restarted.** A worker pane
never reloads — that would kill a live agent — so after a restart every running
pane is still acting on the instructions it read at spawn. The scheduler types a
short "your supervisor was updated, re-read the CLI reference" line into each
pane older than itself, once per version, and reports it as `briefed`. You do
not need to do anything about those. When you need a running agent to know
something *specific* — which the automatic notice cannot say, since a hash does
not reveal what changed — push it yourself:

```sh
shachar brief --run work-a1 "the build instructions changed; re-read the runbook"
```

One line only (Enter submits), and it refuses a pane that has never journalled a
worker event, because that pane might be a bare shell rather than an agent.

**A brief points at files; the refresh phase is what moves them.** Telling a
pane to re-read a workflow document is only true if its own worktree has the new
version — and a worktree is cut from `origin/main` once and never moves on its
own. The notice arrives before phase 11 and may be acted on immediately. Refresh
is separately gated and may skip or fail, so the notice alone never proves the
new bytes are present in the checkout.

One tick, in order:

1. **Reconcile panes** — panes that vanished are marked lost; panes in the
   slaves tab that no live run owns are **adopted** by reading the bead id out
   of their title.
2. **Blockers** — `bd` is asked whether each live run's bead is still workable.
   Before revive on purpose: a bead can gain a blocking dependency after it was
   claimed, and respawning onto one wastes a pane.
3. **Revive** — a lost-but-live run is respawned into a fresh pane, reusing its
   existing worktree and branch. Never re-claimed, never restarted from zero.
   A run that is blocked or exhausted is not respawned: it is **parked**
   instead, and revived once it clears.
   **Park** (in the same tick, after revive) — each blocked or exhausted run's
   pane is closed, the bead is flagged once with a comment and the
   `needs-human` label, and the run holds no slot once the cull succeeds. The `needs-human` label the
   scheduler added goes when the parking episode ends
   ([how](../../../../docs/scheduler-input-failures-1.md#blocked-runs)).
4. **Brief** — panes older than the running scheduler's own source are told to
   re-read the CLI reference. After revive, so a pane respawned this tick is
   already current.
5. **Pull requests** — PR and CI state is refreshed for every live run, so the
   panes and the report show what is open. *Watching only.*
6. **Completion** — dispositions are noticed, including Research handback as well as bead closure.
7. **Stalled panes** — a pane silent for the grace with a byte-identical
   screen is marked `[STALLED]`: inferred from outside, never typed into, and
   cleared once the screen moves. See [Stalled panes](../../shachar-scheduler.md#stalled-panes).
8. **Reap** — a finished run's pane is culled, its worktree removed, and its
   journal archived to `<state_dir>/archive/`. A bead-closed run still working
   a molecule it declared (`shachar molecule --root`) is held (`reap-held`,
   bounded: `reap-hold-expired`); a declared molecule bd shows open (not found
   counts as closed) or a dirty tree keeps the worktree (`worktree-kept`): see
   [the guard](../../../../docs/scheduler-safety-resources-4.md#the-build-molecule-guard).
   **Worktree sweep** (after reap, at most every 15 minutes) — removes the
   trees of closed beads: merged ones at once, others saved under
   `refs/shachar/reaped/` after the grace ([rules](../../../../docs/scheduler.md#worktree-lifecycle)).
   Your manual route: `shachar worktrees` lists, `--apply` sweeps now (deletes; list first).
9. **Spawn** — freed slots are filled from the backlog, in the same tick.
10. **Retitle** — every pane and both tab names are brought in line with
    reality.
11. **Refresh** — on its own interval (5 minutes by default, not every tick),
    the remote is fetched and every live worktree that is *behind on
    agent-facing files* — `.shachar/`, the formulas,
    `AGENTS.md` — is rebased onto `origin/main`, so a skill fixed mid-run
    reaches the panes still working. Reported as `rebased`, and the pane is
    told its checkout moved. Last on purpose; a detached HEAD, a worktree with
    uncommitted changes, one mid-rebase or an already pushed branch is reported
    `refresh-skipped`. A rebase that **conflicts** is aborted, reported as an
    error, and that run is then left alone for good
    ([why](../../../../docs/scheduler-checkout-refresh.md#refreshing-live-checkouts)).
    If you want that branch moved, rebase it by hand in its worktree. The checkout you are
    running in is fast-forwarded too, but only while it is on `main`, clean,
    and carrying no commits of its own — which is what lets a scheduler fix
    merged to `main` reach your own repo. The running loop still executes the
    old binary until a release carrying the fix is installed (see above).

## Attaching a pane, or running headless

Everything above describes the ordinary shape: one `loop`, one pane. One
process can also serve the fleet with **no pane watching it**, or a second pane
can follow the first. One fleet serves the repository; only one process holds
the conductor election at a time.

**`attach`** is what a supervisor pane does instead of `loop` when a
*conductor already exists* for this session:

```sh
shachar attach
```

This stamps your pane as the fleet's supervisor and then either conducts
(if no other process holds the election) or **follows**: it prints the fleet's
reports as another process produces them, byte-identical to ticking it
yourself — you cannot tell from the output which one is happening, and you do
not need to. Attaching a second pane silently takes over supervision from the
first (last-writer-wins); do not `attach` from two panes expecting both to stay
live.

**A headless start** — a conductor with no supervisor pane at all — is a
different runbook, not a variant of "start the loop":

```sh
zellij attach -b <session-name>          # or: zellij --session <name> ...
shachar serve --session <session-name>
```

`serve` registers the fleet with **no** home pane: nothing is retitled, no
focus is restored, and there is no supervisor pane for the loop to reset —
its questions surface only through `shachar status` / `questions`, which is
where you read them whether or not anything is attached. Needs a session to act
against: `--session`, `[zellij] session` in config, or being started from inside
that session.

**What a follower pane shows.** A pane that lost the election, or `attach`ed
while another process conducts, prints exactly what the conductor is
printing — one report per interval, same format, same exit-code contract.
[The checkpoint discipline](../../shachar-scheduler.md#a-closed-bead-is-your-checkpoint-report-it-then-re-derive-the-fleet)
above works unchanged either way. If the conductor holding the lock dies, a
follower is promoted within one poll — you may notice a `scheduler.started`
line appear in the stream where you would otherwise not expect one; that is
the promotion, not a restart you caused.

**Do not start two `loop`/`serve`/`attach` invocations expecting two
conductors.** Only one holds the election at a time; the rest follow. That is
by design, not a race to avoid.

