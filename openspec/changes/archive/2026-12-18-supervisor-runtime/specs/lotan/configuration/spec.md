# lotan/configuration Specification Delta

## ADDED Requirements

### Requirement: `[supervisor.runtime]` is strictly local-only configuration
The `[supervisor.runtime]` table (`harness`, `command`, `model`, `trim_high_tokens`, `trim_target_tokens`, `idle_recycle_minutes`, `status_interval_sec`, `tmp_cleanup_enabled`, `vault_renew_enabled`, `vault_address`) SHALL be loadable only from user-global (`~/.lotan/config.toml`) and per-repository local config layers, and SHALL be refused before decode in committed `.agents/lotan.toml`. `trim_target_tokens` SHALL be strictly less than `trim_high_tokens`. `[supervisor.runtime]` SHALL hold no secret values.

#### Scenario: Committed `[supervisor.runtime]` is refused
- **WHEN** `.agents/lotan.toml` declares `[supervisor.runtime]`
- **THEN** config loading fails naming `supervisor.runtime` and the local layer

#### Scenario: Invalid trim bounds are refused
- **WHEN** `~/.lotan/config.toml` sets `trim_target_tokens >= trim_high_tokens`
- **THEN** `LoadSupervisorRuntime` fails naming `trim_target_tokens`

### Requirement: `[compact]` remains scoped to legacy single-repo scheduler panes
`[compact]` configuration SHALL apply only to legacy single-repo scheduler panes and SHALL NOT reset or modify a managed `lotan supervisor run` session.

#### Scenario: Managed supervisor runtime ignores `[compact]`
- **WHEN** `[compact] enabled = true` is configured in a repository while `lotan supervisor run` is active
- **THEN** the managed supervisor runner uses its own hybrid trim and deferred recycle policy and never invokes `[compact]` pane resets
