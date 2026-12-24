## ADDED Requirements

### Requirement: The supervisor runtime uses its own hub token

`lotan supervisor run`, and `lotan supervisor` verbs inside its harness, SHALL use the configured supervisor token before any admin token, however it was configured. Without one they SHALL use the admin token, warn once per process and report `hub_credential: "admin-fallback"` in `lotan supervisor status --json`. A configured but unreadable supervisor token file SHALL be an error with no fallback.

#### Scenario: Fallback to an admin token warns

- **WHEN** no supervisor token is configured and `lotan supervisor run` connects with the admin token
- **THEN** it keeps working, prints the warning and reports `admin-fallback`

#### Scenario: An unreadable supervisor token stops the command

- **WHEN** `[server] supervisor_token_file` names a file with mode `0644`
- **THEN** the command fails naming the file and sends no request

#### Scenario: A token path from the environment reaches the harness

- **WHEN** the supervisor token file is set only through `$LOTAN_HUB_SUPERVISOR_TOKEN_FILE` and the harness runs a `lotan supervisor` verb
- **THEN** that verb uses the supervisor token, not the admin token

### Requirement: `lotan release owner` shows and changes release ownership

`lotan release owner` SHALL show the repository's release owner, and its `take` and `return` forms SHALL change it with an admin token, with `--json` output `lotan.release.owner/v1`. The existing `lotan release --run` form SHALL keep its behavior.

#### Scenario: Taking over a release

- **WHEN** a person runs `lotan release owner take --hub-repo tehomio/lotan --epic lotan-lgw5 --pr 510 --json`
- **THEN** the output names them as owner with that epic and pull request and a new `generation`
