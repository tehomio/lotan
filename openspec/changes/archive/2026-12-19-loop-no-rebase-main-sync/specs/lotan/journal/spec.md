# lotan/journal Specification Delta

## ADDED Requirements

### Requirement: Targeted worker sync journals `run.synced`

When Phase 13 creates a targeted skill-sync commit on a worker branch, the scheduler SHALL record `run.synced` on that run's journal with actor `scheduler` and data `{base, base_sha, head, updated}` (plus `skipped` when any watched paths were skipped). Historical `run.rebased` and `run.rebase_conflicted` events SHALL remain valid for replay.

#### Scenario: Worker targeted sync emits `run.synced`
- **WHEN** Phase 13 commits updated watched files `.lotan/skills/a.md` on run `r1` while skipping `.lotan/skills/b.md`
- **THEN** `r1`'s journal records `run.synced` carrying `base`, `base_sha`, `head`, `updated: [".lotan/skills/a.md"]`, and `skipped: [".lotan/skills/b.md"]`

### Requirement: Primary checkout LLM `main-sync` lifecycle journals on `_scheduler`

The scheduler SHALL record `main_sync.started` (`{pane_id, head_sha, base_sha, base_ref, reason}`), `main_sync.completed` (`{pane_id, head_sha, base_sha, new_head_sha}`), and `main_sync.failed` (`{pane_id, head_sha, base_sha, reason, outcome}`) on `_scheduler` with actor `scheduler`. Replaying `_scheduler` SHALL fold `Board.MainSync` (carried unnarrowed through `ForDomain`) tracking the active pane and the last failed/timed-out `(head_sha, base_sha)` backoff pair.

#### Scenario: Failed `main-sync` records backoff SHA pair across restarts
- **WHEN** `_scheduler` records `main_sync.started` followed by `main_sync.failed` with `head_sha: H`, `base_sha: B`, `outcome: "timeout"`
- **THEN** replaying the board folds `Board.MainSync.Active == false`, `BackedOffHead == H`, `BackedOffBase == B`, and `LastOutcome == "timeout"`

#### Scenario: Completed `main-sync` clears active state and backoff
- **WHEN** `_scheduler` records `main_sync.started` followed by `main_sync.completed`
- **THEN** replaying the board folds `Board.MainSync.Active == false`, empty `BackedOffHead` and `BackedOffBase`, and `LastOutcome == "completed"`
