## ADDED Requirements

### Requirement: `lotan release run` shows and steers release runs

`lotan release run` SHALL provide `status`, `attach`, `soak`, `review`, `resume`, `cancel` and `confirm`, with `--json` output `lotan.release.run/v1`. `attach --plan ID --control-file PATH|-` SHALL send a plan's `lotan.release.control/v1` document to the hub and print its run; a supervisor token may attach. `resume`, `cancel` and `confirm` SHALL need an admin token. `status --json` SHALL hold what a new supervisor session needs: step, attempt, open requests, soak signals and lagging hosts.

#### Scenario: A new supervisor session picks up a release

- **WHEN** the supervisor restarts during a soak and runs `lotan release run status --hub-repo tehomio/lotan --json`
- **THEN** the output names the run, attempt, soak end and any review or diagnosis still waiting

#### Scenario: The supervisor attaches a plan's contents

- **WHEN** the supervisor runs `lotan release run attach --plan plan-1 --control-file contents.json --hub-repo tehomio/lotan --json`
- **THEN** the hub receives the document for `plan-1` and the output is the plan's run; when a person already approved the run's contents, the command exits non-zero and says that a person cancels the run before the document is attached again

### Requirement: `lotan release run unfreeze` undoes a finished run's freeze

`lotan release run unfreeze [--reason TEXT]` SHALL need an admin token and SHALL ask the hub to undo the freeze of a cancelled or released run, printing the run like the other verbs.

#### Scenario: An admin unfreezes a cancelled run

- **WHEN** an admin runs `lotan release run unfreeze --run run-2 --reason "cancelled after the incident" --hub-repo tehomio/lotan --json`
- **THEN** the hub receives the unfreeze of `run-2` with the reason and the output is the run

### Requirement: Local self-release refuses hub-controlled repositories

`lotan supervisor self-release run` SHALL exit non-zero without creating a tag when the hub controls the repository's releases.

#### Scenario: No second release path

- **WHEN** release control is enabled for `tehomio/lotan` and an operator runs `lotan supervisor self-release run`
- **THEN** the command creates no tag and names the hub's release run as the way to release
