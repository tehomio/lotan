# lotan/configuration Specification Delta

## ADDED Requirements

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
- `shape` (`local` default, or `server`), `server_host` and `server_port` from the user configuration layers;
- the database from `dolt_database` in the tracker's `.beads/metadata.json` (the checkout's, else the primary checkout's).

A tracker kept under `~/.lotan` SHALL be `local`. A server shape missing host, port or metadata database SHALL be invalid, naming what is missing. Lotan SHALL never write mode, host or port to `.beads/metadata.json`.

#### Scenario: A per-repository local override beats a server default

- **WHEN** `~/.lotan/overlay/config.toml` sets `shape = "server"` with host and port, and `~/.lotan/overlay/repos/acme/widget/config.toml` sets `shape = "local"`
- **THEN** the identity of `acme/widget` is `local`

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

### Requirement: Misplaced lifecycle tables in a configuration layer are reported

When a configuration layer (`config.toml` or `.agents/lotan.toml`) defines a lifecycle-owned top-level table, loading SHALL warn once per layer, naming the table and `lifecycle.toml`, and SHALL still load. The lifecycle-owned tables are:
`quality_gates`, `prepare`, `terminal_gate`, `handoff`, `deploy_adapter`, `security_trigger`, `package_owners`, `review`, `hooks`, `release`, `acceptance`, `spec_tests`, `architecture`, `ux`.

`lotan verify` SHALL report the same as a finding.

#### Scenario: `[ux]` in the committed policy

- **WHEN** `.agents/lotan.toml` holds a `[ux]` table
- **THEN** `lotan config` loads with one warning naming `ux` and `.agents/lifecycle.toml`, and `lotan verify` exits `1` with that finding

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

## MODIFIED Requirements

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

### Requirement: Lifecycle UX table fields and layering

The core, committed, user-global and per-repository user `lifecycle.toml` files SHALL accept an optional `[ux]` table (`surface`, `paths`, `guidance`, `preview_command`, `preview_url`, `verify_command`, `screenshot_dir`). Global is `~/.lotan/overlay/lifecycle.toml` and HomeLocal is `~/.lotan/overlay/repos/<key>/lifecycle.toml`. `ResolveLayered` SHALL merge fields `Core -> Global -> Repo -> HomeLocal` with per-field `Source`, default unset fields to `core`, and never execute commands.

#### Scenario: Absent UX table resolves inactive core defaults

- **WHEN** no layer defines `[ux]`
- **THEN** `lifecycleconfig.ResolveLayered` returns `ux.surface = nil`, `ux.paths = []`, and nil optional strings with `source = "core"`, adding no `ux-designer` entry to `package_owners`

#### Scenario: Home-local layer overrides or clears repo UX fields

- **WHEN** `.agents/lifecycle.toml` sets `ux.surface = "web"`, `ux.paths = ["internal/hubui/"]`, `ux.preview_url = "http://127.0.0.1:4173"` and `ux.guidance = "repo"`, and `~/.lotan/overlay/repos/<key>/lifecycle.toml` sets `ux.preview_url = "http://127.0.0.1:5173"` and `ux.guidance = ""`
- **THEN** `lifecycleconfig.ResolveLayered` returns `ux.preview_url = "http://127.0.0.1:5173"` (`source = "home-local"`) and `ux.guidance = nil` (`source = "home-local"`)

## REMOVED Requirements

### Requirement: Tracker identity keys

**Reason**: The committed identity keys are retired. Shape, host and port are user-level, and the database comes from `.beads/metadata.json`.
**Migration**: replaced by `Tracker identity comes from user-level layers and bd metadata`.

### Requirement: The tracker identity is committed or home-local

**Reason**: The identity is no longer committed (settled decision 7).
**Migration**: replaced by `Tracker identity comes from user-level layers and bd metadata`.

### Requirement: The tracker identity is read from the committed file and the home-local layer alone

**Reason**: The reader now reads the user layers and `.beads/metadata.json`.
**Migration**: replaced by `Tracker identity comes from user-level layers and bd metadata`.

### Requirement: Stealth mode ignores repository-committed configuration, lifecycle, tier, and overlay files

**Reason**: `[repo] mode` and stealth are removed (settled decision 3).
**Migration**: replaced by `Committed repository settings are optional allowlisted overrides and committed overlays are never read`. A remaining `[repo]` table is warned about and ignored.
