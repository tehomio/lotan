# lotan/configuration Specification Delta

## MODIFIED Requirements

### Requirement: Worktree sweep keys

`[worktree]` SHALL accept committable sweep and artifact-stripping keys: `sweep_enabled` (bool, default `true`), `sweep_grace_days` (whole days, default `1`), `sweep_ref_retention_days` (whole days, default `30`), `strip_artifacts_enabled` (bool, default `true`), and `artifact_dirs` (12 default single-segment basenames). Loading SHALL refuse negative day counts and unsafe `artifact_dirs` entries. `remove_on_archive` keeps its meaning and default; `lotan config` prints all keys (`[]` for empty slices).

#### Scenario: Defaults

- **WHEN** no layer sets the `[worktree]` sweep or artifact-stripping keys
- **THEN** configuration loads with `sweep_enabled = true`, `sweep_grace_days = 1`, `sweep_ref_retention_days = 30`, `strip_artifacts_enabled = true`, and the 12 default `artifact_dirs` basenames (`target`, `node_modules`, `.venv`, `.gradle`, `dist`, `build`, `.next`, `.nuxt`, `__pycache__`, `.pytest_cache`, `.mypy_cache`, `.ruff_cache`), and `lotan config` prints them

#### Scenario: Negative day value refused

- **WHEN** a layer sets `sweep_grace_days` or `sweep_ref_retention_days` below zero
- **THEN** loading fails with a configuration error naming the key

#### Scenario: Unsafe `artifact_dirs` entry refused

- **WHEN** a layer sets `worktree.artifact_dirs` containing an empty string, path separator (`/` or `\`), glob metacharacter (`*?[]`), control character, `.`, `..`, or `.git`
- **THEN** loading fails with a configuration error naming `worktree.artifact_dirs`

#### Scenario: Zero days

- **WHEN** a layer sets `sweep_grace_days = 0`
- **THEN** configuration loads and dirty closed-bead trees and retired molecule roots are eligible for sweep at once

#### Scenario: Sweep disabled

- **WHEN** a layer sets `sweep_enabled = false`
- **THEN** the loop runs no worktree sweep, and `lotan worktrees` still lists and, with `--apply`, sweeps

### Requirement: Local-only security trust boundary

A committed `.agents/lotan.toml` SHALL use an explicit committable-key allowlist (default-deny: every non-allowlisted or future key, including all `disk.*` keys, is local-only and SHALL fail `config.Load` before decode with exit code `2`, naming the file, key without value, and `~/.lotan/repos/<key>/config.toml`). Empty table headers and retired keys SHALL keep their existing behavior.

#### Scenario: Committed repo config cannot weaken workstation security or spend controls

- **WHEN** `.agents/lotan.toml` defines any non-allowlisted key (including `state_dir`, `repo.mode`, `disk.*`, `worker.{harness,command,research_command,wrapper,env}`, `worker.{env_policy,sandbox,limits}.*` (including `worker.sandbox.proxy` and `worker.sandbox.allow_credential_paths`), `worktree.{enabled,root,name_template,copy_paths,setup_commands}`, `compact.*`, `forge.{host,token_env}`, `guardrails.*`, `zellij.{max_panes,session}`, `multiplexer.*`, `usage.{mode,auth_file,auth_key,api_budget.*}`, `tracker.external.*`, `server.*`, `update.*`, `supervisor.*`, `notifications.*`, or non-allowlisted `telemetry.*`)
- **THEN** `config.Load` refuses the committed layer before decode with exit code `2`, naming the offending key and `~/.lotan/repos/<key>/config.toml` without echoing its value

#### Scenario: Allowlisted policy keys remain committable

- **WHEN** `.agents/lotan.toml` sets `poll_interval_seconds`, `[git] merge_strategy`, `[forge.review_loop] mode`, `[worktree] epic_branch_template`, `[worktree] strip_artifacts_enabled`, `[worktree] artifact_dirs = ["target", "out"]`, `[selection] exclude_labels`, `[stall] grace_seconds`, `[prompts]` relative repo globs, and `[telemetry] enabled = false`
- **THEN** `config.Load` succeeds

#### Scenario: Committed repo config cannot declare alert sources

- **WHEN** `.agents/lotan.toml` defines `[supervisor.alerts.sources.ops]` (as a table, dotted key, or inline table)
- **THEN** `config.Load` refuses the committed layer before decode naming the key and the local layer without echoing values

## ADDED Requirements

### Requirement: Local-only `[disk]` hygiene, thresholds, and retention configuration

Local configuration layers (`~/.lotan/config.toml` and `~/.lotan/repos/<key>/config.toml`) SHALL support the local-only `[disk]` table for hygiene cadence, two-tier byte/inode floors, recovery hysteresis, ambient cache caps, archive/bench retention, Git maintenance, and `/tmp` cleanup. Loading SHALL refuse invalid ranges, any `hard_*` floor exceeding its matching `soft_*` floor, or unsafe `tmp_dir`, and `lotan config --json` SHALL project `.disk`.

#### Scenario: Built-in `[disk]` defaults load with hygiene enabled

- **WHEN** no layer defines `[disk]`
- **THEN** `config.Load` resolves `enabled = true`, `hygiene_interval_minutes = 15`, soft floors `30 GiB / 15% / 10% inodes`, hard floors `15 GiB / 5% / 5% inodes`, recovery hysteresis `2 GiB / 1% inodes`, `cache_max_age_days = 14`, cache caps `gocache = 10 GiB`, `golangci_lint = 2 GiB`, `uv = 5 GiB`, `npm = 2 GiB`, archive `30d / 2 GiB`, bench `50 runs / 30d / 1 GiB`, `git_maintenance_enabled = true` (`24h`), `tmp_min_age_minutes = 120`, and `lotan config --json` projects `.disk`

#### Scenario: Hard threshold above soft threshold is refused

- **WHEN** a local layer sets `[disk] soft_min_free_gib = 10` and `hard_min_free_gib = 20`
- **THEN** `config.Load` fails with a configuration error naming `disk.hard_min_free_gib`

#### Scenario: Committed `[disk]` key is refused before decode

- **WHEN** `.agents/lotan.toml` sets `[disk] enabled = false`
- **THEN** `config.Load` fails with exit code `2` naming `disk.enabled` and `~/.lotan/repos/<key>/config.toml` without echoing the value
