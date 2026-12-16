# lotan/configuration Specification Delta

## ADDED Requirements

### Requirement: Local-only `[supervisor.renovate]` schema, defaults, and trust boundary
`config.Load` SHALL accept a strictly local-only `[supervisor.renovate]` table (excluded from `committableKeys`, refused before decode in committed `.agents/lotan.toml` or `.agents/scheduler.toml`) with `enabled` (default `false`), `poll_interval_minutes` (`1..1440`, default `15`), `auto_merge_majors` (default `false`), `merge_method` (`"squash"` default | `"merge"` | `"rebase"`), `max_fix_attempts` (`0..10`, default `2`), `authors` (non-empty list, default `["renovate[bot]"]`), and `labels` (default `[]`). `lotan config` JSON SHALL render `supervisor.renovate` with non-nil empty slices (`[]`, never `null`).

#### Scenario: Built-in defaults keep Renovate watching disabled
- **WHEN** no local layer defines `[supervisor.renovate]`
- **THEN** `config.Load` resolves `supervisor.renovate.enabled = false`, `poll_interval_minutes = 15`, `auto_merge_majors = false`, `merge_method = "squash"`, `max_fix_attempts = 2`, `authors = ["renovate[bot]"]`, and `labels = []`

#### Scenario: Committed repo config cannot enable or configure `[supervisor.renovate]`
- **WHEN** `.agents/lotan.toml` sets any key under `[supervisor.renovate]` (table, dotted key, or inline table)
- **THEN** `config.Load` refuses the committed layer before decode naming the offending key and local layer without echoing values

#### Scenario: Per-repo local layer overrides global defaults cleanly
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.renovate]` with `enabled = true`, `poll_interval_minutes = 15`, `merge_method = "squash"`, and `~/.lotan/repos/<key>/config.toml` sets `[supervisor.renovate]` with only `enabled = false` or `auto_merge_majors = true`
- **THEN** `config.Load` preserves untouched fields from `~/.lotan/config.toml` while applying the per-repo override

#### Scenario: Invalid `[supervisor.renovate]` values or unknown keys are refused
- **WHEN** a local layer sets `poll_interval_minutes = 0`, `merge_method = "fast-forward"`, `max_fix_attempts = -1`, `authors = []`, or an unknown key under `[supervisor.renovate]`
- **THEN** `config.Load` fails naming the offending dotted key

### Requirement: Standalone user-global Renovate loader
`config.LoadSupervisorRenovate(home)` SHALL load and validate `[supervisor.renovate]` from `~/.lotan/config.toml` outside any repository, returning defaults when absent, tolerating sibling `[supervisor.alerts]` keys if present, and enforcing the private user-global file check (`0600`, regular, owner-owned, non-symlink).

#### Scenario: Standalone loader enforces private file checks and defaults
- **WHEN** `config.LoadSupervisorRenovate(home)` reads `~/.lotan/config.toml`
- **THEN** it returns defaults when absent, loads and validates `[supervisor.renovate]` when private (`0600`, regular, owner-owned, non-symlink), and refuses symlinked or group/world-readable files without decoding their bytes
