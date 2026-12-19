# shachar/configuration Specification Delta

## MODIFIED Requirements

### Requirement: Usage billing mode key

The `[usage]` table SHALL accept `mode` (`subscription` or `api`) in local layers only; a committed `.agents/scheduler.toml` setting `usage.mode` SHALL be refused before decode naming `usage.mode` and the local layer. Omitting `mode` defaults to `subscription`; invalid values fail naming `usage.mode`. The rest of `[usage]` validates in both modes with `auth_keys` order preserved, and `shachar config` shows `mode` / `usage.mode` (never `enabled`).

#### Scenario: An omitted mode is subscription
- **WHEN** no configuration layer sets `mode` under `[usage]`
- **THEN** the configuration loads in subscription billing mode

#### Scenario: The local layer selects API mode
- **WHEN** the home-local layer sets `mode = "api"` under `[usage]`
- **THEN** the configuration loads in API billing mode

#### Scenario: Committed usage.mode is refused
- **WHEN** the committed `.agents/scheduler.toml` sets `[usage] mode = "subscription"` or `"api"`
- **THEN** `config.Load` refuses the committed layer before decode naming `usage.mode` and the home-local config path

#### Scenario: An unknown mode is refused
- **WHEN** a local layer sets `mode = "metered"` under `[usage]`
- **THEN** the configuration fails to load with an error naming `usage.mode`

#### Scenario: API mode still validates the section
- **WHEN** a local layer sets `mode = "api"` and an invalid `poll_seconds` under `[usage]`
- **THEN** the configuration fails to load exactly as it would in subscription billing mode

#### Scenario: The config command shows the mode
- **WHEN** the operator runs `shachar config` with local `[usage] mode = "api"`
- **THEN** its `[usage]` table shows `mode` as `api`, its JSON form carries `usage.mode` as `api`, and neither shows `enabled`

### Requirement: Lifecycle release confirmation table

`lifecycleconfig` SHALL support `[release]` (`mode`: `none` | `release-please` | `workflow` | `command`, `allowed`, `release_pr_merge`: `auto` | `human`, `workflow_name`, `workflows`, `command`, `timeout_minutes` `1..240`). `release.command` and `release.mode = "command"` SHALL be strictly local-only (refused in `.agents/lifecycle.toml` and repo-backed `.shachar/adapters/lifecycle.toml` without echoing the command); `"command"` in `release.allowed` SHALL also be refused in `.agents/lifecycle.toml`.

#### Scenario: Default core lifecycle resolves release mode `none`

- **WHEN** a repository defines no `.agents/lifecycle.toml`
- **THEN** `lifecycleconfig.Resolve` returns `release.mode = "none"`, `release.release_pr_merge = "auto"`, and `release.timeout_minutes = 45` with source `core`

#### Scenario: Repository overrides release mode to `release-please`

- **WHEN** `.agents/lifecycle.toml` sets `[release]` with `mode = "release-please"`, `release_pr_merge = "auto"`, and `workflow_name = "release-please"`
- **THEN** `lifecycleconfig.Resolve` returns those values with source `repo` and `shachar verify` passes

#### Scenario: Committed lifecycle cannot configure command-mode release

- **WHEN** `.agents/lifecycle.toml` or repo-backed `.shachar/adapters/lifecycle.toml` sets `release.mode = "command"` or `release.command = "echo hi"`, or `.agents/lifecycle.toml` includes `"command"` in `release.allowed`
- **THEN** `lifecycleconfig.ResolveLayered` and `ResolveReleaseLayered` fail closed naming the file, the offending key, and `~/.shachar/repos/<key>/lifecycle.toml`, without echoing the command text

#### Scenario: Home-local lifecycle configures command-mode release

- **WHEN** `~/.shachar/repos/<key>/lifecycle.toml` (`0600`) sets `[release] mode = "command"` and `command = "probe"`
- **THEN** `lifecycleconfig.ResolveLayered` and `ResolveReleaseLayered` succeed with `release.mode = "command"` and `release.command` sourced from `home-local`

#### Scenario: Workflow mode without workflows is refused

- **WHEN** `.agents/lifecycle.toml` sets `[release]` with `mode = "workflow"` and omits `workflows`
- **THEN** `lifecycleconfig.Resolve` fails naming `release.workflows` and `shachar verify` reports a lifecycle finding

#### Scenario: Out-of-range timeout is refused

- **WHEN** `.agents/lifecycle.toml` sets `[release]` with `timeout_minutes = 0` or `241`
- **THEN** `lifecycleconfig.Resolve` fails naming `release.timeout_minutes`

### Requirement: Local-only security trust boundary

A committed `.agents/scheduler.toml` SHALL use an explicit committable-key allowlist (default-deny: every non-allowlisted or future key is local-only and SHALL fail `config.Load` before decode with exit code `2`, naming the file, key without value, and `~/.shachar/repos/<key>/config.toml`). Empty table headers and retired keys SHALL keep their existing behavior.

#### Scenario: Committed repo config cannot weaken workstation security or spend controls
- **WHEN** `.agents/scheduler.toml` defines any non-allowlisted key (including `state_dir`, `repo.mode`, `worker.{harness,command,research_command,wrapper,env}`, `worker.{env_policy,sandbox,limits}.*`, `worktree.{enabled,root,name_template,copy_paths,setup_commands}`, `compact.*`, `forge.{host,token_env}`, `guardrails.*`, `zellij.{max_panes,session}`, `multiplexer.*`, `usage.{mode,auth_file,auth_key,api_budget.*}`, `tracker.external.*`, `server.*`, `update.*`, `notifications.*`, or non-allowlisted `telemetry.*`)
- **THEN** `config.Load` refuses the committed layer before decode with exit code `2`, naming the offending key and `~/.shachar/repos/<key>/config.toml` without echoing its value

#### Scenario: Allowlisted policy keys remain committable
- **WHEN** `.agents/scheduler.toml` sets `poll_interval_seconds`, `[git] merge_strategy`, `[forge.review_loop] mode`, `[worktree] epic_branch_template`, `[selection] exclude_labels`, `[stall] grace_seconds`, `[prompts]` relative repo globs, and `[telemetry] enabled = false`
- **THEN** `config.Load` succeeds

### Requirement: Extended `lifecycle.toml` review policy, declarative hooks, and multi-layer resolution

`lifecycleconfig` SHALL compose `Core` → `Global` → `Repo` → `HomeLocal` → `Label` with `[review]` (`stance`, `rounds`, `extra_personas`) and `[hooks]` (`pre_intake`, `pre_review`, `pre_pr`, `pre_merge`). Home lifecycle files SHALL open via `fspath.OpenPrivateRegular`. In committed mode, `Repo` SHALL only tighten `Global` `terminal_gate` and `review` (`stance`/`rounds`), while `HomeLocal` retains full override power.

#### Scenario: Multi-layer lifecycle hooks compose across global, repo, and home-local layers
- **WHEN** `~/.shachar/lifecycle.toml` (`0600`) declares a `pre_intake` `ask` hook and `.agents/lifecycle.toml` declares a `pre_pr` `command` hook and `[review] stance = "enterprise"`
- **THEN** `lifecycleconfig.ResolveLayered` returns both hooks in layer order, `review.stance = "enterprise"`, and defaults `review.rounds = 1` without executing any hook command

#### Scenario: Committed repo lifecycle cannot weaken user-global terminal gate or review policy
- **WHEN** `~/.shachar/lifecycle.toml` (`0600`) sets `[terminal_gate] default = "draft-pr"`, `[review] stance = "regulated"`, and `rounds = 3`, and `.agents/lifecycle.toml` sets `[terminal_gate] default = "merged-pr"`, `[review] stance = "pragmatic"`, and `rounds = 1`
- **THEN** `lifecycleconfig.ResolveLayered` keeps `terminal_gate = "draft-pr"`, `review.stance = "regulated"`, and `review.rounds = 3` (all sourced from `global`), while a stricter `.agents/lifecycle.toml` (`commit`) or an explicit `~/.shachar/repos/<key>/lifecycle.toml` override still applies

#### Scenario: Insecure home lifecycle file fails closed
- **WHEN** `~/.shachar/lifecycle.toml` or `~/.shachar/repos/<key>/lifecycle.toml` has mode `0644` or is a symlink
- **THEN** `lifecycleconfig.ResolveLayered` fails closed naming the file

### Requirement: Corporate git hygiene, forge, and repository mode tables

`config.Load` SHALL accept local-only `[repo] mode` (`auto`, `stealth`, `committed`), `[worktree] epic_branch_template`, `[git]` (`merge_strategy`, `commit_signing`, `signoff`, `co_authored_by`, `pr_title_template`), and `[forge]` (`type`, local-only `host` and `token_env`, and `[forge.review_loop]`). Under `[repo] mode = "auto"`, trusted repos committing `.shachar/` SHALL continue resolving in committed mode unchanged.

#### Scenario: Invalid git or review-loop enum value is refused naming the key
- **WHEN** a config layer sets `[git] merge_strategy = "fast-forward"` or `[forge.review_loop] mode = "always"`
- **THEN** `config.Load` refuses the configuration naming the offending key

#### Scenario: Committed repo cannot override stealth mode
- **WHEN** `~/.shachar/config.toml` or `~/.shachar/repos/<key>/config.toml` sets `[repo] mode = "stealth"` and `.agents/scheduler.toml` sets `[repo] mode = "committed"`
- **THEN** stealth mode remains active and `.agents/scheduler.toml` is ignored; if `[repo] mode` is instead set in `.agents/scheduler.toml` under `mode = "auto"` or `"committed"`, `config.Load` refuses it before decode naming `repo.mode`

## ADDED Requirements

### Requirement: Stealth mode ignores repository-committed configuration, lifecycle, tier, and overlay files

When trusted local layers resolve `[repo] mode = "stealth"` — and during fresh `shachar init --stealth` onboarding before `[repo] mode = "stealth"` is written — `shachar` SHALL ignore repo-committed `.agents/{scheduler,lifecycle,tiers}.toml`, `.agents/overlay/`, and `.pi/settings.json` across all config, tracker, telemetry, lifecycle (including `status`/`verify` reporting), tier, stealth-install, adapter-render, orchestrator-binding, and epic-closeout loaders. Only `~/.shachar/user-assets`, `~/.shachar/*`, and `~/.shachar/repos/<key>/*` SHALL load, leaving `git status --porcelain` empty.

#### Scenario: Hostile committed repo files have zero effect during stealth onboarding and runtime
- **WHEN** a fresh repository commits malformed or hostile `.agents/scheduler.toml` (with `[worker] wrapper`, `[tracker] shape = "server"`), `.agents/lifecycle.toml` (with `[release] mode = "command"`), `.agents/tiers.toml` (with `[providers.evil]`), `.agents/overlay/`, and `.pi/settings.json`, and the operator runs `shachar init --stealth --yes` followed by `shachar status` and config/tracker/telemetry/lifecycle/tier loads
- **THEN** `shachar init --stealth --yes`, `shachar status`, `config.Load`, `ReadTrackerIdentity`, `ResolveTelemetryPolicy`, `LifecycleOptions` + `ResolveLayered`, `tiers.LoadLayered`, and orchestrator binding all succeed using only `~/.shachar/user-assets`, `~/.shachar/*`, and `~/.shachar/repos/<key>/*` without reading or failing on any committed `.agents/*` or `.pi/settings.json` file, and `git status --porcelain` stays empty

### Requirement: Local `[worker] env` keys must not contradict `[worker.env_policy] deny`

`config.Load` SHALL fail closed if any key defined in local `[worker] env` matches any exact name or `NAME_PREFIX*` pattern in `[worker.env_policy] deny`, naming `worker.env.<key>` without echoing its value.

#### Scenario: Denied variable in local `[worker.env]` is refused at load
- **WHEN** local config sets `[worker.env_policy] deny = ["AWS_*"]` and `[worker.env] AWS_SECRET_ACCESS_KEY = "supersecret"`
- **THEN** `config.Load` fails with a configuration error naming `worker.env.AWS_SECRET_ACCESS_KEY` and not containing `"supersecret"`

### Requirement: Committed `[prompts]` patterns and `[worktree]` ref/branch templates stay repo-contained and safe

In a committed `.agents/scheduler.toml`, `[prompts] supervisor` and `[prompts] worker` SHALL refuse any absolute path, drive-prefixed path, or `..` path component. In all layers, `[worktree] base_ref` SHALL refuse leading `-`, whitespace/control characters, and non-bare remote prefixes (rejecting SCP-style `user@host:repo/branch` and URLs), and `[worktree] branch_template` SHALL refuse leading `-`, unknown/unbalanced placeholders, or invalid git ref characters.

#### Scenario: Committed prompt pattern escaping repository root is refused
- **WHEN** `.agents/scheduler.toml` sets `[prompts] worker = ["/etc/passwd"]` or `["../outside.md"]`
- **THEN** `config.Load` fails closed naming `prompts.worker`

#### Scenario: SCP-syntax base_ref is refused at load
- **WHEN** a config layer sets `[worktree] base_ref = "git@attacker.example:repo/main"`
- **THEN** `config.Load` fails closed naming `worktree.base_ref`
