## ADDED Requirements

### Requirement: Private home root dual-lookup (`~/.lotan/` with `~/.shachar/` fallback)
During Expand, `lotan` SHALL resolve the private home root read-only by checking `~/.lotan` first and falling back to `~/.shachar` with at most one stderr deprecation warning per process; fresh installs SHALL target `~/.lotan`. Both roots SHALL enforce `O_NOFOLLOW`, owner UID, and `0700`/`0600` permissions. In Contract, `~/.shachar` fallback SHALL be removed and `~/.lotan` SHALL be the sole private root.

#### Scenario: Symlinked `~/.lotan` is refused
- **WHEN** `~/.lotan` is a symbolic link pointing to `~/.shachar`
- **THEN** configuration loading refuses the path as an unsafe private path and never follows the link

#### Scenario: Existing `~/.shachar` works during Expand with one-time deprecation warning
- **WHEN** `~/.lotan` does not exist and `~/.shachar/config.toml` is a valid `0600` regular file during Expand
- **THEN** `lotan` loads `~/.shachar/config.toml` and prints a single stderr warning pointing to `lotan migrate-home`

#### Scenario: Both `~/.lotan` and `~/.shachar` present uses `~/.lotan` exclusively
- **WHEN** both `~/.lotan` and `~/.shachar` exist during Expand
- **THEN** `lotan` reads `~/.lotan` exclusively and prints an informational advisory in `verify` and `status`

### Requirement: Committed policy file rename (`.agents/lotan.toml`) with ambiguity guard
During Expand, the committed repository policy file SHALL resolve `.agents/lotan.toml` first and fall back to `.agents/scheduler.toml` with a one-time deprecation warning. If both files exist in the same checkout, configuration loading SHALL refuse with an explicit ambiguity error. In Contract, `.agents/scheduler.toml` fallback SHALL be removed.

#### Scenario: Simultaneous `.agents/lotan.toml` and `.agents/scheduler.toml` is refused
- **WHEN** a repository contains both `.agents/lotan.toml` and `.agents/scheduler.toml`
- **THEN** `lotan` fails closed naming both paths rather than silently choosing one

### Requirement: Expand-phase `[telemetry] namespace` toggle
During Expand, `[telemetry]` SHALL accept a committable `namespace` key (local overriding committed) with values `"tevel"` (default) or `"lotan"`; any other value SHALL be refused naming `telemetry.namespace`. In Contract, `[telemetry] namespace` SHALL be removed from the schema and all telemetry SHALL emit in the `lotan` namespace.

#### Scenario: Invalid `[telemetry] namespace` is refused
- **WHEN** a configuration layer sets `[telemetry] namespace = "custom"`
- **THEN** configuration loading refuses it naming `telemetry.namespace`

### Requirement: Configuration environment variables and runtime defaults
Configuration environment overrides SHALL use `LOTAN_CONFIG`, `LOTAN_WORKER_CMD`, `LOTAN_STATE_DIR`, `LOTAN_MULTIPLEXER`, `LOTAN_SESSION`, and `LOTAN_CA_BUNDLE`, preferring `LOTAN_*` over legacy `TEVEL_SCHEDULER_*`/`SHACHAR_CA_BUNDLE` during Expand and accepting `LOTAN_*` only in Contract. Defaults for `[worktree] name_template` and `[fleet] slice` SHALL stay `"tevel-sched-{slug}"`/`"tevel-fleet"` in Expand and flip to `"lotan-{slug}"`/`"lotan-fleet"` in Contract.

#### Scenario: `LOTAN_CONFIG` takes precedence over `TEVEL_SCHEDULER_CONFIG` during Expand
- **WHEN** both `LOTAN_CONFIG` and `TEVEL_SCHEDULER_CONFIG` are set during Expand
- **THEN** `lotan` loads the file named by `LOTAN_CONFIG`
