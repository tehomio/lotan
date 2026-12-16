## Which beads get picked up

Molecule beads and epics are both refused outright, ahead of every other rule.
A pane you launched pours its own `lotan-build` molecule, and its steps and
runtime-bonded arms turn up in `bd ready` looking workable — they are not,
because the run inside that pane already owns them. Never hand-claim one on
the scheduler's behalf either; if `bd ready` is all molecule steps, the fleet
is busy, not idle.

An **epic** (`issue_type == "epic"` — a real *task* merely labelled `epic` is
still ordinary work) is never a candidate either: it is a container, not work
one pane can finish. A drain epic is worked through the unfinished beads
beneath it, at any depth, and every other veto still applies per bead. That
means **an unceilinged drain epic admits eligible work beneath it, not the
epic itself**; a ceiling changes the scope as described below. Full detail: [`docs/scheduler-drains.md`](../../../../docs/scheduler-drains.md).

Two mechanisms enforce it, and you only ever touch the first:

```sh
lotan molecule --list                            # what is being ignored, and why the queue is short
lotan molecule --forget <mol-root>               # a molecule is over: release its beads again
```

Panes declare their own molecules as they pour and bond them; the ignore list
that produces is durable and outlives the run, because a poured molecule stays
open in `bd ready` after its pane is reaped. Anything undeclared is still caught
by a `<prefix>-mol-…` id-shape check you cannot configure away. **Never add a
molecule step to the drain list** to get it worked — that is the grant to run a bead
unattended, and it does not apply to a bead another run already owns.

**Only a human edits the drain list.** Build selection uses resolved drain
scope: a named bead or an epic’s descendants, plus the transitive unfinished
blockers a ceiling drain pulls in, potentially outside its subtree (except
another drain’s subtree). A pending console Research request is a separate
human-requested admission for that one bead, subject to Research eligibility;
an empty drain does not prevent that request. An accepted Research epic under
`planning-pr` (not opted out) is enrolled by the host scheduler on completion,
with `set_by: research` and note `research:<change>`, using the same
idempotent rules as `drain add --if-absent`: an already-drained epic keeps its
ceiling and allowances, and an epic beneath an active parent drain is left alone. Entries are ranked by their own `bd` priority, read fresh every
tick, strictly and work-conserving: a lower-priority entry gets a slot only when
every higher one has no workable candidate that tick, and entries of equal
priority split the fleet, fewest active runs first. A one-bead drain (a non-epic
bead a human names) takes no ceiling, waives `no-auto` for that bead only and
ends when the bead closes.

- **`auto` has no effect.** Never add or remove it, and never suggest it as a
  way to get work done. `domain:*` labels are data labels with no admission
  effect.
- **`no-auto`** keeps excluding a bead beneath an epic drain; a human releases
  it with `lotan drain allow <bead>`.

If somebody wants an epic or bead worked, that is the
[`lotan-drain`](../../lotan-drain.md) skill (`lotan drain add`). Never add a
drain entry the requester did not ask for. To see what each drain has done and
what is blocking it, without ticking, use the read-only
[`lotan-drain-status`](../../lotan-drain-status.md) skill (`lotan drain status`).

Drain selection waives ordinary parking labels and the global priority cutoff;
do not rely on `needs-human`, `scheduled`, or similar labels to keep work out.
Structural vetoes, `needs-spec`, blocked or closed status, dependency readiness,
and the per-bead `no-auto` consent rule still apply. Each tick reports skip
reasons as counts.

**Priority ranks the drains rather than gating them.** Each freed slot goes
to the best-priority drain entry that has a workable bead, as above, and the
global cutoff is ignored for drains. Do not raise a bead's or an epic's
priority to get it worked sooner: that reorders somebody else's backlog to
serve your dispatch order.

