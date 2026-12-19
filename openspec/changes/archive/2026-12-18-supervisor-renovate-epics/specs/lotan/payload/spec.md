# lotan/payload Specification Delta

## ADDED Requirements

### Requirement: Optional hidden Renovate watch supervisor skill
The core payload SHALL include `.lotan/skills/lotan-supervisor-renovate.md` with `disable-model-invocation: true` (rendered to `.agents/skills/lotan-supervisor-renovate/SKILL.md` with `disable-model-invocation: true`, adding 0 bytes to passive session context). `.lotan/skills/lotan-supervisor.md` SHALL load `./lotan-supervisor-renovate.md` only when `lotan --repo <root> supervisor renovate --json` reports `active: true`.

#### Scenario: Disabled Renovate watch adds zero passive context and never activates
- **WHEN** `[supervisor.renovate]` is not enabled for a repo
- **THEN** `lotan --repo <root> supervisor renovate --json` reports `active: false`, `.lotan/skills/lotan-supervisor-renovate.md` is not loaded, and `lotan context audit` counts 0 passive bytes for `lotan-supervisor-renovate`

#### Scenario: Active Renovate watch manages rebases, failing checks, and safe merges
- **WHEN** `lotan --repo <root> supervisor renovate --json` reports `active: true`
- **THEN** the supervisor polls open Renovate PRs no more frequently than `poll_interval_minutes`, triggers Renovate's rebase checkbox on conflicts/behind-main before filing beads, files and auto-drains at most one active `no-spec` + `renovate-fix` bead per failing PR pushing to the Renovate PR branch (including major PRs, capped at `max_fix_attempts`), respects `[guardrails]` / `never_unattended`, auto-merges green non-major PRs with `--match-head-commit`, and notifies the human for green major PRs when `auto_merge_majors` is `false`

### Requirement: Unattended research epic closeout without confirmation
`.lotan/skills/lotan-supervisor.md` SHALL close finished research epics without asking human confirmation while respecting `release_pr_merge`: (a) when a finished research epic is held on `openspec/changes/<name>` with no `epic/<id>` branch, spawn a single-flight background `release-mechanic` subagent to open, drive green, and merge an OpenSpec archive PR on `main` so the scheduler closes the epic; and (b) when a finished non-drained research epic has all children closed and any `openspec_change` archived on `origin/main`, close the epic directly via `bd close`.

#### Scenario: Research epic held on active OpenSpec without an epic branch
- **WHEN** all child beads of a research epic are closed, no `epic/<id>` branch exists ahead of `origin/main`, and the scheduler holds the epic on active `openspec/changes/<name>/`
- **THEN** the supervisor spawns a single-flight background `release-mechanic` subagent without human confirmation to archive `openspec/changes/<name>/` via PR on `main` (escalating `delta-spec-unsynced` to `technical-writer` rather than blindly skipping spec sync), allowing the scheduler to close the epic

#### Scenario: Non-drained finished research epic is closed automatically
- **WHEN** an open research epic (`metadata.openspec_change` present) is not in an active drain, all its children are closed, and its OpenSpec change is archived on `origin/main`
- **THEN** the supervisor closes the epic via `bd close` without asking human confirmation
