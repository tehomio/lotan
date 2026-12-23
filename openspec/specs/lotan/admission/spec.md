# lotan/admission Specification

## Purpose
Which Beads a fleet may dispatch: opt-in and domain labels, parking labels, focus and its concurrent epic drains, per-fleet priority cutoffs, molecule vetoes, deploy-bead admission (the owned-deploy skip and the deploy-labelled-epic veto), and run ownership. Its public surfaces are the label vocabulary humans and agents apply to Beads and the selection configuration.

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

### Requirement: Research eligibility predicate

One predicate SHALL decide research eligibility, on a fresh tracker read, at request time (console) and at dispatch time (scheduler). It SHALL check, in this order: status `open` or `blocked`; carries `needs-spec`; not a molecule bead; no active run; no pending research request; no Research root, open or closed, names it as goal bead; a registered fleet serves its domain label. It SHALL return the first failing check's reason.

#### Scenario: Not open or blocked

- **WHEN** the bead is `in_progress`
- **THEN** the predicate refuses with `is not open or blocked (status "in_progress")`

### Requirement: Eligibility refusal reasons

The reasons SHALL be, for each check in order: `is not open or blocked (status "<status>")`, `does not carry needs-spec`, `is a molecule bead`, `already has a run`, `already has a pending research request`, `already has a Research root`, `carries no domain label a registered fleet serves`.

#### Scenario: Published Research

- **WHEN** a closed Research root carries the bead as its goal bead
- **THEN** the predicate refuses with `already has a Research root`

### Requirement: Epics, blocked status and the owning fleet

The predicate SHALL NOT refuse an epic for being an epic, nor a `needs-spec` bead whose tracker status is `blocked`. The owning fleet of an eligible bead SHALL be the first registered domain, in sorted order, that the bead's domain label matches.

#### Scenario: Blocked status is eligible

- **WHEN** a `needs-spec` bead with tracker status `blocked` in a registered domain, with no run, request or root, is checked
- **THEN** the predicate admits it

#### Scenario: Epic is eligible

- **WHEN** an open `needs-spec` epic in a registered domain, with no run, request or root, is checked
- **THEN** the predicate admits it

### Requirement: Research requests are admitted first

A pending `research.requested` whose domain a fleet selects SHALL be admitted by that fleet on its tick, in journal order, ahead of backlog selection and ahead of drain selection. For that one bead it SHALL be exempt from the `needs-spec` veto, the other parking-label vetoes, focus membership and the priority cutoff.

#### Scenario: Dispatch under a drain

- **WHEN** a drain is active and a research request for a bead in this fleet's domain is pending
- **THEN** the tick spawns the research pane for that bead first, then selects drain candidates with the remaining budget

#### Scenario: Another fleet's request

- **WHEN** a pending request names a domain this fleet does not select
- **THEN** this fleet's tick leaves it pending and journals nothing about it

### Requirement: Research requests stay bounded

A research request SHALL consume free pane slots and `max_spawns_per_tick`, which it shares with ordinary selection in the same tick. It SHALL be held by the usage throttle (a halted or reduced pane budget), the memory-pressure hold, `never_unattended`, and the worker-command and worktree guardrails. A request that is held, or whose start fails, SHALL stay pending for a later tick.

#### Scenario: Budget

- **WHEN** `max_spawns_per_tick = 1` and a research request is pending
- **THEN** only the research pane is spawned that tick

### Requirement: Research requests are re-checked at dispatch

At dispatch the fleet SHALL re-apply the research eligibility predicate. A request that no longer passes SHALL be withdrawn with `research.withdrawn{bead, domain, reason}` carrying the predicate's reason, and nothing SHALL be claimed.

#### Scenario: Withdrawn

- **WHEN** the requested bead was closed before the tick
- **THEN** `research.withdrawn` is journaled with reason `is not open or blocked (status "closed")` and nothing is claimed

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

### Requirement: Research eligibility needs only a registered fleet

In drains mode, and always after the contract phase, the scheduler-side Research eligibility predicate SHALL keep checks one to six of the Research eligibility predicate and SHALL replace the owning-fleet check with: a fleet is registered. A bead SHALL NOT be refused for carrying no domain label.

#### Scenario: No domain label
- **WHEN** a needs-spec bead with no domain label is dispatched for Research in drains mode
- **THEN** it is eligible

### Requirement: Finished epics are classified bottom-up

The scheduler SHALL judge an epic finished when no unfinished bead other than finished sub-epics lies beneath it; an epic with nothing beneath it SHALL count as finished. Finished epics SHALL be ordered bottom-up, every sub-epic before its parent.

#### Scenario: Nested empty sub-epics close bottom-up

- **WHEN** epic E contains sub-epic S1, which contains sub-epic S2, and nothing else is unfinished beneath E
- **THEN** the classifier orders S2, then S1, then E as finished

#### Scenario: A childless epic is finished

- **WHEN** epic E has no children
- **THEN** E is finished

### Requirement: A molecule epic is never closed

An epic belonging to a molecule run SHALL never be closed by the scheduler and SHALL keep every ancestor unfinished; finished epics beneath it MAY still be closed.

#### Scenario: A molecule epic keeps its parent open

- **WHEN** epic E's only child is a molecule-owned epic M with nothing beneath it
- **THEN** neither M nor E is closed

### Requirement: A drain closes the epics it finishes

On every tick, for each active drain, the scheduler SHALL close every finished sub-epic beneath the drain's epic bottom-up and then the drain's epic itself once it passes its closeout gate, with close reason `nothing unfinished is left under it`. An epic held in closeout SHALL remain open and its drain SHALL remain active until closeout completes. An epic closed earlier in a tick SHALL count as finished for the rest of that tick and SHALL never be closed twice.

#### Scenario: A drain closes its sub-epics and then its epic

- **WHEN** drain E's only unfinished beads are sub-epic S1 (childless) and sub-epic S2 (every child closed), and no `epic/E` remote branch or active closeout exists
- **THEN** one tick closes S1 and S2 before E, and then clears the drain as drained

#### Scenario: A childless focused epic is closed

- **WHEN** drain E is set on an epic with no children and no `epic/E` remote branch
- **THEN** the next tick closes E and clears the drain

#### Scenario: A drain with an unmerged integration branch stays active

- **WHEN** all children of drain E are closed and `origin/epic/E` has commits ahead of `[worktree] base_ref`
- **THEN** E stays open with closeout stage `pr-open`, and drain E remains active until the integration PR merges and configured release confirmation succeeds

### Requirement: A ceiling drain keeps its epic open while work above the ceiling remains

A drain with a priority ceiling SHALL close finished sub-epics as any drain does, and SHALL NOT close its epic while any bead above the ceiling is unfinished beneath it.

#### Scenario: A ceiling drain keeps its epic open

- **WHEN** drain E has ceiling 1, a finished sub-epic S, and an unfinished P3 task
- **THEN** S is closed and E stays open

### Requirement: Epic closes run on every tick

The scheduler SHALL run its epic closes on every tick, including a paused tick and a tick with no free pane, because closing a finished epic admits no work.

#### Scenario: A paused fleet still closes

- **WHEN** the fleet is paused and an admitted epic is finished
- **THEN** the tick closes it

### Requirement: The backlog closes the finished epics this fleet admits

On every tick the scheduler SHALL close, bottom-up as a drain does, every finished epic outside every active drain's subtree that this fleet's epic admission admits (with its finished sub-epics, childless epics included), subject to the same closeout gate as a drain epic. It SHALL never close from the backlog an epic this fleet does not admit, one inside a drain, or one whose `epic/<id>` branch or release closeout is still pending.

#### Scenario: An admitted finished epic is closed

- **WHEN** no drain is active and an `auto` epic of a domain the fleet serves has every child closed and no `epic/<id>` remote branch
- **THEN** the tick closes it

#### Scenario: Removing a drain does not bypass the closeout gate

- **WHEN** drain E is removed while `origin/epic/E` still has unmerged commits ahead of `[worktree] base_ref` (or while E has an active closeout awaiting release confirmation)
- **THEN** the backlog pass holds E open under the closeout gate and SHALL NOT close E over unmerged or unreleased work

#### Scenario: Another fleet's epic is untouched

- **WHEN** a finished `auto` epic carries a domain this fleet does not serve, or carries no `auto`
- **THEN** the tick does not close it

#### Scenario: A finished sub-epic of an open epic

- **WHEN** an admitted epic has an unfinished task and a finished sub-epic
- **THEN** the sub-epic is closed and the epic stays open

### Requirement: An epic labelled no-auto is never closed by the scheduler

The scheduler SHALL never close an epic labelled `no-auto`, in a drain or in the backlog. Such an epic that would otherwise be finished, and every ancestor that would be finished but for it, SHALL be held open; an ancestor that also has other unfinished work beneath it SHALL be unfinished, not held.

#### Scenario: A no-auto sub-epic holds its parent

- **WHEN** epic E's only unfinished child is sub-epic S labelled `no-auto` with nothing beneath it
- **THEN** neither S nor E is finished, and both are reported as held

#### Scenario: A held epic stays open in the backlog

- **WHEN** an admitted epic's only child is a childless sub-epic labelled `no-auto`
- **THEN** neither is closed

### Requirement: A failing epic close is retried and then parked

When closing an epic fails, the scheduler SHALL report an error naming the epic, SHALL close no ancestor of it that tick, and SHALL retry on the next tick; a drain containing it SHALL stay active. A successful close SHALL reset the epic's consecutive-failure count, and the count MAY reset when the scheduler process restarts.

#### Scenario: A failed close blocks its parent

- **WHEN** a drain's sub-epic S fails to close
- **THEN** S's parent is not closed that tick and the drain stays active

### Requirement: The third consecutive close failure parks the epic

On the third consecutive failure to close the same epic the scheduler SHALL label it `needs-human` and SHALL end a drain containing it with the reason `closing epic <id> failed 3 consecutive times; labelled needs-human`. An epic labelled `needs-human` SHALL never be closed by the scheduler and SHALL be held like a `no-auto` one, keeping its ancestors open.

#### Scenario: A drain survives two failures and ends on the third

- **WHEN** drain E is on a childless epic whose close fails on every tick
- **THEN** the drain is still active after ticks one and two, each reporting the failure, and on tick three E is labelled `needs-human` and the drain is cleared with that reason

#### Scenario: A backlog close is parked after three failures

- **WHEN** a finished admitted epic's close fails on three consecutive ticks
- **THEN** it is labelled `needs-human`, and later ticks no longer try to close it

#### Scenario: A parked sub-epic is not retried

- **WHEN** an admitted epic A's only child is a sub-epic S whose close fails on three consecutive ticks
- **THEN** S is labelled `needs-human`, and later ticks try to close neither S nor A

### Requirement: An epic whose OpenSpec change is still active is never closed

The scheduler SHALL never close a finished epic whose `metadata.openspec_change` (or `notes` fallback `openspec=<change>`) names an active `openspec/changes/<change>/` directory on its base ref, or is unreadable/invalid, unless `terminal_gate` is `commit`, `draft-pr`, or `ready-pr`. With an active `epic/<id>` branch or closeout, an active change on the base ref SHALL NOT retire the drain or block integration PR creation; the scheduler SHALL re-check fetched `base_ref` after merge and release.

#### Scenario: A capability epic waits for its archive

- **WHEN** an admitted epic's children are all closed, no `epic/<id>` branch exists, and its `openspec_change` directory still exists on the base ref
- **THEN** the tick does not close it

#### Scenario: The archive releases the epic

- **WHEN** the same epic's change directory is absent from the base ref on a later tick
- **THEN** that tick closes it

#### Scenario: An archive on `epic/<id>` does not deadlock integration PR creation

- **WHEN** all children of drain E are closed, E names an active `openspec_change` archived on `epic/E` (still on `origin/main`), and `origin/epic/E` is ahead of `origin/main`
- **THEN** the scheduler keeps drain E active, opens/tracks `epic/E -> main` as `pr-open`, and closes E after merge and release confirmation once fetched `origin/main` lacks `openspec/changes/<change>/`

#### Scenario: An unarchived change still blocks close after integration merge

- **WHEN** `epic/E` merges into `main` without archiving E's `openspec_change`
- **THEN** fetched `origin/main` still contains `openspec/changes/<change>/` and the scheduler holds E open rather than closing it

#### Scenario: An unreadable change holds

- **WHEN** reading the change from the base ref fails
- **THEN** the epic stays open and the report carries one error naming the change

### Requirement: Epic closeout gates closure on integration PR merge and release confirmation

When all children under epic `<id>` are closed and `<remote>/epic/<id>` is ahead of `base_ref` (or closeout is active), the scheduler SHALL hold the epic open until its integration PR merges AND resolved `[release]` confirmation succeeds. It SHALL never call `gh pr merge`, SHALL open missing PRs idempotently, SHALL mark closed-unmerged PRs `release-failed`, and SHALL close branchless/0-ahead epics immediately.

#### Scenario: Integration PR merged under release mode `none`

- **WHEN** lifecycle `[release] mode` resolves to `none` and `epic/lotan-abc`'s integration PR merges into `main`
- **THEN** the next tick clears closeout state, closes `lotan-abc`, and retires its drain

#### Scenario: Release Please mode confirms workflow success on merged release PR

- **WHEN** `[release] mode` is `release-please`, `epic/lotan-abc` merges to `main` at `merge_sha`, `release-please` succeeds on `merge_sha`, a Release Please PR whose merge commit is a descendant of `merge_sha` merges, and `release-please` on that merge commit finishes with `conclusion == "success"`
- **THEN** the scheduler confirms the release, closes `lotan-abc`, and retires its drain

#### Scenario: Release Please mode auto-skips non-releasing epic commits

- **WHEN** `[release] mode` is `release-please`, `epic/lotan-abc` merges at `merge_sha` with only non-releasing commits (`docs:`/`chore:`), `release-please` finishes `success` on `merge_sha`, and no open or merged Release Please PR covers `merge_sha`
- **THEN** the scheduler confirms no release was triggered, closes `lotan-abc`, and retires its drain without hanging

#### Scenario: Batched Release Please PR releases multiple epics

- **WHEN** epics `lotan-a` (`merge_sha` A) and `lotan-b` (`merge_sha` B) are in `awaiting-release-pr` and one Release Please PR merges at commit R that is a descendant of both A and B
- **THEN** both advance to `awaiting-release` watching R and close once the release workflow on R completes `success`

#### Scenario: Failed publish workflow holds epic open and recovers on re-run

- **WHEN** tag `lotan/0.4.0` exists on GitHub, but the `release-please` / `publish_release` workflow run on the release merge commit completes with `conclusion == "failure"`
- **THEN** the scheduler transitions the epic to `release-failed`, keeps the epic and its drain open without re-running the workflow, and automatically closes the epic on a later tick once a newer run on that commit completes `success`

#### Scenario: Workflow and command release modes

- **WHEN** `[release] mode` resolves to `workflow` naming `["publish"]` (or `command` running a read-only probe)
- **THEN** the scheduler holds the epic in `awaiting-release` until all named workflows complete `success` (or the probe exits `0`; exit `75` stays pending; any other non-zero exit enters `release-failed`)

#### Scenario: Closed-unmerged integration PR does not loop PR creation

- **WHEN** `origin/epic/lotan-abc` is ahead of `origin/main` and its most recent PR was closed without merging
- **THEN** the scheduler transitions closeout to `release-failed` naming the closed PR and SHALL NOT create a duplicate PR

### Requirement: Epic integration PR title derives its Conventional Commit type

When opening an integration PR for `epic/<id>`, the scheduler SHALL derive the Conventional Commit type from commits in `<base>..<remote>/epic/<id>` using precedence `feat > fix > hotfix > perf > refactor > build > ci > test > docs > chore` (preserving `!` for breaking commits and defaulting to `feat` when unrecognized), formatting `<type>(<slug>): <epic-title>` instead of hardcoding `feat`.

#### Scenario: Docs-only epic opens a `docs` integration PR

- **WHEN** all commits in `origin/main..origin/epic/lotan-doc` have `docs:` or `chore:` subjects
- **THEN** the scheduler creates the integration PR titled `docs(doc): <epic-title>`

#### Scenario: Mixed fix and chore epic opens a `fix` integration PR

- **WHEN** commits in `origin/main..origin/epic/lotan-bug` include `fix(api): ...` and `chore: ...`
- **THEN** the scheduler creates the integration PR titled `fix(bug): <epic-title>`

### Requirement: Accepted Research epics enroll safely and idempotently

Research auto-drain enrollment SHALL apply only under `handoff=planning-pr` when not opted out at `approval`, for `initial` and `amendment` modes, serialized under host `focus.lock`. Already-drained epics (preserving ceilings, notes, and allowances) and epics under an active parent drain SHALL be silent no-ops; contained-drain overlaps and childless epics SHALL warn and skip; failures SHALL warn with the manual `lotan drain add <epic>` command without failing publish.

#### Scenario: Amendment on an already-drained epic with a ceiling
- **WHEN** epic E is already an active drain with priority ceiling P1 and Research publishes an amendment to E under `handoff=planning-pr`
- **THEN** enrollment is a no-op, no `focus.set` event is journaled, and E keeps its P1 ceiling, note, and allowances

#### Scenario: Sub-epic published beneath an active parent drain
- **WHEN** epic P is already an active drain and Research publishes child epic C beneath P under `handoff=planning-pr`
- **THEN** enrollment is a no-op and no `focus.set` event is journaled

#### Scenario: Epic containing an active sub-epic drain is skipped with a warning
- **WHEN** sub-epic C is already an active drain and Research publishes ancestor epic P containing C under `handoff=planning-pr`
- **THEN** P is not added, C remains active unchanged, and a warning names C

#### Scenario: Childless epic is skipped with a warning
- **WHEN** Research publishes an epic E with zero unfinished non-epic descendants under `handoff=planning-pr`
- **THEN** E is not added to the drain list and a warning is emitted

#### Scenario: Non-planning-pr handoff or approval opt-out skips auto-drain
- **WHEN** Research publishes under `handoff=branch` or `handoff=local-copy`, or the requester opted out at `approval`
- **THEN** the epic is not added to the drain list

### Requirement: Centralized hub bead dispatch and capability-aware routing
For shared remote Dolt repositories managed by `lotan-server`, the hub SHALL group workers by canonical cross-host `hub_repo_id` (normalized `owner/repo` or static config ID) and own the shared drain list, bead selection, and Dolt claiming. The hub SHALL route ready drained beads only to live worker-mode clients authorized for that repository with free slots whose advertised capabilities (harnesses, providers, models, OS, arch, and worker tags) satisfy the bead's requirements, enforcing at most one active lease per `(hub_repo_id, bead_id)`.

#### Scenario: Bead with capability requirement routes only to matching worker
- **WHEN** a drained bead carries `os:darwin` and two live workers have free slots (`worker-linux` with `os=linux`, `worker-mac` with `os=darwin`)
- **THEN** `lotan-server` leases and pushes `DispatchLease` exclusively to `worker-mac`

#### Scenario: Single active lease exclusivity per bead
- **WHEN** a bead already has a `pending_ack` or `active` lease in the hub store
- **THEN** subsequent dispatch ticks do not claim or lease that bead to another worker until the existing lease is released or expired

### Requirement: Lease TTL expiry, handoff release, and stale-worker fencing
Each dispatched bead SHALL carry a configurable lease TTL (default `5m`) and a monotonically increasing `fencing_token`. If the owning worker fails to renew before `expires_at`, the hub SHALL expire the lease, release the bead in Dolt with a handoff note, and make it eligible for re-dispatch to another eligible worker with an incremented `fencing_token`. If the previous worker later reconnects or attempts renewal, the hub SHALL instruct it to abort the stale lease without mutating Dolt.

#### Scenario: Crashed worker's lease expires and re-dispatches with fencing
- **WHEN** `worker-a` holds an active lease with `fencing_token = 1`, disconnects, and `lease_ttl` elapses without renewal
- **THEN** `lotan-server` marks lease 1 `expired`, releases the bead in Dolt with a `[hub-lease-expired]` handoff note, dispatches the bead to `worker-b` with `fencing_token = 2`, and sends `AbortLease` to `worker-a` upon reconnect

### Requirement: Explicit hub-worker mode without split-brain fallback
A `lotan loop` running in `[server] mode = "worker"` SHALL execute only hub-dispatched leases and SHALL NEVER fall back to local bead selection, local Dolt claiming, or local epic closeout when `lotan-server` is unreachable. Standalone loops (`mode = "standalone"`) SHALL remain unchanged.

#### Scenario: Hub outage does not cause worker-mode local claiming
- **WHEN** a worker-mode `lotan loop` loses connectivity to `lotan-server` while ready beads exist in Dolt
- **THEN** the worker finishes any active leased panes, buffers lease completion reports for reconnect, and issues zero local `Ready` or `Claim` calls

### Requirement: Server-side epic closeout for hub-managed repositories
`lotan-server` SHALL execute epic closeout (integration PR creation/tracking, release-gate confirmation, OpenSpec active-change verification, and bottom-up Dolt epic closing) directly from server-managed git mirrors using configured forge credentials, eliminating multi-worker closeout races.

#### Scenario: Hub closes a finished drained epic once its integration PR and release gate pass
- **WHEN** all children of a hub-drained epic are closed and its integration PR has merged with release confirmation
- **THEN** `lotan-server` closes the epic in Dolt, removes the completed drain entry, and broadcasts the updated drain state

### Requirement: Post-merge epic children wait for `epic/<id>` integration and target `base_ref`

Within a drained epic `E`, unfinished beads or sub-epics carrying `post-merge` (or `phase:post-merge`, case-insensitive), descendants of `post-merge` sub-epics, and transitive `blocks` dependents inside `E` SHALL form `E`'s post-merge set. Selection and hub dispatch SHALL withhold post-merge beads until `E`'s closeout reaches durable stage `post-merge`, then SHALL dispatch all remaining children of `E` targeting `[worktree] base_ref`, never `epic/<id>`.

#### Scenario: Post-merge child and transitive dependent are withheld until `epic/<id>` merges, then target `main`

- **WHEN** epic `E` has an open pre-merge child `E.1`, a `post-merge` child `E.2` (with no `blocks` edge on `E.1`), and an unlabelled child `E.3` blocked by `E.2`
- **THEN** both `E.2` and `E.3` are in `E`'s post-merge set and withheld while `E.1` is open or `epic/E -> main` is unmerged; once `E.1` closes and `epic/E -> main` merges and enters closeout stage `post-merge`, `E.2` and then `E.3` are dispatched targeting `main` instead of `epic/E`

#### Scenario: Epic with only `post-merge` children and no `epic/<id>` branch transitions to `post-merge` and targets `main`

- **WHEN** drained epic `E` has zero pre-merge children, one ready `post-merge` child `E.1`, and no `epic/E` branch on the remote
- **THEN** the closeout loop transitions `E` directly to stage `post-merge` and `E.1` is admitted branching from and targeting `[worktree] base_ref`

### Requirement: Two-phase epic closeout integrates `epic/<id>` before closing post-merge children

When all non-post-merge children of epic `E` close while post-merge children remain, the scheduler and `lotan-server` SHALL run `closeout.Gate` to integrate `epic/E -> <default>`, confirm `[release]`, and verify OpenSpec archival. Once passed with post-merge children remaining, closeout SHALL enter stage `post-merge` (keeping `pr_number`, `merge_sha`, `release_tag`) without closing `E` or reopening PRs, and SHALL close `E` once all children finish.

#### Scenario: Pre-merge completion triggers integration PR and transitions to `post-merge` without closing the epic

- **WHEN** all pre-merge children of drained epic `E` close while `post-merge` child `E.15` remains open and `origin/epic/E` is ahead of `origin/main`
- **THEN** the closeout gate opens `epic/E -> main`; once that PR squash-merges and `[release]` confirms (and OpenSpec is archived on `main`), closeout transitions to stage `post-merge`, `E` remains open, `E.15` unlocks targeting `main`, and no duplicate PR is opened even if `origin/epic/E` is retained on the remote

#### Scenario: Final post-merge child completion closes the epic with integration facts

- **WHEN** drained epic `E` is in closeout stage `post-merge` (carrying `pr_number`, `merge_sha`, and `release_tag`) and its last remaining child closes
- **THEN** the scheduler or hub closes `E`, clears its closeout (`reason: "closed"`), records the integration facts on `epic.closed`, and removes `E` from the active drain list

### Requirement: Active runs whose tracker bead becomes `blocked` are parked automatically

When `refreshBlockers` reads `bd` for a non-closed active run and observes `status == "blocked"` while `!run.Blocked`, the scheduler SHALL journal `run.blocked` (`reason: "bd status is blocked"`, empty `blocked_by`) so `parkRuns` culls the pane and frees the slot without changing `bd`'s status. If `bd` later reports a workable status with zero open `blocks` dependencies for a run carrying that status-derived block, `refreshBlockers` SHALL journal `run.unblocked`.

#### Scenario: Worker sets `bd` status to `blocked` and stops without calling `lotan blocked`

- **WHEN** an active run's bead transitions to `status == "blocked"` in `bd` with no open `blocks` dependencies and no worker-written `run.blocked`
- **THEN** `refreshBlockers` journals `run.blocked` (`reason: "bd status is blocked"`), `parkRuns` culls the pane freeing its slot (`HoldsSlot() == false`), `bd` retains `status == "blocked"`, and the run is not flagged `stalled`

### Requirement: Epic acceptance gate holds `openspec_change` epic merge until `head_sha` pass or waiver

For any finished epic whose metadata (or notes fallback) names an `openspec_change` and whose effective lifecycle `[acceptance] mode` resolves to `"required"` (the default), the scheduler and `lotan-server` SHALL hold epic integration PR merge and epic closure until epic bead metadata `acceptance_json` records either `status == "passed"` for the exact current `head_sha` of `epic/<id>` or an audited `RoleAdmin` waiver pinned to that exact `head_sha`. Any new commit advancing `epic/<id>` SHALL invalidate a prior `head_sha` pass or waiver. Epics without `openspec_change`, or repositories with `[acceptance] mode = "off"`, SHALL bypass the acceptance gate.

#### Scenario: Finished `openspec_change` epic waits for `head_sha`-pinned acceptance pass

- **WHEN** all implementation children under an `openspec_change` epic close and `origin/epic/<id>` is ahead of `origin/main` at commit `SHA1` with no `acceptance_json` pass or waiver for `SHA1`
- **THEN** the closeout gate holds the epic open and refuses to merge its integration PR until acceptance passes or is waived for `SHA1`

#### Scenario: Advancing `epic/<id>` invalidates a previous acceptance pass

- **WHEN** `acceptance_json` records `status == "passed"` for `SHA1` and a subsequent commit pushes `SHA2` to `epic/<id>`
- **THEN** `SHA1`'s attestation no longer satisfies the gate for `SHA2`, and merge remains blocked until `SHA2` passes acceptance or receives a `RoleAdmin` waiver

#### Scenario: Non-OpenSpec epic or `mode = "off"` bypasses acceptance gate

- **WHEN** a finished epic carries no `openspec_change` (or `[acceptance] mode = "off"` is configured)
- **THEN** closeout proceeds without requiring an acceptance run or waiver

### Requirement: Dispatched isolated acceptance worker with bounded remediation and guardrail escalation

When an `openspec_change` epic needs acceptance for the current `head_sha` of `epic/<id>`, `hubdispatch` (via `DispatchLease` with `workflow = "acceptance"` and `target_branch = "epic/<id>"`) or the standalone scheduler SHALL dispatch an isolated read-only acceptance worker running `lotan-epic-acceptance` (`plan-architect` + `sdet` + hermetic checks) on that exact `head_sha`. The worker SHALL emit a structured JSON report (`lotan.epic.acceptance.report/v1`); the hub or scheduler SHALL validate its schema, `head_sha` pin, round cap (`max_remediation_rounds`, default `2`), and guardrails (`never_unattended`, `needs-human`, `spec-contradiction`). On a remediable failure within the round cap, the hub or scheduler SHALL atomically file deduplicated child remediation beads under the epic so the active drain builds them onto `epic/<id>`; on guardrail violation, round-cap exhaustion, or a malformed/mismatched-SHA report, it SHALL fail closed to `status = "escalated"`, file zero remediation beads, and escalate to a human.

#### Scenario: Remediable acceptance gaps file child remediation beads within round cap

- **WHEN** an acceptance worker reports `verdict = "fail"` at round `1` of `2` with a blocking `missing-requirement` gap carrying no guarded labels
- **THEN** the hub or scheduler persists `status = "remediating"` and `rounds_used = 1` in `metadata.acceptance_json`, atomically creates the deduplicated child remediation bead under the epic, and releases the epic bead back to `open` so the active drain builds the fix onto `epic/<id>`

#### Scenario: Guardrail violation, round-cap exhaustion, or malformed report escalates fail-closed

- **WHEN** an acceptance worker reports a `spec-contradiction` or `needs-human` gap, carries a `never_unattended` label, exceeds `max_remediation_rounds`, or emits a malformed or wrong-`head_sha` report
- **THEN** the hub or scheduler persists `status = "escalated"` in `metadata.acceptance_json`, creates zero remediation beads, holds the epic PR merge, and alerts the operator or connected supervisors
