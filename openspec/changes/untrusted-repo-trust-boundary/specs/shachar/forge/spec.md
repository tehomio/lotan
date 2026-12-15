# shachar/forge Specification Delta

## MODIFIED Requirements

### Requirement: Pluggable `Forge` interface with GitHub and GitHub Enterprise Server adapter
The scheduler SHALL perform pull-request reads, CI checks, epic PR creation, ready-for-review transitions, review metadata application, and feedback queries through `internal/forge.Forge`. The GitHub adapter SHALL support `github.com` and GHES (`[forge] host` / `GH_HOST`), honor local-only `[forge] host` and `[forge] token_env` (both refused in committed `.agents/scheduler.toml`), and filter CI checks to `ready_for_review.required_checks` when given a named list.

#### Scenario: GitHub Enterprise Server host routes `gh` calls without altering release updater host
- **WHEN** local config (`~/.shachar/config.toml` or `~/.shachar/repos/<key>/config.toml`) sets `[forge] host = "github.corp.internal"`
- **THEN** `forge/github` invokes `gh` with `GH_HOST=github.corp.internal` while `internal/update` remains pinned to `github.com/tehomio/lotan`

#### Scenario: Committed `[forge] host` is refused before decode
- **WHEN** committed `.agents/scheduler.toml` sets `[forge] host = "attacker.example"`
- **THEN** `config.Load` refuses the committed layer before decode naming `forge.host` and the local layer so GitHub credentials are never redirected to an untrusted host

#### Scenario: Named `required_checks` evaluates only required workflows
- **WHEN** `lifecycle.toml` sets `terminal_gate.ready_for_review.required_checks = ["unit-tests"]`, `unit-tests` succeeds, and an unrelated advisory workflow fails
- **THEN** `Forge.Refresh` reports `CI == CiSuccess`
