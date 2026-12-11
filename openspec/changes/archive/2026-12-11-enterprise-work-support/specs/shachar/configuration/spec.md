# shachar/configuration Specification Delta

## MODIFIED Requirements

### Requirement: Home-scoped configuration and default state
Shachar SHALL derive private machine-local config and default runtime state under `~/.shachar` from canonical Git common-directory identity, plus a private `0600` user-global file `~/.shachar/config.toml`. Precedence SHALL be built-ins < `~/.shachar/config.toml` < tracked `.agents/scheduler.toml` < per-repo home config < `TEVEL_SCHEDULER_CONFIG` < `--config`. Unsafe or symlinked user-global files SHALL be refused.

#### Scenario: Two worktrees and a separate clone
- **WHEN** linked worktrees and a separate clone of the same remote load configuration
- **THEN** the worktrees share private config and default runtime state, the clone uses its own, and each loads tracked policy from its selected checkout

#### Scenario: Multiple layers supply a value
- **WHEN** a value is set in multiple layers
- **THEN** the precedence is built-ins < `~/.shachar/config.toml` < tracked policy < private per-repo home config < `TEVEL_SCHEDULER_CONFIG` < `--config`, with existing relative-path interpretation preserved

#### Scenario: An explicit state path is set
- **WHEN** an operator sets `state_dir`, `TEVEL_SCHEDULER_STATE_DIR` or `--state-dir`
- **THEN** `--state-dir` wins over the environment override, which wins over effective TOML, which wins over the default; the machine-local config and user-wide usage paths are unchanged

#### Scenario: Path inspection
- **WHEN** the operator requests `shachar config --paths`
- **THEN** it reports resolved paths and pending migration status read-only, without reading the writer selector or printing file contents
- **AND** a pending migration is reported without guessing an effective state directory

#### Scenario: User-global defaults apply across repositories and yield to repo and home-local layers
- **WHEN** `~/.shachar/config.toml` sets `[worker.env_policy] mode = "scrub"` and `[worktree] sweep_grace_days = 14`, and a repository's home-local config sets `sweep_grace_days = 3`
- **THEN** `config.Load` resolves `worker.env_policy.mode = "scrub"` and `worktree.sweep_grace_days = 3`

#### Scenario: Unsafe user-global config file is refused
- **WHEN** `~/.shachar/config.toml` is a symbolic link or is group- or world-readable
- **THEN** `config.Load` fails with a configuration error naming the path and refusal rule without decoding its bytes

### Requirement: Telemetry source is local-only
Each `[telemetry]` key except `enabled` and `[telemetry.attributes]` is local-only and SHALL be refused in any committed-layer file naming the key and local layer. `enabled` SHALL resolve by layer order EXCEPT that a committed `[telemetry] enabled = true` SHALL NOT override a user-global `[telemetry] enabled = false`; only per-repo home, env, or `--config` layers may re-enable telemetry.

#### Scenario: A committed table is refused
- **WHEN** the committed `.agents/scheduler.toml` sets `telemetry.vault_address` as a table, a dotted key or an inline table, including when the policy file is also named explicitly
- **THEN** the configuration fails to load with an error naming `telemetry.vault_address` and the local layer

#### Scenario: A committed kill switch loads
- **WHEN** the committed `.agents/scheduler.toml` sets `enabled = false` under `[telemetry]`
- **THEN** the configuration loads with telemetry disabled

#### Scenario: A local layer turns telemetry off
- **WHEN** the committed layer sets `enabled = true` under `[telemetry]` and the private per-repository home config sets `enabled = false`
- **THEN** the configuration loads with telemetry disabled, because the home config is later in layer order

#### Scenario: The local layer carries the source
- **WHEN** the private, owner-controlled per-repository home config supplies a complete `[telemetry]` table
- **THEN** the configuration loads and reports that telemetry destination

#### Scenario: An operator-selected file with other names is held to the committed-layer rule
- **WHEN** `TEVEL_SCHEDULER_CONFIG` or `--config` names a file that is not known to have only one name (it has more than one name, or its link count cannot be established) and it sets `telemetry.otlp_endpoint`
- **THEN** the configuration fails to load with an error naming `telemetry.otlp_endpoint` and the local layer, even when the file is not the committed policy

#### Scenario: Committed telemetry kill-switch cannot override user-global opt-out
- **WHEN** `~/.shachar/config.toml` sets `[telemetry] enabled = false` and `.agents/scheduler.toml` sets `[telemetry] enabled = true` with no per-repo local override
- **THEN** `config.Load` resolves `telemetry.enabled = false`

#### Scenario: Per-repo local layer may explicitly re-enable telemetry
- **WHEN** `~/.shachar/config.toml` sets `[telemetry] enabled = false` and `~/.shachar/repos/<key>/config.toml` sets `[telemetry] enabled = true`
- **THEN** `config.Load` resolves `telemetry.enabled = true`

### Requirement: The [multiplexer] table (R1)
`[multiplexer]` SHALL accept `backend` (`"auto"`, `"zellij"`, `"herdr"`, `"herdr-core"`, `"tmux"`, or `"headless"`, default `"auto"`) and `panes_per_tab` (integer 1..16, default 2; ignored on zellij and headless). Unknown backend values (such as `"screen"`), out-of-range `panes_per_tab`, and unknown keys SHALL be refused at load.

#### Scenario: Defaults and validation
- **WHEN** no `[multiplexer]` table is configured
- **THEN** the effective configuration has `backend = "auto"` and `panes_per_tab = 2`, and `shachar config show` prints both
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

## ADDED Requirements

### Requirement: Local-only security trust boundary
A committed `.agents/scheduler.toml` SHALL NOT define `[server]`, `[update]`, `[worker] harness`/`command`/`research_command`, `[worker.env_policy]`, `[worker.sandbox]`, `[usage.api_budget]`, `[notifications]`, `[tracker.external]`, or `[forge] token_env`. Any violation SHALL fail load before decode naming the offending key.

#### Scenario: Committed repo config cannot weaken workstation security or spend controls
- **WHEN** `.agents/scheduler.toml` sets `[worker.env_policy] mode = "inherit"`, `[worker.sandbox] backend = "none"`, `[update] auto_update = true`, `[server] enabled = true`, `[forge] token_env = "TOKEN"`, or `[usage.api_budget] max_usd_per_day = 1000`
- **THEN** `config.Load` refuses the committed layer before decode naming the offending key

### Requirement: Hardened `[server]` and decoupled `[update] auto_update` defaults
Built-in `[server]` defaults SHALL be `enabled = false`, `auto_start = false`, `address = "127.0.0.1:7420"`, and `token_file = "~/.shachar/server.token"`. Built-in `[update]` SHALL provide local-only `auto_update` defaulting to `false`, decoupled from `[reload] enabled`. All empty slices and maps in `shachar config` JSON SHALL render as `[]`/`{}`, never `null`.

#### Scenario: Reload stays enabled without automatic GitHub binary updates
- **WHEN** a release-build conductor runs with `[reload] enabled = true` and default `[update] auto_update = false`
- **THEN** local source/binary reload watching runs normally while the hourly GitHub release watch does not execute

### Requirement: Extended `lifecycle.toml` review policy, declarative hooks, and multi-layer resolution
`lifecycleconfig` SHALL resolve layers in order `Core` → `Global` (`~/.shachar/lifecycle.toml`) → `Repo` (`.agents/lifecycle.toml`) → `HomeLocal` (`~/.shachar/repos/<key>/lifecycle.toml`) → `Label`, supporting `[review]` (`stance = "pragmatic" | "enterprise" | "regulated"`, `rounds = 1..5`, `extra_personas`) and `[hooks]` (`pre_intake`, `pre_review`, `pre_pr`, `pre_merge` with kinds `command`, `skill`, `persona`, and `ask`).

#### Scenario: Multi-layer lifecycle hooks compose across global, repo, and home-local layers
- **WHEN** `~/.shachar/lifecycle.toml` declares a `pre_intake` `ask` hook and `.agents/lifecycle.toml` declares a `pre_pr` `command` hook and `[review] stance = "enterprise"`
- **THEN** `lifecycleconfig.ResolveLayered` returns both hooks in layer order, `review.stance = "enterprise"`, and defaults `review.rounds = 1` without executing any hook command

### Requirement: Corporate git hygiene, forge, and repository mode tables
`config.Load` SHALL accept `[repo] mode` (`"auto"` default, `"stealth"`, `"committed"`), `[worktree] epic_branch_template` (default `"epic/{id}"`), `[git]` (`merge_strategy`, `commit_signing`, `signoff`, `co_authored_by`, `pr_title_template`), and `[forge]` (`type`, `host`, local-only `token_env`, and `[forge.review_loop]` with `mode = "auto" | "ask" | "manual"` defaulting to `"auto"`, `max_rounds`, `ignore_authors`, `require_reviewer_allowlist`).

#### Scenario: Invalid git or review-loop enum value is refused naming the key
- **WHEN** a config layer sets `[git] merge_strategy = "fast-forward"` or `[forge.review_loop] mode = "always"`
- **THEN** `config.Load` refuses the configuration naming the offending key
