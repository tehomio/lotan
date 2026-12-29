# lotan/admission/drains-and-priority Specification

## Purpose
Fleet priority cutoffs, drains/focus sets, priority ceilings, fair share, pauses, deploy-bead admission, persona data labels, drains mode, and automatic parking of blocked tracker beads.

## Requirements
### Requirement: A fleet may carry its own priority cutoff

A fleet MAY carry its own priority cutoff, an integer from 0 to 4 stored on the fleet's registration as `max_priority`. When present it SHALL replace `[selection] max_priority` for that fleet's unfocused selection, whether narrower or wider; when absent the global cutoff SHALL apply. The two are never combined.

#### Scenario: A narrower fleet cutoff rejects a bead the global one admits

- **WHEN** `[selection] max_priority` is 4, the infra registration carries `max_priority` 0, and a ready `auto` infra bead has priority 2
- **THEN** the infra fleet does not select the bead, and its rejection reason is `priority 2 is below the infra cutoff p0`

#### Scenario: A wider fleet cutoff admits a bead the global one rejects

- **WHEN** `[selection] max_priority` is 0, the infra registration carries `max_priority` 4, and a ready `auto` infra bead has priority 2
- **THEN** the infra fleet selects the bead

#### Scenario: Without a fleet cutoff the global wording is unchanged

- **WHEN** `[selection] max_priority` is 0, the infra registration carries no `max_priority`, and a ready `auto` infra bead has priority 2
- **THEN** its rejection reason is `priority 2 is below the cutoff p0`

#### Scenario: Epics and their promoted children meet the fleet cutoff

- **WHEN** the infra registration carries `max_priority` 0
- **THEN** an `auto` infra epic of priority 3 admits no children and its reason is `is an epic, and would not have passed anyway (priority 3 is below the infra cutoff p0)`
- **AND** a priority-2 child of an admitted priority-0 epic is rejected with `priority 2 is below the infra cutoff p0`

#### Scenario: Focus waives the fleet cutoff

- **WHEN** a focus names an epic and the fleet's registration carries `max_priority` 0
- **THEN** a priority-3 bead in the focused subtree is still a candidate

### Requirement: Only an attach states or clears a fleet cutoff

An `attach` that states a cutoff SHALL write it to the fleet's registration, and an `attach` that states none SHALL clear it, so the last attach wins. `serve`, `loop`, `[[fleets]]` materialization, and the conductor's own pane stamp and pane clear SHALL leave the stored cutoff as it is.

#### Scenario: Attach restates the cutoff

- **WHEN** the infra registration stores `max_priority` 1 and `lotan attach --domain infra --max-priority 0` starts
- **THEN** the registration stores `max_priority` 0

#### Scenario: Attach without a cutoff clears it

- **WHEN** the infra registration stores `max_priority` 0 and `lotan attach --domain infra` starts
- **THEN** the registration stores no `max_priority`, and the fleet selects at `[selection] max_priority` on the next rotation

#### Scenario: Other writers preserve the cutoff

- **WHEN** the infra registration stores `max_priority` 0
- **THEN** `lotan serve --domain infra`, a `loop` registering infra, materializing a `[[fleets]]` row for infra, and stamping or clearing infra's supervising pane each leave `max_priority` 0 stored

### Requirement: The conductor reads the cutoff from the registration

The conducting process SHALL apply a fleet's stored cutoff on its next rotation without a restart, whether or not it is the process that attached. A registration whose `max_priority` is not an integer from 0 to 4 or null SHALL be refused like any other malformed registration.

#### Scenario: A follower's attach reaches the conductor

- **WHEN** one process conducts and a second process runs `lotan attach --domain infra --max-priority 0`
- **THEN** the conductor's next service of infra rejects a priority-2 infra bead with `priority 2 is below the infra cutoff p0`

#### Scenario: A malformed stored cutoff is a registry error

- **WHEN** a registration file carries `max_priority` 5, 2.5 or `"0"`
- **THEN** the registry scan reports one error for that file and the fleet is not served from it

### Requirement: Focus is a set of drains

The scheduler SHALL fold the `_scheduler` journal's focus records into an ordered set of active focuses ("drains"), one per epic, in the order they were set. A `focus.set` carrying `mode` = `add` SHALL add its epic, leaving every other drain and its allowances unchanged, and SHALL be a no-op when that epic is already a drain. A `focus.set` without `mode` = `add` SHALL replace the whole set with its epic and drop every allowance. A `focus.set` with an empty epic SHALL be ignored.

#### Scenario: Two sets add two drains

- **WHEN** `focus.set{epic:A, mode:add}` then `focus.set{epic:B, mode:add}` are folded
- **THEN** drains A and B are both active, in that order

#### Scenario: A legacy journal folds as before

- **WHEN** `focus.set{epic:A}`, `focus.set{epic:B}` and `focus.cleared{epic:B}`, none carrying `mode`, are folded
- **THEN** no drain is active

### Requirement: Clearing ends one drain or every drain

A `focus.cleared` naming an epic SHALL end that drain only, and SHALL be ignored when no such drain is active. A `focus.cleared` naming no epic SHALL end every drain. Ending a drain SHALL drop that drain's allowances and no others.

#### Scenario: Named clear keeps the other drain

- **WHEN** A and B are active with allowance x under A and y under B, and `focus.cleared{epic:A}` is folded
- **THEN** only B is active and its allowance y remains

#### Scenario: Bare clear ends all

- **WHEN** A and B are active and a `focus.cleared` naming no epic is folded
- **THEN** no drain is active

### Requirement: Allowances belong to one drain

A `focus.bead_allowed` naming an `epic` SHALL attach its bead to that drain when the drain is active, and SHALL otherwise be ignored. A `focus.bead_allowed` naming no epic SHALL attach its bead to the sole drain when exactly one drain is active, and SHALL otherwise be ignored.

#### Scenario: An allowance attaches to its drain

- **WHEN** A and B are active and `focus.bead_allowed{bead:x, epic:B}` is folded
- **THEN** x is allowed under B and not under A

#### Scenario: A legacy allowance attaches to the sole drain

- **WHEN** `focus.set{epic:A}` then `focus.bead_allowed{bead:x}` without `epic` are folded
- **THEN** A is the only drain and x is allowed under A

### Requirement: Drains are disjoint

The `focus` command SHALL refuse to add an epic that is an ancestor or a descendant, through the tracker's parent chain, of an active drain, naming the conflicting drain. It SHALL refuse an epic that is already a drain when that drain has no ceiling and no `--max-priority` is given. In both cases it SHALL exit 2 and write nothing. Run for an already-focused epic whose drain has a ceiling, or with `--max-priority`, it SHALL update that drain's ceiling instead.

#### Scenario: Descendant refused

- **WHEN** A is active and `focus A.child` is run
- **THEN** it exits 2, says A.child is beneath focused epic A, and no `focus.set` is journaled

#### Scenario: Ancestor refused

- **WHEN** A.child is active and `focus A` is run
- **THEN** it exits 2, says A contains focused epic A.child, and nothing is journaled

#### Scenario: Already focused refused

- **WHEN** A is active without a ceiling and `focus A` is run again without `--max-priority`
- **THEN** it exits 2, says A is already focused, and nothing is journaled

#### Scenario: Already focused with a ceiling updates

- **WHEN** A is active and `focus A --max-priority 2` is run again
- **THEN** it exits 0, journals `focus.set{epic:A, mode:add, update:true, max_priority:2}`, and A keeps its allowances

### Requirement: Each drain keeps today's focus rules

Each drain SHALL be selected under today's focus rules: membership of the drain's unfinished subtree resolved from the tracker; structural, `needs-spec`, closed and blocked refusals; `no-auto` withheld unless allowed by name under that drain; `bd ready` dependency order.

#### Scenario: A no-auto bead waits on its own drain's allowance

- **WHEN** drains A and B are active and a ready `no-auto` bead under A has no allowance
- **THEN** it is withheld as awaiting consent under A while B's ready beads are selected

### Requirement: Fair share across drains

Candidates SHALL be ranked per drain by priority, age and id and interleaved round-robin across drains, one per drain per round, in an order that begins with the drain holding the fewest active runs, ties kept in set order.

#### Scenario: Fair interleave

- **WHEN** drains A and B each have three ready beads, hold equal active runs, and four slots are free
- **THEN** the spawn order is A's first, B's first, A's second, B's second

#### Scenario: Fewest active picks first

- **WHEN** A holds two active runs and B none, and one slot is free
- **THEN** B's top candidate is spawned

### Requirement: Each drain ends and fails on its own

A tick SHALL first close the finished epics beneath every drain (see "A drain closes the epics it finishes") and SHALL then end a drain, journaling `focus.cleared{epic, kind:drained}` and reporting `focus-cleared`, when its epic is closed or blocked, when nothing unfinished is left under it, when every unfinished bead left under it is a held epic (one labelled `no-auto` or `needs-human`, or one whose OpenSpec change is still active, or an ancestor held by them), or when closing an epic in it failed for the third consecutive tick, leaving other drains active. A drain ended because only held epics remain SHALL name those epics, and each epic holding itself with its cause, in its `focus-cleared` reason. A tracker failure reading one drain SHALL report an error naming that drain and select nothing from it that tick, while other drains are selected normally; it SHALL never fall back to the backlog.

#### Scenario: One drain drains

- **WHEN** A's subtree becomes empty while B still has work
- **THEN** A is cleared as drained and B's candidates are still spawned that tick

#### Scenario: One drain's bd failure

- **WHEN** `bd show A` fails with a scheduler error while B is readable
- **THEN** the report carries one error naming A, no bead of A is spawned, and B's candidates are spawned

#### Scenario: A drain held only by no-auto ends

- **WHEN** drain E's only unfinished bead is a childless sub-epic N labelled `no-auto`
- **THEN** nothing is closed, E is cleared as drained, and the `focus-cleared` reason names N and E and that N is labelled `no-auto`

#### Scenario: A drain held only by a needs-human epic ends

- **WHEN** drain E's only unfinished bead is a childless sub-epic S labelled `needs-human`
- **THEN** nothing is closed, E is cleared as drained, and the reason names S and that S is labelled `needs-human`

#### Scenario: A drain held only by an active OpenSpec change ends

- **WHEN** drain E's only unfinished bead is a finished sub-epic C whose `openspec_change` is still active
- **THEN** nothing is closed, E is cleared as drained, and the reason names C and its change

### Requirement: Deploy beads are dispatched under the ordinary gates

A non-epic bead labelled `deploy` SHALL be judged only by the ordinary admission gates: opt-in or promotion, domain, parking, cutoff, status, and the focus and consent rules. No structural veto SHALL apply to a deploy bead as such. The scheduler SHALL start a deploy through the ordinary Build command, which hands the bead to the deploy skill.

#### Scenario: An opted-in deploy bead is a candidate

- **WHEN** a deploy bead carries `auto` and a domain label the fleet serves
- **THEN** it is a candidate

#### Scenario: A deploy bead has no opt-in

- **WHEN** a deploy bead carries neither `auto` nor a promotion
- **THEN** it is rejected for the ordinary reason

#### Scenario: A promoted deploy child under focus

- **WHEN** a deploy bead is promoted as a child of a focused epic
- **THEN** it is a candidate, and a child labelled `no-auto` needs `--allow`

### Requirement: A deploy bead an active run owns is skipped

A deploy bead whose metadata `deploy_run` names a run in the active-run set SHALL be rejected with a reason naming that run. Once that run is no longer active, the ordinary gates SHALL apply. Absent or malformed `deploy_run` metadata SHALL mean the bead has no owner.

#### Scenario: A deploy bead is owned by an active run

- **WHEN** a deploy bead's `deploy_run` names an active run
- **THEN** it is rejected with a reason naming that run

#### Scenario: The owning run has ended

- **WHEN** the owning run ended and the deploy bead is halted
- **THEN** the ordinary gates apply and it can be a candidate

#### Scenario: Metadata is absent or malformed

- **WHEN** a deploy bead has no `deploy_run` or a value that is not a string
- **THEN** it has no owner

### Requirement: A deploy-labelled epic admits no children

A deploy-labelled epic SHALL admit no children, and a molecule bead labelled `deploy` SHALL report the molecule reason.

#### Scenario: An auto deploy epic

- **WHEN** a deploy-labelled epic carries `auto`
- **THEN** its children are not promoted

### Requirement: Pauses fold from the scheduler journal

The scheduler SHALL fold the `_scheduler` journal's `pause.set` and `pause.cleared` records, in journal order, into a set of pauses: a `pause.set` with no `domain` adds a pause on every fleet, one naming a `domain` adds that fleet's own pause (domains compared case-insensitively), and a repeat for an already-paused scope is a no-op. A bare `pause.cleared` SHALL end every pause; a named one SHALL end only that fleet's own pause. A fleet is paused while either applies.

#### Scenario: A named clear keeps the pause on every fleet

- **WHEN** a pause on every fleet and a pause on infra are active and `pause.cleared{domain: infra}` is folded
- **THEN** infra is still paused by the pause on every fleet

#### Scenario: A repeated pause is a no-op

- **WHEN** `pause.set` with no `domain` is folded twice
- **THEN** one pause on every fleet is active, carrying the first record's time and actor

#### Scenario: Domains fold case-insensitively

- **WHEN** `pause.set{domain: Infra}` is folded
- **THEN** the infra fleet is paused

### Requirement: A pause closes admission for a fleet

A paused fleet's tick SHALL run every phase as today except admission: it SHALL claim no bead, SHALL NOT re-admit a usage-handoff bead, SHALL NOT read the ready queue, SHALL report `paused — no new work is admitted` as the reason selection did not run, and SHALL still reconcile panes, revive lost runs, park, brief, refresh pull requests and completion, check stalls, wedges and dead workers, and reap. A hand-run `tick` SHALL honour a pause exactly as the loop does.

#### Scenario: Paused fleet spawns nothing

- **WHEN** a pause on every fleet is active, `auto` beads are ready and slots are free
- **THEN** the tick claims nothing, starts no pane and reports `paused — no new work is admitted` as the reason selection did not run

#### Scenario: Revive continues while paused

- **WHEN** a pause is active and an owned run's pane is lost
- **THEN** the tick revives it, as it does when no pause is active

#### Scenario: Resume-first waits

- **WHEN** a pause is active and the usage throttle owes a bead a resume
- **THEN** the tick does not claim that bead and journals no `handoff.resumed`

#### Scenario: Clearing resumes without a restart

- **WHEN** a fleet was paused and `pause.cleared` with no `domain` is journaled
- **THEN** the next tick of the same running process selects and spawns as today

#### Scenario: A domain pause is scoped to its fleet

- **WHEN** only `pause.set{domain: infra}` is active
- **THEN** the infra fleet's tick spawns nothing and the rust fleet's tick spawns as today

### Requirement: A pause freezes drains without ending them

While a fleet is paused, that fleet SHALL pick nothing from any active focus drain; the drains SHALL stay set, keep their allowances and still be reported; a drain SHALL still end itself when its epic is closed or blocked or nothing unfinished is left under it; and when the pause clears the fleet SHALL pick from the drains as today. A pause on one fleet SHALL NOT stop another fleet picking from a drain.

#### Scenario: Drain frozen

- **WHEN** drain A has ready children and a pause on every fleet is active
- **THEN** the tick spawns none of them, journals no `focus.cleared` for A, and A is still a drain

#### Scenario: Drain still ends

- **WHEN** drain A's epic is closed while a pause is active
- **THEN** the tick journals `focus.cleared{epic: A, kind: drained}` as it does when no pause is active

#### Scenario: Another fleet keeps draining

- **WHEN** drain A has ready children, only the infra fleet is paused, and the rust fleet ticks
- **THEN** the rust fleet picks from A as today

### Requirement: A drain may carry a priority ceiling

A drain MAY carry a priority ceiling N, an integer from 0 to 4. For a drain with a ceiling, the within-ceiling beads SHALL be the unfinished, non-epic beads of the drain's epic subtree whose own priority is N or better (numerically at most N). A bead with no priority SHALL count as above every ceiling. The priority of an epic or sub-epic SHALL never include or exclude the beads beneath it.

#### Scenario: Only beads at the ceiling or better are worked

- **WHEN** drain E has ceiling 2 and its subtree holds ready beads of priority 0, 1, 2, 3 and 4, none blocking another
- **THEN** the P0, P1 and P2 beads are candidates and the P3 and P4 beads are not

#### Scenario: A sub-epic's priority is ignored

- **WHEN** drain E has ceiling 2 and a P1 task sits beneath a P4 sub-epic of E
- **THEN** the P1 task is a candidate

### Requirement: A drain without a ceiling is unchanged

A drain without a ceiling SHALL be selected, ranked, retired and worded exactly as before this change, and SHALL pull no bead in from outside its epic subtree.

#### Scenario: Every priority is still drained

- **WHEN** drain E was focused without `--max-priority` and its subtree holds a ready P4 bead
- **THEN** the P4 bead is a candidate, and every rejection reason reads as it did before this change

#### Scenario: A ceiling-less drain pulls nothing in

- **WHEN** drain E has no ceiling and a bead in E is blocked by a bead outside E
- **THEN** the outside bead is not a member of E's drain

### Requirement: A bead above the ceiling is refused by name

A non-epic bead of a ceiling drain's subtree that is neither within the ceiling nor pulled in SHALL be refused with the reason `above drain <epic>'s ceiling P<N>`, never as not in the focused epic.

#### Scenario: The above-ceiling reason

- **WHEN** drain E has ceiling 2 and a ready P3 bead in E blocks nothing within the ceiling
- **THEN** it is refused with `above drain E's ceiling P2`

### Requirement: A ceiling drain pulls in the blockers of its work

For a drain with a ceiling, every unfinished bead that blocks a within-ceiling bead, directly or through a chain of blocking dependencies, SHALL be pulled in as a member of that drain, inside or outside the epic, in any domain, with or without `auto`. A blocker missing from the tracker's unfinished listing SHALL count as satisfied. The walk SHALL be cycle-safe.

#### Scenario: A transitive blocker chain is pulled in

- **WHEN** drain E has ceiling 2, a P2 bead in E is blocked by a P3 bead in E, and that P3 bead is blocked by a P4 bead outside E in another domain with no `auto`
- **THEN** both blockers are members of E's drain, and once the P4 bead is ready it is a candidate

### Requirement: Another drain's beads are never pulled in

The pull-in walk SHALL NOT enter a bead of another active drain's epic subtree, so that bead stays with its own drain, whatever order the drains were set in.

#### Scenario: A blocker under another drain stays with that drain

- **WHEN** drains E (ceiling 2) and F are active and a P2 bead in E is blocked by a bead in F's subtree
- **THEN** that blocker is not a member of E's drain and is selected only as F's

### Requirement: A pulled-in blocker ranks by the work it unblocks

A pulled-in bead SHALL rank within its drain at the better of its own priority and the best priority of the within-ceiling beads it transitively unblocks.

#### Scenario: A blocker inherits its dependent's priority

- **WHEN** drain E has ceiling 2 and a P1 bead in E is blocked by a P3 bead
- **THEN** the P3 blocker ranks at P1

#### Scenario: A blocker keeps its own better priority

- **WHEN** drain E has ceiling 2 and a P2 bead in E is blocked by a P0 bead outside E
- **THEN** the P0 blocker ranks at P0

### Requirement: Every focus floor holds for a pulled-in bead

A pulled-in bead SHALL be refused or withheld exactly as a subtree bead is: a bead another run holds, a deploy bead an active run owns, the molecule and epic structural vetoes, `needs-spec`, a closed or blocked status, `no-auto` without an allowance under its drain, and the destructive and secrets guardrails.

#### Scenario: A pulled-in no-auto blocker waits for consent

- **WHEN** drain E has ceiling 2 and a pulled-in blocker carries `no-auto` with no allowance
- **THEN** it is withheld as awaiting consent under E

### Requirement: A ceiling drain ends when its within-ceiling work is done

A tick SHALL end a ceiling drain when no within-ceiling bead is left unfinished under its epic, even if beads above the ceiling remain. It SHALL journal `focus.cleared{epic, kind:drained}` with integer data key `above_ceiling`, the count of non-epic subtree beads above the ceiling that are not pulled in. It SHALL report `focus-cleared` with the reason `nothing unfinished at or above P<N> is left under it; <k> bead(s) above the ceiling left untouched`. Other drains SHALL stay active.

#### Scenario: Only above-ceiling work remains

- **WHEN** drain E has ceiling 2 and only two P3 beads and one P4 bead remain unfinished under E
- **THEN** the tick journals `focus.cleared{epic:E, kind:drained, above_ceiling:3}` and reports `nothing unfinished at or above P2 is left under it; 3 bead(s) above the ceiling left untouched`

### Requirement: The ceiling folds from the scheduler journal

A `focus.set` with `mode` = `add` and an integer `max_priority` from 0 to 4, for an epic that is not an active drain, SHALL add the drain with that ceiling. An absent, null or out-of-range `max_priority`, a non-integer number or a string SHALL mean no ceiling.

#### Scenario: A ceiling is folded

- **WHEN** `focus.set{epic:E, mode:add, max_priority:2}` is folded
- **THEN** E is a drain with ceiling 2

#### Scenario: A malformed ceiling is no ceiling

- **WHEN** `focus.set{epic:E, mode:add, max_priority:"2"}` is folded
- **THEN** E is a drain with no ceiling

### Requirement: A ceiling update folds onto its drain

A `focus.set` with `mode` = `add` and `update` = true for an active drain SHALL replace only that drain's ceiling, and an absent `max_priority` SHALL remove it. It SHALL keep the drain's position, set time, setter, note and allowances. With `update` = true for an epic that is not an active drain it SHALL be a no-op, and `mode` = `add` without `update` for an active drain SHALL remain a no-op.

#### Scenario: An update changes only the ceiling

- **WHEN** `focus.set{epic:E, mode:add, max_priority:2}`, `focus.bead_allowed{bead:x, epic:E}` and `focus.set{epic:E, mode:add, update:true, max_priority:1}` are folded
- **THEN** E is the one drain, its ceiling is 1, and x is still allowed under E

#### Scenario: An update without a ceiling removes it

- **WHEN** `focus.set{epic:E, mode:add, max_priority:2}` then `focus.set{epic:E, mode:add, update:true}` are folded
- **THEN** E is a drain with no ceiling

#### Scenario: An update for an unknown epic is ignored

- **WHEN** no drain is active and `focus.set{epic:E, mode:add, update:true, max_priority:1}` is folded
- **THEN** no drain is active

### Requirement: Persona labels are data labels

A label `persona:<name>` SHALL be a data label. It SHALL NOT affect eligibility,
ranking, drains, focus, consent, domain matching or any guardrail, so a bead is
selected and admitted identically with or without it. A `persona:` label that
carries a control character SHALL remain subject to the existing refusal of
control-bearing labels.

#### Scenario: Admission ignores the persona label

- **WHEN** two otherwise identical ready beads are ranked and one carries `persona:junior-engineer`
- **THEN** both are selected, ranked and admitted identically

#### Scenario: Control-bearing persona label

- **WHEN** a bead carries a `persona:` label containing a control character
- **THEN** it is refused exactly as any other control-bearing label is

### Requirement: Drains mode admits only drain entries

In drains mode a bead SHALL be admitted only as a drain entry, a descendant of an epic drain, or a pending console Research request (exempt from drain membership and owned by the single fleet). Only explicit operator `lotan drain add` or Research acceptance under `handoff=planning-pr` (unless opted out at `approval`) SHALL add drain entries. An empty drain list with no Research request SHALL spawn nothing; `auto` and `domain:*` labels SHALL not affect admission; `no-auto` SHALL still withhold under epic drains until allowed by name.

#### Scenario: Empty drain list
- **WHEN** the drain list is empty, no Research request is pending and `auto`-labelled beads are ready
- **THEN** nothing is spawned and each bead is rejected as not in any drain

#### Scenario: Research request with an empty drain list
- **WHEN** the drain list is empty and a console Research request for a ready bead is pending
- **THEN** only that bead's Research pane is spawned and every other ready bead is rejected as not in any drain

#### Scenario: Accepted Research epic joins the drain list
- **WHEN** Research completes `approval` without opt-out and publishes an epic with unfinished non-epic child beads under `handoff=planning-pr`
- **THEN** that epic enters the active drain list with note `research:<change>`
- **AND** any child bead labelled `no-auto` remains withheld until cleared with `lotan drain allow`

#### Scenario: Domain label is data
- **WHEN** a ready bead under an epic drain carries `domain:infra`
- **THEN** it is a candidate exactly as if it carried no domain label

### Requirement: Strict work-conserving drain priority

In drains mode each drain entry's own bd priority SHALL be read fresh every tick. Candidates of a higher-priority entry SHALL all precede candidates of any lower-priority entry, so a lower-priority entry receives a slot only when every higher-priority entry has no workable candidate that tick. Entries of equal priority SHALL share slots by today's fair interleave, beginning with the entry holding the fewest active runs.

#### Scenario: Higher priority drains first
- **WHEN** a P1 drain and a P2 drain each have two ready beads and three slots are free
- **THEN** both P1 beads are spawned before the first P2 bead

#### Scenario: Work-conserving
- **WHEN** the P1 drain's only ready bead is withheld for consent
- **THEN** the P2 drain's beads receive the free slots

#### Scenario: Priority change takes effect next tick
- **WHEN** an operator lowers a drain epic's bd priority between two ticks
- **THEN** the second tick ranks the drain at its new priority

### Requirement: One-bead drains

In drains mode a non-epic bead MAY be added as a one-bead drain. It SHALL be ranked by the bead's own priority, SHALL take no priority ceiling, SHALL end when the bead closes or no longer exists, and naming it SHALL be its consent: `no-auto` is waived for that bead only. Adding a non-epic bead that is, or sits beneath, an active epic drain SHALL be refused. In legacy mode adding a non-epic bead SHALL be refused naming drains mode.

#### Scenario: Consent by naming
- **WHEN** a ready `no-auto` bead is added as a one-bead drain
- **THEN** it is spawned without a separate allowance

#### Scenario: Ends on close
- **WHEN** a one-bead drain's bead closes
- **THEN** the drain ends with a focus.cleared event naming the bead

#### Scenario: Under an active drain
- **WHEN** an operator adds a bead whose grandparent is an active epic drain
- **THEN** the add is refused and nothing is written

### Requirement: Drains mode has a single fleet

In drains mode, and always after the contract phase, the scheduler SHALL serve one fleet per repository that owns every run on the board and stamps no domain; no tab name SHALL name a domain or decide run ownership. A pause SHALL apply fleet-wide; a domain-scoped pause written by an earlier binary SHALL be honoured as a fleet-wide pause until it is cleared.

#### Scenario: Earlier domain pause
- **WHEN** the journal holds a pause for domain `lotan` written by a legacy binary and the fleet runs in drains mode
- **THEN** the fleet is paused until the pause is cleared

### Requirement: Active runs whose tracker bead becomes `blocked` are parked automatically

When `refreshBlockers` reads `bd` for a non-closed active run and observes `status == "blocked"` while `!run.Blocked`, the scheduler SHALL journal `run.blocked` (`reason: "bd status is blocked"`, empty `blocked_by`) so `parkRuns` culls the pane and frees the slot without changing `bd`'s status. If `bd` later reports a workable status with zero open `blocks` dependencies for a run carrying that status-derived block, `refreshBlockers` SHALL journal `run.unblocked`.

#### Scenario: Worker sets `bd` status to `blocked` and stops without calling `lotan blocked`

- **WHEN** an active run's bead transitions to `status == "blocked"` in `bd` with no open `blocks` dependencies and no worker-written `run.blocked`
- **THEN** `refreshBlockers` journals `run.blocked` (`reason: "bd status is blocked"`), `parkRuns` culls the pane freeing its slot (`HoldsSlot() == false`), `bd` retains `status == "blocked"`, and the run is not flagged `stalled`
