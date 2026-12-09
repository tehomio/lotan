# Scheduler: Context Maintenance (part 2)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-context-maintenance-1.md) · [Overview](./scheduler.md) · [Next →](./scheduler.md)

## Supervisor reset continuation

**It is not compaction.** Nothing here summarises a context or asks the agent to;
it resets and re-briefs. The two words are near-synonyms in conversation and
name different mechanisms here, which is why the config section, the event and
the module all say *reset* wherever the mechanism is meant.

### When the instructions change

[Reloading its own code](scheduler-recovery-reload-2.md#reloading-its-own-code) covers the files that decide
how the **loop** behaves: it re-execs into them. `[prompts]` covers the files
that decide how the **agents** behave, and neither audience can be restarted
into a new version of its instructions — a worker pane holds a live agent that
must not be killed mid-run, and the supervisor is a session whose context is
precisely the thing that went stale. So a change here is *told*, never applied.

Two audiences, two fingerprints, two responses:

| Changed | What happens |
|---|---|
| `prompts.supervisor` — the runbook the home-pane agent reads | its pane is [reset and re-briefed](scheduler-context-maintenance-1.md#resetting-the-supervisors-pane), so the new session reads the new text |
| `prompts.worker` — what a pane's agent was told to do | every tracked pane gets one notice telling it to re-read the files its task named |

They are kept apart because the wrong action for each is expensive. A worker
workflow document changing is not the supervisor's business, and resetting its
context over one would throw away everything it holds about a document it does
not act on. A runbook edit, conversely, is worth nothing as a notice: the old
reading is already in the supervisor's context, and a document it has already
summarised is not re-read on request.

**A pane's prompt has two authors, and only one of them is in a config file.**
The operator writes `[worker] command`; the scheduler expands `{grants}` into it
from `INJECTED_PROMPTS` in its own source. Editing that sentence changes what
every pane spawned afterwards is told while every running pane keeps the old
wording — staleness arriving through a channel no path glob can see. So the
worker fingerprint covers the command template and the injected sentences as
well as the listed files, and "the prompt changed" means the whole prompt. **If
you add a substitution that carries instructions, add it to that tuple**; one
left out is invisible to this check, and that is the only failure mode it cannot
detect for itself.

**Where the two facts are recorded, and why differently.** What a *pane* was
told is a fact about that pane, so it rides on the pane's own spawn event
(`RunState.spawn_prompt_fingerprint`) and is compared per pane — a fleet-wide
record would say nothing about the pane that was spawned before the change. The
*supervisor's* reading is a fact about the fleet, so it goes in the shared
`_scheduler` journal as `scheduler.prompts_seen`, which is what makes it survive
a re-exec: the process that notices an edit is rarely the one that was running
when it landed.

**A first reading is a baseline, not a change.** With nothing on record there is
nothing to have changed *from*, so the first tick records the reading and does
nothing — without that, the first tick after this feature ships would reset a
supervisor that had just started the loop. An empty `prompts.supervisor` list
never counts as a change either: that list naming nothing is the off position,
and reading it as a change would make the off switch the loudest setting there
is. Both rules live in `Prompts.supervisor_changed_from`, which is why that is a
method rather than a `!=`.

**The reading is adopted only when a reset actually lands.** A reset deferred
because the pane was mid-turn, or one whose write failed, leaves the edit
pending for a later tick — adopting it would mark the change dealt with by a
session that never re-read it. A reset triggered by something *else* does adopt
it, because the new session reads the new runbook whatever prompted the reset;
not doing so would reset the pane again on the next tick for a change already
resolved.

**Per-pane notices are stamped per fact.** `briefed_fingerprint` and
`briefed_prompt_fingerprint` are separate, so a supervisor-update notice cannot
silence a later instructions notice or the reverse; but when both are stale they
are *sent together*, because a pane owed two facts deserves one interruption.
An unknown stamp counts as stale, which is deliberate and is the common case for
one tick after this ships: every pane already running was spawned without one.
Telling a pane its instructions may have changed when they may not have costs a
line of prose; leaving an agent working from superseded instructions is the
failure this exists to prevent.

Resolved **every tick**, unlike `reload`'s fingerprint, which is fixed for the
life of a process because a source change re-execs it. Nothing re-execs for a
prose edit, so the running loop is the only thing that can notice, and only by
looking again.
