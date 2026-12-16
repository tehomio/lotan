# lotan/configuration Specification Delta

## ADDED Requirements

### Requirement: `[supervisor.unblock]` is strictly local-only opt-in configuration
The `[supervisor.unblock]` table (`enabled`, `poll_interval_seconds`, `max_auto_clears_per_run`, `stall_minutes`, `max_branch_resets`, `auto_admit_blockers`, `transient_patterns`) SHALL default to `enabled = false`, SHALL be loadable only from user-global (`~/.lotan/config.toml`) and per-repository local config layers, and SHALL be refused before decode in committed `.agents/lotan.toml` with exit `2`.

#### Scenario: Committed `[supervisor.unblock]` is refused
- **WHEN** `.agents/lotan.toml` declares `[supervisor.unblock]`
- **THEN** config loading fails before decode naming `supervisor.unblock` and the local layer without echoing values

#### Scenario: Invalid unblock bounds are refused
- **WHEN** `~/.lotan/config.toml` sets `max_auto_clears_per_run = 0` or `stall_minutes = 1`
- **THEN** `LoadSupervisor` fails naming the offending dotted key

### Requirement: Generic HTTP/JSON alerts feed contract for `transport = "http"` and `"command"`
Alert sources configured with `transport = "http"` or `transport = "command"` under `[supervisor.alerts.sources.<name>]` SHALL speak the `lotan.supervisor.alerts.feed/v1` JSON schema (cursor/since watermark, channels, messages) and SHALL read any bearer credential exclusively from the environment variable named by `credential_env` without logging or persisting secret values.

#### Scenario: HTTP alerts feed authenticates from `credential_env` without leaking tokens
- **WHEN** an alert source sets `transport = "http"`, `endpoint = "https://alerts.internal/feed"`, and `credential_env = "ALERTS_TOKEN"`
- **THEN** the deterministic poller sends `Authorization: Bearer <value>` from `ALERTS_TOKEN` and never writes the token to logs, `alerts-state.json`, or `runtime-state.json`
