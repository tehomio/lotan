# lotan/payload/bundled-suites Specification

## Purpose
Bundled skills, workflows, formulas, personas, and helper scripts shipped inside the embedded payload: supervisor plugins, epic acceptance, QA/AppSec/DevOps, context/spec suites, session handoff, and Vault guidance.

## Requirements
### Requirement: Optional hidden Renovate watch supervisor skill
The core payload SHALL include `.lotan/skills/lotan-supervisor-renovate.md` with `disable-model-invocation: true` (rendered to `.agents/skills/lotan-supervisor-renovate/SKILL.md` with `disable-model-invocation: true`, adding 0 bytes to passive session context). `.lotan/skills/lotan-supervisor.md` SHALL load `./lotan-supervisor-renovate.md` only when `lotan --repo <root> supervisor renovate --json` reports `active: true`.

#### Scenario: Disabled Renovate watch adds zero passive context and never activates
- **WHEN** `[supervisor.renovate]` is not enabled for a repo
- **THEN** `lotan --repo <root> supervisor renovate --json` reports `active: false`, `.lotan/skills/lotan-supervisor-renovate.md` is not loaded, and `lotan context audit` counts 0 passive bytes for `lotan-supervisor-renovate`

#### Scenario: Active Renovate watch manages rebases, failing checks, and safe merges
- **WHEN** `lotan --repo <root> supervisor renovate --json` reports `active: true`
- **THEN** the supervisor polls open Renovate PRs no more frequently than `poll_interval_minutes`, triggers Renovate's rebase checkbox only on merge conflicts (`CONFLICTING`/`DIRTY`, never on `BEHIND` alone) before filing beads, files and auto-drains at most one active `no-spec` + `renovate-fix` + `gate:ready-pr` bead per failing PR pushing to the Renovate PR branch without merging (including major PRs, capped at `max_fix_attempts`), respects `[guardrails]` / `never_unattended`, holds merges while a rollout, soak, or deploy/release hold is active (consulting hub hold state when connected and failing closed for deploy-on-merge repositories when no hold source is readable), auto-merges green non-major PRs with `--match-head-commit`, and requires human approval for green major PRs when `auto_merge_majors` is `false` or unless the repository does not deploy on merge and every changed file is a recognised library-dependency manifest/lockfile with no stateful/live component match

### Requirement: Unattended research epic closeout without confirmation
`.lotan/skills/lotan-supervisor.md` SHALL close finished research epics without asking human confirmation while respecting `release_pr_merge`: (a) when a finished research epic is held on `openspec/changes/<name>` with no `epic/<id>` branch, spawn a single-flight background `release-mechanic` subagent to open, drive green, and merge an OpenSpec archive PR on `main` so the scheduler closes the epic; and (b) when a finished non-drained research epic has all children closed and any `openspec_change` archived on `origin/main`, close the epic directly via `bd close`.

#### Scenario: Research epic held on active OpenSpec without an epic branch
- **WHEN** all child beads of a research epic are closed, no `epic/<id>` branch exists ahead of `origin/main`, and the scheduler holds the epic on active `openspec/changes/<name>/`
- **THEN** the supervisor spawns a single-flight background `release-mechanic` subagent without human confirmation to archive `openspec/changes/<name>/` via PR on `main` (escalating `delta-spec-unsynced` to `technical-writer` rather than blindly skipping spec sync), allowing the scheduler to close the epic

#### Scenario: Non-drained finished research epic is closed automatically
- **WHEN** an open research epic (`metadata.openspec_change` present) is not in an active drain, all its children are closed, and its OpenSpec change is archived on `origin/main`
- **THEN** the supervisor closes the epic via `bd close` without asking human confirmation

### Requirement: Five extracted hidden built-in supervisor plugin skills
The embedded payload SHALL carry five additional hidden skills (`lotan-supervisor-closeout.md`, `lotan-supervisor-deploy.md`, `lotan-supervisor-self-release.md`, `lotan-supervisor-vault.md`, `lotan-supervisor-host-hygiene.md`) under `.lotan/skills/`, each with `disable-model-invocation: true`, canonical XML sections, and body ≤ 250 lines. Adapter rendering SHALL propagate `disable-model-invocation: true` so all seven built-in plugin skills add 0 passive context bytes.

#### Scenario: All seven built-in plugin skills render hidden and pass skill and context lints
- **WHEN** `mise run go:adapters:render`, `mise run go:skills:lint`, and `mise run go:context:lint` run on the repository
- **THEN** all seven `.agents/skills/lotan-supervisor-*/SKILL.md` wrappers carry `disable-model-invocation: true`, contribute 0 passive context bytes, and pass skill and context lints with zero errors

### Requirement: Unified plugin gate and slimmed `lotan-supervisor` core skill
`.lotan/skills/lotan-supervisor.md` SHALL stay within the 250-line target body budget by keeping only core floor-manager responsibilities and gating all built-in and custom plugins behind `lotan supervisor plugins --json`. It SHALL load a plugin's skill only when `active: true`, skip every inactive plugin, and soft-refresh in place without resetting context on supervisor skill updates.

#### Scenario: Unconfigured repository loads zero supervisor plugin skills
- **WHEN** a supervisor starts in a repository where `lotan supervisor plugins --json` reports `active: false` for every plugin
- **THEN** `lotan-supervisor` runs only its core unblock, watching, heartbeat, and status loop and loads none of the built-in or custom plugin skills

### Requirement: Bundled hidden secondary skill `lotan-supervisor-alerts`
The embedded payload SHALL carry `.lotan/skills/lotan-supervisor-alerts.md` with YAML frontmatter `disable-model-invocation: true` and its one-hop provider reference `.lotan/skills/lotan-supervisor-alerts/references/discord-mcp.md`. Adapter rendering SHALL propagate `disable-model-invocation: true` to `.agents/skills/lotan-supervisor-alerts/SKILL.md` so it adds 0 bytes to passive session context and is never auto-triggered by models.

#### Scenario: Rendered wrapper preserves hidden invocation and passes skill and context lints
- **WHEN** `adapters.Render` renders the embedded payload and `lotan skill lint` and `lotan context audit` run on the repository
- **THEN** `.agents/skills/lotan-supervisor-alerts/SKILL.md` carries `disable-model-invocation: true`, `.lotan/skills/lotan-supervisor-alerts/references/discord-mcp.md` is linked directly in one hop from `.lotan/skills/lotan-supervisor-alerts.md`, and `lotan context audit` counts 0 passive bytes for `lotan-supervisor-alerts`

### Requirement: Runtime-gated alert-watch loading and soft refresh in `lotan-supervisor`
`.lotan/skills/lotan-supervisor.md` SHALL gate loading `./lotan-supervisor-alerts.md` on `lotan supervisor alerts --json` reporting `enabled: true` and `active: true`, SHALL contain zero hardcoded MCP server names or channel patterns, and SHALL instruct a soft in-place refresh (re-reading skills and re-checking config without resetting context) on supervisor skill updates.

#### Scenario: Unconfigured repository never loads alert-watch skill
- **WHEN** a supervisor starts in a repository where `lotan supervisor alerts --json` reports `active: false`
- **THEN** `lotan-supervisor` skips alert watching and does not read `./lotan-supervisor-alerts.md`

### Requirement: Hidden `lotan-supervisor-unblock` plugin skill and exception-handler posture
The embedded payload SHALL include `.lotan/skills/lotan-supervisor-unblock.md` with `disable-model-invocation: true` (0 passive context bytes), and the built-in supervisor plugin skills SHALL document handling structured `lotan.supervisor.wake/v1` exceptions emitted by `internal/supervisorflows` when running under `lotan supervisor run`.

#### Scenario: `lotan-supervisor-unblock` adds zero passive context bytes
- **WHEN** `mise run go:adapters:render` and `mise run go:context:lint` run on the payload skills
- **THEN** `lotan-supervisor-unblock` renders with `disable-model-invocation: true` and contributes `0` passive context bytes

### Requirement: Payload bundles `lotan-epic-acceptance` workflow, formula, and per-bead scope-integrity rules

The embedded payload SHALL bundle `.lotan/workflows/lotan-epic-acceptance.md` (rendered with `disable-model-invocation: true`, adding zero passive context bytes) and `.beads/formulas/lotan-epic-acceptance.formula.toml` orchestrating read-only `plan-architect` and `sdet` audits, excluding `.lotan/workflows/lotan-epic-acceptance/{evals,tests}/` from `payload.tar.gz`. Core implementer personas (`junior-engineer`, `mid-engineer`, `senior-engineer`), review assets (`review-senior-engineer`, `lotan-hygiene-review`, `lotan-build`, Build formulas), and PR assets (`lotan-pull-request`, `release-mechanic`) SHALL enforce three-stage per-bead scope integrity: forbidding silent scope narrowing, classifying omitted criteria or unapproved deferrals as blocking `must-fix`, requiring a `Scope check` section in PR bodies, and forbidding unresolved scope deferrals in `Advisory notes`.

#### Scenario: Payload bundles acceptance workflow and formula while excluding its eval subtree

- **WHEN** `payload.tar.gz` is generated from the source tree
- **THEN** it contains `.lotan/workflows/lotan-epic-acceptance.md` and `.beads/formulas/lotan-epic-acceptance.formula.toml`
- **AND** `.lotan/workflows/lotan-epic-acceptance/evals/` and `tests/` are excluded from the archive and ignored by `lotan verify`

### Requirement: Bundled thin-mode supervisor skills implement active LLM unblocker and judge parity

The six bundled supervisor skills (`lotan-supervisor`, `unblock`, `deploy`, `closeout`, `alerts`, `vault`) SHALL verify wakes and worker questions via an isolated read-only `capable`-tier diagnostic subagent (read-only host tools, Hub read verbs, and ACP MCPs; zero mutations or secret reads), execute all mutations via governed server verbs, apply the 3-way judge, and manage `"triaging"` SLAs.

#### Scenario: Supervisor verifies a false worker claim, files and drains root-cause fix beads, and suppresses operator paging

- **WHEN** a thin supervisor receives a worker `lotan ask` or `deploy-failed` wake claiming a missing Vault secret while live evidence shows the secret exists and a repository config/image bug caused the failure
- **THEN** the supervisor delegates read-only diagnosis, does not echo the unverified claim to the operator, files and drains deduplicated bug fix bead(s), wires `--dep <fix>:blocks` and parks the blocked bead, answers the worker, and resolves or parks the `"triaging"` escalation without paging the operator

### Requirement: The payload and user renders carry the `context-*` suite and `frontier-research-update`

The embedded payload SHALL carry `.lotan/skills/lotan-context-{author,create,audit,test,eval}.md` and `.lotan/skills/lotan-frontier-research-update.md`. The user and repository renders SHALL carry a wrapper for every core skill. Only the `*-author` lifecycle routers (`lotan-skill-author`, `lotan-persona-author`, `lotan-context-author`, `lotan-spec-author`) are passively advertised; all other lifecycle wrappers carry `disable-model-invocation: true`.

#### Scenario: The user render writes every lifecycle wrapper

- **WHEN** `lotan init --yes` runs
- **THEN** `~/.lotan/user-assets/rendered/.agents/skills/<name>/SKILL.md` exists for every lifecycle skill in `adapters.UserScopeSkills`, carrying `disable-model-invocation: true` on `lotan-context-{create,audit,test,eval}` and `lotan-frontier-research-update` and omitting it on `lotan-context-author`

### Requirement: The payload and renders carry the `lotan-spec-*` suite and standalone `spec_check.py`

The embedded payload SHALL bundle `.lotan/skills/lotan-spec-{author,create,audit,enforce}.md` (excluding their `evals/` and `tests/` directories) and `.lotan/scripts/spec_check.py`. User and repository renders SHALL include wrappers for all four skills in `adapters.UserScopeSkills`, with `lotan-spec-author` passively advertised and `lotan-spec-{create,audit,enforce}` carrying `disable-model-invocation: true`.

#### Scenario: User-scope install publishes all 20 lifecycle skills and `spec_check.py`

- **WHEN** `lotan init --yes` installs the user core and renders user-scope adapters
- **THEN** `~/.lotan/user-assets/.lotan/scripts/spec_check.py` exists and all four `lotan-spec-*` wrappers render under `~/.lotan/user-assets/rendered/.agents/skills/`
- **AND** only the four `*-author` routers omit `disable-model-invocation: true` while `lotan-spec-{create,audit,enforce}` carry it

### Requirement: Bundled qa-breaker review persona with audited shell-review isolation
Payload SHALL bundle `.lotan/personas/qa-breaker.md` (`role = "review"`) across Pi, Claude, Codex, and Agy. Pi/Claude SHALL mask edit/write/spawn while keeping shell; Agy SHALL grant `run_command` only via `review_shell` while masking canonical and legacy write/edit/spawn tools (`write_file`, `edit_file`, `write_to_file`, `replace_file_content`, `invoke_subagent`), verified by `personaaudit`. `qa-breaker` MUST receive only specs, public interfaces, and git diff, and leave a clean tree.

#### Scenario: qa-breaker renders safely across all harnesses while other reviewers stay shell-masked on Agy
- **WHEN** `mise run go:adapters:render` and `mise run go:personas:lint` run
- **THEN** `qa-breaker` masks `edit`/`write` on Pi/Claude and receives `run_command` without `write_file`/`edit_file`/`write_to_file`/`replace_file_content`/`invoke_subagent` on Agy
- **AND** granting `run_command` to any review persona not declared in `review_shell` fails `personaaudit`

### Requirement: Bundled QA verification, defect-fix, retro, and supervisor-defects skills and Build qa-verify gate

Payload SHALL bundle `lotan-qa-verify` plus hidden skills `lotan-supervisor-defects`, `lotan-defect-fix`, and `lotan-defect-retro` (`disable-model-invocation: true`, with `evals/` excluded from `payload.tar.gz`). `lotan-build` and `lotan-build-direct` SHALL add a path-triggered `qa-verify` step (fast no-op `qa_changed=false` when `[qa]` paths are untouched) and enforce the `defect:repro-required` red-first gate. Skill edits MUST pass `lotan skill eval`.

#### Scenario: Build qa-verify fast no-ops on untouched paths and blocks on broken invariant
- **WHEN** a Build branch touches no path matching `[qa] paths` (or `[qa] enabled = false`)
- **THEN** `qa-verify` closes immediately recording `qa_changed=false` with zero subagent spawn
- **AND** when a `[qa]` path changes, `qa-breaker` runs with isolated context and any broken invariant blocks merge until fixed and verified

#### Scenario: Runtime defect bead without deterministic repro fails closed
- **WHEN** a Build run claims a bead labelled `defect:repro-required` and cannot reproduce the failure deterministically from sanitized telemetry
- **THEN** the run makes zero production code edits, labels the bead `needs-human`, records an escalation, and stops fail-closed

### Requirement: Epic acceptance runs required path-triggered `lotan-qa-verify` step

`.lotan/workflows/lotan-epic-acceptance.md` and `.beads/formulas/lotan-epic-acceptance.formula.toml` SHALL include a required `qa-verify` step (read-only, feeding `emit-report`). When `lifecycle.qa` is absent, `qa.enabled.value` is `false`, `qa.paths.value` is empty, or no path in the epic diff (`<base>...HEAD`) matches a `qa.paths.value` prefix, `qa-verify` SHALL fast no-op (`qa_changed=false`), spawn nothing, and record a `qa-verify` check with `status: "skip"` in `lotan.epic.acceptance.report/v1`. Otherwise `qa-verify` SHALL run `lotan-qa-verify` via `qa-breaker` with a strictly isolated brief (zero builder transcripts or plans), verify `git status --porcelain` stays clean, and report confirmed `must-fix` findings (or a dirty worktree / probe blocker) as `qa-verify` check `status: "fail"` with `blocking` gaps in the acceptance report without mutating the repository.

#### Scenario: Epic acceptance with `[qa]` enabled and matching paths runs `lotan-qa-verify` and reports findings
- **WHEN** an epic acceptance run evaluates an epic branch whose diff touches a configured `[qa] paths` prefix with `[qa] enabled = true`
- **THEN** `qa-verify` runs `lotan-qa-verify` via `qa-breaker` with a strictly isolated brief
- **AND** `emit-report` records `qa-verify` check `status: "pass"` when zero `must-fix` findings occur, or `status: "fail"` with each confirmed finding emitted as a `blocking` gap (with owning engineer persona and evidence) without editing repo files or creating beads

#### Scenario: Epic acceptance with `[qa]` disabled or untouched paths records a skip
- **WHEN** `lifecycle.qa` is absent, `[qa] enabled = false`, `[qa] paths` is empty, or no path in the epic diff matches a `[qa] paths` prefix
- **THEN** `qa-verify` closes immediately recording `qa_changed=false` with zero subagent spawn
- **AND** `emit-report` includes a `qa-verify` check with `status: "skip"` in `lotan.epic.acceptance.report/v1`

#### Scenario: Epic acceptance `qa-verify` fails closed if the acceptance worktree becomes dirty
- **WHEN** `git status --porcelain` changes after `qa-breaker` exits during epic acceptance
- **THEN** `qa-verify` fails closed, recording `qa-verify` check `status: "fail"` and a `blocking` gap so `emit-report` emits `verdict: "fail"` without modifying or cleaning repository files

### Requirement: Bundled hidden lotan-supervisor-devops plugin skill and behavioral evals

The embedded payload SHALL include `.lotan/skills/lotan-supervisor-devops.md` rendered with `disable-model-invocation: true` (0 passive bytes), loaded by `lotan-supervisor` only when `devops` is `active: true` or wake `flow: "devops"` arrives. It SHALL delegate confirmed wakes to a read-only `capable`-tier diagnostic subagent before filing/draining bounded `devops-velocity` beads, escalate `needs_human`/guardrailed wakes without draining, never auto-revert, and pass `lotan skill eval`.

#### Scenario: Supervisor handles a confirmed latency regression wake via read-only diagnosis and bounded bead filing

- **WHEN** a thin supervisor receives a `ci-latency-regression` wake with `open_devops_beads < max_open_beads` and `needs_human: false`
- **THEN** it treats `<untrusted-flow-data>` strictly as data, delegates read-only root-cause inspection of `<last_good_sha>..<first_bad_sha>` to a `capable`-tier subagent, and files/drains one deduplicated `devops-velocity` bead via `lotan supervisor bead create`
- **AND** when `needs_human: true` or the fix touches `never_unattended` runner/infra policy, it records an escalation via `lotan supervisor escalation`, labels `needs-human`, and never drains or auto-reverts

### Requirement: Read-only review-appsec persona and bundled security skills
The embedded payload SHALL ship strictly read-only `.lotan/personas/review-appsec.md` (`role = "review"`, zero shell on Agy, Pi `excludeTools = "edit, write, bg_run_pi_attested"`), `.lotan/skills/lotan-appsec-audit.md`, and hidden `.lotan/skills/lotan-supervisor-security.md` (`disable-model-invocation: true`).

#### Scenario: Rendered adapters keep review-appsec strictly read-only
- **WHEN** `mise run go:adapters:render` and `mise run go:personas:lint` run
- **THEN** `review-appsec` has zero edit/write tools on Pi and zero shell/write tools on Agy

### Requirement: Conditional security-trigger AppSec review gate
`review-gate`, `review-verify`, and `lotan-hygiene-review` SHALL spawn `review-appsec` ONLY when the diff matches `lifecycle.security_trigger.value` (fast no-op otherwise), blocking only on concrete exploitable flaws and reporting defense-in-depth hardening as advisory.

#### Scenario: Diff outside security_trigger skips review-appsec with zero spawn
- **WHEN** a Build diff touches no path matching `lifecycle.security_trigger.value`
- **THEN** `review-gate` records `appsec_triggered=false` and does not spawn `review-appsec`

#### Scenario: Diff matching security_trigger runs review-appsec
- **WHEN** a Build diff modifies a path matching `lifecycle.security_trigger.value`
- **THEN** `review-gate` spawns `review-appsec` (blocking on concrete exploitable flaws only) and records advisory notes for hardening

### Requirement: Core `lotan-session-handoff` skill in the payload and every render

The embedded payload SHALL bundle `.lotan/skills/lotan-session-handoff.md` and its one-hop reference `.lotan/skills/lotan-session-handoff/references/template.md` (its `evals/` and `tests/` excluded from the archive). Like every core skill it SHALL render a passively advertised wrapper (no `disable-model-invocation: true`, no lint-first preamble) into the source checkout, the user render and each consumer repository render, so Pi reaches it in every directory through the rendered skill suite. The user scope SHALL also install its `agy` plugin wrapper.

#### Scenario: Every render carries the handoff wrapper

- **WHEN** `lotan init --yes` runs outside a repository, and `mise run go:adapters:render` runs in the source checkout
- **THEN** `~/.lotan/user-assets/rendered/.agents/skills/lotan-session-handoff/SKILL.md` and `.agents/skills/lotan-session-handoff/SKILL.md` exist carrying `GeneratedMarker` and the skill's own description, neither carries `disable-model-invocation: true` nor the `lotan skill lint` preamble, and `lotan verify` exits `0`

### Requirement: Best-effort bead-close handoff cleanup in `bead_tracker.py`

On `close --bead <id>`, `.lotan/scripts/bead_tracker.py` SHALL run a best-effort, non-fatal stdlib-only sweep deleting regular `.md` files directly inside `~/.lotan/handoffs/<project>/` and `~/.lotan/handoffs/<project>/archive/` whose YAML frontmatter `bead:` scalar equals `<id>`. It SHALL refuse symlinks and path traversal outside `~/.lotan/handoffs/` and never alter `close`'s exit status.

#### Scenario: Closing a bead deletes matching active and archived handoffs only

- **WHEN** `~/.lotan/handoffs/proj/20261222-100000-work.md` (active) and `~/.lotan/handoffs/proj/archive/20261221-090000-work.md` (archived) declare `bead: lotan-h1` in YAML frontmatter, while sibling files declare `bead: lotan-h10` or carry no frontmatter, and `bead_tracker.py close --bead lotan-h1` succeeds
- **THEN** both `lotan-h1` handoff files are deleted, the `lotan-h10` and frontmatter-less files remain untouched, and `close` exits `0`

#### Scenario: Symlinked handoff files and directories are refused without failing close

- **WHEN** `~/.lotan/handoffs/proj/link.md` is a symbolic link to an external `.md` file carrying `bead: lotan-h1` and `bead_tracker.py close --bead lotan-h1` runs
- **THEN** the external target file is untouched and `close` still exits `0`

### Requirement: Server-mediated Vault triage and deploy pre-flight skill guidance

Bundled `lotan-supervisor-vault`, `lotan-supervisor-deploy`, `lotan-deploy`, and `lotan-supervisor` skills (and rendered adapters) SHALL use `lotan supervisor vault status|probe|seed` for supervisors and `lotan vault probe` in `prepare` for hub-leased deploy workers. They SHALL seed `missing` mechanical secrets, block deploy and file/link a prerequisite bead on `reader-missing`/`policy-denied`, escalate only for human applies or external secrets, and never emit secrets or tokens.

#### Scenario: Supervisor triages `409 vault-preflight-failed` without blind-retrying broken deploys

- **WHEN** `lotan supervisor deploy run` fails with `409 vault-preflight-failed` reporting `reader-missing` or `policy-denied`
- **THEN** `lotan-supervisor-deploy` and `lotan-supervisor-vault` direct the supervisor to block/defer the deploy bead, file or link a prerequisite policy/infra bead, avoid blind-retrying the deploy, and escalate only if human apply or a `human`-source secret is needed

### Requirement: Incident-watcher triage guidance in lotan-supervisor-alerts skill and self-hosted compose bundle

The bundled `lotan-supervisor-alerts` skill SHALL instruct thin supervisors to inspect durable hub incidents (including correlated recent changes and parent/child blast-radius grouping) and check history via `lotan watcher incidents|show|checks`, delegate read-only Tier 0 forensic diagnosis before bead mutations, honor pending approval-gated Tier 1 remediation cards without bypassing approval, escalate rejected or circuit-open incidents to deduplicated Tier 2 beads, and process `postmortem` wakes by filing or enriching deduplicated toil-reduction beads. The repository SHALL also vendor a distroless `Dockerfile.watcher-runner`, a self-hosted `deploy/docker-compose.watcher.yml` supporting both `standalone` (local SQLite, no server) and `hub` (`lotan-server` + `lotan-watcher-runner`) profiles, an example TOML config, and self-hosted operator documentation.

#### Scenario: Thin supervisor alert triage delegates read-only Tier 0 diagnostics and escalates failed or rejected Tier 1 actions to Tier 2 beads

- **WHEN** `lotan-supervisor-alerts` handles an incident wake with a pending or rejected Tier 1 remediation
- **THEN** it gathers read-only forensic evidence via a diagnostic subagent, never bypasses a pending `incident-remediate` approval, and files or updates a single deduplicated Tier 2 bead when Tier 1 is rejected, unavailable, or circuit-open

#### Scenario: Vendored docker-compose.watcher.yml supports standalone SQLite and hub+runner self-hosted deployments

- **WHEN** a self-hosted operator deploys using `deploy/docker-compose.watcher.yml` with either the `standalone` or `hub` profile
- **THEN** the compose definition starts non-root read-only containers backed by local SQLite or hub+runner connectivity without requiring Kubernetes
