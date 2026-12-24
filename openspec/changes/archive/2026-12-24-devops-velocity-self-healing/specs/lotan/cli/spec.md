## ADDED Requirements

### Requirement: DevOps velocity record, check, status, and report subcommands

`lotan` SHALL expose `devops record|check|status|report`, read-only `supervisor devops [--json]` (`lotan.supervisor.devops/v1`), and the 9th built-in `devops` entry in `supervisor plugins --json`. `devops record` SHALL parse JUnit XML, `go test -json`, or `lotan.devops.report/v1` JSON with optional `--store` and `--push` (exit `0`/`1`/`2`). `devops check` SHALL evaluate resolved `[devops]` SLOs and regressions (exit `0` pass/disabled, `1` breach, `2` error).

#### Scenario: `lotan devops record` and `check` gate a suite from `go test -json`

- **WHEN** `lotan devops record --format go-test-json --suite tier1-integration` parses a test run exceeding `[devops.suites.tier1-integration] max_duration_seconds` and feeds it to `lotan devops check`
- **THEN** `lotan devops record` writes valid `lotan.devops.report/v1` JSON and exits `0`
- **AND** `lotan devops check` reports the suite SLO breach and exits `1`

#### Scenario: `lotan supervisor plugins --json` and `lotan status` surface DevOps plugin and lifecycle SLOs

- **WHEN** `[supervisor.devops]` is configured locally and `.agents/lifecycle.toml` defines `[devops]`
- **THEN** `lotan supervisor plugins --json` includes the `devops` built-in plugin, `lotan supervisor devops --json` emits `lotan.supervisor.devops/v1`, and `lotan status` renders the resolved lifecycle `[devops]` policy
