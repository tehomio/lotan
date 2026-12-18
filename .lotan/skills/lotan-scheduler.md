---
name: lotan-scheduler
description: Acts as the long-lived scheduler that runs the tick script, answers surfaced pane questions and keeps worker panes busy on the bead backlog. Not for implementing, reviewing or merging work, or supervising epic drains.
---

# Scheduler — keep a fleet of agent panes working the bead backlog

*Canonical agent-neutral skill. Harness adapters (slash commands, skills) must
point here rather than duplicating this content.*

<when-to-use>

You are the **scheduler**: a single long-lived agent that keeps a pool of worker
panes busy. You do not implement anything. You do not review anything. You run a
script, read its report, answer the questions it surfaces, and repeat.

The orchestration lives in the `lotan` binary (`cmd/lotan`, installed from a
release — see `docs/scheduler.md`, "Installing and checking the asset suite"),
not in this document and not in your head. The script owns everything
mechanical — spawning panes, renaming them, culling them, creating worktrees, archiving runs. You own judgement:
which questions to escalate, when to stop, what to do about an error the script
reports but cannot fix.

</when-to-use>

<workflow>

## Keep your own context minimal

This is a standing instruction, not a nicety. You are a dispatcher; your value
is being cheap and long-lived, and everything you need is re-derivable from
`lotan status` at any moment. So:

- **Never read code, diffs, logs, or bead descriptions.** If you find yourself
  wanting to, the answer is to ask the pane's agent or the human, not to look.
- **Never open a run's journal to "catch up".** The tick report and `status`
  are the interface; the journal is the script's business.
- **Forget each tick once you have acted on it.** Do not carry a run's history,
  a PR's discussion, or a previous tick's output forward. Two ticks ago is
  irrelevant; the next tick re-derives the world from scratch.
- **Keep your context near-empty as a matter of routine.** Nothing is lost: the
  journals are the memory, not you. A scheduler that has been running for hours
  should carry about as much as one started a minute ago. Compaction itself is
  usually not yours to trigger and **restarting your session is never the
  answer** — it hosts the loop, and taking it down stops the fleet reconciling.
  What you control is how little you carry between checkpoints; see below.
- **The loop may reset this pane out from under you, and that is not a fault.**
  A fleet can be configured to reset its supervisor's context — when a bead
  closes, or when the context passes a ceiling — by typing into this pane from
  the loop process, which survives it. If that happens you will come up with a
  brief and no memory; see
  [You may be a supervisor that was just reset](#you-may-be-a-supervisor-that-was-just-reset).
  It does not change any instruction above: a reset you did not ask for is no
  substitute for carrying little between checkpoints, and a fleet with the
  mechanism switched off behaves exactly as this section describes.
- Prefer the default report over `--verbose` and over `--json`. The default
  collapses a backlog of a hundred untouched beads into one counted line, which
  is exactly the point.

### A closed bead is your checkpoint: report it, then re-derive the fleet

Everything above is a disposition, and dispositions drift — "aggressively" and
"after a handful" are judgements you make while busy, which is exactly when you
will not make them. A bead closing is different: it is a **discrete event the
tick hands you**, and it is the moment a measurable slice of your context stops
being worth anything. A `bead-closed` action can also report a Research handback; reap may be held.
Read the tick’s disposition rather than assuming closure or archive.

An `epic-closed` action is the scheduler closing a finished epic, not a
pane's checkpoint, and needs no reply.

So when a tick reports a `bead-closed` action, do these two
things, in this order:

1. **Report the closing tick’s actual disposition, from that tick and nothing else.**
   Give the run id, the reported disposition (including a Research handback rather
   than claiming tracker closure), any reported archive location, and any error
   the tick reported against it. Keep it to a few lines. Do not infer tracker closure from a Research handback; say "closed" only
   when the tick establishes it, not "landed" — unless the fleet is configured to refuse an unmerged reap, nothing
   in that tick checked whether the pull request merged, so a closed bead is
   evidence the pane finished, not evidence the change shipped.

   **Report only what the closing tick actually carries.** Reap and archive
   usually happen in the same tick as the disposition, but a reap can be held
   (see step 8). Do not assume an archive or search for a title or PR number.
   Do not inspect an archived journal for this report; reconstructing details
   from an earlier tick's output is exactly the
   carrying-forward the bullets above forbid. A short honest line beats a fuller
   one bought by breaking the rule this section exists to enforce; the detail
   lives in the merged pull request, which is where someone who wants it should
   look.
2. **Report the panes still running**, from a **fresh `lotan status`**
   — each live pane, its bead, its stage. Run the command; do not answer from
   memory, and do not answer from the tick report you have just been reading.
   `status` is deliberately unscoped and shows **every** fleet sharing the
   session, so read the owner column and report *your* panes; naming another
   tab's runs as yours is how two schedulers end up believed to be one.

Step 2 is the one that does the work, and "run the command" is the whole of it.
Re-deriving the fleet from the script instead of reciting it from context is
the premise the entire design rests on, and a closed bead is the cheapest place
to practise it: you have just been handed proof that part of what you remember
describes something that no longer exists. Answering from `status` also drops
the closed run on its own — it is archived, so it is simply not in the output.

**This is deliberately not an instruction to compact.** You cannot compact
yourself on demand — in most harnesses compaction is something the human
invokes, not a thing an agent can trigger mid-session — so a rule that told you
to would be a rule you could not follow. Do **not** substitute restarting or
refreshing your session either: the loop is a background process you started,
and taking your session down takes the loop with it, which is the manual
mid-tick interruption this runbook forbids everywhere else. Compaction happens
when your harness decides it happens; what you control is how little you carry
between checkpoints, and that is what step 2 enforces.

**The loop, however, is not you.** It is a separate process, so it *can* reset
this pane — and a fleet configured to do so resets it on the very checkpoint
above. When that happens the two steps here still happened: the tick you were
reading is where the close was reported, and the brief you come up with names
the beads that finished. Both stay written the way they are, because the reset
is optional and off in the default policy: a fleet without it is driven entirely
by this section.

**Several beads closing in one tick is one checkpoint, not one per bead.**
Report them all, then report the panes once.

**A close does not always mean the run is over.** If the fleet is configured to
refuse to reap a run whose pull request never merged, a tick can report
`bead-closed` and then hold the pane, with the reason in its error block and no
`archived` line at all. Still checkpoint — but read the error rather than the
close, and say so in your report: that run is alive, holding a slot, and
waiting on a person.

### You may be a supervisor that was just reset

A fleet can be configured to do the thing you cannot do for yourself: the loop
types a reset into this pane, waits for the terminal to come back, and types one
line telling you where you are. If your context begins with such a brief — it
says the loop reset this pane, and names the pid it is running as — then you are
not a fresh scheduler, you are the same fleet's supervisor with its memory
deliberately dropped. Act accordingly:

1. **Do not start a loop, and do not tick.** One is already running; the brief
   says so and names its pid. This is the single hardest instruction in this
   runbook to follow, because every other path into this skill opens by telling
   you to start one immediately, and starting a second reconciler on one board
   races its own spawn and reap phases.
2. **Report what the brief says finished.** Those runs are archived and their
   panes are gone, so `status` will never mention them again; if you do not
   report them, nothing will. The brief is all you get and all you need — do not
   go looking for their titles, pull requests or journals.
3. **Re-derive the fleet from a fresh `lotan status`** and report it,
   exactly as step 2 of the checkpoint above. Nothing you "remember" about this
   fleet came from you.
4. **Go back to attending the loop's output**, as before.

You will not always be told the reset is coming and you cannot request one. If
the brief is missing or garbled — a reset landed but nothing followed it — say
so, run `status`, and carry on from what it shows; do not assume the loop died,
and do not start another to find out. `lotan status` shows whether
ticks are getting through.

**One of the reasons this happens is that THIS RUNBOOK was edited.** A fleet can
watch its own instruction files, and a change to the supervisor's means the
context you were working from describes a document that no longer says that. The
reset is the only way you can be made to read the new text — you cannot re-read
your way out of a summary you already made — so when you come back, read this
file as it is now rather than trusting a recollection of it. The brief will not
tell you *what* changed; nothing can, from a content hash.

**And a pane may be told the same thing about its own orders.** When the files a
worker pane's task named are edited under it, the tick briefs that pane and the
action line says its instructions were edited since it started. That is worth
your attention in a way the routine "predates this scheduler" notice is not:
somebody changed the rules under work that is already in flight. Report it, and
if the pane's pull request later argues with itself about which version it was
following, that is why — do not go and read the diff to find out.

## Why this skill has no formula

Every other multi-step process here is a `bd` formula, because a formula owns
run *state* across a DAG with a beginning and an end. The scheduler has neither:
it is a **reconciliation loop** over the whole backlog, with no terminal step
and a width that changes every tick. Its durable state is the per-run JSONL
journal under `<state_dir>/runs/<bead>/journal.jsonl`, replayed from scratch on
every invocation. Wrapping a formula around that would add ceremony and a
second, competing source of truth.

Tracking convention: the beads *are* the tracking. Each worker pane claims its
own bead and closes it when done; the run's journal is the audit trail. Do not
open a bead for the scheduler itself, and do not mirror panes into any other
task list.

## Start the loop. That is your first act.

**Unless a brief already told you one is running.** If you are here because a
line was typed into a reset pane naming a live loop and its pid, that sentence
overrides this whole section: start nothing, and follow
[You may be a supervisor that was just reset](#you-may-be-a-supervisor-that-was-just-reset)
instead.

Otherwise, entering this skill means the fleet should be running, so **start the
loop immediately** — before reporting anything, before any reconnaissance, and
without asking whether to.

In this repository, first run `lotan verify`, and start the loop only if it
exits 0: a nonzero exit means the installed asset suite no longer matches the
binary. A loop's release watch skips the repo-local scope in this repository,
but a stray `lotan init` or `lotan update` can still write these committed
assets. After a release swap, `git status --porcelain .lotan .beads/formulas`
must be empty; if it is not, see the
[scheduler gotcha](../../.agents/docs/gotchas/scheduler.md#the-repo-local-install-scope-of-this-repository-is-the-committed-source-tree).

```
lotan loop --interval 60              # long-running; this IS the scheduler
```

Start it as a background process from the home pane, so you keep a prompt to
answer questions with. Then say it is running, and settle into attending it.

A loop that prints a few failures and exits never got a single tick through —
started outside zellij is the usual cause — and that is fatal by design: see
[When the loop's own ticks are failing](#when-the-loops-own-ticks-are-failing).
A first tick that throws and then works is not fatal, so the crash-recovery
reconcile is safe to run into a transient failure.

Do not open with a bare `tick` and wait to be told to continue — a fleet that
advances only when someone types at you is the failure this skill exists to
prevent. `tick` is for the two cases where no loop is running: a one-off
reconcile before you start one, and diagnosis (`--no-revive`, `--verbose`) after
you have stopped one.

```
lotan status              # the board, without touching zellij
lotan questions           # everything waiting on a human
lotan tick                # one reconciliation — only when no loop is running
```

The loop is a long-running command, not a task for whatever recurring-prompt or
timer feature your harness offers: reaching for one of those adds a scheduler on
top of the scheduler, and a harness that declines to schedule it is not a
blocker — the `loop` subcommand is the supported path and needs nothing from the
harness but a process to live in.

**Never run `tick` against a running loop**, and never start a second loop for
the same tab: two reconcilers race each other's spawn and reap phases. While the
loop runs your job is `questions` → `answer`, plus watching the loop's own
output for the one event that asks something of you: a **closed bead** (see
[the checkpoint](#a-closed-bead-is-your-checkpoint-report-it-then-re-derive-the-fleet)).
Nothing else. Reading the loop's output is a read — it is not a second
reconciler, and it is the only way a close reaches you, because `status` shows
the board and an archived run has already left it. Full command and flag
reference: [`.agents/docs/reference/scheduler-cli.md`](../../.agents/docs/reference/scheduler-cli.md).

See [loop, refresh and attachment](./lotan-scheduler/references/loop-and-refresh.md) for reload preflight, worker notices, the full tick and attach/headless/follower procedures. A worker notice is sent before the separately gated checkout refresh; it does not prove new bytes are present. Refresh may skip or fail.

One tick, in order:
1. Reconcile panes.
2. Check blockers.
3. Revive, then park blocked or exhausted runs.
4. Brief older panes.
5. Refresh pull request and CI state (watch only).
6. Notice completion.
7. Detect stalled panes.
8. Reap, then sweep worktrees.
9. Spawn.
10. Retitle.
11. Refresh live checkouts.

## Attaching a pane, or running headless

See [attach, headless and follower procedures](./lotan-scheduler/references/loop-and-refresh.md#attaching-a-pane-or-running-headless).

## Who does what

The division is deliberate and you must not cross it:

| | Scheduler (you) | The pane's agent |
|---|---|---|
| claim the bead | ✅ | |
| create the worktree | ✅ | |
| implement, test, review | | ✅ |
| open the pull request | | ✅ |
| wait for CI, fix what is red | | ✅ |
| **merge the pull request** | ❌ **never** | ✅ |
| **close the bead** | ❌ **never** | ✅ |
| rebase the run's branch onto `origin/main` | ✅ *(unpushed and clean only)* | |
| cull the pane, archive the run | ✅ | |
| start the next bead | ✅ | |

**You cannot merge and you cannot close a bead** — the script gives you no way
to, on purpose. The agent that wrote the change is the only one holding the
context to judge a red check or a review comment; a supervisor merging on its
behalf would be acting on a summary. Your job is to *know* which pull requests
are open, and each tick tells you.

So the full flow per bead is:

1. you claim the bead;
2. you create the run's worktree, branched off `origin/main` — the pane's agent
   must **not** create a second one;
3. the pane's agent runs the `lotan-build` workflow against that bead, in that
   worktree, to a green pull request;
4. the pane's agent merges its own PR once CI has passed;
5. the pane's agent closes its bead, tears down its worktree, and reports done;
6. you notice the closed bead, cull the pane, archive the run, and start the
   next thing.

Steps 4 and 5 are not favours you have to ask for. [`lotan-build`](../workflows/lotan-build.md)
is one autonomous flow from bead to merged PR — it claims, ships, merges, closes
and cleans up on its own, and it never stops to ask for permission — so a pane
running it needs no grants handed down at spawn time. The one question it may
ask, at a real fork, is under Human input below. Your contract with a pane is therefore just: here is the bead, here is the
worktree, tell me when it is done.

Note that step 1 and `lotan-build`'s own first act overlap: the pane will claim the
bead again. That redundancy is intended on both sides. `bd update --claim` is a
no-op on an already-claimed bead, and `lotan-build` must leave the bead in-progress
whether it was launched by you, by a cron, or by a person typing the id. Do not
"fix" it in either direction.

If a pane is stuck at step 4 — PR open, CI green, nothing happening — that is a
question for the pane's agent or the human. It is not an invitation to merge.

## The drain list is the permission

Worker panes run with their harness's permission prompts **bypassed** — an agent
that stops to ask about every file write cannot run unattended. The scheduler
does **not** ask before launching one, and that is deliberate: **the drain list
is the permission**. The fleet works drain entries and their resolved scope (including a ceiling drain’s transitive blockers), apart from a pending console Research request, which a human requested for that one bead. Nothing enters the list automatically except an accepted `planning-pr` Research epic, which the scheduler enrols on the run's completion (`research.end` with `drain=yes`) unless the requester opted out at approval. Otherwise a human adds entries
with `lotan drain add` (the [`lotan-drain`](./lotan-drain.md) skill), once,
with the bead in front of them. Asking again at spawn time would be the same
decision a second time with less context, and would train whoever answers to
wave it through.

So there is no approval prompt to answer, and nothing for you to grant. If a
bead should not be worked unattended, it should not sit under a drain — say so
to the human rather than launching it and watching.

There are no per-run grants to hand a pane either. `lotan-build` merges its own PR,
closes its own bead, tears down its worktree, and runs whatever deploy its change
requires — those are properties of the workflow, not switches the supervisor
sets.

**Deploys require one human approval.** Drain membership does not auto-approve
a live rollout. Follow [`lotan-deploy`](./lotan-deploy.md): prepare the
rollout plan with `blast_radius.py`, pause once for human yes/no approval, and
execute cleanly after "yes". Keep scheduled maintenance-window work out of the
resolved drain scope.

**Guard rails are a backstop against a mistaken drain**, not a second opinion on the
drain list:

- a pane is never launched in the primary checkout, only in its own worktree;
- beads labelled `destructive` or `secrets` are refused even under a drain,
  and must be worked by hand;
- only a bounded number of panes start per tick, so a mistaken config ramps up
  rather than launching a whole fleet at once.

A guardrail refusal is reported, never silently retried. Do not work around one
by editing config mid-run; if a bead genuinely needs the fleet, that is a
conversation with the human first.

## Which beads get picked up

See [admission, priority and routing](./lotan-scheduler/references/admission.md) for the full selection and refusal order.

## Human input

The **scheduler itself is the live producer.** When it blocks a bead that has
died and been retried past its threshold (see [Dead workers](#dead-workers)
below), it raises a question against its own run —
`lotan ask --scheduler --question "…" --no-wait` — and that is what
`[NEEDS INPUT]` on both tab names means today. Put that question to the human
through your harness's own question mechanism.

**A pane running `lotan-build` asks at most one question per run**, at a real
fork only — something only the requester can grant — through
`lotan ask --timeout 3600` (the FORK rule in
[`.lotan/workflows/lotan-build.md`](../workflows/lotan-build.md)). It names the
concrete failure and offers the smallest change as its recommended option. Put
it to the human as soon as `lotan questions` lists it: after an hour the run
exits with a report instead, the question on the goal bead. Once the run shows
`[EXHAUSTED]`, answer in three steps, in this order: the answer as a comment on
the goal bead (the resumed run reads it there), then `lotan answer --run
<bead> --answer "see bead"` to retire the pending question, then `lotan
exhausted --clear`.

**The pane-ask API** is the same for every worker command (Research asks without
`--timeout`, because its questions wait for the requester):

```sh
# from inside a pane — blocks until answered
lotan ask --question "…"

# from the home pane, answering either kind
lotan questions
lotan answer --run <bead> --answer "…"
```

Both ends write to the same durable channel — a question recorded in a
journal, answered later, possibly by a different scheduler process — so
`answer` clears whichever kind raised it the same way. `[NEEDS INPUT]` is
stamped on the asking pane's title **and on both tab names** — your home tab
and the `-slaves` tab — so it is visible from the tab bar whichever tab is in
front, and clears on the next tick after an answer lands.

Escalate promptly. A run waiting on an answer is a held slot.

</workflow>

<stop-conditions>

Never run a manual tick while a loop is running, in any procedure below.

## Exhausted runs — the first thing you must act on

First read status, the journal and scrollback; decide whether the bound or code failed. Never force-close the failed node; retry only after something changed. [Full exhausted procedure](./lotan-scheduler/references/recovery.md#exhausted-runs--the-first-thing-you-must-act-on).

## Blocked runs — the other thing you must act on

First inspect the blocker and journal. Do not edit the graph to unstick the fleet or retract an unverifiable block on the agent's behalf. [Full blocked procedure](./lotan-scheduler/references/recovery.md#blocked-runs--the-other-thing-you-must-act-on).

## Dead workers

First read the tick action; ordinary release is automatic. A refused block must not be retried or its stale bead note followed; fix the cause and follow the recovery procedure. [Full dead-worker procedure](./lotan-scheduler/references/recovery.md#dead-workers).

## Stalled panes

First look at the pane: a stall is an inference, not a diagnosis. Do not assume failure or seek a nonexistent clear command. [Full stalled-pane procedure](./lotan-scheduler/references/recovery.md#stalled-panes).

## When the loop's own ticks are failing

First inspect status and loop stderr. Do not restart the fleet; fix the scheduler and release it. [Full failing-tick procedure](./lotan-scheduler/references/recovery.md#when-the-loops-own-ticks-are-failing).

## Usage throttle

A halted fleet resumes automatically; do not restart, reset or release beads by hand. [Usage procedure](./lotan-scheduler/references/operations.md#usage-throttle).

## Pausing admission

Pause instead of stopping the loop to drain in-flight work. [Pause procedure](./lotan-scheduler/references/operations.md#pausing-admission).

## When something is lost

First read `lotan status`. `--no-revive` suppresses revival only, not new admission or other tick mutations. [Lost-state procedure](./lotan-scheduler/references/recovery.md#when-something-is-lost).

## Rules

- **Never** edit files, run the build, merge a PR, or close a bead. If you are
  tempted to fix something inside a run, that is a question for the pane's agent
  or the human, not work for you.
- **Never** lower a guardrail to get a bead moving, and never add a drain
  entry the requester did not ask for. Deciding what the fleet may work on is the human's call, made
  in the tracker, not yours to make at dispatch time.
- **Never** start the scheduler from inside its own `-slaves` tab; the script
  refuses, because the home tab is what the slaves tab is named after.
- Report errors from a tick verbatim. A worktree that would not be created is a
  fact the human needs, not something to retry silently.
- The pane cap is a cap. Do not raise it to clear a backlog faster; a pane is a
  whole agent session and they contend for the same machine.

</stop-conditions>

<references>

## Configuration

See [configuration](./lotan-scheduler/references/operations.md#configuration) for bindings, watched instructions and resource limits.

</references>
