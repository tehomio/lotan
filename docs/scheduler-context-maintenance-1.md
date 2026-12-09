# Scheduler: Context Maintenance (part 1)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler.md) · [Overview](./scheduler.md) · [Next →](./scheduler-context-maintenance-2.md)

## Keeping the scheduler's own context small

The scheduler agent is a dispatcher that runs for hours, reading one tick report
after another, so its context is a resource the design protects deliberately.
Everything it could want is re-derivable from `shachar status`, which
means it never needs to remember anything.

The tick report is therefore lean by default:

- skipped beads collapse to **counts by reason** — a hundred ready beads in no
  drain are one line, not a hundred;
- archived runs drop out of the run table;
- `--verbose` restores the per-bead detail, for a human debugging;
- `--json` is complete but large, and is for tooling rather than for the agent.

The runbook ([`.shachar/skills/shachar-scheduler.md`](../.shachar/skills/shachar-scheduler.md))
makes the other half binding on the agent: never read code, diffs, logs, bead
descriptions, or run journals; forget each tick once acted on; keep what it
carries between checkpoints near-empty. A scheduler running for hours should
carry about as much context as one started a minute ago, and nothing is lost by
that, because the journals are the memory — the agent is not.

Note that it does **not** ask the agent to compact, or to restart in place of
compacting. Both were instructions here once, and neither was performable; see
[The bead-close checkpoint](scheduler-context-maintenance-1.md#the-bead-close-checkpoint) below for why, and for
what the agent does instead. What the agent cannot do to itself, the **loop** can
do to it from outside — see
[Resetting the supervisor's pane](scheduler-context-maintenance-1.md#resetting-the-supervisors-pane).

Under a [conductor](scheduler-conductor.md#one-conductor-one-fleet) this mechanism is per fleet,
not per process: the fleet has **one compactor while it has a live supervisor
pane**, built when that pane appears and dropped the moment liveness checking
finds it gone, so a re-`attach` gets a fresh one rather than a stale cooldown
clock. A **headless** fleet (`serve`, or a registration with no pane) has no
compactor at all — there is no pane to reset — and its questions surface the
only way a headless fleet's ever can: through `shachar status` / `questions`,
read by whoever is watching it.

### The bead-close checkpoint

Keeping context small used to be a disposition — "compact every few ticks" —
and a disposition gets judged while busy, which is exactly when it is not
applied. So the runbook anchors the habit to a discrete event instead: a
**closed bead**. When a tick reports the `bead-closed` action, the agent
reports the bead that closed, and then reports the panes still running from a
fresh `shachar status`. The reap that follows is not always in that tick: a
Build run closes its goal bead before its pane finishes, so reap holds it
(`reap-held`) until its molecule closes or its pane reports done. The tick that
reaps it then reports `archived` with `worktree-removed` or `worktree-kept`, or,
when the hold ran out, `reap-hold-expired` (see
[the build molecule guard](scheduler-safety-resources-4.md#the-build-molecule-guard)).
`worktree-removed` and `worktree-kept` can also come from the worktree sweep on a
later tick, naming a run, a bead or a kind rather than the run that just closed;
those are not a bead-close checkpoint (see
[Worktree lifecycle](scheduler.md#worktree-lifecycle)).

What the agent may report is deliberately narrow, because reap and archive
usually land in the *same* tick as the close (a Build run's may wait for its
molecule): by then the run is out of the runs table and
out of `open_pull_requests`, so its title and PR number are no longer in the
report at all. The runbook tells the agent to report the run id, the archive
path and any error, and explicitly not to go looking for the rest — the journal
has just been archived (and reading journals is forbidden), and rebuilding the
detail from an earlier tick is the carrying-forward the same section bans. The
merged pull request is where that detail belongs.

**It is not an instruction to compact, and that is on purpose.** An agent
cannot compact itself on demand — compaction is a human-invoked action or an
automatic runtime action, not something an agent triggers mid-session — so a
runbook that ordered it would be ordering something unperformable. The restart
alternative is worse than useless here:
the `loop` is a background process the agent started from its own session, so
tearing the session down takes the reconciler with it, which is the manual
mid-tick interruption [Reloading its own code](scheduler-recovery-reload-2.md#reloading-its-own-code) exists
to prevent. What the agent actually controls is how little it carries between
checkpoints, and re-deriving from `status` is what enforces that.

The agent's side of that is unchanged by anything below. What changed is that
the *loop* — a separate process, which survives a reset of the pane — can now
act on the same checkpoint from outside, and
[Resetting the supervisor's pane](scheduler-context-maintenance-1.md#resetting-the-supervisors-pane) is that
mechanism. The two are complementary, not alternatives: a reset with no
discipline behind it just refills the context faster.

The second step is therefore the load-bearing one. Answering from
`shachar status` rather than from the tick report just read forces the
fleet picture to come from the script, which is the premise the whole design
rests on; and it drops the closed run for free, since an archived run is not on
the board at all. Several beads closing in one tick is one checkpoint, not one
per bead.

**The `reap.require_pr_merged` caveat.** With that option on, a tick can emit
`bead-closed` and then *refuse* to reap, holding the pane and logging an error,
because the bead closed while its pull request did not merge. The close is
still a real checkpoint — the report and the re-derivation both still apply —
but the run is *not* over, and the tick's error block is the part that matters.
Nothing is discarded on the strength of the close alone. A research run (one
dispatched from a hub dashboard request) is not held by
`reap.require_pr_merged`: it opens no run pull request, so its ending is reaped
without that refusal. By mode: an initial publish releases the converted goal to
`open`, an amendment publish closes it, and abandon releases it; the run is
reaped once `bd` no longer shows the bead `in_progress` (see
[Hub dashboard](./scheduler-web.md#the-completion-rule)).

Both steps are readable with what already exists: bead closes appear in the
tick report's actions, and the pane picture comes from `status`.

### Resetting the supervisor's pane

Every other mechanism in the package reaches **down** into a worker pane. This
one reaches **up**, into the home pane the loop was started from — the
supervising agent's own terminal. The asymmetry it corrects is structural: a
worker pane lives for one bead and is reaped, so its context is recycled for
free, while the supervisor is never reaped and accumulates every tick report of
every run when it needed only the last one.

The agent cannot fix that itself, for the reason above. The loop can, because it
is a **different process**: it survives the reset of the pane it is typing into.
So, on a trigger, it does what the pane cannot do to itself:

1. waits for the pane to go **quiet** — two byte-identical viewports, the same
   settle test [stalled panes](scheduler-input-failures-2.md#stalled-panes) makes, resting on the same
   observation: an agent that is working repaints its own footer, and one that is
   waiting does not. A pane still repainting is mid-turn, and a reset verb typed
   at a mid-turn agent is not a reset — it queues and arrives as a *prompt*, so
   the context is not dropped and the brief behind it explains a reset that never
   happened. Seen moving, the whole thing is deferred to a later tick;
2. types the configured **reset line** into the home pane;
3. waits the same way again — which is what lets a slow start-up hook (a
   context-priming command a fresh session runs, say) finish before anything else
   is typed at it;
4. types **one line** — a brief.

Note the asymmetry in step 1: a viewport that cannot be *read* is not evidence of
a busy pane, so an unreadable one proceeds. Only something actually seen moving
holds a reset back — otherwise a broken `dump-screen` would masquerade as a
permanently mid-turn supervisor and switch the whole mechanism off in silence.

The brief is one line because that is what a pane can be told: `write_chars`
collapses whitespace and sends a single carriage return, and a TUI agent reads
Enter as *submit*, so a second line would land in the next prompt. It leads with
the harness's own way of loading this runbook, and then says only the two things
a fresh context cannot re-derive:

- **which beads finished** since the last reset. Those runs are archived and
  their panes are gone, so `status` will never mention them again — if the brief
  does not name them, nothing ever will;
- **that the loop is still running**, with its pid. Every runbook tells a fresh
  supervisor to start the loop as its first act; one that came up *because* the
  loop reset it must not, or the session ends up with two fleets reconciling one
  board.

It deliberately does **not** paste the board. `status` answers that, more
recently and better, and a brief that shipped a run table would re-teach the
supervisor exactly the habit the reset exists to break.

**Three triggers.** A **closed bead** is the interesting one — the same
checkpoint above, acted on mechanically instead of dispositionally. The **token
ceiling** (`compact.token_threshold`, 100k by default) is the backstop for the
long stretches where nothing closes. And an **edited runbook** — see
[When the instructions change](scheduler-context-maintenance-2.md#when-the-instructions-change) — which is the one
trigger that is not about size at all.

**Nothing here can measure a context on its own.** How you ask an agent how big
its conversation is, is a property of that agent, so `compact.tokens_command`
names a command that prints a token count and the package reads the integer off
its last line. Leave it unbound and the ceiling is simply not enforced; the
bead-close trigger still works. Every way the answer can be unknown — no probe,
a failing probe, a probe printing prose — is treated identically: an unknown
context size is never evidence of a large one, so nothing is reset on the
strength of it, and the complaint goes to stderr once per loop rather than once
per tick. The probe is run with `TEVEL_SCHEDULER_COMPACT_NONCE` set to the marker
the last brief typed into the pane, which is how a probe tells the session it
should be measuring from any other the same agent has open on the same
repository — a reset can start a *new* session, and the loop's inherited
environment still names the old one.

**A cooldown, and why it is load-bearing.** `compact.cooldown_seconds` (five
minutes by default) refuses a second reset inside the window. An agent needs
long enough between resets to act on a brief — and a probe needs long enough to
notice the session it was measuring has been replaced, or it reports the same
over-threshold number every tick and the pane is cleared on every one of them.
Beads closing inside the window are not lost: they accumulate in the loop and
are named by the next brief.

**Failure policy** splits at the reset line. If *that* write fails — or step 1
found the pane busy — nothing else happens: no journal entry, no cooldown, and the
accumulated closes stay pending, so the next tick tries again against a pane whose
context was never touched. Once
it has landed, the brief goes in whatever the settle check said — a supervisor
whose context went blank with no explanation is worse off than one briefed a
second early — and a brief that then fails is recorded rather than retried,
because retrying would clear the pane twice. A reset never takes the loop down:
its whole surface is typing into a pane and shelling out to a probe, and a
failure there leaves the supervisor with the context it already had, which is
the state every loop before this ran in permanently.

**Off by default, and the switch means something.** `[compact] enabled` is the
one assertion that the home pane holds an *agent* rather than a shell — a reset
verb one agent CLI understands is a line of prose to the next, and a shell would
run it. So `enabled`, `reset_line`, `skill_command` and `tokens_command` are
harness bindings and belong in the home-local layer (the `local_config` path `shachar config --paths` prints), exactly like
`[worker] command`; the committed policy in `.agents/scheduler.toml` ships the
mechanism switched off.

**The human-gate alert.** The same pane carries one more line. Some parks never
end by themselves: [human-gated parks](scheduler-input-failures-1.md#blocked-runs)
wait for a person, and a supervisor that only reads tick reports may not look.
When `[compact] enabled` is true and the owning fleet has a live registered home
pane (its registry `home_pane_id`, confirmed live this rotation), the compactor
the conductor keeps for the fleet types the alert into that pane — only the
fleet's registered home pane, nothing else. A headless fleet (`serve`, a
registration in another zellij session, a pane that is gone) and a fleet with
`[compact]` disabled are never read or typed for it. The
alert uses the same settle test as the reset: a pane seen repainting defers it
with nothing typed or journaled, and an unreadable pane (or
`settle_poll_seconds = 0`) proceeds. It is attempted only on a tick where the
reset was not attempted — never on a tick that attempted a reset — which can
delay it by a tick. It is one batched line of fixed wording:
`shachar: N parked run(s) need a person - <run> (bead <bead>): <phrase>; … - see shachar status`.
The phrases are: `needs-spec` "needs Research", `excluded-label` "blocker is
parked by a label", `outside-focus` (outside every drain) "blocker is outside the
focus", `exhausted` "exhausted", `unnamed-block` "blocked, no blocker named",
`strand` "worker died repeatedly". A run or bead id that does not match `^[A-Za-z0-9._:-]+$` is
replaced by "see shachar status". No label, reason, action, remedy or other
tracker text is ever typed. After a successful write, `run.human_alerted`
`{run_id, parked_at, channel: "home_pane"}` is journaled per run, so the alert
fires once per park episode: a restart or re-exec never repeats it, and a new
episode (after `run.unparked` or a fresh `run.parked`) alerts again. A failed
write journals nothing and is retried next tick. It adds no config key, reuses
`settle_poll_seconds` and `settle_timeout_seconds`, and never touches the
reset's cooldown, nonce or `scheduler.compacted`. When the alert cannot be
typed, the one-line WARN notice (emitted on stderr and logged at WARN by every
conductor-served tick, for every fleet, on the tick a run newly parks
human-gated) and the `human_gated` list of `tick --json` and `status --json`
remain the only channels.

The reset and the human-gate alert fire only from the conductor's service of a
fleet with a live registered home pane — `loop`, `serve`, `attach`, or a
hand-run `tick` when the fleet is registered, which types only into that
registered pane — and never from a `tick` with no registered fleet. An operator
may well run `tick` from an ordinary shell, or from a pane that is not an agent
at all, and nothing should type into a terminal on the strength of that. And
`shachar compact` runs the reset only, never the alert. To prove the bindings on
purpose:

```sh
shachar compact --reason "checking the bindings"
```

which runs the same sequence once, ignoring both triggers and the cooldown —
and, run from the supervised pane, resets the caller. That is the point: it is
how you find out whether `reset_line` and `skill_command` mean anything to the
agent in there before a bead closes at 3am and answers the question the
expensive way. It still honours `enabled`, and names the key if it is off.

Each reset writes a `scheduler.compacted` event to the shared `_scheduler`
journal — the trigger, the measured size, the marker, the beads named, and
whether the pane had settled. That entry's timestamp *is* the cooldown clock, so
a loop that [reloads](scheduler-recovery-reload-2.md#reloading-its-own-code) mid-cooldown does not reset the pane again the moment it comes up.
