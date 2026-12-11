# shachar/configuration Specification Delta

## ADDED Requirements

### Requirement: Lifecycle release confirmation table

`.shachar/adapters/lifecycle.toml` and `.agents/lifecycle.toml` SHALL support `[release]` (`mode`: `none` | `release-please` | `workflow` | `command`, default `none`; `allowed`; `release_pr_merge`: `auto` | `human`, default `auto`; `workflow_name`; `workflows`; `command`; `timeout_minutes` `1..240`, default `45`). `Resolve` SHALL validate without running `command`, and `shachar verify` SHALL surface errors.

#### Scenario: Default core lifecycle resolves release mode `none`

- **WHEN** a repository defines no `.agents/lifecycle.toml`
- **THEN** `lifecycleconfig.Resolve` returns `release.mode = "none"`, `release.release_pr_merge = "auto"`, and `release.timeout_minutes = 45` with source `core`

#### Scenario: Repository overrides release mode to `release-please`

- **WHEN** `.agents/lifecycle.toml` sets `[release]` with `mode = "release-please"`, `release_pr_merge = "auto"`, and `workflow_name = "release-please"`
- **THEN** `lifecycleconfig.Resolve` returns those values with source `repo` and `shachar verify` passes

#### Scenario: Workflow mode without workflows is refused

- **WHEN** `.agents/lifecycle.toml` sets `[release]` with `mode = "workflow"` and omits `workflows`
- **THEN** `lifecycleconfig.Resolve` fails naming `release.workflows` and `shachar verify` reports a lifecycle finding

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
