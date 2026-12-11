# shachar/journal Specification Delta

## ADDED Requirements

### Requirement: Epic closeout state events fold on the scheduler journal

The `_scheduler` journal (actor `scheduler`) SHALL record `epic.closeout_updated` and `epic.closeout_cleared` (registered in `internal/events`, folded into `Board.EpicCloseouts`, unnarrowed across `ForDomain`). `epic.closeout_updated` SHALL record `epic`, `stage` (`pr-open`, `awaiting-release-pr`, `awaiting-release`, `release-failed`), and PR/release metadata, preserving `started_at` on same-stage updates and emitting only on changes. `epic.closeout_cleared` SHALL remove the entry.

#### Scenario: Closeout survives scheduler restart with preserved stage start time

- **WHEN** `_scheduler` records `epic.closeout_updated{epic: E, stage: "awaiting-release", release_run_id: "100"}` at T1 and `epic.closeout_updated{epic: E, stage: "awaiting-release", release_run_id: "101"}` at T2
- **THEN** replaying the journal yields `Board.EpicCloseouts["E"]` with `Stage: "awaiting-release"`, `StartedAt: T1`, `UpdatedAt: T2`, and `ReleaseRunID: "101"`

#### Scenario: Clear removes the closeout entry

- **WHEN** `epic.closeout_cleared{epic: E, reason: "closed"}` follows `epic.closeout_updated{epic: E, ...}`
- **THEN** `Board.EpicCloseouts` no longer contains `"E"`

#### Scenario: Legacy journals without closeout events fold unchanged

- **WHEN** a journal written before this change is replayed
- **THEN** `Board.EpicCloseouts` is empty and every other folded board field is unchanged

### Requirement: Epic closeout alert deduplication event

The scheduler journal (`_scheduler`, actor `scheduler`) SHALL carry `epic.closeout_alerted {epic, updated_at, channel}` written once after typing a home-pane alert for a `release-failed` or human-gated `awaiting-release-pr` closeout episode. The fold SHALL set `EpicCloseout.AlertedAt` only when `updated_at` equals the entry's current `UpdatedAt`, and a new failure or human-gate episode with a new `UpdatedAt` SHALL make the alert pending again.

#### Scenario: Restart does not repeat a closeout alert

- **WHEN** `_scheduler` holds `epic.closeout_updated{epic: E, stage: "release-failed"}` at T1 followed by `epic.closeout_alerted{epic: E, updated_at: T1, channel: "home_pane"}`
- **THEN** `Board.EpicCloseouts["E"].CloseoutAlertPending()` is false

#### Scenario: A fresh failure episode alerts again

- **WHEN** a subsequent `epic.closeout_updated{epic: E, stage: "release-failed", release_run_id: "202"}` lands at T2
- **THEN** `Board.EpicCloseouts["E"].CloseoutAlertPending()` becomes true
