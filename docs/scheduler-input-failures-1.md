# Scheduler: Input Failures (part 1)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler.md) · [Overview](./scheduler.md) · [Next →](./scheduler-input-failures-2.md)

## Human input

**The scheduler itself is the live producer of this channel.** When
[a bead has died and been retried past its threshold](scheduler-safety-resources-1.md#dead-workers), the
scheduler raises a question against its own run:

```sh
# from the scheduler, on its own behalf — this is what a block actually does
lotan ask --scheduler --question "tevel-a1 has died 3 times…" --no-wait
```

That is what `[NEEDS INPUT]` on both tab names means in practice: nothing
before this fix ever wrote `input.requested`, across the fleet's whole
history, because nothing raised one.

**A pane running [`lotan-build`](../.lotan/workflows/lotan-build.md) asks at most one
question per run**, and only at a real fork: something only the requester can
grant, asked with the concrete failure in hand and the smallest change as the
recommended option (the FORK rule in
[`.lotan/workflows/lotan-build.md`](../.lotan/workflows/lotan-build.md)). It asks with
`lotan ask --timeout 3600`, so the pane waits at most an hour; unanswered,
it exits with a report, the question on the goal bead. After that a person
answers in three steps, in this order: the answer as a comment on the goal bead
(the resumed run reads the bead first), then `lotan answer --run <bead>
--answer "see bead"` to retire the pending question, then `lotan exhausted
--clear`. Everything else it
decides and records. A Build pane holding on a question for longer than that,
or on a second question, is not the workflow working as designed.

A persona's `needs-confirmation` exit in a fleet pane (an unattended run) halts
the run as today; only a human-attended run is asked.

**The pane-ask API is the same for every worker command**, without `--timeout`
for a requester decision that waits for the requester (Research), and both
kinds answer through the same durable channel — a question recorded
in a journal, answered later, possibly by a different scheduler process:

```sh
# from inside a pane — blocks until answered
lotan ask --question "dev or prod for this migration?" --option dev --option prod

# from the home pane, answering either kind
lotan questions
lotan answer --run tevel-a1 --answer dev
```

`lotan ask --admin-only` marks a question only an admin may answer (the
`admin_only` key on `input.requested`): the client refuses an `operator`,
`viewer`, or `supervisor` answer to it, and the waiting `lotan ask` skips any
answer whose role is not admin. On routine (non-`admin_only`) questions, the
`supervisor` role is accepted without a tracker read — including on a
deploy-bead run, matching 0.27.0 — while deploy approval stays admin-only via
`--admin-only` and `askApproved`. Inside the managed supervisor runtime
(`LOTAN_SUPERVISOR_RUNTIME=1`), a local `lotan answer` writes `role=supervisor`
and refuses `admin_only` questions; outside that runtime, a local `lotan answer`
carries no role and counts as an admin's. The `lotan-deploy` "Approve this
deploy?" gate always asks with `--admin-only`.

A run with an unanswered question is never merged.

## Blocked runs

A question and a block are different things, and the scheduler treats them
differently. A question has an answer somebody can type. A **block** has a
*bead*: the run's work cannot proceed until another bead lands, and no answer
moves it.

Either end can report one:

```sh
# from inside a pane, as its last act, right after wiring the dependency with bd dep add
lotan blocked --by tevel-7brd --reason "the account must exist first"

# and, once the blocker is gone, from the same pane
lotan blocked --clear
```

Inside a worker pane (`$TEVEL_SCHEDULER_RUN` set), `blocked` and `exhausted`
without `--clear`, and `done --bead-status` with anything but `closed`, refuse
(exit 2) a `--run` that is not the pane's own: a pane may park only its own run.
Runs spawned by a current scheduler carry a per-spawn token, exported to the
agent as `$TEVEL_SCHEDULER_SPAWN`, and parking reports on such a run need that
token too. The other way through is from a person's own terminal with
`$TEVEL_SCHEDULER_RUN` unset: pass `--human`, which is journalled with actor
human, as in `lotan blocked --run <id> --reason "..." --human` from a terminal
where `$TEVEL_SCHEDULER_RUN` is unset (not a worker pane). `--human` inside a pane
is refused (exit 2). `--human` relaxes the own-run guard only for the parking
reports (`blocked` and `exhausted` without `--clear`, `done --bead-status` with
anything but `closed`). On `blocked --clear` and `exhausted --clear`, which are
unguarded, it changes no guard but still journals the clear with actor human.
With `done` closed it is accepted and has no effect, since the closed path is
unguarded and journals `worker.completed` without an actor. Runs spawned before this
change keep the env-only rule; a run whose journal cannot be found is treated as
legacy (env-only), and a journal that exists but cannot be read refuses the report.
`--clear`, `report`, `pr` and `done` closed are
unguarded. This is a guardrail, not authentication: every agent runs as the same
OS user; the token is readable from the journal, `ps` and `/proc/<pid>/environ`;
`--human` can be typed by anyone; and a same-user process can write the run's
journal directly (append `run.blocked`, or forge a `run.spawned` or `run.revived` event). The change raises the bar from unsetting
one variable to deliberately stealing another run's token or impersonating a
human in the journal.

...and every tick the scheduler asks `bd` about each live run's bead
independently, recording a block whether or not the agent inside was still
alive to report one. That check is why blocks get noticed at all: `bd ready`
already filters blocked beads, but it is consulted **once**, at spawn. A bead
that gains a blocking dependency *after* it was claimed — which is exactly what
happens when a pane discovers its work needs another bead first — stays `open`,
keeps its pane, and looks healthy to every other signal the scheduler polls.

What a block does — it parks the run, as an exhaustion does below:

- **culls the pane.** The supervisor closes it on the same tick or the next,
  through the terminate-first close that reap uses. When that cull succeeds, the
  run holds no pane, and from the tick after it stops holding a slot (see below).
  A cull is refused and the pane is kept when the pane is the home pane (left
  open silently) or sits outside this fleet's worker tabs (reported as
  `pane-kept` on the tick). A refused cull keeps the pane, the `[BLOCKED]` marker
  on it, and the run's slot. A fresh agent would come up only to announce it has
  nothing to do;
- **flags the bead.** The bead gets a comment (the reason, where the
  run stopped, its blockers, how to resume) and the `needs-human` label, unless
  it already carried the label. The scheduler journals the parking
  (`run.parked`, naming the label it is about to add) before it adds the label,
  and records `run.park_labeled` once `bd` has added it. A label add that `bd`
  refuses, or a restart between the two, is retried on later ticks without a
  second comment, and the label still counts as the scheduler's, so it is
  removed when the episode ends. That includes a `needs-human` a person added by
  hand while `bd` was refusing the add: the scheduler cannot tell it from its
  own, so it is removed too. The comment is posted before `run.parked` is
  journaled, so a crash or a failed journal write between the two can post the
  comment a second time on a later tick. Worker text (reason, where the run
  stopped, blockers) is stripped of control and bidi characters
  (`term.ScrubName`) in the comment, the tick's parked line and the journal's
  `reason` and `node`; `blocked_by` stays raw;
- **keeps the run.** The bead stays `in_progress`, and the run keeps its branch
  and worktree. It is not released or archived. Once its pane is gone it no
  longer counts against `max_panes` or the conductor's spawn budget, and from
  the moment it is blocked the usage throttle neither counts it toward its force
  cap nor retires it (a handoff already pending for it is dropped). The slot is
  freed from the tick after the cull, not at the cull itself: reconcile marks the
  run lost on the next tick, and only a lost parked run holds no slot. A refused
  cull never frees it;
- **stops the run being revived** while the block stands, and the tick says
  `revive-skipped` and why;
- **marks both tab names** with `[BLOCKED]` while any parked run exists, and
  **leads the tick report**, unsummarised, as the one thing the agent driving
  the fleet is expected to act on before anything else. `lotan status` lists
  it too.

**Off-workflow park.** A third park beside the block and the exhaustion: a Build
run that shows a pull request while neither a Build position report nor a
declared molecule exists for it is parked `needs-human` with the reason token
`off-workflow`, by the scheduler, in the tick that first sees the pull request.
It takes the same path as a block: `run.blocked` (from the scheduler, reason
`off-workflow: pull request #<n> shows no Build position reported and no molecule
declared`), then `run.parked`, the `needs-human` label, the alert, and the pane
closed. The pull request, the branch and the worktree are kept. It is
human-gated as an unnamed block (kind `unnamed-block`, never `strand`): only a
person's `blocked --clear` ends it. See the
[Off-workflow park bullet](./scheduler.md#off-workflow-park) for the rule.

**Human-gated parks.** Not every park ends by itself. On the tick a run is first
flagged, its park is *human-gated* if and only if the run is exhausted; or it is
blocked with no named blocker (an agent's unnamed block, or the dead-worker
strand); or it is blocked by a named bead the fleet will not dispatch: a blocker
labelled `needs-spec` (always), a blocker carrying a
label the effective selection excludes (with a live drain only `no-auto`, unless
the drain containing the blocker allows it by name; with none,
`[selection] exclude_labels`), or, with a live drain, a blocker outside every one.
Molecule-shaped beads are never blockers here. The pane's ignored-beads list does
not suppress an otherwise real ordinary-goal blocker from the tracker; such an
admission-ignored blocker can still gate under the existing classes, including
`needs-spec`. A blocker the fleet can drain itself never gates a park, which
reads as before. The scheduler reads each blocker's labels with `bd show`
on that tick. A failed show defers flagging only for the runs naming that
blocker; with a live drain, a failed drain-membership listing defers every run
that names a blocker. A deferred run still has its pane culled, but nothing is
commented, journaled or labelled; the tick reports an error and the flag is
retried next tick, so no wrong classification is ever journaled for an episode.
The classification is made once per park episode and journaled in `run.parked` as
the optional key `human_gate` `{kind, action, blockers}` (an off-workflow park
is gated as `unnamed-block`), where `kind` is one of
`needs-spec`, `excluded-label`, `outside-focus`, `exhausted`, `unnamed-block` or
`strand`. A `run.parked` without the key folds as not human-gated, so old journals
fold unchanged, and later ticks never reclassify. A gated park's tick action line
ends "flagged for follow-up; bead kept in_progress with its worktree — needs a
person: <action>", and the bead comment's resume clause reads "<ids> await a
person: <action>", followed by "; <ids> must also close in bd" for any other named
blocker that is not gated. The `needs-spec` action is "request Research (web
console or lotan-research)"; other actions name the label to remove (and the allow
command, when a `no-auto` blocker sits inside a drain) or the outside-focus remedy
(work the blocker by hand, or widen or end the drain), and exhausted, unnamed and strand parks keep their
existing remedy text (`exhausted --clear`, `blocked --clear`, `release`). Only an
ungated park with named blockers says it unblocks by itself. For each named
blocker that makes a park human-gated, the scheduler also posts one `bd` comment
on the blocker bead, batching every waiting run (run and bead) not already named
on it in that run's park episode, with the action. The comment is posted first,
then `run.blocker_commented` `{run_id, blocker_id, parked_at}` is journaled once
per run named. A refused comment journals nothing, is reported as a tick error and
is retried next tick; a crash between the two can repeat the comment once. Note
that the blocker bead is never labelled: `needs-spec` already parks it, and a
`needs-human` there would have no owner to remove it. The tick text prints a
`NEEDS A PERSON — N parked run(s):` block after the blocked runs, one line per run
(`<run> (bead <bead>) blocked by <blockers or (none named)>: <action>`), and
`tick --json` and `status --json` carry the key `human_gated`; `status` text adds
no block. On the tick a run newly parks human-gated, a conductor-served tick emits
one batched WARN notice line on stderr (also logged at WARN); see
[the CLI reference](../.agents/docs/reference/scheduler-cli.md#tick--one-full-reconciliation). Where the
fleet has a live registered home pane and `[compact]` is enabled, a typed line
reaches that pane too: see
[the home-pane alert](scheduler-context-maintenance-1.md#resetting-the-supervisors-pane).

On clear, the run is respawned into a fresh pane from its kept worktree on the next
tick that may revive it. A tick that is usage-halted, or runs with revive disabled,
does not revive, so the run stays parked and the `needs-human` label stays on the
bead until a tick does. On that tick, once the run is live in a pane again, the
scheduler removes the `needs-human` label it added. A label that was already on the
bead when the run was parked is left alone.

The label is removed when the parking episode ends in any other way too: a
`lotan release --run <id>` without `--keep-bead`, or any scheduler-side archive
(reap of a closed or merged bead, a forced usage-throttle handoff, a dead-worker
release). `--keep-bead` and `lotan archive` keep the label. A removal that `bd`
refuses is a warning (stderr for `release`, a tick error for the scheduler) and the
label stays; a person must then remove it. `lotan release` also only warns, and
still archives, when it cannot journal `run.unparked` after handing the bead back.

Removal follows the journal: it removes the label that the `run.parked` record
names. A forged `run.parked` can therefore remove a person's `needs-human` label.
This is accepted, since forging it needs journal write access.

The exception is the dead-worker strand (the scheduler blocked the run itself, naming
no blocker): nothing clears it and nothing revives it. Its remedy is
`lotan release --run <id>`, which hands the bead back and removes the `needs-human`
label the scheduler added, so no `bd label remove` is needed. A label that was already on
the bead before parking is left, and a person removes it before the fleet retries (a refused removal
warns to do it by hand).

The scheduler's own `bd` check parks a run on the tick it sees the dependency —
mid-turn, with no grace — so an agent wires the dependency and reports `blocked`
as its last two acts, after its cleanup and its end-of-run telemetry. The
verb is chained on the wire (`bd dep add … && lotan blocked …`), because a
block whose dependency never landed is retracted; a wire that failed ends the
run as an exhaustion instead. Work that must continue after a blocker is discovered (a `needs-spec` amendment while
independent package arms still run) defers the edge until that work is done.
Whatever was in progress survives in the kept worktree.

**A run's own molecule is not a blocker.** `lotan-build` wires
`bd dep add <goal-bead> <molecule root> -t tracks` as its first act, so every
fleet-lane run's bead carries a tracking dependency on the molecule executing
it, not a blocking one. The scheduler keeps only true `blocks` dependencies,
then excludes molecule-shaped bead IDs (covering the root, every step and
runtime-bonded arm). Molecule-shaped
IDs remain excluded even when the declaration or admission's ignored-beads list
names them; the shape exclusion does not inspect `issue_type`. In contrast, a
true tracker `blocks` edge to an ordinary goal is retained even if that goal is
listed as ignored for the molecule declaration/admission. Admission is unchanged:
the ignored list still controls admission, and this retention does not fix an
admission/gating edge or bad declaration. An otherwise eligible ordinary blocker
may still require reconciling that declaration. Existing human-gate classes
alone determine whether it gates; for example, the live original incident goal
`.56` carries `needs-spec`, an existing human-gate class. See
[selection](scheduler-lifecycle-selection.md#selection-the-drain-list-then-veto) for
why molecule steps remain outside ordinary selection.

Clearing follows what the block *names*, not who reported it. A block naming
beads is a claim `bd` can check: once it no longer sees them, the run is
unblocked and revivable again, whoever recorded it — the pane that reported it
may be long gone (a run that ended with `done --bead-status blocked` has no
agent left to retract anything). That clearing is mechanical: whether the blocker ever closes without
a person is what the human-gate classification above judges. A block naming **nothing** is not checkable: an
agent knows about blocks the tracker does not — a decision nobody wrote down, a
credential that has to be rotated first — and "no edge in `bd`" is not evidence
against it. Those stand until `blocked --clear` or a human retracts them. The
recorded blocker set is re-recorded when it changes, so the report never names a
bead that has since closed.

`lotan done --bead-status blocked` is recorded as a block, not a
completion — an agent ending with the command it was told to end with, while
saying its bead is blocked, is making this report with the wrong noun. That path
looks the blockers up in `bd` itself, so the report names beads and can still be
cleared after the pane is gone.

## Exhausted runs

A block has a bead that will eventually land. An **exhaustion** has neither that
nor an answer somebody can type: the agent gave up short of its goal — a bounded
loop in [`lotan-build`](../.lotan/workflows/lotan-build.md) ran out of
rounds, or it hit a fork it had no grant to resolve — and nothing in the fleet
will move it again.

A VAR GATE refusal is not giving up: nothing ran. A top-level poured workflow
(`lotan-build` `worktree`, `lotan-research` `claim`, `lotan-deploy`
`issue`) refuses a var its pattern does not admit, reports `outcome=exhausted`,
and leaves the pour open; a person re-pours with valid values. A nested pour
refuses silently and leaves the pane to its enclosing step.

It is the only one of the three the scheduler cannot work out for itself. A
question and a block both leave evidence elsewhere (an unanswered `input.requested`,
a dependency edge `bd` can see); a run that ran out of verifier rounds leaves an
`in_progress` bead and a pane that stopped talking, which is indistinguishable
from one quietly working. **So the pane must say so before it exits:**
a Build run first writes its evidence as one comment on the goal bead (what
stopped it, with the failing test ids from a gate it actually ran; the smallest
change that would get past the stop; the rule that keeps the run from making
it) and files no bead for the stop itself, then reports:

```sh
# from inside a pane, as its last act before exiting short
lotan exhausted \
  --reason "verifier REFUTED all 2 rounds; the Vault path in the diff does not exist" \
  --at pkg-pbs-storage-docs.verify

# and, once somebody has dealt with it, from anywhere
lotan exhausted --clear
```

What an exhaustion does — the same parking a block gets, for the same reasons:

- **culls the pane**, on the same tick or the next, and **flags the bead**
  (comment and `needs-human` label, as above). A fresh agent on the same
  bead exhausts the same bound again, and the second report is worth no more
  than the first;
- **keeps the run.** The bead stays `in_progress`, and the run keeps its claim,
  its branch, and its worktree — that worktree holds the evidence somebody is
  about to be asked to look at. A successful cull frees its slot from the tick
  after it (as for a block); a refused cull, which keeps the pane, keeps the slot;
- **stops the run being revived**, and the tick says `revive-skipped` and why;
- **does not currently page the operator via Grafana once the configured pause is
  applied**: both lotan rules are paused because they were noisy. The home-pane
  alert and bead flags remain available; the dashboard and OTLP/Mimir metrics are
  unchanged. The rules and routing are retained for a reviewed re-enable (set both
  `is_paused` values to `false` and deploy a reviewed plan). Until the pause is
  applied the previous live rules may still notify. When enabled, the Grafana rule
  `ShacharRunNeedsHuman` (`infra/layers/50-platform/terraform/grafana/alerting-shachar.tf`) posts
  to the homelab Discord channel once a run has been `exhausted` or waiting on
  a question for 15 minutes: one message for that bead, with the commands to
  read why and to clear it. When the run stops waiting the channel gets one
  more message for it, and a run that is cleared, resumes and gives up again
  is announced again after another 15 minutes. Nothing is repeated while it
  waits (short of about every 5 days, when Grafana forgets what it sent), and
  a run that moves between `exhausted` and waiting on a question is not
  announced twice: the 15 minutes count across both, and the timer stops
  within about 45 seconds of a clear, a release or an answer that leaves it in
  neither. `ShacharRunBlockedLong` does the same for a run
  blocked for 6 hours. Both group by `tevel_drain_epic` and name the drain, when
  the run has one, in their summary (`<bead> (drain <epic>): …`). They read the `lotan.run.active` gauge the loop emits each tick, so
  they are silent while no loop runs, and a notification that resolves because
  the loop stopped does not mean the bead was handled;
- **marks both tab names** with `[EXHAUSTED]` while any parked run exists, and
  **leads the tick report**, above even the blocked runs. An exhaustion, like any
  human-gated park, clears only when a person acts; only a block on a blocker the
  fleet can work clears itself when that blocker lands.

On `exhausted --clear` the run is revived from its kept worktree on the next tick
that may revive it, and the label the scheduler added is removed then, as for a
block (including the release, archive and `--keep-bead` rules above).

`--reason` is mandatory, because the marker without it is a signal nobody can
act on without reading a pane's scrollback — and by then the pane may be gone.
The own-run guard in the block section applies to `exhausted` too — including the per-spawn token and the `--human` override.

**A `done` that does not close its bead is recorded as an exhaustion**, on the
same reasoning as `done --bead-status blocked`: `done` is the closed-bead report —
a landed change (PR merged, bead closed) or a superseded close (goal already
satisfied, bead closed with no PR) — so `done --bead-status in_progress` is an
agent that stopped short and signed off with the command it had been told to end with.
Taken at face value it reads `done` on the board while holding a pane against a
close `bd` will never confirm, and gets revived onto the same dead end each time
its pane dies. This is the net under an agent that forgets to report; the
explicit `exhausted` call is what carries a reason worth reading.

Clearing is always a person's call. Unlike a block, nothing here is a claim `bd`
can check, so `exhausted --clear` (or a human retracting it) is the only exit —
and clearing a *block* deliberately does not clear an exhaustion, since they are
different facts with different cures.

