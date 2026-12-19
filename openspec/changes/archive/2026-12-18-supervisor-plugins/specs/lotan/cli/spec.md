# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: Unified read-only `lotan supervisor plugins [--json]` command
`lotan supervisor` SHALL accept `plugins [--json]` (and `lotan --json supervisor plugins`). It SHALL be read-only, resolve layered repo config inside a git repo or with `--repo`/`--config` (else `config.LoadSupervisor(home)` with `scope: "user"`), and emit `"lotan.supervisor.plugins/v1"` JSON or scrubbed text listing all seven built-in plugins alphabetically followed by custom plugins alphabetically.

#### Scenario: Unified JSON output surfaces built-in and custom plugins with effective state
- **WHEN** `lotan --repo <root> supervisor plugins --json` runs with `[supervisor.closeout] enabled = true` and an enabled custom plugin `[supervisor.plugins.backups]` with `skill = "~/skills/backups.md"`
- **THEN** stdout is valid JSON with `schema: "lotan.supervisor.plugins/v1"`, `scope: "repo"`, `repo_root: <root>`, all seven built-in plugins sorted by `name` (with `closeout` having `enabled: true, active: true, kind: "builtin", cli_verb: "closeout"` and the other six having `enabled: false, active: false`), followed by `backups` (`kind: "custom", enabled: true, active: true`, expanded `skill` path, and `config`), and exit code `0`

#### Scenario: Outside-git invocation falls back to user-global scope
- **WHEN** `lotan supervisor plugins --json` runs outside any git repository without `--repo` or `--config`
- **THEN** stdout reports `scope: "user"`, `repo_root: ""`, and the user-global built-in and custom plugins from `~/.lotan/config.toml` (or built-in defaults when absent), exiting `0`

#### Scenario: Invalid or committed-layer supervisor config exits 2
- **WHEN** `lotan --repo <root> supervisor plugins --json` runs against a repo whose committed `.agents/lotan.toml` defines any `[supervisor.*]` key or whose local config fails validation
- **THEN** the command prints the config error to stderr and exits with code `2`

### Requirement: Dedicated read-only `lotan supervisor <verb> [--json]` subcommands for every built-in plugin
`lotan supervisor` SHALL provide read-only subcommands for all seven built-in plugins (`alerts`, `renovate`, `closeout`, `deploy`, `self-release`, `vault`, `host-hygiene`), each emitting `"lotan.supervisor.<verb>/v1"` JSON or compact text, resolving repo vs user scope without creating files, and exiting `2` on invalid or committed-layer config.

#### Scenario: Each new built-in plugin subcommand emits its versioned JSON schema
- **WHEN** `lotan --repo <root> supervisor <verb> --json` runs for each of `closeout`, `deploy`, `self-release`, `vault`, and `host-hygiene`
- **THEN** stdout is valid JSON carrying `schema: "lotan.supervisor.<verb>/v1"`, `scope: "repo"`, `repo_root: <root>`, `enabled`, `active`, `skill`, and the plugin's effective settings (with expanded paths for `source_repo` and `tmp_dir`), exiting `0`

#### Scenario: Existing `alerts` and `renovate` subcommands remain backwards-compatible
- **WHEN** `lotan supervisor alerts --json` or `lotan supervisor renovate --json` runs
- **THEN** stdout preserves the `lotan.supervisor.alerts/v1` and `lotan.supervisor.renovate/v1` schemas and field sets unchanged
