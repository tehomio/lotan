# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: `lotan supervisor alerts` inspects resolved alert-watch configuration
`lotan supervisor alerts [--json]` (accepting global or subcommand `--json`) SHALL inspect effective `[supervisor.alerts]` config read-only without creating files or directories. In a repository (`--repo`, `$LOTAN_REPO`, `--config`, `$LOTAN_CONFIG`, or inside Git) it SHALL load full repo-layered config (`scope: "repo"`, inheriting `repo_root` when `target_repo` is unset); outside Git it SHALL load `~/.lotan/config.toml` (`scope: "user"`). Invalid or committed-layer-refused config SHALL exit `2`.

#### Scenario: Active repo-scoped alert source inherits `--repo` as target repository
- **WHEN** `~/.lotan/config.toml` configures `[supervisor.alerts]` `enabled = true` with one enabled `discord`/`mcp` source omitting `target_repo`, and `lotan --repo /path/to/repo supervisor alerts --json` runs
- **THEN** it exits `0` and emits `lotan.supervisor.alerts/v1` with `scope: "repo"`, `enabled: true`, `active: true`, `state_file` ending in `/.lotan/supervisor/alerts-state.json`, and that source's `target_repo` equal to the resolved `/path/to/repo`

#### Scenario: Disabled or source-less configuration reports `active: false`
- **WHEN** no `[supervisor.alerts]` table is configured (or all configured sources have `enabled = false`) and `lotan supervisor alerts --json` runs outside any Git repository
- **THEN** it exits `0` with `scope: "user"`, `active: false`, and `sources` rendered as a JSON array (never `null`)

#### Scenario: Committed-layer alert config fails with exit 2
- **WHEN** `.agents/lotan.toml` defines `[supervisor.alerts] enabled = true` and `lotan supervisor alerts --json` runs in that repository
- **THEN** it exits `2` with an error naming `supervisor.alerts.enabled` and the local layer

### Requirement: `lotan supervisor alerts --json` emits `lotan.supervisor.alerts/v1`
With `--json`, `lotan supervisor alerts` SHALL emit a deterministic `lotan.supervisor.alerts/v1` object containing `schema`, `scope`, `repo_root`, `enabled`, `active`, `state_file`, `poll_interval_seconds`, `lookback_hours`, `drain_mode`, `max_drain_priority`, and `sources` (sorted by `name`, `[]` when empty, with effective `target_repo`, `channel_repos`, `drain_mode`, and `max_drain_priority`).

#### Scenario: Sources are sorted deterministically with effective drain overrides
- **WHEN** two sources `zeta` and `alpha` are configured and `alpha` sets `drain_mode = "ask"` while top-level `drain_mode = "auto"`
- **THEN** `sources` lists `alpha` before `zeta`, with `alpha.drain_mode == "ask"` and `zeta.drain_mode == "auto"`

### Requirement: `lotan supervisor heartbeat` maintains the local same-host supervisor registry
`lotan supervisor heartbeat` SHALL record the supervisor's identity, host, terminal ID, multiplexer backend, session, and timestamp in `~/.lotan/supervisor/registry.json` (`0600` inside `0700` `~/.lotan/supervisor/`) on every heartbeat, and `--offline` SHALL remove that entry, whether `[server] enabled` is `true` or `false`. On `herdr-core`, heartbeat SHALL best-effort stamp `lotan.supervisor=<id>` on the terminal (`--offline` clears it). Hub HTTP heartbeats SHALL continue only when `[server] enabled` is `true`.

#### Scenario: Hub-less heartbeat still registers the local supervisor pane
- **WHEN** `[server] enabled = false` and `HC_TERMINAL_ID=term-7 lotan supervisor heartbeat --id sup-1` runs
- **THEN** it exits `0` without making any HTTP request, `~/.lotan/supervisor/registry.json` (`0600`) records `sup-1` with `terminal_id: "term-7"` and `mux_backend: "herdr-core"`, and `lotan.supervisor=sup-1` is stamped on `term-7`
- **AND** a subsequent `lotan supervisor heartbeat --id sup-1 --offline` removes `sup-1` from `~/.lotan/supervisor/registry.json` and clears `lotan.supervisor` on `term-7`

### Requirement: Tick report carries the supervisor skill fingerprint
`TickReportDocument` (emitted by `lotan tick --json` and nested under `report` in `reports.jsonl`) SHALL carry `prompts_supervisor_skill` directly after `prompts_supervisor`, holding the current SHA-256 supervisor skill fingerprint (empty string when no supervisor skill files exist).

#### Scenario: Tick JSON includes `prompts_supervisor_skill`
- **WHEN** `lotan tick --json` runs in a repository whose core root contains `.lotan/skills/lotan-supervisor.md`
- **THEN** the JSON document carries `prompts_supervisor_skill` directly after `prompts_supervisor` with a 64-character lowercase hex digest
