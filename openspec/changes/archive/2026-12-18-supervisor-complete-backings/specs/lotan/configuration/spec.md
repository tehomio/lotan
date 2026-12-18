# lotan/configuration Specification Delta

## ADDED Requirements

### Requirement: `[supervisor.vault]` and `[supervisor.host_hygiene]` are the single sources of truth
`[supervisor.vault]` SHALL accept optional `address` (safe endpoint URL: `https://` or loopback `http://`, host required, no userinfo or control chars) and optional `token_file` (non-empty path without control chars or `~user`). `[supervisor.host_hygiene]` SHALL be the sole authoritative table driving `/tmp` cleanup (`enabled`, `tmp_dir`, `prune_percent`, `alert_percent`, `min_age_minutes`).

#### Scenario: Invalid `[supervisor.vault] address` or `token_file` is refused without echoing values
- **WHEN** a local layer sets `[supervisor.vault] address = "http://vault.corp.example:8200"` or `token_file = "~other/.vault-token"`
- **THEN** config loading fails naming `supervisor.vault.address` or `supervisor.vault.token_file` and never echoes the rejected value

### Requirement: Deprecated `[supervisor.runtime]` Vault and `/tmp` keys warn and fall back
The `[supervisor.runtime]` keys `vault_renew_enabled`, `vault_address`, and `tmp_cleanup_enabled` SHALL be deprecated and remain local-only (refused before decode in committed `.agents/lotan.toml`), with `tmp_cleanup_enabled` defaulting to `false`. Defining any of them SHALL emit one deprecation warning naming the file, key, and replacement without echoing values, and fall back only when the authoritative plugin table does not set the key.

#### Scenario: Deprecated `[supervisor.runtime]` keys warn and fall back when plugin tables are unset
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.runtime] vault_renew_enabled = true`, `vault_address = "https://vault.internal:8200"`, and `tmp_cleanup_enabled = true` without setting `[supervisor.vault]` or `[supervisor.host_hygiene]`
- **THEN** config loading emits one deprecation warning per key naming the replacement table, and the resolved configuration has `supervisor.vault.enabled = true`, `supervisor.vault.address = "https://vault.internal:8200"`, and `supervisor.host_hygiene.enabled = true`

#### Scenario: Authoritative `[supervisor.vault]` and `[supervisor.host_hygiene]` win over deprecated keys
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.runtime] tmp_cleanup_enabled = true` and `[supervisor.host_hygiene] enabled = false`
- **THEN** the resolved configuration keeps `supervisor.host_hygiene.enabled = false` while still warning about the deprecated `[supervisor.runtime]` key

### Requirement: Local-only optional deterministic `command` check hook on `[supervisor.plugins.<name>]`
`[supervisor.plugins.<name>]` MAY define optional `command` (non-empty argv words without control chars) and `interval_seconds` (`60..86400`, defaulting to `300` when `command` is set). Both keys SHALL be strictly local-only (refused before decode in committed `.agents/lotan.toml` with exit `2`) and merge cleanly across per-repository local layers.

#### Scenario: Committed `[supervisor.plugins.<name>] command` is refused before decode
- **WHEN** committed `.agents/lotan.toml` sets `[supervisor.plugins.backups] command = ["/usr/bin/check"]`
- **THEN** config loading fails before decode with exit `2`, naming `supervisor.plugins.backups.command` and the local layer without echoing the command

#### Scenario: Out-of-bounds `interval_seconds` or malformed `command` is refused
- **WHEN** a local config sets `[supervisor.plugins.backups] command = [""]` or `interval_seconds = 10`
- **THEN** config validation fails naming the dotted key (`supervisor.plugins.backups.command` or `supervisor.plugins.backups.interval_seconds`)

### Requirement: Per-repository `[supervisor.runtime]` layering
When `lotan supervisor run` runs in repository scope, `[supervisor.runtime]` SHALL load from the full local configuration layer stack (`~/.lotan/config.toml`, `~/.lotan/repos/<key>/config.toml`, `$LOTAN_CONFIG`, and `--config`) rather than the user-global file alone.

#### Scenario: Per-repository `[supervisor.runtime]` overrides user-global settings
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.runtime] status_interval_sec = 600` and `~/.lotan/repos/<key>/config.toml` sets `[supervisor.runtime] status_interval_sec = 120`
- **THEN** `lotan supervisor run` invoked inside that repository runs with `status_interval_sec = 120`
