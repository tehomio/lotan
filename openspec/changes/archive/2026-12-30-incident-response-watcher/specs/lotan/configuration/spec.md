## ADDED Requirements

### Requirement: Trusted server-side watcher and notifier configuration with fail-closed validation

`lotan-server` SHALL configure `[watcher]`, `[watcher.self_monitor]`, `[watcher.postmortem]`, `[watcher.topology]`, `[watcher.quiet_hours]`, `[watcher.providers.*]`, `[watcher.checks.*]`, `[watcher.remediations.*]`, and `[notifiers.*]` strictly inside trusted operator `--supervisor-config` TOML (never committable repository config). Tier 1 playbooks SHALL default to `require_approval = true`. Startup validation SHALL exit `2` fail-closed on unknown keys, cyclic `[watcher.topology]` dependencies, invalid durations, invalid IANA timezones, invalid `allowed_params` regexes, conflicting `*_file` and `*_env` credentials, or any `external-exec` / `external-mcp` plugin configured for hub-side execution. Target service credentials SHALL be referenced only by logical `secret_ref` names in hub config and resolved locally on the executing runner via symlink-friendly files without transmitting secret values to `lotan-server`.

#### Scenario: Untrusted repository config cannot declare watcher checks, playbooks, or notifiers

- **WHEN** a repository checkout contains `[watcher]` or `[notifiers]` tables in its committable config
- **THEN** `lotan` refuses or ignores the untrusted keys and never executes repository-declared probes, playbooks, or notifiers

#### Scenario: Server startup exits 2 on unknown watcher keys, invalid parameter regexes, or server-side exec/MCP external plugins

- **WHEN** `lotan-server` starts with an unknown key under `[watcher]`, an invalid regex in `allowed_params`, or a provider using `plugin = "external-exec"` on the hub
- **THEN** `lotan-server` exits with status `2` naming the invalid key and never binds its listener

#### Scenario: Runner resolves target secret_refs locally via symlink-friendly files without transmitting secrets to the hub

- **WHEN** a `WatchJob` specifies a logical `secret_ref` and the runner's secret file is a rotated symlink
- **THEN** the runner reads the live symlink target locally on execution, scrubs any secret occurrences from `WatchJobResult`, and never sends raw secret material to `lotan-server`
