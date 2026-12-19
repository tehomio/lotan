# lotan/configuration Specification Delta

## ADDED Requirements

### Requirement: `[refresh] main_sync_timeout_seconds` configures the LLM `main-sync` pane timeout

The `[refresh]` section SHALL accept `main_sync_timeout_seconds` (floating-point seconds, default `600.0` = 10 minutes), validated under the comparable-seconds rule (finite; `0` or negative disables spawning the LLM `main-sync` pane while keeping deterministic primary refresh active). `refresh.main_sync_timeout_seconds` SHALL be allowlisted as a committable key in `.agents/lotan.toml`.

#### Scenario: Default `[refresh] main_sync_timeout_seconds`
- **WHEN** configuration loads without specifying `refresh.main_sync_timeout_seconds`
- **THEN** `cfg.Refresh.MainSyncTimeoutSeconds` is `600`

#### Scenario: Zero disables LLM `main-sync` pane spawning
- **WHEN** configuration sets `refresh.main_sync_timeout_seconds = 0`
- **THEN** configuration loads without error and deterministic primary refresh stays active while LLM `main-sync` pane spawning is disabled

#### Scenario: Non-finite `main_sync_timeout_seconds` is rejected
- **WHEN** configuration sets a non-numeric or non-finite value for `refresh.main_sync_timeout_seconds`
- **THEN** configuration load fails naming `refresh.main_sync_timeout_seconds`

## MODIFIED Requirements

### Requirement: `[refresh] paths` scopes targeted worker skill sync

`[refresh] paths` (default `[".lotan", ".beads/formulas", "AGENTS.md"]`, automatically expanding `.agents/overlay` and `.agents/lifecycle.toml` when `.lotan` is included) SHALL define the exact pathspecs eligible for worker worktree targeted sync commits in Phase 13, rather than triggering a full branch rebase.

#### Scenario: Unwatched path changes on base ref do not create a worker sync commit
- **WHEN** commits land on `<baseRef>` touching only paths outside `[refresh] paths` (and its `.agents/overlay` / `.agents/lifecycle.toml` extension points)
- **THEN** Phase 13 leaves worker branches untouched and creates no sync commit
