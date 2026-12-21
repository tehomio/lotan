## REMOVED Requirements

### Requirement: `web` runs the fleet console

**Reason:** The standalone `lotan web` HTTP server (`internal/web/`) was removed and superseded by `lotan-server` (`cmd/lotan-server/`, `internal/hubserver/`, `internal/hubui/`); `web` is no longer a registered subcommand in `internal/cli/dispatch.go`.
**Migration:** Operators use `lotan-server serve` and the embedded Hub Web UI.

### Requirement: `web` arguments and failures

**Reason:** The standalone `lotan web` subcommand was removed from `internal/cli/dispatch.go` when superseded by `lotan-server`.
**Migration:** Use `lotan-server serve` flags (`--listen`, `--db-dsn`, etc.).
