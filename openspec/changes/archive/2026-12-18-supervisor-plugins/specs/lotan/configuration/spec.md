# lotan/configuration Specification Delta

## ADDED Requirements

### Requirement: Unified local-only built-in supervisor plugin tables
`config.Load` SHALL accept strictly local-only `[supervisor.<name>]` tables for all seven built-in supervisor plugins (`alerts`, `renovate`, `closeout`, `deploy`, `self_release`, `vault`, `host_hygiene`), all excluded from `committableKeys` (refused before decode in committed `.agents/lotan.toml`) and defaulting to `enabled = false`. `config.BuiltinSupervisorPlugins()` SHALL expose the descriptor table for all seven built-ins, and `lotan config` JSON SHALL render them under `supervisor`.

#### Scenario: All seven built-in plugins default to disabled with documented defaults
- **WHEN** no local layer defines `[supervisor]`
- **THEN** `config.Load` resolves `enabled = false` for `alerts`, `renovate`, `closeout`, `deploy`, `self_release`, `vault`, and `host_hygiene`, with `closeout` (`max_rebase_rounds = 3`, `max_fix_rounds = 3`, `auto_close_research_epics = true`, `release_please_wait_minutes = 5`), `deploy` (`require_approval = true`, `persona = "release-mechanic"`), `self_release` (`source_repo = ""`, `tag_prefix = "v"`, `require_approval = false`), `vault` (`renew_interval_minutes = 10`, `escalate_interactive_auth = true`), `host_hygiene` (`tmp_dir = "/tmp"`, `prune_percent = 70`, `alert_percent = 80`, `min_age_minutes = 120`), and `plugins = {}`

#### Scenario: Committed repo config cannot enable or configure any built-in supervisor plugin
- **WHEN** `.agents/lotan.toml` sets any key under `[supervisor.closeout]`, `[supervisor.deploy]`, `[supervisor.self_release]`, `[supervisor.vault]`, or `[supervisor.host_hygiene]` (table, dotted key, or inline table)
- **THEN** `config.Load` refuses the committed layer before decode naming the offending key and local layer without echoing values

#### Scenario: Invalid built-in plugin values are refused naming the dotted key
- **WHEN** a local layer sets `supervisor.closeout.max_rebase_rounds = 0`, `supervisor.deploy.persona = "bad persona"`, `supervisor.self_release.tag_prefix = "bad..tag"`, `supervisor.vault.renew_interval_minutes = 0`, or `supervisor.host_hygiene.alert_percent = 60` with `prune_percent = 70`
- **THEN** `config.Load` fails naming the offending dotted key without echoing untrusted values

### Requirement: Local-only custom supervisor plugins (`[supervisor.plugins.<name>]`)
`config.Load` SHALL accept local-only `[supervisor.plugins.<name>]` entries (refused before decode in `.agents/lotan.toml`) with `enabled` (default `false`), `skill` (`.md` path, required when enabled), optional `when`/`notes` (no control chars, ≤1024B), and freeform `config`. Names SHALL match `^[a-z0-9][a-z0-9._-]{0,63}$` without colliding with built-in plugins or `supervisor` verbs; local layers SHALL merge by name and merge `config` keys.

#### Scenario: Global custom plugin enabled and overridden per repo
- **WHEN** `~/.lotan/config.toml` defines `[supervisor.plugins.backups]` with `enabled = false`, `skill = "~/skills/backups.md"`, and `config = { bucket = "prod", region = "us-east-1" }`, and `~/.lotan/repos/<key>/config.toml` sets `[supervisor.plugins.backups]` with `enabled = true` and `config = { bucket = "staging" }`
- **THEN** `config.Load` resolves `backups.enabled = true`, preserves `skill = "~/skills/backups.md"` and `config.region = "us-east-1"`, and overrides `config.bucket = "staging"`

#### Scenario: Committed repo config cannot define custom supervisor plugins
- **WHEN** `.agents/lotan.toml` defines `[supervisor.plugins.custom]` or `[supervisor.plugins.custom.config]`
- **THEN** `config.Load` refuses the committed layer before decode naming the offending key and local layer

#### Scenario: Custom plugin name collision or enabled plugin without valid markdown skill is refused
- **WHEN** a local layer defines `[supervisor.plugins.alerts]`, `[supervisor.plugins.self-release]`, or an enabled `[supervisor.plugins.foo]` with an empty or non-`.md` `skill`
- **THEN** `config.Load` fails naming the offending dotted key

### Requirement: Unified standalone user-global supervisor loader
`config.LoadSupervisor(home)` SHALL load and validate the full `[supervisor]` table (all seven built-in plugins and `plugins`) from `~/.lotan/config.toml` outside any repository, enforcing the private user-global file check (`0600`, regular, owner-owned, single-link, non-symlink), returning `DefaultSupervisor()` when absent, and rejecting unknown keys under `supervisor.*`.

#### Scenario: Standalone loader enforces private file checks and validates the full `[supervisor]` table
- **WHEN** `config.LoadSupervisor(home)` reads `~/.lotan/config.toml`
- **THEN** it returns `DefaultSupervisor()` when absent, loads and validates all built-in and custom supervisor plugins when private, refuses symlinked or group/world-readable files without decoding their bytes, and rejects unknown keys under `supervisor.*`
