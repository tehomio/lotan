# lotan/configuration/core-and-layers Specification

## Purpose
Core configuration layout, layering, trust boundaries, home root (`~/.lotan/`), committed `.agents/lotan.toml`, migrations, tracker identity, multiplexer, sandbox, worktree sweep, refresh, disk, and update defaults.

## Requirements
### Requirement: The [multiplexer] table (R1)
`[multiplexer]` SHALL accept `backend` (`"auto"`, `"zellij"`, `"herdr"`, `"herdr-core"`, `"tmux"`, or `"headless"`, default `"auto"`) and `panes_per_tab` (integer 1..16, default 2; ignored on zellij and headless). Unknown backend values (such as `"screen"`), out-of-range `panes_per_tab`, and unknown keys SHALL be refused at load.

#### Scenario: Defaults and validation
- **WHEN** no `[multiplexer]` table is configured
- **THEN** the effective configuration has `backend = "auto"` and `panes_per_tab = 2`, and `lotan config show` prints both
- **AND** `backend = "screen"` is refused naming `auto`, `zellij`, `herdr`, `herdr-core`, `tmux`, and `headless`, `panes_per_tab = 0` is refused, and an unknown key under `[multiplexer]` is refused

#### Scenario: herdr-core is accepted
- **WHEN** `[multiplexer] backend = " Herdr-Core "` is configured
- **THEN** the configuration loads with `backend = "herdr-core"`

#### Scenario: tmux and headless are accepted
- **WHEN** `[multiplexer] backend` is `"tmux"` or `"headless"`
- **THEN** configuration loads with that canonical backend

### Requirement: The --multiplexer flag (R2)
The global `--multiplexer` flag SHALL accept `auto|zellij|herdr|herdr-core|tmux|headless` and override `[multiplexer] backend` for one invocation. On `herdr-core` and `headless`, `--session` and `[zellij] session` SHALL be accepted without error and ignored.

#### Scenario: The flag overrides the configuration
- **WHEN** `[multiplexer] backend = "zellij"` is configured and `--multiplexer herdr` is passed
- **THEN** the invocation drives herdr

#### Scenario: herdr-core ignores the session
- **WHEN** `--multiplexer herdr-core --session work` is passed and `[zellij] session` is set
- **THEN** the invocation drives herdr-core without error
- **AND** no hc command receives the session name

#### Scenario: Headless flag ignores session without error
- **WHEN** `--multiplexer headless --session work` is passed
- **THEN** the invocation drives the headless backend without error

### Requirement: The committed policy stays loadable by the previous binary (R3)

The committed `.agents/lotan.toml` SHALL document the `[multiplexer]` table in comments only, so that a binary predating this change still loads it.

#### Scenario: Rollback loads the policy

- **WHEN** a binary built before this change loads the committed `.agents/lotan.toml`
- **THEN** it loads without an unknown-section refusal

### Requirement: Home-scoped configuration and default state

Lotan SHALL keep machine-local configuration and default runtime state under `~/.lotan/repos/<hash>/` (Git common-directory identity), and per-repository user layers under `~/.lotan/overlay/repos/<key>/`. Precedence SHALL be built-ins < `~/.lotan/overlay/config.toml` < `~/.lotan/config.toml` < committed `.agents/lotan.toml` < `~/.lotan/overlay/repos/<key>/config.toml` < `~/.lotan/repos/<hash>/config.toml` < `LOTAN_CONFIG` < `--config`. Unsafe home-side files SHALL be refused.

#### Scenario: Two worktrees and a separate clone

- **WHEN** linked worktrees and a separate clone of the same remote load configuration
- **THEN** the worktrees share machine-local config and default runtime state, the clone uses its own `~/.lotan/repos/<hash>/` but the same `~/.lotan/overlay/repos/<key>/`, and each loads committed policy from its selected checkout

#### Scenario: Multiple layers supply a value

- **WHEN** a value is set in multiple layers
- **THEN** the precedence is built-ins < `~/.lotan/overlay/config.toml` < `~/.lotan/config.toml` < committed policy < `~/.lotan/overlay/repos/<key>/config.toml` < `~/.lotan/repos/<hash>/config.toml` < `LOTAN_CONFIG` < `--config`, with existing relative-path interpretation preserved

#### Scenario: An explicit state path is set

- **WHEN** an operator sets `state_dir`, `LOTAN_SCHEDULER_STATE_DIR` or `--state-dir`
- **THEN** `--state-dir` wins over the environment override, which wins over effective TOML, which wins over the default; the machine-local config and user-wide usage paths are unchanged

#### Scenario: Path inspection

- **WHEN** the operator requests `lotan config --paths`
- **THEN** it reports resolved paths, including the user layer directories, and pending migration status, read-only, without reading the writer selector or printing file contents
- **AND** a pending migration is reported without guessing an effective state directory

#### Scenario: User-global defaults apply across repositories and yield to repo and home-local layers

- **WHEN** `~/.lotan/overlay/config.toml` sets `[worker.env_policy] mode = "scrub"` and `[worktree] sweep_grace_days = 14`, and a repository's `~/.lotan/overlay/repos/<key>/config.toml` sets `sweep_grace_days = 3`
- **THEN** `config.Load` resolves `worker.env_policy.mode = "scrub"` and `worktree.sweep_grace_days = 3`

#### Scenario: Unsafe user-global config file is refused

- **WHEN** `~/.lotan/config.toml` or `~/.lotan/overlay/config.toml` is a symbolic link or is group- or world-readable
- **THEN** `config.Load` fails with a configuration error naming the path and the refusal rule, without decoding its bytes

#### Scenario: Shareable and machine layers compose

- **WHEN** `~/.lotan/overlay/config.toml` sets `[usage] auth_keys = ["anthropic"]` and `~/.lotan/repos/<hash>/config.toml` sets `[worker] command`
- **THEN** the loaded configuration carries both, and the machine layer wins a key both define

### Requirement: Attended migration of legacy Lotan configuration and state

Lotan SHALL refuse normal cutover while unmigrated checkout-local configuration, legacy default runtime state or an unfinished migration exists. Migration SHALL require a path-only preview, positive attended confirmation and stopped loops and serves. It SHALL retain recoverable originals, use private destinations and never merge, overwrite or silently fall back to legacy data. Init SHALL seed only the trusted home-local layer.

#### Scenario: Unsafe cutover refuses
- **WHEN** migration detects liveness, ambiguous linked-worktree sources, unsafe locations or occupied destinations
- **THEN** it does not switch state and reports an actionable error without echoing contents

#### Scenario: Interrupted migration
- **WHEN** interruption leaves a transaction unfinished
- **THEN** normal cutover refuses and attended retry or rollback uses the transaction evidence without replacing existing data

#### Scenario: State was written after migration
- **WHEN** the operator attempts rollback after the new scheduler has written data
- **THEN** rollback preserves new data and stops rather than merging or overwriting state where recovery is ambiguous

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

A committed `.agents/lotan.toml` SHALL use an explicit committable-key allowlist (default-deny: every non-allowlisted or future key, including all `disk.*` keys, is local-only and SHALL fail `config.Load` before decode with exit code `2`, naming the file, key without value, and `~/.lotan/repos/<key>/config.toml`). Empty table headers and retired keys SHALL keep their existing behavior: a retired key or table, such as `[repo] mode`, is warned once per layer and ignored, never refused.

#### Scenario: Committed repo config cannot weaken workstation security or spend controls

- **WHEN** `.agents/lotan.toml` defines any non-allowlisted key (including `state_dir`, `disk.*`, `worker.{harness,command,research_command,wrapper,env}`, `worker.{env_policy,sandbox,limits}.*` (including `worker.sandbox.proxy` and `worker.sandbox.allow_credential_paths`), `worktree.{enabled,root,name_template,copy_paths,setup_commands}`, `compact.*`, `forge.{host,token_env}`, `guardrails.*`, `zellij.{max_panes,session}`, `multiplexer.*`, `usage.{mode,auth_file,auth_key,api_budget.*}`, `tracker.external.*`, `server.*`, `update.*`, `supervisor.*`, `notifications.*`, or non-allowlisted `telemetry.*`)
- **THEN** `config.Load` refuses the committed layer before decode with exit code `2`, naming the offending key and `~/.lotan/repos/<key>/config.toml` without echoing its value

#### Scenario: Allowlisted policy keys remain committable

- **WHEN** `.agents/lotan.toml` sets `poll_interval_seconds`, `[git] merge_strategy`, `[forge.review_loop] mode`, `[worktree] epic_branch_template`, `[worktree] strip_artifacts_enabled`, `[worktree] artifact_dirs = ["target", "out"]`, `[selection] exclude_labels`, `[stall] grace_seconds`, `[prompts]` relative repo globs, and `[telemetry] enabled = false`
- **THEN** `config.Load` succeeds

#### Scenario: Committed repo config cannot declare alert sources

- **WHEN** `.agents/lotan.toml` defines `[supervisor.alerts.sources.ops]` (as a table, dotted key, or inline table)
- **THEN** `config.Load` refuses the committed layer before decode naming the key and the local layer without echoing values

### Requirement: Hardened `[server]` and decoupled `[update] auto_update` defaults
Built-in `[server]` defaults SHALL be `enabled = false`, `auto_start = false`, `address = "127.0.0.1:7420"`, and `token_file = "~/.lotan/server.token"`. Built-in `[update]` SHALL provide local-only `auto_update` defaulting to `false`, decoupled from `[reload] enabled`. All empty slices and maps in `lotan config` JSON SHALL render as `[]`/`{}`, never `null`.

#### Scenario: Reload stays enabled without automatic GitHub binary updates
- **WHEN** a release-build conductor runs with `[reload] enabled = true` and default `[update] auto_update = false`
- **THEN** local source/binary reload watching runs normally while the hourly GitHub release watch does not execute

### Requirement: Local `[worker] env` keys must not contradict `[worker.env_policy] deny`

`config.Load` SHALL fail closed if any key defined in local `[worker] env` matches any exact name or `NAME_PREFIX*` pattern in `[worker.env_policy] deny`, naming `worker.env.<key>` without echoing its value.

#### Scenario: Denied variable in local `[worker.env]` is refused at load
- **WHEN** local config sets `[worker.env_policy] deny = ["AWS_*"]` and `[worker.env] AWS_SECRET_ACCESS_KEY = "supersecret"`
- **THEN** `config.Load` fails with a configuration error naming `worker.env.AWS_SECRET_ACCESS_KEY` and not containing `"supersecret"`

### Requirement: Committed `[prompts]` patterns and `[worktree]` ref/branch templates stay repo-contained and safe

In a committed `.agents/lotan.toml`, `[prompts] supervisor` and `[prompts] worker` SHALL refuse any absolute path, drive-prefixed path, or `..` path component. In all layers, `[worktree] base_ref` SHALL refuse leading `-`, whitespace/control characters, and non-bare remote prefixes (rejecting SCP-style `user@host:repo/branch` and URLs), and `[worktree] branch_template` SHALL refuse leading `-`, unknown/unbalanced placeholders, or invalid git ref characters.

#### Scenario: Committed prompt pattern escaping repository root is refused
- **WHEN** `.agents/lotan.toml` sets `[prompts] worker = ["/etc/passwd"]` or `["../outside.md"]`
- **THEN** `config.Load` fails closed naming `prompts.worker`

#### Scenario: SCP-syntax base_ref is refused at load
- **WHEN** a config layer sets `[worktree] base_ref = "git@attacker.example:repo/main"`
- **THEN** `config.Load` fails closed naming `worktree.base_ref`

### Requirement: Sandbox proxy URL and credential opt-in configuration
`[worker.sandbox]` SHALL default to `backend = "none"` and `network = "full"`, and SHALL accept local-only `proxy` (default `""`; valid `http`/`https` URL with host and optional port `1..65535`, refusing control chars without echoing credentials in errors or `lotan config` JSON) and `allow_credential_paths` (default `[]`; non-empty, control-char-free absolute or `~/...` paths, refusing relative paths and bare `~`).

#### Scenario: Invalid sandbox proxy URL or bare home credential opt-in is refused without leaking credentials
- **WHEN** a local config layer sets `[worker.sandbox] proxy = "socks5://user:secret@proxy.corp:1080"` or `[worker.sandbox] allow_credential_paths = ["~"]`
- **THEN** `config.Load` fails naming the offending key and never prints `"secret"` in the error message

### Requirement: Worker-client config load permission tolerance
`config.LoadWithOptions` SHALL support `TolerateUnreadableHome` so worker-invoked CLI subcommands treat `fs.ErrPermission` on `~/.lotan/config.toml`, `~/.lotan/overlay/config.toml`, `~/.lotan/overlay/repos/<key>/config.toml`, and `~/.lotan/repos/<key>/config.toml` as absent while continuing to refuse symlinks (`ErrUnsafePrivatePath`), foreign owners, bad modes, malformed TOML, and committed-layer trust violations.

#### Scenario: Worker-client config load tolerates permission-denied home config while rejecting unsafe symlinks
- **WHEN** `config.LoadWithOptions` runs with `TolerateUnreadableHome: true` and `~/.lotan/config.toml` returns `EPERM`/`EACCES`
- **THEN** the load succeeds using defaults and committed policy; if `~/.lotan/config.toml` is a symlink instead, the load still fails closed with `ErrUnsafePrivatePath`

### Requirement: Private home root is `~/.lotan/`
`lotan` SHALL resolve the private home root as `~/.lotan` only, with no `~/.shachar` fallback and no deprecation path. Fresh installs SHALL target `~/.lotan`, and every private-path helper SHALL enforce `O_NOFOLLOW`, owner UID, and `0700`/`0600` permissions on it.

#### Scenario: Symlinked `~/.lotan` is refused
- **WHEN** `~/.lotan` is a symbolic link
- **THEN** configuration loading refuses the path as an unsafe private path and never follows the link

#### Scenario: `~/.shachar` is never consulted
- **WHEN** `~/.lotan` does not exist and `~/.shachar/config.toml` exists
- **THEN** `lotan` does not read `~/.shachar/config.toml`

### Requirement: Committed policy file is `.agents/lotan.toml`
The committed repository policy file SHALL be `.agents/lotan.toml`, with no `.agents/scheduler.toml` fallback.

#### Scenario: Legacy policy file name is not loaded
- **WHEN** a repository contains `.agents/scheduler.toml` and no `.agents/lotan.toml`
- **THEN** `lotan` loads no committed policy layer from `.agents/scheduler.toml`

### Requirement: Configuration environment variables and runtime defaults
Configuration environment overrides SHALL use `LOTAN_CONFIG`, `LOTAN_WORKER_CMD`, `LOTAN_STATE_DIR`, `LOTAN_MULTIPLEXER`, `LOTAN_SESSION`, and `LOTAN_CA_BUNDLE`, and legacy `TEVEL_SCHEDULER_*` and `SHACHAR_*` names SHALL NOT be read. Defaults SHALL be `[worktree] name_template = "lotan-{slug}"` and `[fleet] slice = "lotan-fleet"`.

#### Scenario: `LOTAN_CONFIG` names the configuration file
- **WHEN** `LOTAN_CONFIG` is set to a configuration file
- **THEN** `lotan` loads that file as the configuration layer above the home-local layer and a `TEVEL_SCHEDULER_CONFIG` value is ignored

### Requirement: `[compact]` remains scoped to legacy single-repo scheduler panes
`[compact]` configuration SHALL apply only to legacy single-repo scheduler panes and SHALL NOT reset or modify a managed `lotan supervisor run` session.

#### Scenario: Managed supervisor runtime ignores `[compact]`
- **WHEN** `[compact] enabled = true` is configured in a repository while `lotan supervisor run` is active
- **THEN** the managed supervisor runner uses its own hybrid trim and deferred recycle policy and never invokes `[compact]` pane resets

### Requirement: `[refresh] main_sync_timeout_seconds` configures the LLM `main-sync` pane timeout

The `[refresh]` section SHALL accept `main_sync_timeout_seconds` (floating-point seconds, default `600.0` = 10 minutes), validated under the comparable-seconds rule (finite; `0` or negative disables spawning the LLM `main-sync` pane while keeping deterministic primary refresh active). `refresh.main_sync_timeout_seconds` SHALL be allowlisted as a committable key in `.agents/lotan.toml`.

#### Scenario: Default `[refresh] main_sync_timeout_seconds`
- **WHEN** configuration loads without specifying `refresh.main_sync_timeout_seconds`
- **THEN** `cfg.Refresh.MainSyncTimeoutSeconds` is `600`

#### Scenario: Zero disables LLM `main-sync` pane spawning
- **WHEN** configuration sets `refresh.main_sync_timeout_seconds = 0`
- **THEN** configuration loads without error and deterministic primary refresh stays active while LLM `main-sync` pane spawning is disabled

#### Scenario: Non-finite `main_sync_timeout_seconds` is rejected
- **WHEN** configuration sets a non-numeric or non-finite value for `refresh.main_sync_timeout_seconds`
- **THEN** configuration load fails naming `refresh.main_sync_timeout_seconds`

### Requirement: `[refresh] paths` scopes targeted worker skill sync

`[refresh] paths` (default `[".lotan", ".beads/formulas", "AGENTS.md"]`, automatically expanding `.agents/overlay` and `.agents/lifecycle.toml` when `.lotan` is included) SHALL define the exact pathspecs eligible for worker worktree targeted sync commits in Phase 13, rather than triggering a full branch rebase.

#### Scenario: Unwatched path changes on base ref do not create a worker sync commit
- **WHEN** commits land on `<baseRef>` touching only paths outside `[refresh] paths` (and its `.agents/overlay` / `.agents/lifecycle.toml` extension points)
- **THEN** Phase 13 leaves worker branches untouched and creates no sync commit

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

### Requirement: Sandbox isolated network posture and host-port allowlist
`[worker.sandbox] network` SHALL accept `"isolated"` alongside `"full"` (default), `"none"`, and `"proxy-only"`, and `[worker.sandbox]` SHALL accept local-only `allow_host_ports` (default `[]`; TCP ports in `1..65535`, rendered as `[]` when empty in `lotan config` JSON). Both keys SHALL be refused in committed `.agents/lotan.toml` before decode.

#### Scenario: Out-of-range or committed `allow_host_ports` is refused
- **WHEN** a local config layer sets `allow_host_ports = [0]` (or `65536`), or `.agents/lotan.toml` sets `worker.sandbox.allow_host_ports` or `worker.sandbox.network`
- **THEN** `config.Load` fails naming the offending key

#### Scenario: Valid `network = "isolated"` and `allow_host_ports` render in `lotan config`
- **WHEN** a local config layer sets `[worker.sandbox] network = "isolated"` and `allow_host_ports = [4318, 5432]`
- **THEN** `config.Load` succeeds and `lotan config` JSON emits `"network": "isolated"` and `"allow_host_ports": [4318, 5432]` (and `[]` when unset)

### Requirement: User-level files are keyed by owner/repo

User files that apply to every repository SHALL live under `~/.lotan/overlay/`. Per-repository user files SHALL live under `~/.lotan/overlay/repos/<key>/`. The key comes from `origin` only, lowercased:
- `<owner>/<repo>` on `github.com`;
- `<host>/<owner>/<repo>` on any other host;
- the 64-hex path-hash key when there is no usable `origin`, or any segment fails `^[a-z0-9][a-z0-9._-]{0,99}$` or is `.` or `..`.

Runtime state stays under `~/.lotan/repos/<hash>/`.

#### Scenario: Case-differing and non-GitHub remotes get distinct keys

- **WHEN** one checkout's `origin` is `https://github.com/Tehomio/Tevel.git` and another's is `git@git.example.com:2222/tehomio/tevel.git`
- **THEN** their keys are `tehomio/tevel` and `git.example.com/tehomio/tevel`

#### Scenario: A traversal segment falls back to the path hash

- **WHEN** `origin` is `https://github.com/../etc.git`
- **THEN** the per-repository user directory is `~/.lotan/overlay/repos/<64-hex repo key>/`

#### Scenario: Per-repository files cover every user-level kind

- **WHEN** `~/.lotan/overlay/repos/<key>/` holds `config.toml`, `lifecycle.toml`, `tiers.toml`, `agy-tiers.toml`, `blast-radius.toml`, `overlay.toml`, `personas/` and `deploy/`
- **THEN** each is read for that repository only, and `~/.lotan/overlay/` holds the same kinds (except `deploy/`) for every repository

### Requirement: Tracker identity comes from user-level layers and bd metadata

One shared reader SHALL resolve the identity:
- `shape` (`local` default, or `server`), `server_host` and `server_port` from the user configuration layers, except in a worker pane as below;
- the database from `dolt_database` in the tracker's `.beads/metadata.json` (the checkout's, else the primary checkout's).

Inside a worker pane, `shape`, `server_host` and `server_port` SHALL come from `LOTAN_TRACKER_IDENTITY` instead of the user layers, which the reader SHALL then not open (a sandbox masks or denies them). The variable SHALL be honoured only when `LOTAN_RUN` is set and `LOTAN_REPO` is the same repository; elsewhere it SHALL be ignored. Its value SHALL be exactly `{"shape":"local"}` or `{"shape":"server","server_host":<host>,"server_port":<port>}`; any other honoured value (including key case variants, duplicate keys, `null` values or extra whitespace) SHALL be refused as invalid, naming the variable but not echoing any part of its value, and never applied in part. No user layer file SHALL be exposed to a pane for this.

A tracker kept under `~/.lotan` SHALL be `local`. A server shape missing host, port or metadata database SHALL be invalid, naming what is missing. Lotan SHALL never write mode, host or port to `.beads/metadata.json`.

#### Scenario: A per-repository local override beats a server default

- **WHEN** `~/.lotan/overlay/config.toml` sets `shape = "server"` with host and port, and `~/.lotan/overlay/repos/acme/widget/config.toml` sets `shape = "local"`
- **THEN** the identity of `acme/widget` is `local`

#### Scenario: A sandboxed pane resolves the launcher's identity

- **WHEN** `~/.lotan/overlay/config.toml` sets `shape = "server"` with host and port, and a worker pane whose sandbox hides or denies `~/.lotan` runs `lotan tracker commit`
- **THEN** the pane resolves the same shape, host and port as the host from `LOTAN_TRACKER_IDENTITY`, without reading any user layer

#### Scenario: The pane identity is honoured only in the launcher's pane

- **WHEN** `LOTAN_TRACKER_IDENTITY` is set but `LOTAN_RUN` is unset, or `LOTAN_REPO` names another repository
- **THEN** the identity comes from the user layers
- **AND** a honoured value that is not JSON, has an unknown key or trailing data, lacks `shape`, or carries server keys on the local shape is refused as invalid

#### Scenario: Committed identity keys are retired

- **WHEN** `.agents/lotan.toml` sets `[tracker] shape = "server"` and `server_host`, or any layer sets `server_database`
- **THEN** the configuration loads, one warning per layer names the retired keys without their values, and the identity comes from the user layers and the metadata

### Requirement: Committed repository settings are optional allowlisted overrides and committed overlays are never read

A repository SHALL need no committed Lotan file. When present, `.agents/{lotan,lifecycle,tiers,agy-tiers}.toml` SHALL be read in every repository under the existing committed-layer rules. Lotan SHALL never read a committed `.agents/overlay/`, a committed `.pi/settings.json`, or a checkout `.lotan/` outside the source repository. `deploy_adapter` SHALL be accepted only in user lifecycle layers.

#### Scenario: A hostile committed overlay has no effect

- **WHEN** a consumer repository commits `.agents/overlay/personas/evil.md` with a manifest entry, and a `.pi/settings.json` naming another model
- **THEN** no adapter, persona, delegation or pane model derives from either file, and `verify` lists both as leftovers

#### Scenario: A committed deploy adapter is ignored

- **WHEN** `.agents/lifecycle.toml` sets `deploy_adapter` and no user lifecycle layer does
- **THEN** one warning names it, and `lifecycle.deploy_adapter.value` is unset

### Requirement: One-time user-layout migration

`init`, `update` and the release watch SHALL migrate each repository's legacy user files to `~/.lotan/overlay/` once, copying each only when its destination is absent. The migration SHALL snapshot an existing `~/.lotan/overlay/` before its first write, SHALL never delete or modify a source file, SHALL report every copy, and SHALL be idempotent. Legacy locations SHALL NOT be read afterwards.

#### Scenario: Legacy user files are copied forward

- **WHEN** `~/.lotan/tiers.toml` and `~/.lotan/repos/<hash>/overlay/personas/infra.md` exist, and `lotan init --yes` runs twice
- **THEN** `~/.lotan/overlay/tiers.toml` and `~/.lotan/overlay/repos/<key>/personas/infra.md` exist with the same bytes, the originals are unchanged, and the second run copies nothing

#### Scenario: Committed settings seed an empty user level once

- **WHEN** no user layer sets a tracker identity, deploy adapter or overlay, and the checkout commits `[tracker]` shape, host and port, `deploy_adapter` and `.agents/overlay/`
- **THEN** the first run copies them into `~/.lotan/repos/<hash>/config.toml` and `~/.lotan/overlay/repos/<key>/`, and later runs never read the committed copies
- **AND** in `tehomio/lotan` only the `[tracker]` shape, host and port are copied

#### Scenario: The old global overlay is snapshotted

- **WHEN** `~/.lotan/overlay/` exists before the first migration
- **THEN** `~/.lotan/migrations/user-scope-default-install/overlay.orig/` holds its prior contents

### Requirement: Local-only choice to follow the hub's version

`[update] follow = "hub"` SHALL make a host follow the version its hub approves. It SHALL be local-only, default to off and be refused together with `auto_update = true`.

#### Scenario: Two update sources are refused

- **WHEN** a host sets both `follow = "hub"` and `auto_update = true`
- **THEN** configuration loading fails naming both keys

### Requirement: Local-only `[disk] handoff_archive_max_days` retention key

The local-only `[disk]` table SHALL accept `handoff_archive_max_days` (whole days, default `30`; `0` disables pruning; negative refused naming `disk.handoff_archive_max_days`). Setting it in committed `.agents/lotan.toml` SHALL be refused before decode with exit code `2` naming the file, key, and local layer without echoing its value. `lotan config --json` SHALL project `.disk.handoff_archive_max_days`.

#### Scenario: Default and zero values load in local layers

- **WHEN** no layer sets `disk.handoff_archive_max_days`
- **THEN** `config.Load` resolves `disk.handoff_archive_max_days = 30` and `lotan config --json` projects `.disk.handoff_archive_max_days == 30`
- **AND** when a local layer sets `disk.handoff_archive_max_days = 0`, `config.Load` succeeds with automatic handoff archive pruning disabled

#### Scenario: Negative or committed `disk.handoff_archive_max_days` is refused

- **WHEN** a local layer sets `disk.handoff_archive_max_days = -1`, or committed `.agents/lotan.toml` sets `disk.handoff_archive_max_days = 7`
- **THEN** `config.Load` fails with exit code `2` naming `disk.handoff_archive_max_days` (and for committed `.agents/lotan.toml`, naming the local layer without echoing the value)
