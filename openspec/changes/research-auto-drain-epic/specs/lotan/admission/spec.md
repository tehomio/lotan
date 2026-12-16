# lotan/admission Specification Delta

## MODIFIED Requirements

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

## ADDED Requirements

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
