# lotan/configuration Specification Delta

## ADDED Requirements

### Requirement: Local-only `[supervisor.runtime]` triage SLA and ACP MCP configuration

`~/.lotan/config.toml` SHALL support local-only `[supervisor.runtime]` triage keys (`triage_timeout_seconds`, `question_triage_timeout_seconds`, `triage_max_queue_wait_seconds`, `triage_extend_seconds`) and `[[supervisor.runtime.mcp_servers]]` (`name`, `type`, `command`, `args`, `url`, `env`, `env_from`, `headers_from`). Committed `.agents/lotan.toml` SHALL refuse these keys with exit `2`; resolved `env_from`/`headers_from` secrets SHALL redact from stderr.

#### Scenario: Committed `.agents/lotan.toml` cannot configure supervisor triage timeouts or MCP servers

- **WHEN** a repository's committed `.agents/lotan.toml` sets `[supervisor.runtime] triage_timeout_seconds` or `[[supervisor.runtime.mcp_servers]]`
- **THEN** configuration loading fails closed with exit `2` naming the refused key without echoing values

#### Scenario: Local `[[supervisor.runtime.mcp_servers]]` wires into ACP `session/new` and redacts env secrets

- **WHEN** `~/.lotan/config.toml` configures a `stdio` MCP server with `env_from = { GRAFANA_TOKEN = "HOST_GRAFANA_TOKEN" }`
- **THEN** `AgyACPDriver` includes the resolved server entry in `session/new` `mcpServers` and redacts the `HOST_GRAFANA_TOKEN` value from captured stderr

### Requirement: Trusted server `--supervisor-config` `[supervisor.budgets]` caps

`lotan-server --supervisor-config` SHALL support an optional `[supervisor.budgets]` table configuring `max_fix_beads_per_24h` (default `3`, `0..50`), `max_clear_exhausted_per_24h` (default `1`, `0..20`), `max_kill_pane_per_24h` (default `1`, `0..20`), and `max_lease_abort_per_24h` (default `1`, `0..20`), refusing unknown or out-of-bounds keys at startup with exit `2`.

#### Scenario: Out-of-bounds `[supervisor.budgets]` fails `lotan-server` startup

- **WHEN** `lotan-server serve` is started with `--supervisor-config` setting `max_fix_beads_per_24h = -1`
- **THEN** `lotan-server` refuses to start and exits with code `2`
