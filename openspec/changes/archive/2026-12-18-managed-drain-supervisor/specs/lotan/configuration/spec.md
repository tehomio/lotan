# lotan/configuration Specification Delta

## ADDED Requirements

### Requirement: Local-only `[supervisor]` launch configuration
`config.Supervisor` SHALL support local-only launch keys `command`, `cwd`, `multiplexer`, `session`, `pane_name`, and `id`. All `[supervisor]` keys SHALL remain excluded from `committableKeys` and refused before decode in `.agents/lotan.toml`. `supervisor.multiplexer = "headless"` SHALL be refused during validation. `config.LoadSupervisor(home)` SHALL load `[supervisor]` from `~/.lotan/config.toml` outside any repository, and `lotan config` JSON SHALL expose these fields under `supervisor`.

#### Scenario: Committed `.agents/lotan.toml` cannot set `[supervisor] command`
- **WHEN** `.agents/lotan.toml` sets `[supervisor]\ncommand = ["pi", "/skill:lotan-supervisor"]`
- **THEN** config load fails before decode naming `supervisor.command` and the local config layer

#### Scenario: `supervisor.multiplexer = "headless"` is refused
- **WHEN** `~/.lotan/config.toml` sets `[supervisor]\nmultiplexer = "headless"`
- **THEN** config load fails validation naming `supervisor.multiplexer`

#### Scenario: Layered `[supervisor]` scalar keys preserve sibling `alerts` and `renovate` tables
- **WHEN** `~/.lotan/config.toml` sets `[supervisor] command = ["pi"]` and `[supervisor.alerts] enabled = true`, and `~/.lotan/repos/<key>/config.toml` sets `[supervisor] pane_name = "ops-sup"`
- **THEN** resolved config keeps `command = ["pi"]`, `alerts.enabled = true`, and `pane_name = "ops-sup"`
