## ADDED Requirements

### Requirement: `lotan service refresh` and post-update `service.env` refresh

`lotan service refresh [TARGET ... | --all] [--json]` SHALL re-render `0600` `service.env` (and LaunchAgent plist environment on macOS) for installed repository units without altering enablement or disrupting running worker panes. After a successful binary swap, `lotan update` SHALL automatically invoke a non-fatal service refresh over installed units and report any refresh warning without rolling back the swap.

#### Scenario: `lotan service refresh` updates `service.env` with mode `0600`

- **WHEN** an operator runs `lotan service refresh --all --json` after `PATH` changes
- **THEN** each installed repository's `service.env` is rewritten atomically with mode `0600` carrying the refreshed environment and `lotan.service.status/v1` reports the refreshed units

### Requirement: Drain hold, CI deploy job status, and lock inspection CLI verbs

`lotan drain add <id>` SHALL accept `--hold` and `--hold-reason`, and `lotan drain hold <id> [--reason "..."]` / `lotan drain unhold <id>` SHALL toggle `hold_closeout` via the hub API (`lotan drain status` SHALL surface active holds in text and JSON). `lotan supervisor deploy status <job-id>` SHALL query `GET /api/v1/repos/{repoId}/deploy-jobs/{jobId}`, and `lotan supervisor locks [--hub-repo <id>]` SHALL query `GET /api/v1/locks`.

#### Scenario: Operator holds and releases a hub drain from CLI

- **WHEN** an admin runs `lotan drain hold ep-1 --reason "manual-only until cutover"` and then `lotan drain status --json`
- **THEN** the hub persists `hold_closeout = true`, `drain status` renders the hold and reason, and `lotan drain unhold ep-1` clears the hold
