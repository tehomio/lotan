## REMOVED Requirements

### Requirement: Console table

**Reason:** The `[web]` configuration table (`listen`, `refresh_seconds`, `closed_window_days`, `hosts`) belonged exclusively to the deleted standalone `lotan web` HTTP server and has been removed from `internal/config/` and `internal/itaudit/manifests.go:ConfigTables`.
**Migration:** Configure the hub dashboard and API via `[server]` and `lotan-server serve` flags.
