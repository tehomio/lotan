## ADDED Requirements

### Requirement: Committable data-only lifecycle [qa] verification contract

`lifecycleconfig` SHALL resolve an optional `[qa]` table (`enabled`, `paths`, `probe_command`, `setup_command`, `preview_url`, `max_probes`, `timeout_seconds`, `guidance`) across `Core -> Global -> Repo -> HomeLocal`, rejecting unknown keys, path traversal, or `enabled = true` without valid `paths`. Configured commands SHALL be pure data executed strictly inside worker OS sandboxes and MUST NEVER run in `lifecycleconfig` or on `lotan-server`.

#### Scenario: Valid [qa] policy resolves across layers without executing commands
- **WHEN** `.agents/lifecycle.toml` sets `[qa] enabled = true`, `paths = ["internal/"]`, and `probe_command = "go test ./..."`
- **THEN** `lifecycleconfig.ResolveLayered` resolves the effective `[qa]` policy with `repo` source attribution and executes no command

#### Scenario: Invalid [qa] paths or enabled without paths fails closed
- **WHEN** a lifecycle layer sets `[qa] enabled = true` with `paths = []` or `paths = ["../escape"]`
- **THEN** lifecycle resolution refuses the file with an error naming the invalid `qa.*` key

### Requirement: Local-only [supervisor.defects] and [update] rollback/soak policy

`[supervisor.defects]` (plugin #9, default disabled, caps, storm/recurrence windows, `drain_mode`) and `[update]` `soak_seconds` and `rollback_keep_snapshots` SHALL remain local-only and fail closed (exit `2`) if declared in committed `.agents/lotan.toml`. `--supervisor-config` SHALL add opt-in `[flows.defects]`, `[defects]`, `[defects.webhooks.<name>]`, and `[deploy.adapters.<name>]` verify/rollback/soak keys, failing exit `2` on invalid combinations.

#### Scenario: Committed [supervisor.defects] or [update] rollback key is refused
- **WHEN** committed `.agents/lotan.toml` defines `[supervisor.defects] enabled = true` or `[update] soak_seconds = 60`
- **THEN** `lotan` refuses the configuration before decode and exits `2` naming the key

#### Scenario: Server supervisor config refuses shell rollback command or soak without rollback
- **WHEN** `--supervisor-config` defines `[deploy.adapters.prod]` with `rollback_command = ["/bin/sh", "-c", "..."]` or `soak_window = "10m"` without `rollback_command`
- **THEN** `lotan-server serve` refuses startup and exits `2`
