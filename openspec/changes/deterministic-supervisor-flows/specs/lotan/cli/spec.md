# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: `lotan supervisor unblock` read-only inspection and `lotan supervisor self-release run` explicit trigger
The CLI SHALL provide a read-only `lotan supervisor unblock [--json]` subcommand (`schema: "lotan.supervisor.unblock/v1"`) following the unified supervisor plugin scope rules, and SHALL provide an explicit `lotan supervisor self-release run [--json]` subcommand that executes the deterministic Go self-release runner (`RELEASE_HOLD` check, tag+push, `release.yml` wait, checksum-verified install, `lotan init --user --yes`, `lotan verify`, conductor re-exec check, and clearing waiting runs).

#### Scenario: `lotan supervisor unblock --json` reports effective local config read-only
- **WHEN** an operator runs `lotan supervisor unblock --json`
- **THEN** the command writes no files, exits `0`, and prints valid JSON with `schema: "lotan.supervisor.unblock/v1"` and `enabled: false` by default

#### Scenario: `lotan supervisor self-release run` fails closed on `RELEASE_HOLD`
- **WHEN** an operator invokes `lotan supervisor self-release run` while `RELEASE_HOLD` exists at the target commit on `origin/main`
- **THEN** the command creates no git tag, makes no install changes, and exits non-zero reporting `release-hold-active`
