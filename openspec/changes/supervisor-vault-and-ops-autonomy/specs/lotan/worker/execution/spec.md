## ADDED Requirements

### Requirement: Host fleet targets apply allowlisted operational `config.toml` tuning keys

When a hub fleet target includes a host-scoped operational tuning setting on the client's compiled allowlist (starting with `disk.gocache_max_gib`), a following host SHALL validate its value range, re-validate the resulting `~/.lotan/config.toml` via `config.ValidateUserGlobalConfig`, and atomically write `~/.lotan/config.toml` with mode `0600` while preserving unrelated keys. Unknown keys, out-of-range values, or any secret/credential/command key SHALL be refused without modifying `~/.lotan/config.toml`.

#### Scenario: Hub delivers `disk.gocache_max_gib` tuning to worker host

- **WHEN** a following host receives a fleet target setting `disk.gocache_max_gib = 20`
- **THEN** the host updates `[disk] gocache_max_gib = 20` atomically in `~/.lotan/config.toml` with mode `0600`, keeping all existing local tables intact
- **AND** a target setting `disk.gocache_max_gib = -5` or `vault.token_file = "/tmp/x"` is refused with `~/.lotan/config.toml` unchanged
