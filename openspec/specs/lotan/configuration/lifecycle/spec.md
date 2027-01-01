# lotan/configuration/lifecycle Specification

## Purpose
Committable repository lifecycle contracts under `.agents/lifecycle.toml` and multi-layer resolution: `[release]`, `[release.pipeline]`, `[architecture]`, `[ux]`, `[acceptance]`, `[spec_tests]`, `[qa]`, `[devops]`, hooks, and repository modes.

## Requirements
### Requirement: Lifecycle release confirmation table

`lifecycleconfig` SHALL support `[release]` (`mode`: `none` | `release-please` | `workflow` | `command`, `allowed`, `release_pr_merge`: `auto` | `human`, `workflow_name`, `workflows`, `command`, `timeout_minutes` `1..240`). `release.command` and `release.mode = "command"` SHALL be strictly local-only (refused in `.agents/lifecycle.toml` and repo-backed `.lotan/adapters/lifecycle.toml` without echoing the command); `"command"` in `release.allowed` SHALL also be refused in `.agents/lifecycle.toml`.

#### Scenario: Default core lifecycle resolves release mode `none`

- **WHEN** a repository defines no `.agents/lifecycle.toml`
- **THEN** `lifecycleconfig.Resolve` returns `release.mode = "none"`, `release.release_pr_merge = "auto"`, and `release.timeout_minutes = 45` with source `core`

#### Scenario: Repository overrides release mode to `release-please`

- **WHEN** `.agents/lifecycle.toml` sets `[release]` with `mode = "release-please"`, `release_pr_merge = "auto"`, and `workflow_name = "release-please"`
- **THEN** `lifecycleconfig.Resolve` returns those values with source `repo` and `lotan verify` passes

#### Scenario: Committed lifecycle cannot configure command-mode release

- **WHEN** `.agents/lifecycle.toml` or repo-backed `.lotan/adapters/lifecycle.toml` sets `release.mode = "command"` or `release.command = "echo hi"`, or `.agents/lifecycle.toml` includes `"command"` in `release.allowed`
- **THEN** `lifecycleconfig.ResolveLayered` and `ResolveReleaseLayered` fail closed naming the file, the offending key, and `~/.lotan/overlay/repos/<key>/lifecycle.toml`, without echoing the command text

#### Scenario: Home-local lifecycle configures command-mode release

- **WHEN** `~/.lotan/overlay/repos/<key>/lifecycle.toml` (`0600`) sets `[release] mode = "command"` and `command = "probe"`
- **THEN** `lifecycleconfig.ResolveLayered` and `ResolveReleaseLayered` succeed with `release.mode = "command"` and `release.command` sourced from `home-local`

#### Scenario: Workflow mode without workflows is refused

- **WHEN** `.agents/lifecycle.toml` sets `[release]` with `mode = "workflow"` and omits `workflows`
- **THEN** `lifecycleconfig.Resolve` fails naming `release.workflows` and `lotan verify` reports a lifecycle finding

#### Scenario: Out-of-range timeout is refused

- **WHEN** `.agents/lifecycle.toml` sets `[release]` with `timeout_minutes = 0` or `241`
- **THEN** `lifecycleconfig.Resolve` fails naming `release.timeout_minutes`

### Requirement: Per-epic release label narrowing

`lifecycleconfig.Resolve` SHALL accept per-bead `release:<token>` labels: mode tokens (`none`, `release-please`, `workflow`, `command`) SHALL narrow `release.mode` with source `label` only when in `release.allowed`, and merge-policy tokens (`auto`, `human`) SHALL override `release.release_pr_merge` with source `label`. Conflicting mode labels or conflicting merge-policy labels SHALL be refused, while combining one mode label with one merge-policy label SHALL succeed.

#### Scenario: Per-epic `release:human` requires human Release Please merge

- **WHEN** `.agents/lifecycle.toml` sets `mode = "release-please"` and `release_pr_merge = "auto"`, and epic `lotan-abc` carries label `release:human`
- **THEN** `lifecycleconfig.Resolve` returns `release.mode = "release-please"` (source `repo`) and `release.release_pr_merge = "human"` (source `label`)

#### Scenario: Disallowed release mode label is refused

- **WHEN** `.agents/lifecycle.toml` sets `allowed = ["release-please"]` and an epic carries label `release:none`
- **THEN** `lifecycleconfig.Resolve` returns an error stating `release` label `"none"` is not allowed

#### Scenario: Conflicting release policy labels are refused

- **WHEN** an epic carries both `release:auto` and `release:human`
- **THEN** `lifecycleconfig.Resolve` returns a conflicting `release` label error

### Requirement: Extended `lifecycle.toml` review policy, declarative hooks, and multi-layer resolution

`lifecycleconfig` SHALL compose `Core` → `Global` → `Repo` → `HomeLocal` → `Label` with `[review]` (`stance`, `rounds`, `extra_personas`) and `[hooks]` (`pre_intake`, `pre_review`, `pre_pr`, `pre_merge`). Home lifecycle files SHALL open via `fspath.OpenPrivateRegular`. `Repo` SHALL only tighten `Global` `terminal_gate` and `review` (`stance`/`rounds`), while `HomeLocal` retains full override power.

#### Scenario: Multi-layer lifecycle hooks compose across global, repo, and home-local layers
- **WHEN** `~/.lotan/overlay/lifecycle.toml` (`0600`) declares a `pre_intake` `ask` hook and `.agents/lifecycle.toml` declares a `pre_pr` `command` hook and `[review] stance = "enterprise"`
- **THEN** `lifecycleconfig.ResolveLayered` returns both hooks in layer order, `review.stance = "enterprise"`, and defaults `review.rounds = 1` without executing any hook command

#### Scenario: Committed repo lifecycle cannot weaken user-global terminal gate or review policy
- **WHEN** `~/.lotan/overlay/lifecycle.toml` (`0600`) sets `[terminal_gate] default = "draft-pr"`, `[review] stance = "regulated"`, and `rounds = 3`, and `.agents/lifecycle.toml` sets `[terminal_gate] default = "merged-pr"`, `[review] stance = "pragmatic"`, and `rounds = 1`
- **THEN** `lifecycleconfig.ResolveLayered` keeps `terminal_gate = "draft-pr"`, `review.stance = "regulated"`, and `review.rounds = 3` (all sourced from `global`), while a stricter `.agents/lifecycle.toml` (`commit`) or an explicit `~/.lotan/overlay/repos/<key>/lifecycle.toml` override still applies

#### Scenario: Insecure home lifecycle file fails closed
- **WHEN** `~/.lotan/overlay/lifecycle.toml` or `~/.lotan/overlay/repos/<key>/lifecycle.toml` has mode `0644` or is a symlink
- **THEN** `lifecycleconfig.ResolveLayered` fails closed naming the file

### Requirement: Corporate git hygiene, forge, and repository mode tables

`config.Load` SHALL accept `[worktree] epic_branch_template`, `[git]` (`merge_strategy`, `commit_signing`, `signoff`, `co_authored_by`, `pr_title_template`), and `[forge]` (`type`, local-only `host` and `token_env`, and `[forge.review_loop]`). Any remaining `[repo]` table (`mode`) is retired: warned once per layer and ignored, never refused.

#### Scenario: Invalid git or review-loop enum value is refused naming the key
- **WHEN** a config layer sets `[git] merge_strategy = "fast-forward"` or `[forge.review_loop] mode = "always"`
- **THEN** `config.Load` refuses the configuration naming the offending key

#### Scenario: Retired `[repo]` table warns and is ignored
- **WHEN** a config layer sets `[repo] mode = "stealth"`
- **THEN** `config.Load` warns once naming `repo`, ignores the table, and loads the remaining layers normally

### Requirement: Lifecycle architecture documentation table

`.lotan/adapters/lifecycle.toml`, `.agents/lifecycle.toml`, `~/.lotan/overlay/lifecycle.toml`, and `~/.lotan/overlay/repos/<key>/lifecycle.toml` SHALL support an optional `[architecture]` table with `path` (non-empty repository-relative path without leading `/`, `\`, `..` segments, or control characters; default `"ARCHITECTURE.md"`) and optional `guidance` (string; empty string clears lower layers). `lifecycleconfig.ResolveLayered` SHALL merge fields in `Core -> Global -> Repo -> HomeLocal` order with per-field `Source` attribution.

#### Scenario: Default core lifecycle resolves ARCHITECTURE.md with Miro disabled

- **WHEN** a repository defines no `[architecture]` table in `.agents/lifecycle.toml`
- **THEN** `lifecycleconfig.Resolve` returns `architecture.path = "ARCHITECTURE.md"` (source `core`), `architecture.guidance` unset, and `architecture.miro.enabled = false` (source `core`)

#### Scenario: Traversal architecture path is refused

- **WHEN** a layer sets `architecture.path = "../ARCHITECTURE.md"` or an absolute path
- **THEN** `lifecycleconfig.Resolve` fails naming `architecture.path` and `lotan verify` reports a lifecycle finding

### Requirement: Lifecycle architecture Miro board table

`[architecture]` SHALL accept an optional `[architecture.miro]` table with `enabled` (bool, default `false`), `mode` (`"shared-board"` | `"per-repo"`), `board_url` (absolute `https` URL with host and no userinfo or control characters), and `section` (non-empty single-line string). When effective `enabled` is `true`, `mode` and `board_url` SHALL be required; `section` SHALL be required for `"shared-board"` and refused if non-empty for `"per-repo"`. Violations SHALL fail load naming the key.

#### Scenario: Repository configures shared-board Miro sync

- **WHEN** `.agents/lifecycle.toml` sets `[architecture]` with `path = "ARCHITECTURE.md"`, non-empty `guidance`, and `[architecture.miro]` with `enabled = true`, `mode = "shared-board"`, `board_url = "https://miro.com/app/board/uXjVEDAiQ5U=/"`, and `section = "lotan"`
- **THEN** `lifecycleconfig.Resolve` returns those values with source `repo` and `lotan verify` passes

#### Scenario: Home-local layer disables Miro over repository config

- **WHEN** `.agents/lifecycle.toml` enables Miro with `mode = "shared-board"`, `board_url`, and `section`, and `~/.lotan/overlay/repos/<key>/lifecycle.toml` sets `[architecture.miro] enabled = false`
- **THEN** `lifecycleconfig.ResolveLayered` returns `architecture.miro.enabled = false` with source `home-local`

#### Scenario: Shared-board mode without section is refused

- **WHEN** a layer sets `[architecture.miro]` with `enabled = true`, `mode = "shared-board"`, and a valid `board_url` but omits `section`
- **THEN** `lifecycleconfig.Resolve` fails naming `architecture.miro.section` and `lotan verify` reports a lifecycle finding

#### Scenario: Per-repo mode with non-empty section is refused

- **WHEN** a layer sets `[architecture.miro]` with `enabled = true`, `mode = "per-repo"`, a valid `board_url`, and `section = "lotan"`
- **THEN** `lifecycleconfig.Resolve` fails naming `architecture.miro.section`

#### Scenario: Non-HTTPS Miro board URL is refused

- **WHEN** a layer sets `architecture.miro.board_url = "http://miro.com/app/board/x/"`
- **THEN** `lifecycleconfig.Resolve` fails naming `architecture.miro.board_url`

### Requirement: Lifecycle UX table fields and layering

The core, committed, user-global and per-repository user `lifecycle.toml` files SHALL accept an optional `[ux]` table (`surface`, `paths`, `guidance`, `preview_command`, `preview_url`, `verify_command`, `screenshot_dir`). Global is `~/.lotan/overlay/lifecycle.toml` and HomeLocal is `~/.lotan/overlay/repos/<key>/lifecycle.toml`. `ResolveLayered` SHALL merge fields `Core -> Global -> Repo -> HomeLocal` with per-field `Source`, default unset fields to `core`, and never execute commands.

#### Scenario: Absent UX table resolves inactive core defaults

- **WHEN** no layer defines `[ux]`
- **THEN** `lifecycleconfig.ResolveLayered` returns `ux.surface = nil`, `ux.paths = []`, and nil optional strings with `source = "core"`, adding no `ux-designer` entry to `package_owners`

#### Scenario: Home-local layer overrides or clears repo UX fields

- **WHEN** `.agents/lifecycle.toml` sets `ux.surface = "web"`, `ux.paths = ["internal/hubui/"]`, `ux.preview_url = "http://127.0.0.1:4173"` and `ux.guidance = "repo"`, and `~/.lotan/overlay/repos/<key>/lifecycle.toml` sets `ux.preview_url = "http://127.0.0.1:5173"` and `ux.guidance = ""`
- **THEN** `lifecycleconfig.ResolveLayered` returns `ux.preview_url = "http://127.0.0.1:5173"` (`source = "home-local"`) and `ux.guidance = nil` (`source = "home-local"`)

### Requirement: Lifecycle UX table validation

`ux.surface` SHALL accept `"web"`, `"native"`, `"tui"`, or `"hybrid"` and SHALL be required when `ux.paths` is non-empty. `ux.verify_command` SHALL be required when `ux.paths` is non-empty and `ux.surface` is `"native"`, `"tui"`, or `"hybrid"`. `ux.paths` and `ux.screenshot_dir` SHALL be clean relative paths, and `ux.preview_url` SHALL be an absolute `http://` or `https://` URL with host and no userinfo. Invalid fields SHALL fail load naming `ux.<key>`.

#### Scenario: Native desktop repository without verify_command is refused

- **WHEN** `.agents/lifecycle.toml` sets `[ux]` with `surface = "native"` and `paths = ["crates/ui/"]` but omits `verify_command`
- **THEN** `lifecycleconfig.ResolveLayered` fails naming `ux.verify_command` and `lotan verify` reports a lifecycle finding

#### Scenario: Paths without surface is refused

- **WHEN** a layer sets `[ux]` with `paths = ["web/"]` and no layer sets `ux.surface`
- **THEN** `lifecycleconfig.ResolveLayered` fails naming `ux.surface`

#### Scenario: Invalid path, URL, or surface is refused naming the key

- **WHEN** a layer sets `ux.surface = "mobile"`, `ux.paths = ["../web/"]`, `ux.preview_url = "ftp://localhost:3000"`, or `ux.screenshot_dir = "/tmp/shots"`
- **THEN** `lifecycleconfig.ResolveLayered` fails naming the offending `ux.<key>`

### Requirement: Lifecycle UX `package_owners` binding and clash refusal

When effective `ux.paths` is non-empty, `lifecycleconfig.ResolveLayered` SHALL append `{persona: "ux-designer", engineer_tier: "none", paths: ux.paths.value, source: ux.paths.source}` to `package_owners`. If a user overlay manifest (`~/.lotan/overlay/overlay.toml` or `~/.lotan/overlay/repos/<key>/overlay.toml`) also registers a `package_owner = true` persona named `ux-designer`, resolution SHALL refuse the duplicate owner registration. A committed `.agents/overlay/overlay.toml` is never read, so it registers no owner.

#### Scenario: Web repository binds `ux-designer` package ownership

- **WHEN** `.agents/lifecycle.toml` sets `[ux]` with `surface = "web"` and `paths = ["internal/hubui/"]`
- **THEN** `lifecycleconfig.ResolveLayered` includes `{persona: "ux-designer", engineer_tier: "none", paths: ["internal/hubui/"], source: "repo"}` in `package_owners`

#### Scenario: Duplicate ux-designer owner between `[ux]` and overlay manifest is refused

- **WHEN** `.agents/lifecycle.toml` sets `[ux]` with `surface = "web"` and `paths = ["web/"]` and `~/.lotan/overlay/overlay.toml` declares `[personas.ux-designer]` with `package_owner = true`
- **THEN** `lifecycleconfig.ResolveLayered` returns an error naming the duplicate `ux-designer` package owner

### Requirement: Lifecycle `[acceptance]` table fields, defaults, and layering

The core, committed, user-global (`~/.lotan/overlay/lifecycle.toml`) and per-repository user lifecycle files SHALL accept an optional `[acceptance]` table with `mode` (`"required"` default, or `"off"`) and `max_remediation_rounds` (integer `0..5`, default `2`). `lifecycleconfig.ResolveLayered` SHALL merge fields in `Core -> Global -> Repo -> HomeLocal` order with per-field `Source` attribution and refuse unknown keys or out-of-range values naming `acceptance.<key>`.

#### Scenario: Absent `[acceptance]` table resolves default-on core policy

- **WHEN** no lifecycle layer overrides `[acceptance]`
- **THEN** `lifecycleconfig.ResolveLayered` returns `acceptance.mode = "required"` and `acceptance.max_remediation_rounds = 2` with `source = "core"`

#### Scenario: Invalid `[acceptance]` values fail closed naming the key

- **WHEN** a lifecycle layer sets `acceptance.mode = "advisory"` or `acceptance.max_remediation_rounds = 9`
- **THEN** `lifecycleconfig.ResolveLayered` fails with an error naming `acceptance.mode` or `acceptance.max_remediation_rounds`

### Requirement: Lifecycle `[spec_tests]` table fields, validation, and layering

Lifecycle layers (`Core -> Global -> Repo -> HomeLocal`) SHALL accept an optional `[spec_tests]` table (`enabled`, `spec_glob` defaulting to `"openspec/specs/**/spec.md"`, `test_globs`, optional single-line data-only `run_command` and `check_command`, `coverage_mode`, `require_every_spec`, and optional repo-relative `waiver_file`). Resolution SHALL never execute `run_command` or `check_command`, validate clean repo-relative paths, and refuse `enabled = true` when effective `test_globs` is empty.

#### Scenario: Enabled `[spec_tests]` without `test_globs` is refused

- **WHEN** `.agents/lifecycle.toml` sets `[spec_tests] enabled = true` and omits or empties `test_globs`
- **THEN** `lifecycleconfig.ResolveLayered` fails naming `spec_tests.test_globs` and `lotan verify` reports a lifecycle finding

#### Scenario: Valid `[spec_tests]` declaration resolves layered policy

- **WHEN** `.agents/lifecycle.toml` configures `[spec_tests]` with `enabled = true`, `spec_glob = "openspec/specs/lotan/**/spec.md"`, `test_globs = ["internal/itest/**/*_test.go"]`, `run_command = "mise run go:test:it"`, `coverage_mode = "diff"`, `require_every_spec = true`, and `waiver_file = ".agents/spec-waivers.toml"`
- **THEN** `lifecycleconfig.ResolveLayered` resolves every field with `source = "repo"` and never executes `run_command`

#### Scenario: Local overlay configures `check_command` for a standalone Python checker

- **WHEN** `~/.lotan/overlay/repos/<key>/lifecycle.toml` sets `[spec_tests] check_command = "python3 scripts/spec_check.py"`
- **THEN** `lifecycleconfig.ResolveSpecTestsLayered` resolves `check_command` with `source = "home-local"` without executing it
- **AND** setting `check_command = ""` in a higher layer clears it, while a multiline value is refused

### Requirement: Optional `.agents/spec-standards.toml` repository standards overlay

Repositories MAY commit `.agents/spec-standards.toml` (or pass `--standards <file>`) to tighten `[limits]`, promote advisory spec rules to `error`, suppress unlocked warnings, or configure `waiver_categories`. Loading SHALL fail closed with exit `2` on unknown keys, invalid category tokens, negative limits, or any attempt to weaken a `locked = true` invariant.

#### Scenario: Overlay customizes waiver categories and promotes warnings without relaxing locks

- **WHEN** `.agents/spec-standards.toml` configures custom `waiver_categories` and promotes `rfc2119-keyword` to `error`
- **THEN** `lotan spec audit` applies the customized categories and fails on missing RFC 2119 keywords
- **AND** an overlay attempting to suppress or downgrade a locked rule such as `sections-required` is refused with exit `2`

### Requirement: Misplaced lifecycle tables in a configuration layer are reported

When a configuration layer (`config.toml` or `.agents/lotan.toml`) defines a lifecycle-owned top-level table, loading SHALL warn once per layer, naming the table and `lifecycle.toml`, and SHALL still load. The lifecycle-owned tables are:
`quality_gates`, `prepare`, `terminal_gate`, `handoff`, `deploy_adapter`, `security_trigger`, `package_owners`, `review`, `hooks`, `release`, `acceptance`, `spec_tests`, `architecture`, `ux`.

`lotan verify` SHALL report the same as a finding.

#### Scenario: `[ux]` in the committed policy

- **WHEN** `.agents/lotan.toml` holds a `[ux]` table
- **THEN** `lotan config` loads with one warning naming `ux` and `.agents/lifecycle.toml`, and `lotan verify` exits `1` with that finding

### Requirement: Committable data-only lifecycle [qa] verification contract

`lifecycleconfig` SHALL resolve an optional `[qa]` table (`enabled`, `paths`, `probe_command`, `setup_command`, `preview_url`, `max_probes`, `timeout_seconds`, `guidance`) across `Core -> Global -> Repo -> HomeLocal`, rejecting unknown keys, path traversal, or `enabled = true` without valid `paths`. Configured commands SHALL be pure data executed strictly inside worker OS sandboxes and MUST NEVER run in `lifecycleconfig` or on `lotan-server`.

#### Scenario: Valid [qa] policy resolves across layers without executing commands
- **WHEN** `.agents/lifecycle.toml` sets `[qa] enabled = true`, `paths = ["internal/"]`, and `probe_command = "go test ./..."`
- **THEN** `lifecycleconfig.ResolveLayered` resolves the effective `[qa]` policy with `repo` source attribution and executes no command

#### Scenario: Invalid [qa] paths or enabled without paths fails closed
- **WHEN** a lifecycle layer sets `[qa] enabled = true` with `paths = []` or `paths = ["../escape"]`
- **THEN** lifecycle resolution refuses the file with an error naming the invalid `qa.*` key

### Requirement: Committable data-only `[release.pipeline]` lifecycle table

`.agents/lifecycle.toml` SHALL support an optional `[release.pipeline]` table layered `Core -> Global -> Repo -> HomeLocal` declaring `archetype` (`versioned-artifact`, `staged-monorepo`, or `continuous-gitops`), hard RC caps (`deterministic_timeout_minutes` `1..20`, `agentic_timeout_minutes` `1..15`, `max_rc_cycles` `1..2`), `staging_required_for`, `golden_dataset_dir`, Tier A/B bounds, and repo-relative `risk_paths`. `staging_required_for` SHALL drive a plan's staging requirement: omitted keeps the built-in solo-train and hub-surface default, an explicit `[]` never requires staging, and a non-empty list requires it only for the listed tokens. It SHALL remain strictly data-only with zero commands, URLs, or secrets.

#### Scenario: Invalid caps or unsafe risk paths in `[release.pipeline]` fail validation closed

- **WHEN** a repository sets `deterministic_timeout_minutes = 30`, `max_rc_cycles = 5`, or a `../` path under `[release.pipeline.risk_paths]`
- **THEN** lifecycle config loading refuses the configuration naming the offending key

### Requirement: Committable numeric-only lifecycle devops SLOs and local-only supervisor devops policy

`lifecycle.toml` SHALL support a committable `[devops]` table layered across `Core`, `Global`, `Repo`, and `HomeLocal` holding strictly numeric SLO targets and `<= 32` workflow/suite entries, with zero commands, URLs, paths, or secrets. Operational polling, retention, bead caps, cooldowns, CPD sensitivity, and ingest credentials SHALL live only in local-only `[supervisor.devops]` (refused in `.agents/lotan.toml`) and trusted `--supervisor-config`.

#### Scenario: Committed `[devops]` table enforces bounds and rejects operational or secret keys

- **WHEN** `.agents/lifecycle.toml` sets `[devops]` with `ci_wall_p90_seconds < ci_wall_p50_seconds`, more than 32 suites, or an unknown key
- **THEN** lifecycle validation fails closed naming the offending key
- **AND** valid numeric `[devops]` settings resolve via `ResolveDevOpsLayered` and bare-mirror `ParseDevOpsFromTOML` without executing any command

#### Scenario: `[supervisor.devops]` is refused in the committed configuration layer

- **WHEN** `.agents/lotan.toml` declares a `[supervisor.devops]` table
- **THEN** configuration loading refuses the committed file before decode

#### Scenario: `--supervisor-config` fails closed when `[flows.devops]` lacks a required server forge

- **WHEN** `lotan-server serve` starts with `[flows.devops] enabled = true` (default `github_poll = true`) and no `[forge]` or `--forge-*` configuration, or with both `secret_file` and `secret_env` on `[devops.ingest."owner/repo"]`
- **THEN** `lotan-server` refuses to start and exits with code `2`
