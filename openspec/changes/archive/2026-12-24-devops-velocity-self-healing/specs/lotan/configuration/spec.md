## ADDED Requirements

### Requirement: Committable numeric-only lifecycle devops SLOs and local-only supervisor devops policy

`lifecycle.toml` SHALL support a committable `[devops]` table layered across `Core`, `Global`, `Repo`, and `HomeLocal` holding strictly numeric SLO targets and `<= 32` workflow/suite entries, with zero commands, URLs, paths, or secrets. Operational polling, retention, bead caps, cooldowns, CPD sensitivity, and ingest credentials SHALL live only in local-only `[supervisor.devops]` (refused in `.agents/lotan.toml`) and trusted `--supervisor-config`.

#### Scenario: Committed `[devops]` table enforces bounds and rejects operational or secret keys

- **WHEN** `.agents/lifecycle.toml` sets `[devops]` with `ci_wall_p90_seconds < ci_wall_p50_seconds`, more than 32 suites, or an unknown key
- **THEN** lifecycle validation fails closed naming the offending key
- **AND** valid numeric `[devops]` settings resolve via `ResolveDevOpsLayered` and bare-mirror `ParseDevOpsFromTOML` without executing any command

#### Scenario: `[supervisor.devops]` is refused in the committed configuration layer

- **WHEN** `.agents/lotan.toml` declares a `[supervisor.devops]` table
- **THEN** configuration loading refuses the committed file before decode

#### Scenario: `--supervisor-config` fails closed when `[flows.devops]` lacks a required server forge

- **WHEN** `lotan-server serve` starts with `[flows.devops] enabled = true` (default `github_poll = true`) and no `[forge]` or `--forge-*` configuration, or with both `secret_file` and `secret_env` on `[devops.ingest."owner/repo"]`
- **THEN** `lotan-server` refuses to start and exits with code `2`
