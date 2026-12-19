# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: Read-only `lotan supervisor renovate [--json]` command
`lotan supervisor` SHALL accept the `renovate` subcommand (`lotan supervisor renovate [--json]` and `lotan --json supervisor renovate`). It SHALL be strictly read-only (creating no files or directories), resolve layered repo config when inside a git repo or given `--repo`/`--config` (else fall back to `config.LoadSupervisorRenovate(home)` with `scope: "user"`), and emit schema `"lotan.supervisor.renovate/v1"` in JSON mode or a concise summary in text mode.

#### Scenario: Repo-scoped JSON resolution reflects per-repo overrides
- **WHEN** `lotan --repo <root> supervisor renovate --json` runs with `~/.lotan/config.toml` enabling `[supervisor.renovate]` and `~/.lotan/repos/<key>/config.toml` overriding `auto_merge_majors = true`
- **THEN** stdout is valid JSON with `schema: "lotan.supervisor.renovate/v1"`, `scope: "repo"`, `repo_root: <root>`, `enabled: true`, `active: true`, `auto_merge_majors: true`, `state_file` under `~/.lotan/supervisor/renovate-state.json`, and exit code `0`

#### Scenario: Outside-git invocation falls back to user-global scope
- **WHEN** `lotan supervisor renovate --json` runs outside any git repository without `--repo` or `--config`
- **THEN** stdout reports `scope: "user"`, `repo_root: ""`, and the user-global `[supervisor.renovate]` settings (or defaults with `enabled: false`, `active: false`), exiting `0`

#### Scenario: Invalid or committed-layer Renovate config exits non-zero
- **WHEN** `lotan --repo <root> supervisor renovate --json` runs against a repo whose committed `.agents/lotan.toml` defines `[supervisor.renovate]` or whose local config has an invalid `merge_method`
- **THEN** the command prints the config error to stderr and exits with code `2`
