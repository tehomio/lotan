# shachar/configuration Specification Delta

## ADDED Requirements

### Requirement: Global user defaults layer (`~/.shachar/config.toml`)
`config.Load` SHALL layer configuration in strict precedence order: built-in defaults, user-global `~/.shachar/config.toml` (validated as a private `0600` regular owner-owned non-symlink file), committed `.agents/scheduler.toml`, per-repo home-local `~/.shachar/repos/<key>/config.toml`, `$TEVEL_SCHEDULER_CONFIG`, and `--config`.

#### Scenario: User-global defaults apply across repositories and yield to repo and home-local layers
- **WHEN** `~/.shachar/config.toml` sets `[worker.env_policy] mode = "scrub"` and `[worktree] sweep_grace_days = 14`, and a repository's home-local config sets `sweep_grace_days = 3`
- **THEN** `config.Load` resolves `worker.env_policy.mode = "scrub"` and `worktree.sweep_grace_days = 3`

#### Scenario: Unsafe user-global config file is refused
- **WHEN** `~/.shachar/config.toml` is a symbolic link or is group- or world-readable
- **THEN** `config.Load` fails with a configuration error naming the path and refusal rule without decoding its bytes

### Requirement: Local-only security trust boundary
A committed `.agents/scheduler.toml` SHALL NOT define `[server]`, `[update]`, `[worker] harness`/`command`/`research_command`, `[worker.env_policy]`, `[worker.sandbox]`, `[usage.api_budget]`, `[notifications]`, or `[tracker.external]`. A committed `[telemetry] enabled = true` SHALL NOT override a user-global `[telemetry] enabled = false`; only a per-repo local, env, or explicit layer may re-enable telemetry.

#### Scenario: Committed repo config cannot weaken workstation security or spend controls
- **WHEN** `.agents/scheduler.toml` sets `[worker.env_policy] mode = "inherit"`, `[worker.sandbox] backend = "none"`, `[update] auto_update = true`, `[server] enabled = true`, or `[usage.api_budget] max_usd_per_day = 1000`
- **THEN** `config.Load` refuses the committed layer before decode naming the offending key

#### Scenario: Committed telemetry kill-switch cannot override user-global opt-out
- **WHEN** `~/.shachar/config.toml` sets `[telemetry] enabled = false` and `.agents/scheduler.toml` sets `[telemetry] enabled = true` with no per-repo local override
- **THEN** `config.Load` resolves `telemetry.enabled = false`

### Requirement: Hardened `[server]` and decoupled `[update] auto_update` defaults
Built-in `[server]` defaults SHALL be `enabled = false`, `auto_start = false`, `address = "127.0.0.1:7420"`, and `token_file = "~/.shachar/server.token"`. Built-in `[update]` SHALL provide local-only `auto_update` defaulting to `false`, decoupled from `[reload] enabled`.

#### Scenario: Reload stays enabled without automatic GitHub binary updates
- **WHEN** a release-build conductor runs with `[reload] enabled = true` and default `[update] auto_update = false`
- **THEN** local source/binary reload watching runs normally while the hourly GitHub release watch does not execute

### Requirement: Extended `lifecycle.toml` review policy, declarative hooks, and multi-layer resolution
`lifecycleconfig` SHALL resolve layers in order `Core` → `Global` (`~/.shachar/lifecycle.toml`) → `Repo` (`.agents/lifecycle.toml`) → `HomeLocal` (`~/.shachar/repos/<key>/lifecycle.toml`) → `Label`, supporting `[review]` (`stance = "pragmatic" | "enterprise" | "regulated"`, `rounds = 1..5`, `extra_personas`) and `[hooks]` (`pre_intake`, `pre_review`, `pre_pr`, `pre_merge` with kinds `command`, `skill`, `persona`, and `ask`).

#### Scenario: Multi-layer lifecycle hooks compose across global, repo, and home-local layers
- **WHEN** `~/.shachar/lifecycle.toml` declares a `pre_intake` `ask` hook and `.agents/lifecycle.toml` declares a `pre_pr` `command` hook and `[review] stance = "enterprise"`
- **THEN** `lifecycleconfig.ResolveLayered` returns both hooks in layer order, `review.stance = "enterprise"`, and defaults `review.rounds = 1` without executing any hook command

### Requirement: Corporate git hygiene, forge, and repository mode tables
`config.Load` SHALL accept `[repo] mode` (`"auto"` default, `"stealth"`, `"committed"`), `[worktree] epic_branch_template` (default `"epic/{id}"`), `[git]` (`merge_strategy`, `commit_signing`, `signoff`, `co_authored_by`, `pr_title_template`), and `[forge]` (`type`, `host`, `[forge.review_loop]` with `mode = "auto" | "ask" | "manual"` defaulting to `"auto"`, `max_rounds`, `ignore_authors`, `require_reviewer_allowlist`).

#### Scenario: Invalid git or review-loop enum value is refused naming the key
- **WHEN** a config layer sets `[git] merge_strategy = "fast-forward"` or `[forge.review_loop] mode = "always"`
- **THEN** `config.Load` refuses the configuration naming the offending key
