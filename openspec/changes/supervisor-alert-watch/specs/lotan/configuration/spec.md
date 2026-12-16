# lotan/configuration Specification Delta

## MODIFIED Requirements

### Requirement: Local-only security trust boundary
A committed `.agents/scheduler.toml` (or `.agents/lotan.toml`) SHALL NOT define `[server]`, `[update]`, `[supervisor]`, `[worker] harness`/`command`/`research_command`, `[worker.env_policy]`, `[worker.sandbox]`, `[usage.api_budget]`, `[notifications]`, `[tracker.external]`, or `[forge] token_env`. Any violation SHALL fail load before decode naming the offending key.

#### Scenario: Committed repo config cannot weaken workstation security or spend controls
- **WHEN** `.agents/lotan.toml` sets `[worker.env_policy] mode = "inherit"`, `[worker.sandbox] backend = "none"`, `[update] auto_update = true`, `[server] enabled = true`, `[supervisor.alerts] enabled = true`, `[forge] token_env = "TOKEN"`, or `[usage.api_budget] max_usd_per_day = 1000`
- **THEN** `config.Load` refuses the committed layer before decode naming the offending key

#### Scenario: Committed repo config cannot declare alert sources
- **WHEN** `.agents/lotan.toml` defines `[supervisor.alerts.sources.ops]` (as a table, dotted key, or inline table)
- **THEN** `config.Load` refuses the committed layer before decode naming the key and the local layer without echoing values

## ADDED Requirements

### Requirement: Local-only `[supervisor.alerts]` schema and defaults
`config.Load` SHALL accept a local-only `[supervisor.alerts]` table with `enabled` (default `false`), `poll_interval_seconds` (`60..86400`, default `600`), `lookback_hours` (`1..168`, default `24`), `drain_mode` (`"auto"` default | `"ask"` | `"bead-only"`), optional `max_drain_priority` (`0..4`), and keyed `[supervisor.alerts.sources.<name>]` entries (default empty map). `lotan config` JSON SHALL render `supervisor` with non-nil empty slices and maps (`[]`/`{}`).

#### Scenario: Built-in defaults keep alert watching disabled
- **WHEN** no local layer defines `[supervisor.alerts]`
- **THEN** `config.Load` resolves `supervisor.alerts.enabled = false`, `poll_interval_seconds = 600`, `lookback_hours = 24`, `drain_mode = "auto"`, `max_drain_priority = null`, and empty `sources` (`{}` in `lotan config` JSON)

### Requirement: Pluggable alert source validation
Each `[supervisor.alerts.sources.<name>]` SHALL validate `<name>`, `provider` (`discord`|`datadog`|`slack`|`custom`), `transport` (`mcp`|`command`|`http`), transport fields (`server`, `command`, or safe `endpoint`), `credential_env`, `channel_patterns`, `exclude_channels`, `target_repo`, `channel_repos`, and optional drain/epic overrides. Unknown keys or invalid values SHALL fail load naming the key without echoing endpoints.

#### Scenario: Unknown key inside a named alert source is refused
- **WHEN** a local layer sets an unknown key `servr = "x"` under `[supervisor.alerts.sources.homelab]`
- **THEN** `config.Load` fails naming `supervisor.alerts.sources.homelab.servr`

#### Scenario: Invalid transport or unsafe HTTP endpoint is refused without echoing value
- **WHEN** a local layer sets `transport = "mcp"` without `server`, or `transport = "http"` with `endpoint = "http://user:secret@alerts.example/hook"`, or `provider = "discord"` without `channel_patterns`
- **THEN** `config.Load` fails naming the offending key and never prints `secret`

### Requirement: Layered per-source merging across local config files
Across local layers (`~/.lotan/config.toml` → `~/.lotan/repos/<key>/config.toml` → `$LOTAN_CONFIG` → `--config`), `[supervisor.alerts.sources]` SHALL merge by source name and field-by-field within each named source (merging `channel_repos` key-by-key) so a per-repo file can override `target_repo` or disable a global source without repeating lower-layer fields.

#### Scenario: Per-repo local layer merges over a user-global source
- **WHEN** `~/.lotan/config.toml` enables `[supervisor.alerts]` and defines `[supervisor.alerts.sources.homelab]` with `provider = "discord"`, `transport = "mcp"`, `server = "my-mcp"`, `channel_patterns = ["alerts", "alerts-*"]`, and `~/.lotan/repos/<key>/config.toml` sets `[supervisor.alerts.sources.homelab]` with only `target_repo = "/repos/infra"` or `enabled = false`
- **THEN** `config.Load` preserves `provider`, `transport`, `server`, and `channel_patterns` from the user-global layer while applying the per-repo override

### Requirement: Standalone user-global alert loader
`config.LoadSupervisorAlerts(home)` SHALL load and validate `[supervisor.alerts]` from `~/.lotan/config.toml` outside any repository, returning defaults when absent and enforcing the private user-global file check (`0600`, regular, owner-owned, non-symlink).

#### Scenario: Standalone user-global alert loader enforces private file checks
- **WHEN** `config.LoadSupervisorAlerts(home)` reads `~/.lotan/config.toml`
- **THEN** it returns defaults when the file is absent, loads and validates `[supervisor.alerts]` when private (`0600`, regular, owner-owned, non-symlink), and refuses symlinked or group/world-readable files without decoding their bytes
