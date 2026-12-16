## ADDED Requirements

### Requirement: User-wide usage, lease, and pricing paths under `~/.lotan/`
User-wide subscription usage files (`usage.json`, `usage.lock`, `usage-writer`) and user/per-repo API pricing overrides (`prices.toml`, `repos/<key>/prices.toml`) SHALL resolve under the active private home root (`~/.lotan/`, falling back to `~/.shachar/` during Expand only; `~/.lotan/` exclusively in Contract). The usage file environment override SHALL be `LOTAN_USAGE_FILE` (falling back to `TEVEL_SCHEDULER_USAGE_FILE` during Expand only).

#### Scenario: Usage lease and snapshot follow the active private home root
- **WHEN** `~/.lotan` exists on a host running subscription mode
- **THEN** the conductor attempts `flock` on `~/.lotan/usage.lock` and writes `~/.lotan/usage.json` and `~/.lotan/usage-writer` without touching `~/.shachar`
