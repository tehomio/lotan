# Scheduler: Lifecycle Selection

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler.md) · [Overview](./scheduler.md) · [Next →](./scheduler.md)

## The run lifecycle

```
  SCHEDULER                              │  PANE (its own agent session)
  ───────────────────────────────────────┼──────────────────────────────────────
  bd ready ─► in a drain?                │
      └─► claim bead                     │
      └─► create worktree ──► spawn pane ──►  runs `lotan-build` in that worktree
                                         │        │
      watches, titles, reports  ◄────────┼──── opens a pull request
                                         │        │
      [NEEDS INPUT] on pane +  ◄─────────┼──── asks a question
      home tab + slaves tab   ──answer──►│        │
                                         │        │
      [BLOCKED] culls pane; flags bead ◄─┼──── reports another bead must land
      keeps bead; revives on clear       ┼──── first (or `bd` says so)
      leads the tick report              │        │
                                         │        ▼
                                         │   waits for CI, fixes what is red
                                         │        │
                                         │        ▼
                                         │   MERGES ITS OWN PR
                                         │        │
                                         │        ▼
                                         │   CLOSES ITS OWN BEAD ──► reports done
                                         │        │
  notices the closed bead  ◄─────────────┼────────┘
      └─► cull pane ─► remove worktree ─► archive journal ─► free slot
      └─► spawn the next bead            │
```

**Creation fetch is checked.** A new worktree fetches the remote selected by
`[worktree] base_ref` (default `origin/main`) before worktree add, copy-in or
setup. Fetch failure stops creation and pane spawn, even when stale tracking
refs exist; it does not fall back to local HEAD. Explicit custom bases remain
unchanged, and dirty, non-main or ahead primary state is not an admission gate.
Existing-run adoption still reuses its checkout without fetching or moving its
base; Build admission later merges `origin/main` into it. [Interval refresh and postmerge sync](scheduler-checkout-refresh.md)
are separate policies, not creation prerequisites.

**A claim whose result is unknown.** A `bd update --claim` that fails with a tracker transport error (a dropped connection, a timeout) may still have landed. The scheduler re-reads the bead with `bd show`, each command capped at 15 seconds, and then:

- **Adopted.** If the re-read shows the bead `in_progress`, held by this bd actor, the claim is adopted. When the bead was not already `in_progress` when selected, the run starts. When it was already `in_progress` when selected, no run starts and the bead is left as bd has it, with an error row saying so.
- **Otherwise** (the claim did not land, the re-read failed, the actor is unresolved, or another actor holds the bead), the claim is remembered in memory and retried at the start of the next claim phase, ahead of research requests and selection.

The actor is unresolved when `bd config get actor` fails; only an empty value falls back to `$BEADS_ACTOR`, git `user.name`, then `$USER`.

**Retrying a remembered claim.** At the start of each tick's claim phase, every remembered claim is re-read with a bounded `bd show` and settled in this order:

1. It already has a run: forgotten.
2. It is now a molecule member: forgotten, with an error row ending "left as bd has it".
3. The read fails: kept for the next tick.
4. It is `open`: forgotten, and ordinary selection (or the research pass) decides on fresh data.
5. It has any other non-`in_progress` status: forgotten and reported as dropped.
6. It is `in_progress`: it must pass again the policy that admitted it, judged on the fresh record in its pre-claim status. An ordinary bead must again be admitted by the drain list (drain membership, the selection vetoes and consent); a research request must pass research eligibility on fresh roots, and a refused one is withdrawn. A refused claim is forgotten and **not** released, because whose claim it is remains unknown; its error row ends "dropped, left as bd has it". An admitted claim still faces the memory hold and the never-unattended guardrail, and a hold keeps it for the next tick. Otherwise the claim is retried: ours is adopted and started (unless the bead was already `in_progress` when first selected, as above), and someone else's is refused and forgotten.

Readiness (blockers, prose prerequisites) is not re-checked on retry. A conductor restart forgets pending retries. Any tracker transport error the claim phase sees (a claim, a re-read, a research read, or the unfinished listing) stops further claims for the rest of that tick; the earlier phases are not stopped.

**The split is the design.** The scheduler owns the worktree so `lotan-build` does not
create a second one. The *pane* owns the merge and the bead close, because the
agent that wrote the change is the only one holding the context to judge a red
check or a review comment — a supervisor merging on its behalf would be acting
on a summary. The scheduler is given no way to merge, and it never closes a
bead a pane works: `GitHubClient` has no `merge`, and `beads.Client.Close` is
called only on epics — an epic is never taken by a pane (see below), so closing
one when nothing unfinished is left beneath it is the scheduler's job (see
[Finished epics are closed](#finished-epics-are-closed)).

A closed bead is therefore the completion signal. The scheduler polls `bd` for
it each tick, culls the pane, and fills the slot.

## Selection: the drain list, then veto

The drain list is the only source of work. A ready bead is admitted only when it
is a drain entry or a descendant of an epic drain; every other ready bead is
rejected as not in any drain, and with an empty list (and no pending dashboard
Research request, below) the fleet spawns nothing. Nothing enters the list
automatically except an accepted `planning-pr` Research epic (enrolled on the
run's completion, idempotently, unless opted out). [`scheduler-drains.md`](./scheduler-drains.md) defines the drain
list, epic drains and one-bead drains and the `lotan drain` commands that
change it; this section is what selection does with them each tick.

`[selection] mode` unset resolves to `drains`; `mode = "legacy"` and the retired
keys (`include_labels`, `domain`, `domain_dimension`, `require_domain`,
`[[fleets]]`, `[fleet]`) are accepted, ignored and warned, as
[Turning drains mode on](./scheduler-drains.md#turning-drains-mode-on) states.
The repository has one fleet, which owns every run (see
[Run ownership](scheduler-focus-ownership-2.md#run-ownership)).

Two structural refusals come first, checked ahead of every label-driven rule and
impossible to configure away: **a molecule bead is never taken**, and **an epic
is never taken**.

A pane the scheduler launched pours its own `lotan-build` molecule, whose steps and
runtime-bonded arms surface in `bd ready` like any other work — they are already
owned, by the run inside that pane. Taking one would put a second agent, in a
second worktree, on a step whose siblings the first agent is executing.

Two independent mechanisms enforce that, because either alone has a hole.

**The declaration** is the authoritative one. The agent that pours a molecule
says so, and the architect repeats it for the arms it bonds afterwards:

```sh
lotan molecule --root tevel-mol-tdbe --bead tevel-mol-p4aw …
lotan molecule --list              # what is currently ignored
lotan molecule --forget tevel-mol-tdbe   # release them again
```

That writes `molecule.poured` to the **scheduler's own journal**, not the
pouring run's, and every scheduler reads it as an ignore list. The scheduler's
journal is the one that is never archived, which is the point: a poured molecule
is persistent, and its steps stay open in `bd ready` long after the pane that
owned them was reaped. Reports accumulate per root, so declaring the same
molecule twice adds the arms bonded since rather than replacing the list. It is
safe to run when no scheduler exists — it appends to a gitignored journal.

**The shape check** is the backstop, for molecules nobody declared: one poured by
a `lotan-build` run a human started by hand, by a different harness, or by an architect that
lost context before reporting. A bead is molecule-shaped when its `issue_type` is
`molecule` (a poured root), when its id is `<prefix>-mol-…` (`tevel-mol-p4aw`,
and by extension every arm at `tevel-mol-p4aw.pkg-client.merge`), or when its
parent is. It runs ahead of every label rule and has no configuration knob.

Both guard [adoption](scheduler-pane-state-1.md#adopt-and-revive) too: a pane titled with a molecule step
is left alone rather than claimed as a run.

The complement matters in each direction. The declaration catches a molecule
bead under an id `bd` did not mint, which the shape check cannot see; the shape
check catches an undeclared molecule, which the declaration cannot. Neither
depends on labels.

### What a label does

| Label | Effect on admission |
|---|---|
| `auto` | none: inert, neither required nor honoured |
| `no-auto` | withholds a bead under an epic drain until `lotan drain allow` names it; naming a bead as a one-bead drain waives it for that bead only |
| `domain:<x>`, a bare topic label | none: data labels |
| `persona:<name>` | none: a data label naming the implementer (see below) |
| `needs-spec` | vetoes the bead until Research publishes (see below) |

A `persona:<name>` label is a **data label**: it names the implementer. Build
triage pre-fills the direct lane's engineer from it, and Research handoff writes
it. It no longer names the persona whose model a Build pane starts on: the
pane's persona, model and effort come from `[worker] orchestrator_persona` (see
[Configuration](./scheduler-configuration-zellij-1.md)). It never matches a
dimension, value or guardrail, admits or parks nothing.

Naming an epic or a bead is the operator's override of the ordinary label policy,
so the parking labels (`blocked`, `waiting`, `needs-human`, `paused`, …) and
`[selection] exclude_labels` are not consulted for a drain member, and no
priority cutoff applies: `[selection] max_priority` gates nothing. What
survives is what was never policy:

| Veto | Source |
|---|---|
| not a member of any drain | the whole opt-in: `not in the focused epic <epic>`, `not in any focused epic (<epics>)`, or `not in any drain (the drain list is empty)` |
| declared as a molecule bead | an agent reported it via `lotan molecule` — not configurable |
| is molecule-*shaped* | `issue_type: molecule`, a `<prefix>-mol-…` id, or a molecule parent — not configurable |
| is an epic | a container, never work one pane can finish; the drain works what is beneath it |
| status `closed` or `blocked` | finished, or taken out of the queue by a human or the dead-worker circuit breaker: reopen with `bd update <id> --status open` |
| `needs-spec` | no published contract yet; see below |
| `no-auto`, no allowance | withheld and reported with the `lotan drain allow` command that releases it, not refused |
| above a drain's ceiling | `above drain <epic>'s ceiling P<N>` — see [A drain with a priority ceiling](scheduler-focus-ownership-1.md#a-drain-with-a-priority-ceiling) |
| already has a live run | the full board, whatever opened it |
| a deploy bead an active run owns | metadata `deploy_run` names a run in the active-run set — reason `deploy bead owned by active run <id>`; not configurable |
| prerequisites named only in prose | a prerequisite reference in the description (see [which references count](#prerequisites-written-only-in-prose)) names an unfinished bead (a bead id carrying the bead's own id prefix, or `#N` resolved through the External field `gh-N`) with no `blocks` edge — reason `names unfinished prerequisite(s) [...] in its description with no blocking dependency on them — add each with bd dep add`; not configurable |
| a guardrail | `never_unattended`, `max_spawns_per_tick` and `require_worktree` apply to every spawn; they are not selection policy |

Candidates still come from `bd ready`, so an unsatisfied blocking dependency
holds a bead, and `blocked` is not waivable: the dead-worker breaker's whole
mechanism is setting that status. See
[Blocked and dependencies are not waivable](scheduler-focus-ownership-1.md#blocked-and-dependencies-are-not-waivable).

A `deploy`-labelled bead is filed by Build's Phase 9 (or the direct lane) for
lotan-deploy, stamped with metadata `deploy_run`. The value is the filing
run's `$TEVEL_SCHEDULER_RUN` when set, else the goal bead id, else the key is
omitted. Only a value naming an active scheduler run makes the bead owned. A
value naming no active scheduler run, such as a goal-bead stamp from a human
session, is not an owner: the ordinary gates decide that bead. The active-run
set is this machine's board, so a human-filed deploy bead is never owned, and a
deploy bead another host's scheduler run filed looks unowned here too. Build
therefore files every deploy bead it is about to run itself `no-auto` (in a
scheduler pane and a human session alike) until its deploy run ends, and that
parking label is what holds it; the owned skip is a second, same-board guard.

It is ordinary work: a member of a drain like any other, so the ordinary gates
decide it (drain membership, consent for a `no-auto` one, status, and
`never_unattended`, which refuses a deploy bead only when `deploy` is added to
that list, since the default list does not name it), and the scheduler starts it
through Build. Build never claims it: it burns its molecule,
removes the empty worktree and hands the bead to lotan-deploy, unattended
unless a person opted the session in with `TEVEL_DEPLOY_ATTENDED=yes` outside a
scheduler pane, then ends the pane from the bead's final status. While the run
named by `deploy_run` is active it is skipped with the reason above; once that
run ends the ordinary gates apply. Metadata that is absent, null, not a JSON
object or not valid JSON, and a `deploy_run` that is absent or not a string, all
mean no owner. A molecule bead labelled deploy is refused as a molecule.

Every tick reports why beads were skipped — collapsed to counts by reason, so a
hundred-bead ready list is one line rather than a hundred.

`needs-spec` is stronger than the parking labels a drain waives. Naming an epic
can waive queue preferences, but it cannot manufacture Build's published
contract. Research removes `needs-spec` and applies `spec-ready` only after the
reviewed planning PR is merged; until then drain selection does not dispatch the
bead, and `lotan drain allow` cannot admit it. On an initial capability
publish the usual case is the goal bead itself: the handoff removes its
`needs-spec` and makes it the capability epic, so the epic is the converted goal
and no `spec-ready` is applied to it. A deploy bead is not: it is a member like
any other, a `no-auto` one waits for `lotan drain allow`, and one an active run
owns is skipped.

**One exemption: a hub dashboard research request.** A person can request
Research for an eligible `needs-spec` bead from the hub dashboard
(`lotan-server`, see [Hub dashboard](scheduler-web.md)), whose loop journals
`research.requested`. The fleet's tick dispatches one research run per such
request **ahead of selection**, under `[worker] research_command`, whether or not
the bead is in a drain, and that run alone is exempt from the `needs-spec` veto
for that bead. It is still bounded by slots, the spawn ramp (`max_spawns_per_tick`
is shared with ordinary selection), the memory guard and the usage throttle; a
held request stays pending. This is not a drain waiver: drain selection still
vetoes `needs-spec`, and the request is re-checked against the research
eligibility predicate at dispatch, so a bead that stopped being eligible is
withdrawn rather than run. Eligibility needs only a registered fleet: a bead is
not refused for carrying no domain label.

Selection needs no spec label to admit a Bead: `no-spec` is not an opt-in,
and its absence is not a veto — only `needs-spec` parks. That is what lets
an unlabelled Bead default to no spec: an unlabelled Bead under a drain is
dispatched to Build, whose intake records it as implied
`no-spec` (see [implied no-spec](agent-tooling.md#implied-no-spec)). A Bead
that needs a spec under its realm rule (for a shachar-realm Bead, a
capability-level change to a registered domain's public surface) is labelled
`needs-spec` by a human, at filing, and parks here until Research publishes.

That breakdown only accounts for beads that reached the pool, which is why the
pool is asked for **unlimited**: `bd ready --json --limit 0`, the same
load-bearing flag as the subtree query [below](scheduler-focus-ownership-1.md#the-subtree-comes-from-the-tracker-not-from-bd-ready)
and against the same class of default (100 for `bd ready`, 50 for `bd list`).
A capped batch does not skip the beads past the cut — they never become
candidates, so no veto is recorded and nothing in the report says the queue was
truncated. It reads as a short list, and as an epic drain sitting at
`0 workable now` with ready work beneath it.

### Prerequisites written only in prose

Only a `blocks` edge records a prerequisite to the tracker and the scheduler. A ready bead whose description names an unfinished prerequisite
with no `blocks` edge to it is refused, not claimed. This is `bd ready`'s
dependency order applied to prerequisites the tracker does not record. It is a
readiness refusal, not an admission gate, so it applies to deploy beads and to
pulled-in beads exactly as to subtree beads.

Which references count as prerequisites:

- A bead id counts only when it carries the dependent bead's own id prefix (the
  text before its first `-`). `#N` is the only form that resolves across
  prefixes, through the External field `gh-N`. A `#N` inside a longer token
  (`PR#12`, `org/repo#N`, `&#39;`) is not a reference.
- Under a heading beginning *Depends on*, *Blocked by*, *Blocked on*,
  *Prerequisite* or *Requires*, every reference in the section. (A heading such
  as `## Requires approval` therefore counts; this is pinned as a known false
  positive.)
- Under a heading beginning *Dependencies* (`## Dependencies`, `## Dependencies and
  ordering`), only the clauses introduced by *depends on*,
  *blocked by*, *blocked on* or *requires*, wherever they appear under it. (A
  `requires` anywhere under that heading is a trigger; pinned as a known false
  positive.)

How a section and a clause end:

- A section runs from its heading to the next heading of any level. A line
  indented four or more spaces is not a heading. Text in code fences (the
  delimiters included) is not counted; an unclosed fence hides the rest of the
  description.
- An inline clause ends at the first `;`, at a newline, or at a sentence-ending
  period (a `.` followed by whitespace or the end of the line; a `.` inside an id
  such as `tevel-x.1` does not end it).
- Under a bare trigger (nothing after the phrase on its line but punctuation),
  the following list items count: `-`, `*`, `+`, `1.` or `1)`, at any indent.
  Blank lines before the first item are skipped; a blank line or a non-item line
  after an item ends the list.
- The opposite direction is cut per line: on a counted line, the word `blocks`,
  `blocking` or `unblocks` and the rest of that same line are not counted
  (`Blocks #N`). The cut does not carry to the next line. `blocked by` and
  `blocked on` are not among the words.
- Only the first 64 KiB of a description is read (cut back to a whole
  character); a reference past that point is not counted.

Rules:

- A reference is unfinished when it names a non-closed bead in the ready batch or
  the tick's unfinished listing. A closed or unknown reference is satisfied. If
  the tracker's unfinished listing cannot be read, only the ready batch is
  consulted, so a prerequisite outside that batch is not refused that tick.
- A reference to the bead itself or to any of its ancestor epics is ignored: an
  epic closes only after its children, so a blocks edge to it could never be
  satisfied. Ancestors are found only through unfinished parents: the walk stops
  at a closed parent, so an unfinished grandparent above it is not an ancestor
  and is reported.
- Epics closed earlier in the same tick count as closed.
- The check runs last in selection, so any other refusal is the reason reported.
- An epic's own prose-only prerequisites do not hold its members (a drain is a
  human's order); each member is judged only on its own.
- The remedy is `bd dep add <bead> <prerequisite>` with the default `blocks`
  type. A `tracks` or `related` edge does not count, and does not withhold a bead
  from `bd ready` either.
- A ceiling drain does not pull in a prose-only prerequisite: pull-in follows
  `blocks` edges only (see [A drain with a priority ceiling](scheduler-focus-ownership-1.md#a-drain-with-a-priority-ceiling)).
  The edge is what lets the drain pull it in.

### Epics are never taken

`issue_type == "epic"` is the second structural refusal — an epic is a
container, never work one pane can finish, so handing one out would ask a
single agent to deliver every task beneath it on one branch. Only `issue_type`
counts: a *task* carrying a literal `epic` **label** (`tevel-298v.8` is
labelled `auto`, `epic`, `infra`, `minecraft`) is ordinary work and stays
workable.

The refusal is not a dead end: naming the epic as a drain is how its work is
reached. An epic drain's members are every unfinished bead beneath the epic at
any depth, resolved from the tracker (see [the subtree comes from the
tracker](scheduler-focus-ownership-1.md#the-subtree-comes-from-the-tracker-not-from-bd-ready)),
and each member is judged individually by the vetoes above, so a `needs-spec`,
wrong-status, molecule or owned-deploy child is refused on its own. Labelling an
epic authorizes nothing.

### Priority stack-ranks the queue

Priority is a ranking, not a gate: a p4 is worked once nothing above it is
left, instead of never (#534). It ranks at two levels.

- **Across drains**, strictly and work-conserving. Each entry's own `bd`
  priority is read fresh every tick; a lower-priority entry gets a slot only when
  every higher-priority entry has no workable candidate that tick, and entries
  of equal priority alternate, fewest active runs first. An entry whose bead has
  no priority ranks last. See [Ordering](./scheduler-drains.md#ordering) for the
  worked example.
- **Within a drain**, candidates are ordered p0, then p1, p2, p3, p4 — oldest
  first within a priority, bead id to break the tie — and each freed slot takes
  the head of that queue. A bead with no priority parses as p99 and sorts last.
  A bead a usage-throttle handoff retired is resumed first, but only within its
  own drain's priority tier.

`[selection] max_priority` and a fleet's own cutoff gate nothing. A drain's own
ceiling is the one priority gate: `lotan drain add EPIC --max-priority N`
(an integer 0–4) works only the beads under the epic whose own priority is N or
better, plus every unfinished bead that blocks that work, pulled in from
anywhere outside another drain's epic. An epic's or sub-epic's priority never
includes or excludes the beads beneath it, and a bead with no priority is above
every ceiling. A pulled-in blocker ranks at the better of its own priority and
the best priority of the work it unblocks. Every floor above is unchanged for
it; see [A drain with a priority ceiling](scheduler-focus-ownership-1.md#a-drain-with-a-priority-ceiling).

## Finished epics are closed

An epic is never taken by a pane, so nothing a pane does closes one. The
scheduler does: on every tick it closes the epics it finishes with `bd close`.
A **finished** epic is one with nothing unfinished beneath it; a childless
epic counts as finished. Epics are closed **bottom-up**: a finished sub-epic
is closed before the epic above it, so no ancestor is ever closed over a
descendant still open.

- **An epic drain** closes every finished sub-epic beneath its epic,
  bottom-up, and then the drain epic itself if it is finished.
- **A drain with a ceiling** (`lotan drain add EPIC --max-priority N`) closes
  only the finished sub-epics: its epic stays open while work above the
  ceiling remains beneath it, and is closed once none does.
- **Outside every drain** the scheduler closes, the same way, the finished
  epics that pass the epic-close policy and the finished sub-epics beneath
  them, childless ones included. The policy is status in `allowed_statuses`,
  no label in `exclude_labels`, a priority no worse than `[selection]
  max_priority` (an epic with no priority fails it), and neither a molecule nor
  a deploy-labelled epic; no `auto` label or domain is involved. It never closes
  a drain epic or anything beneath one, even under another epic it walks: a
  drain the drain pass skipped (its epic is `blocked`, say) holds that epic
  open while the drain is active, and its finished sub-epics outside the
  drain still close. Once the drain has ended, its former epic is an ordinary
  epic beneath the one the pass walks.

Closing an epic admits no work, and an epic that fails the policy is never
touched. A one-bead drain closes nothing.

**A held epic is never closed.** An epic labelled `no-auto`, one labelled
`needs-human` (parked after three failed closes, or by a person), and one
whose OpenSpec change is still active (below) are held: such an epic stays
open even when it would otherwise be finished, and so does every ancestor of
it. A drain held only by held epics still ends, and its `focus-cleared`
reason names them, each epic holding itself with its cause:
`only held epics are left under it: <ids>; <epic>: <cause>`, where the cause
is `labelled no-auto`, `labelled needs-human`, or the active OpenSpec change.

**Status is not a hold, so a finished `blocked` epic can be closed.** A
`blocked` epic is never where a pass starts: a drain whose epic is `blocked`
ends and closes nothing, and the pass outside drains starts only at an epic whose
status is in `allowed_statuses` (`["open"]` by default, which leaves `blocked`
out). A finished `blocked` epic beneath an epic a pass does walk is closed like
any other finished epic, in a drain or outside one. That includes a former
drain epic once its drain has ended and it sits beneath an epic the pass walks. The
shachar-drain-closes-epic contract holds only the labels and the OpenSpec
change guard above. To keep a finished epic open, label it `no-auto`. This is
pinned by `epicclose_blocked_test.go` in `internal/scheduler` and
`internal/selection` (tevel-gdwbum.14).

**An active OpenSpec change holds only an unstamped or merged-pr epic.** The scheduler
never closes a finished epic whose metadata names an `openspec_change` that is
still present under `openspec/changes/<change>/` on the base ref (`origin/main`
by default) as last fetched by its own checkout, unless its `terminal_gate`
stamp is `commit`, `draft-pr` or `ready-pr`. These recognized non-merged gates
have no consolidation child to archive the change. An absent stamp and
`merged-pr` retain the hold. An invalid or unknown stamp fails closed: it holds
the epic and adds a diagnostic to the tick report. The scheduler never reads
`lifecycle.toml`, runs a suite script, fetches for this check or performs a git
write. A held epic and its ancestors stay open, and a drain held only by it
ends with `only held epics are left under it: <ids>; <epic>: <cause>`. A
`merged-pr` capability epic's consolidation child archives the change, so the
epic closes on the first tick after that archive is on the fetched base ref. A fleet whose
`[refresh]` fetch is off keeps such epics open until someone fetches. The epic
is usually the converted goal bead itself, so the drain closing the epic is what
closes the goal. Capability epics filed before the goal-conversion change were
nested under their goal by `reparent-capability-epics` (a dry run unless
`--apply` is given) and drain like any other.

**Each close is recorded.** It journals `epic.closed {epic, reason,
focus_epic}` under the `_scheduler` actor, like `focus.cleared`; `focus_epic`
is carried only for a close inside a drain. The tick reports it as the action
`epic-closed` (subject the epic id, detail the reason). `focus.cleared` itself
is unchanged.

**Each close re-reads the epic first.** A tick plans its closes from one
listing, which can be stale by the time the close runs. A migration such as
`reparent-capability-epics --apply` can reopen a goal and only then reparent
its capability epic under it. So just before each `bd close`, the scheduler
re-reads that epic's children from bd (`bd list --parent=<epic>`). If any child
is unfinished, or the re-read fails, the close is put off to a later tick. That
epic and its ancestors stay open, and a drain on it stays active. A put-off
close is not a failed close and never parks the epic. Only a failed re-read is
reported as a tick error.

**A failed close is retried, then parked.** A `bd close` that fails keeps a
drain active, and the close is retried on every tick. The scheduler counts
consecutive failures per epic id in memory, so a restart resets the count. The
third consecutive failure ends the drain, if there is one, and labels the epic
`needs-human`, in a drain and outside one alike.


**An epic whose integration branch exists waits for its merge and release.**
When an epic's `epic/<id>` branch is on the remote ahead of `base_ref`, or a
closeout for it is in flight, the scheduler holds the epic open until its
integration pull request into the default branch is merged and the resolved
`[release]` mode confirms the release. The scheduler never merges. The stages,
the pull request title and the supervisor's handoff are in
[Closing a finished epic](scheduler-drains.md#closing-a-finished-epic) and
[Reporting a closeout](scheduler-drains.md#reporting-a-closeout).

**The `[release]` table.** Keys, with their defaults:

- `mode`: `none` (default), `release-please`, `workflow` or `command`.
- `allowed`: the modes a `release:<token>` label may select. Defaults to all
  four; it must contain the effective `mode`.
- `release_pr_merge`: `auto` (default) or `human`. A `human` Release Please pull
  request is never merged by the scheduler; the home pane is alerted instead.
- `workflow_name`: the Release Please workflow, default `release-please`. Used
  by `release-please` mode only.
- `workflows`: a non-empty list of workflow names that must each conclude
  `success` on the merge commit. Required by `workflow` mode.
- `command`: a read-only probe run as `sh -c` in the repository. Required by
  `command` mode. Exit `0` confirms, `75` is pending, anything else fails. It
  is never executed by config resolution, only at closeout. It is local-only:
  it may come only from `~/.lotan/overlay/lifecycle.toml` or
  `~/.lotan/overlay/repos/<key>/lifecycle.toml` (both `0600`), never from the committed
  `.agents/lifecycle.toml` or a repo-backed `.lotan/adapters/lifecycle.toml`. At
  closeout it runs with the `[worker.env_policy]` scrub applied and the five
  `LOTAN_*` probe variables added.
- `timeout_minutes`: `1` to `240`, default `45`. A stage still waiting after
  this long becomes `release-failed`.

Each key is validated on load: `workflow` without `workflows`, `command`
without `command`, or a timeout outside `1`–`240` is refused naming the key,
and `lotan verify` reports it.

**Where it is set.** Two declaration layers, read in this order, the later one
winning key by key:

- the core declaration `.lotan/adapters/lifecycle.toml` (materialized by the
  adapter; its default is `mode = "none"`, all four modes allowed, `auto`,
  `45`), then
- the repository's `.agents/lifecycle.toml`.

A committed layer cannot set `release.mode = "command"` or `release.command` in either
file. It also cannot list `"command"` in `release.allowed`. A committed layer may
only tighten the user-global file's `terminal_gate.default` and `review` policy.

`allowed` in the repository layer replaces the core list wholesale. A checkout
with no core declaration falls back to the built-in defaults and still honours a
valid repository layer. `lotan status` prints the resolved `release` with its
source (`core`, `repo` or `label`) under `lifecycle`.

**Per-epic narrowing by label.** A bead's `release:<token>` labels are read
when its closeout is resolved:

- a mode token (`none`, `release-please`, `workflow`, `command`) narrows the
  mode for that epic, and must be in the effective `allowed` list, else the
  closeout is `release-failed` naming the label;
- a merge token (`release:auto`, `release:human`) overrides `release_pr_merge`
  for that epic only;
- one mode label and one merge label combine; two different mode labels, two
  different merge labels, or any other `release:` value is refused the same way.

**The OpenSpec guard during a closeout.** An epic's active OpenSpec change does
not hold it while its closeout is in flight (or, for a drain's epic, while
`epic/<id>` is ahead of `base_ref`), because the change is archived on the
integration branch and lands with the pull request. The integration pull request
is therefore not blocked by the guard. After the merge and the release, the guard
is read again on fresh `base_ref`: if the change is still present there (the
branch merged without archiving it), the closeout is cleared with reason
`openspec-active` and the epic stays open. An unreadable or invalid change is
never exempted; it holds as above. Code: `closeoutAwareHold` and
`recheckOpenSpec` in `internal/scheduler/epiccloseout.go`, and `openSpecGuard`
in `internal/scheduler/openspecguard.go`, over the shared guard in
`internal/closeout/openspec.go`.

## The `[acceptance]` and `[spec_tests]` tables

Two optional tables configure the epic acceptance gate and spec-to-test
traceability. Both are data only: config resolution never runs a command. Layers
are read `Core -> Global -> Repo -> HomeLocal`, the later one winning key by
key, and `lotan status` prints each resolved table with its highest contributing
layer under `lifecycle` (`lotan --json status` carries each field with its
`value` and `source` as `lifecycle.acceptance` and `lifecycle.spec_tests`).
Every key may come from a committed layer.

`[acceptance]`:

- `mode`: `required` (default) or `off`.
- `max_remediation_rounds`: `0` to `5`, default `2`.

`[spec_tests]`:

- `enabled`: default `false`. When `true`, `test_globs` must be non-empty.
- `spec_glob`: repository-relative glob of spec files, default
  `openspec/specs/**/spec.md`.
- `test_globs`: repository-relative globs of test files, default `[]`.
- `run_command`: optional single-line command; an empty string clears a lower
  layer's value.
- `check_command`: optional single-line command (data only, never executed by
  config resolution) naming an alternate spec-check command; an empty string
  clears a lower layer's value. When `enabled` is `true` and `lotan` is on
  `PATH`, the Build, Build Direct and Epic Acceptance gates run it in place of
  the default `lotan spec check --diff-base origin/<base>` (`run_command`, when
  set, still runs too); with no `lotan` they run the standalone
  `python3 scripts/spec_check.py --diff-base origin/<base>` when that script
  exists (see [`testing.md`](./testing.md#dual-mode-enforcement-and-the-standalone-checker)).
- `coverage_mode`: `diff` (default) or `all`. `diff` requires coverage of the
  requirements a branch adds or modifies, `all` of every requirement. Both track
  only canonical spec files under `spec_glob`; unarchived planning deltas under
  `openspec/changes/<change>/specs/` are not counted until they are synced, so a
  planning-only PR passes `lotan spec check` in either mode.
- `require_every_spec`: default `false`.
- `waiver_file`: optional repository-relative path.

Globs and `waiver_file` refuse a leading `/`, any `\`, a `..` segment and
control characters. Each violation is refused on load naming the key, and
`lotan verify` reports it. Code: `ResolveAcceptanceLayered` and
`ResolveSpecTestsLayered` in `internal/lifecycleconfig`.

## The `[architecture]` table

The optional `[architecture]` table names the repository's architecture
document and the optional Miro diagram it is mirrored to. It is data only:
config resolution never contacts Miro. Layers are read `Core -> Global -> Repo
-> HomeLocal`, the later one winning key by key, and `lotan status` prints the
resolved `architecture` with the highest contributing layer under `lifecycle`.

- `path`: a non-empty repository-relative path, default `ARCHITECTURE.md`. A
  leading `/`, any `\`, a `..` segment or a control character is refused.
- `guidance`: optional free text for the architecture documenter. An empty
  string in a higher layer clears a lower layer's guidance.
- `[architecture.miro]` `enabled`: default `false`.
- `mode`: `shared-board` or `per-repo`; `board_url`: an absolute `https://` URL
  with a host, no userinfo and no control characters; `section`: the frame name
  on a shared board (single line; an empty string clears a lower layer's value).

When `enabled` is `true`, `mode` and `board_url` are required. `section` is
required for `shared-board` and refused when non-empty for `per-repo`. Each
violation is refused on load naming the key, and `lotan verify` reports it. A
home-local layer can set `enabled = false` to turn the sync off on one
workstation without changing committed config.

The Miro direct-MCP tools are granted to one persona only,
`architecture-diagrammer`, which `deploy-close` spawns for `docs-arch-miro-sync`.
`architecture-documenter`, which runs the pre-PR `docs-arch-update` step
(Direct `arch-docs`, Full `docs-archive`) on every build, declares no `tools`
allowlist and so keeps Pi's normal builtins and needs no MCP server: a Miro
outage or expired login never stops it. Any `mcp:` entry turns Pi's `tools`
into a strict allowlist that refuses the child launch when a selected server or
tool is missing, so an unreachable or logged-out Miro server refuses only the
`architecture-diagrammer` launch, which `deploy-close` records as a warning
without changing the board or blocking closeout.

When `[architecture.miro]` resolves to `enabled = true`, the Pi adapter renderer
(`internal/adapters`: `RenderRepo`, `RenderRepoLayered`, `RenderStealth`) emits
the `tools` allowlist declared for `architecture-diagrammer` (`read`, `bash`,
`grep`, `find`, `ls` plus the five `mcp:miro/canvas_*` selectors). For a
repo-scope install (`RenderRepo`), the grant follows the repository's
`.agents/lifecycle.toml` so committed adapters stay machine-independent; a
home-local override affects adapter rendering only in stealth or layered renders
(`RenderStealth`, `RenderRepoLayered`). When `enabled` is `false` — including
pure `Render`, user-scope renders, and repos without Miro configured — the
renderer omits that `tools` key so Pi does not enforce a strict allowlist
against a missing or disconnected Miro server. Under Pi's built-in MCP
(`~/.pi/agent/mcp.json`, without `pi-mcp-adapter`), foreground direct subagent
children connect configured `mcp.json` servers themselves; `async: true` is only
required for servers registered by ambient extensions, so
`architecture-diagrammer` runs under Lotan's foreground-only worker dispatch
contract (`GrantsSentence`) without background delegation.

## The `[ux]` table

The optional `[ux]` table declares the repository's user-interface surface, the
paths `ux-designer` owns, and how the interface is verified. It is data only:
config resolution never runs a command or starts a preview. Layers are read
`Core -> Global -> Repo -> HomeLocal`, the later one winning key by key. `lotan
status` prints the resolved `ux` with its highest contributing layer, and
`lotan --json status` carries it as `lifecycle.ux`, each field with its `value`
and `source`. With no `[ux]` table the policy is inactive: `paths` is empty, no
`ux-designer` owner is registered and the Build gate is a no-op.

```toml
# .agents/lifecycle.toml (example)
[ux]
surface = "web"
paths = ["internal/hubui/"]
guidance = "Operational console: keep dark and light themes at parity."
preview_command = "npm --prefix internal/hubui/web run preview -- --host 127.0.0.1 --port 4173"
preview_url = "http://127.0.0.1:4173"
verify_command = "mise run hubui:verify"
screenshot_dir = "internal/hubui/web/test-results/screenshots"
```

- `surface`: `"web"`, `"native"`, `"tui"` or `"hybrid"`. Required when `paths` is
  non-empty.
- `paths`: repository-relative path prefixes. No leading `/`, backslash, `..`
  or drive letter; an empty array clears the lower layers' paths.
- `guidance`: free text for the UX designer (control characters other than
  newline and tab are refused).
- `preview_command`: a single-line command that serves a preview.
- `preview_url`: an absolute `http://` or `https://` URL with a host and no
  userinfo.
- `verify_command`: a single-line command that verifies the interface. Required
  when `paths` is non-empty and `surface` is not `"web"`.
- `screenshot_dir`: a repository-relative directory for the emitted screenshots.

Every string accepts `""` to clear the value set by a lower layer. Each violation
is refused on load naming the key, and `lotan verify` reports it. The cross-field
rules apply to the effective values: `paths` without `surface` is refused, and
`native`, `tui` or `hybrid` with `paths` but no `verify_command` is refused.

**Where it is set.** The core declaration `.lotan/adapters/lifecycle.toml`
(under `~/.lotan/user-assets/` in consumer/user scope, or the checkout in
`tehomio/lotan`) sets no `[ux]` by default, then the user-global
`~/.lotan/overlay/lifecycle.toml`, the optional committed
`.agents/lifecycle.toml`, and the per-repository user layer
`~/.lotan/overlay/repos/<key>/lifecycle.toml`. Unlike `release.command` and
`deploy_adapter`, every `[ux]` field may come from a committed layer. Placing
`[ux]` (or any other lifecycle table) in a `config.toml` or `.agents/lotan.toml`
layer emits one warning per layer naming the table and `lifecycle.toml` and is
reported by `lotan verify` (exit `1`), though it still loads so older checkouts
keep running until migrated.

**Routing to `ux-designer`.** A non-empty effective `ux.paths` appends a
`ux-designer` entry to `package_owners` (engineer tier `none`, owning exactly
those prefixes, with the layer that set `paths` as its source). Committed
`.agents/overlay/` is never read; user-level overlay personas under
`~/.lotan/overlay/` and `~/.lotan/overlay/repos/<key>/` still compose, and a
user overlay that also registers `ux-designer` is refused as a duplicate.
`lotan status` lists the owner under `package_owners` as
`ux-designer [<source>]`.

**The `ux-verify` gate.** The `ux-verify` step runs in the `lotan-build-direct`
formula after `implement` and in `lotan-build` after `packages-barrier`
(before `docs-archive`). It is a fast no-op
when `lifecycle.ux` is absent (a host `lotan` before `0.14`), when
`ux.paths` is empty, or when the branch diff touches no path under them. Otherwise
it spawns `ux-designer` with `lotan-ux-verify`, fail-closed per surface:

- `web` and `hybrid`: Playwright browser verification against `preview_command`
  and `preview_url`.
- `native`, `tui` and `hybrid`: the `verify_command` must pass, and the
  screenshots in `screenshot_dir` are inspected.

Missing tooling blocks the step; it is never skipped, and a failed check leaves
the step open rather than closing it. The rule is documented in
`.lotan/workflows/lotan-build.md`.
