## ADDED Requirements

### Requirement: Canonical `lotan` binary and `vX.Y.Z` bridge self-updater
The CLI executable SHALL be named `lotan` (with companion hub server `lotan-server`) and release tags SHALL use `vX.Y.Z`. During Expand, bridge release `shachar/0.7.x` SHALL ship alongside `cmd/shachar` and discover both `v*` (`lotan-*`) and `shachar/*` (`shachar-*`) releases. In Contract, `cmd/shachar`, `shachar/*` tag/asset fallback, and `$XDG_STATE_HOME/shachar/reconciled` fallback SHALL be removed.

#### Scenario: Bridge binary self-updates from `shachar/0.7.x` to `v0.8.0`
- **WHEN** a host running bridge release `shachar/0.7.x` runs `shachar update` after `v0.8.0` is published with `lotan-0.8.0-*` and `lotan-server-0.8.0-*` assets
- **THEN** the updater verifies the SHA-256 checksums, probes `--version`, installs sibling `lotan` and `lotan-server` binaries, updates the running binary atomically, and exits `0`

#### Scenario: Contract binary ignores legacy `shachar/*` tags
- **WHEN** a host running the Phase 3 Contract `lotan` binary checks published releases containing both `shachar/0.9.9` and `v0.9.0`
- **THEN** the updater considers only `v*` tags and selects `v0.9.0`

### Requirement: Transactional home and XDG state migration (`lotan migrate-home`)
During Expand, `lotan` SHALL provide `lotan migrate-home` (dry-run by default, `--apply`, `--rollback`, `--json` emitting `lotan.migrate-home/v1`) to move `~/.shachar` to `~/.lotan` and `$XDG_{CONFIG,STATE}_HOME/shachar` to `.../lotan` (upgrading `SHACHAR_TELEMETRY_*` keys in `otlp.env`) in one journaled transaction enforcing `O_NOFOLLOW` and live lock checks. In Contract, `lotan migrate-home` SHALL be removed.

#### Scenario: `lotan migrate-home --apply` refuses when a scheduler loop lock is held
- **WHEN** an active scheduler holds `~/.shachar/repos/<key>/state/scheduler.lock` (or `usage.lock` / `hub-server.lock`) and an operator runs `lotan migrate-home --apply`
- **THEN** the command refuses with a non-zero exit status naming the active lock path and leaves `~/.shachar` untouched

#### Scenario: `lotan migrate-home --apply` refuses symlinks and pre-existing destinations
- **WHEN** `~/.shachar` or any entry inside it is a symlink, or `~/.lotan` already exists outside an interrupted journal
- **THEN** `lotan migrate-home --apply` fails closed without mutating any directory

#### Scenario: `lotan migrate-home --rollback` restores the original home tree
- **WHEN** an operator completes `lotan migrate-home --apply` and then runs `lotan migrate-home --rollback`
- **THEN** `~/.lotan` is parked under a timestamped backup directory and `~/.shachar` and migrated XDG directories are restored to their original paths

### Requirement: Versioned JSON document schemas and CLI environment variables
From Phase 1B (`v0.8.0`) onward, every CLI JSON document schema SHALL use the `lotan.*/v1` prefix (`lotan.drain.status/v1`, `lotan.notify/v1`, `lotan.import/v1`, `lotan.standards.*/v1`, `lotan.{skill,persona,context}.*/v1`, `lotan.bench.*/v1`, and Expand-only `lotan.migrate-home/v1`). CLI inbound environment variables SHALL use `LOTAN_*`, falling back to legacy `SHACHAR_*`/`TEVEL_*` during Expand only.

#### Scenario: `lotan drain status --json` emits `lotan.drain.status/v1`
- **WHEN** an operator runs `lotan drain status --json`
- **THEN** the JSON output carries `"schema": "lotan.drain.status/v1"`
