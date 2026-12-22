## ADDED Requirements

### Requirement: `lotan release run` shows and steers release runs

`lotan release run` SHALL provide `status`, `soak`, `review`, `resume`, `cancel` and `confirm`, with `--json` output `lotan.release.run/v1`. `resume`, `cancel` and `confirm` SHALL need an admin token. `status --json` SHALL contain everything a new supervisor session needs to continue: step, attempt, open requests, soak signals and lagging hosts.

#### Scenario: A new supervisor session picks up a release

- **WHEN** the supervisor restarts during a soak and runs `lotan release run status --hub-repo tehomio/lotan --json`
- **THEN** the output names the run, attempt, soak end and any review or diagnosis still waiting

### Requirement: Local self-release refuses hub-controlled repositories

`lotan supervisor self-release run` SHALL exit non-zero without creating a tag when the hub controls the repository's releases.

#### Scenario: No second release path

- **WHEN** release control is enabled for `tehomio/lotan` and an operator runs `lotan supervisor self-release run`
- **THEN** the command creates no tag and names the hub's release run as the way to release
