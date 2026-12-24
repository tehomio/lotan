# lotan/payload Specification

## Purpose
The agent-asset bundle the `lotan` binary embeds and installs: the set and layout of payload assets, where each asset root installs (the scope root, or a harness's user-level directory), and how installed assets are written, judged and refreshed.

## Requirements

### Requirement: Harness asset writes follow the asset write rules

A missing harness user-level directory SHALL be created with mode 0700, while the scope root itself SHALL still never be created. Harness asset writes SHALL follow no symbolic link in any existing path component and SHALL go through a temporary file and a rename.

#### Scenario: A symbolic-link component is refused

- **WHEN** the harness extension directory is a symbolic link
- **THEN** `init` refuses to write the harness asset through it and reports the refusal

### Requirement: Harness roots are judged only in their own directory

Unexpected files SHALL be judged only inside a harness root's own destination directory, and nothing else under the harness user-level directory SHALL be read.

#### Scenario: Only the harness root's own directory is judged

- **WHEN** a stray file sits beside the bundle in its destination directory and other files exist elsewhere under the harness user-level directory
- **THEN** `verify` reports the stray file as unexpected and never reads or reports the other files

### Requirement: Harness assets never make a scope installed

Harness assets SHALL NOT count toward whether the user scope is installed, so their presence never makes a never-installed user scope look installed. `lotan update --user`, `lotan update --user --assets-only` and a running loop's release watch SHALL refresh harness assets together with the user scope they reconcile, under the user scope's own reconcile record and no other; a repository-scope reconcile SHALL NOT write or refresh them.

#### Scenario: A harness asset alone does not make a scope installed

- **WHEN** a user scope has never been installed but the harness asset is present at its destination
- **THEN** a reconcile of that user scope writes nothing and `verify --user` still reports the scope as never installed

#### Scenario: Only the user-scope reconcile restores a deleted harness asset

- **WHEN** the installed harness asset is deleted and the repository scope is reconciled
- **THEN** the asset stays absent and the repository-scope reconcile reports nothing written and nothing refused for it, and a following user-scope reconcile restores it byte-identical to its payload entry

### Requirement: Harness asset roots belong to the user scope

A payload asset under `.lotan/harness/<harness>/` SHALL belong to the user scope's expected set only: the user scope SHALL install, verify and refresh it at `<the harness's user-level directory>/<rest of the path>`, never under the scope root, and the repository scope SHALL NOT read, write, judge or refuse it. For the `pi` harness that directory SHALL be `PI_CODING_AGENT_DIR` when it is a non-empty absolute path, otherwise `~/.pi/agent`.

#### Scenario: Only a user-scope install writes the harness asset

- **WHEN** `lotan init --yes` runs at the repository scope and then with `--user` on a machine with no installed harness asset
- **THEN** the repository-scope run writes nothing under the harness user-level directory, and the user-scope run writes the asset there byte-identical to its payload entry

#### Scenario: A repository scope is judged without harness assets

- **WHEN** the harness user-level directory holds no harness asset or cannot be resolved, and every repository-scope asset matches
- **THEN** `lotan verify` at the repository scope reports no harness asset and exits 0, and a repository-scope reconcile writes nothing and refuses nothing

### Requirement: An unresolved harness directory still fails the user scope

When the harness user-level directory cannot be resolved, the user scope SHALL report each harness asset `Missing` with detail `harness directory not resolved`, and a user-scope reconcile SHALL refuse to write it.

#### Scenario: An unresolved harness directory fails verify --user and update --user

- **WHEN** the harness user-level directory cannot be resolved
- **THEN** `lotan verify --user` reports each harness asset `Missing` with detail `harness directory not resolved` and exits non-zero, and `lotan update --user --assets-only` refuses it

### Requirement: The harness adapter bundle is generated at build time

The payload SHALL carry `.lotan/harness/pi/extensions/lotan/index.js`, built from the adapter source at `.lotan/harness/lotan`, and the bundle SHALL NOT be committed. Every mise Go task that compiles or embeds (each through `mise run go:generate`), CI and the release build SHALL generate it before the payload archive `internal/payload/payload.tar.gz`, which is likewise generated and never committed. The installed path and asset set SHALL be unchanged.

#### Scenario: The payload carries the generated bundle

- **WHEN** the embedded payload of a binary built by a mise Go task or the release build is decoded
- **THEN** it contains `.lotan/harness/pi/extensions/lotan/index.js` with exactly the bytes `harness-telemetry:bundle` wrote from that commit's adapter source, with runtime dependencies inlined and the harness's own module left external

#### Scenario: The bundle is never committed

- **WHEN** the repository is checked out
- **THEN** `.lotan/harness/pi/extensions/lotan/index.js` and `payload.tar.gz` are absent from the tracked files and matched by `.gitignore`

#### Scenario: A fresh checkout generates before it embeds

- **WHEN** `mise run go:generate` runs in a fresh checkout
- **THEN** it builds the bundle first and then the payload archive that carries it

#### Scenario: A missing bundle is never stubbed

- **WHEN** archive generation runs and the bundle root is missing
- **THEN** generation fails loudly and no placeholder, stub or empty payload is produced

### Requirement: A bare Go build is unsupported

A bare `go build` or `go install` in a fresh checkout SHALL fail at compile on the missing embedded archive; the supported paths are mise tasks and release binaries. A stale archive under a bare `go test` is accepted, because generation, not a source-tree comparison, is the guarantee.

#### Scenario: A bare Go build fails at compile

- **WHEN** `go build` or `go install` runs in a fresh checkout without `mise run go:generate`
- **THEN** compilation fails on the missing embedded archive

### Requirement: Generated artifacts are byte-identical per commit

The build SHALL produce byte-identical generated artifacts for the same commit on the pinned toolchains (Go and Node from `mise.lock`, esbuild from the adapter's `package-lock.json`): the bundle, the payload archive, and the release binaries for linux/amd64 and darwin/arm64. This is proven by the rebuild-and-compare check (`mise run go:repro`).

#### Scenario: Two clean builds of one commit match

- **WHEN** the rebuild-and-compare check builds one commit twice on the pinned toolchains, with the release build's own generate and build steps and flags, each pass in its own fresh checkout of the commit with a fresh Go build cache
- **THEN** the bundle, the payload archive and both release binaries are byte-identical between the two passes, the check exits 0, nothing is published and the caller's checkout is never written

#### Scenario: A non-reproducible artifact fails the check

- **WHEN** any of these artifacts differs between the two passes
- **THEN** the check exits non-zero and names each differing artifact

#### Scenario: A release rebuild matches its published digests

- **WHEN** a re-run of a tag's release build rebuilds the binaries of an already published commit
- **THEN** their digests equal the published ones, so publish never fails on digest drift caused by the build itself

### Requirement: The payload carries the default tier ladder

The payload SHALL carry the file root `.lotan/adapters/tiers.toml`, the product default tier ladder, beside `.lotan/adapters/adapter.toml` and the adapter templates, so a binary renders adapters from its own embedded default ladder. A released binary that does not know the root SHALL leave the file unjudged, because it lies under none of that binary's payload roots.

#### Scenario: The default ladder is bundled
- **WHEN** the payload is collected from the source tree
- **THEN** it holds an entry at `.lotan/adapters/tiers.toml` with the source file's bytes

### Requirement: The payload and user scope carry the `context-*` suite and `frontier-research-update`

The embedded payload SHALL carry `.lotan/skills/lotan-context-{author,create,audit,test,eval}.md` and `.lotan/skills/lotan-frontier-research-update.md`. The user scope SHALL publish one private Pi wrapper (`.lotan/pi-resources/skills/<name>/SKILL.md`) for each of the 16 `UserScopeSkills` (5 `lotan-skill-*`, 5 `lotan-persona-*`, 5 `lotan-context-*`, and `lotan-frontier-research-update`), with `lotan-context-author` passively advertised and the 4 `lotan-context-*` siblings plus `lotan-frontier-research-update` carrying `disable-model-invocation: true`.

#### Scenario: User-scope install writes all 16 lifecycle skill wrappers

- **WHEN** `lotan init --user --yes` runs
- **THEN** `.lotan/pi-resources/skills/<name>/SKILL.md` is written for each of the 16 `UserScopeSkills`, carrying `disable-model-invocation: true` on `lotan-context-{create,audit,test,eval}` and `lotan-frontier-research-update` and omitting it on `lotan-context-author`

### Requirement: Zero-commit stealth asset and tracker resolution
When `[repo] mode = "stealth"` (or `mode = "auto"` without `.lotan/`), Lotan SHALL resolve core assets from `~/.lotan/user-assets/`, render adapters (rewriting core pointers to absolute `<CoreRoot>/.lotan/...` paths) and synthesized `.pi/settings.json` under `~/.lotan/repos/<key>/rendered/`, store externalized `bd` state under `tracker/.beads/`, and store OpenSpec under `openspec/` with zero checkout writes.

#### Scenario: Stealth initialization leaves repository working tree untouched
- **WHEN** `lotan init --stealth --yes` runs on a clean git repository containing no `.lotan/`, `.agents/`, `.beads/`, or `.pi/`
- **THEN** `git status --porcelain` remains empty, core assets exist under `~/.lotan/user-assets/`, rendered adapters with valid absolute pointers and synthesized `.pi/settings.json` exist under `~/.lotan/repos/<key>/rendered/`, and `bd -C ~/.lotan/repos/<key>/tracker status` succeeds

### Requirement: Three-layer overlays with opt-in `append` and `override` modes
`internal/overlay` and `internal/adapters` SHALL compose `~/.lotan/overlay/` → `.agents/overlay/` → `~/.lotan/repos/<key>/overlay/`. Entries default to `add` (no shadowing); `append` and `override` SHALL inline persona bodies into both `.agents/agents/<name>.md` and `.agents/agy-agents/agy-<name>.md` keeping markers and read-only review tools. `scripts` stay `add`-only; committed overlays SHALL NOT remove `edit`/`write` exclusions on `role == "review"` personas.

#### Scenario: Global and home-local append addenda compose in layer order
- **WHEN** `~/.lotan/overlay/` appends an enterprise checklist to `review-senior-engineer` (`mode = "append"`) and `~/.lotan/repos/<key>/overlay/` appends repo-specific criteria (`mode = "append"`)
- **THEN** both `.agents/agents/review-senior-engineer.md` and `.agents/agy-agents/agy-review-senior-engineer.md` inline the core body followed by the global addendum and then the home-local addendum

#### Scenario: Untrusted repo overlay cannot grant write tools to read-only review personas
- **WHEN** a committed `.agents/overlay/overlay.toml` declares `mode = "override"` for any core persona with `role == "review"` in `adapter.toml` omitting `edit`/`write` from `exclude_tools`
- **THEN** `adapters.RenderRepo` refuses the overlay with an overlay refusal error

#### Scenario: Composed Antigravity review adapter retains read-only tools
- **WHEN** a persona overlay uses `mode = "append"` or `mode = "override"` on a core `role == "review"` persona
- **THEN** `.agents/agy-agents/agy-<name>.md` includes `GeneratedMarker`, `<!-- lotan-overlay-{append,override}: ... -->`, and only read-only review tools

### Requirement: Functional debranding and posture-aware core assets
Core personas, skills, workflows, formulas, and `blast_radius.py` SHALL contain no hardcoded Tevel homelab repository paths (`repos/tehomio/tevel`), solo-homelab scope assumptions, or mandatory Vault renewal requirements, and SHALL read lifecycle `review.stance`, `review.rounds`, `review.extra_personas`, `hooks`, `ready_for_review`, and `LOTAN_GIT_*` policy at runtime while preserving current pragmatic defaults when unset.

#### Scenario: Core scripts and skills operate on arbitrary non-Tevel repositories
- **WHEN** `blast_radius.py` runs on a repository with no `.agents/blast-radius.toml` and no matching `lifecycle.security_trigger`
- **THEN** it reports `"dangerous": false` without flagging Tevel-specific homelab paths

### Requirement: Canonical `.lotan/` asset root and `lotan-*` skills, workflows, and formulas
The embedded core asset suite SHALL live under `.lotan/` (stealth user-assets under `~/.lotan/user-assets/`), core skills SHALL be `lotan-*.md`, the Build workflow SHALL be `lotan-build.md`, the Antigravity research persona wrapper SHALL be `agy-lotan-research.md`, and core formulas SHALL be `lotan-*.formula.toml` and `mol-lotan-*.formula.toml`.

#### Scenario: Core assets install under `.lotan/` with `lotan-*` names
- **WHEN** the payload is installed into a repository
- **THEN** core skills, workflows, and formulas are written under `.lotan/` with `lotan-*` names and no `.shachar/` tree or `shachar-*` asset is written

### Requirement: Adapter and overlay markers use the `lotan` name
Rendered adapters SHALL carry `<!-- generated by lotan-harness-adapters; do not edit -->`, `.agents/agents.json` SHALL carry `"_lotan"`, and overlays SHALL carry `# lotan-overlay-source: ` / `<!-- lotan-overlay-{append,override}: ... -->`.

#### Scenario: Rendered adapters carry the `lotan-harness-adapters` marker
- **WHEN** `lotan update --assets-only` renders adapters
- **THEN** each generated adapter carries `<!-- generated by lotan-harness-adapters; do not edit -->` and unmarked user files are untouched

### Requirement: Optional hidden Renovate watch supervisor skill
The core payload SHALL include `.lotan/skills/lotan-supervisor-renovate.md` with `disable-model-invocation: true` (rendered to `.agents/skills/lotan-supervisor-renovate/SKILL.md` with `disable-model-invocation: true`, adding 0 bytes to passive session context). `.lotan/skills/lotan-supervisor.md` SHALL load `./lotan-supervisor-renovate.md` only when `lotan --repo <root> supervisor renovate --json` reports `active: true`.

#### Scenario: Disabled Renovate watch adds zero passive context and never activates
- **WHEN** `[supervisor.renovate]` is not enabled for a repo
- **THEN** `lotan --repo <root> supervisor renovate --json` reports `active: false`, `.lotan/skills/lotan-supervisor-renovate.md` is not loaded, and `lotan context audit` counts 0 passive bytes for `lotan-supervisor-renovate`

#### Scenario: Active Renovate watch manages rebases, failing checks, and safe merges
- **WHEN** `lotan --repo <root> supervisor renovate --json` reports `active: true`
- **THEN** the supervisor polls open Renovate PRs no more frequently than `poll_interval_minutes`, triggers Renovate's rebase checkbox only on merge conflicts (`CONFLICTING`/`DIRTY`, never on `BEHIND` alone) before filing beads, files and auto-drains at most one active `no-spec` + `renovate-fix` bead per failing PR pushing to the Renovate PR branch (including major PRs, capped at `max_fix_attempts`), respects `[guardrails]` / `never_unattended`, auto-merges green non-major PRs with `--match-head-commit`, and notifies the human for green major PRs when `auto_merge_majors` is `false`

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

### Requirement: Skill `evals/` and `tests/` directories are excluded from the bundled payload and install verification

`archive.Collect` SHALL exclude `evals/` and `tests/` subtrees under `.lotan/skills/<name>/` and `.lotan/workflows/<name>/` from `payload.tar.gz`, while continuing to bundle neutral `.md` sources and companion `references/`, `scripts/`, and `assets/` files and refuse symlinks. `archive.Build` and `archive.Read` SHALL refuse paths beneath `.lotan/{skills,workflows}/<name>/{evals,tests}/`. `install.Verify` SHALL skip those subtrees when scanning for unexpected files.

#### Scenario: Skill test suites and eval fixtures do not enter `payload.tar.gz`
- **WHEN** `.lotan/skills/lotan-drain/evals/evals.json`, `.lotan/skills/lotan-drain/tests/test_graders.py`, and `.lotan/workflows/lotan-build/evals/evals.json` exist in the source tree and `archive.Collect` runs
- **THEN** none of those paths appear in the collected entries or built `payload.tar.gz`, while `.lotan/skills/lotan-scheduler/references/admission.md` remains bundled

#### Scenario: `Build` and `Read` refuse excluded skill test/eval paths
- **WHEN** `archive.Build` or `archive.Read` encounters an entry at `.lotan/skills/lotan-drain/evals/evals.json` or `.lotan/workflows/lotan-build/tests/test_x.py`
- **THEN** it returns an error naming the excluded skill test/eval path

#### Scenario: `lotan verify` does not flag local skill `evals/` or `tests/` as unexpected
- **WHEN** a repository checkout carries `.lotan/skills/lotan-drain/evals/evals.json` and `.lotan/skills/lotan-drain/tests/test_graders.py` beside matching payload assets
- **THEN** `lotan verify` reports neither directory as unexpected and exits `0`

### Requirement: Workflow adapter rendering forwards source frontmatter

The adapter renderer (`internal/adapters`) and `.lotan/adapters/templates/workflow.md.tmpl` SHALL forward YAML frontmatter `description` and `disable-model-invocation: true` from `.lotan/workflows/<name>.md` into `.agents/skills/<name>/SKILL.md`, matching `.lotan/skills/<name>.md`. A workflow source without frontmatter SHALL retain the fallback description `"Adapter for the canonical <name> workflow."`.

#### Scenario: Workflow source with frontmatter renders its description into `SKILL.md`
- **WHEN** `.lotan/workflows/lotan-build.md` carries valid YAML frontmatter with `name: lotan-build` and a third-person description containing an exclusion clause
- **THEN** `adapters.Render` emits `.agents/skills/lotan-build/SKILL.md` carrying that exact YAML-quoted description instead of the generic fallback

### Requirement: Payload bundles `lotan-epic-acceptance` workflow, formula, and per-bead scope-integrity rules

The embedded payload SHALL bundle `.lotan/workflows/lotan-epic-acceptance.md` (rendered with `disable-model-invocation: true`, adding zero passive context bytes) and `.beads/formulas/lotan-epic-acceptance.formula.toml` orchestrating read-only `plan-architect` and `sdet` audits, excluding `.lotan/workflows/lotan-epic-acceptance/{evals,tests}/` from `payload.tar.gz`. Core implementer personas (`junior-engineer`, `mid-engineer`, `senior-engineer`), review assets (`review-senior-engineer`, `lotan-hygiene-review`, `lotan-build`, Build formulas), and PR assets (`lotan-pull-request`, `release-mechanic`) SHALL enforce three-stage per-bead scope integrity: forbidding silent scope narrowing, classifying omitted criteria or unapproved deferrals as blocking `must-fix`, requiring a `Scope check` section in PR bodies, and forbidding unresolved scope deferrals in `Advisory notes`.

#### Scenario: Payload bundles acceptance workflow and formula while excluding its eval subtree

- **WHEN** `payload.tar.gz` is generated from the source tree
- **THEN** it contains `.lotan/workflows/lotan-epic-acceptance.md` and `.beads/formulas/lotan-epic-acceptance.formula.toml`
- **AND** `.lotan/workflows/lotan-epic-acceptance/evals/` and `tests/` are excluded from the archive and ignored by `lotan verify`

### Requirement: User-scope Gemini plugin carries inlined canonical `agy` persona agents
`internal/adapters` SHALL render every canonical `.lotan/personas/*.md` (excluding the `lotan-research` skill) to `.lotan/harness/gemini/plugins/lotan/agents/agy-<name>.md` with its frontmatter-stripped body inlined directly and no repo-relative `.lotan/personas/` pointer. `ScopeUser` SHALL install, refresh, and verify these under `~/.gemini/config/plugins/lotan/agents/agy-<name>.md`.

#### Scenario: User-scope Gemini plugin carries inlined canonical `agy` persona agents
- **WHEN** `lotan init --user --yes` (or `lotan update --user`) runs
- **THEN** `~/.gemini/config/plugins/lotan/agents/agy-<name>.md` is written for every canonical persona in `.lotan/personas/*.md` with `GeneratedMarker`, role-appropriate `tools`, and the inlined canonical body (containing no repo-relative `.lotan/personas/` pointer), and `agy-lotan-research.md` is not written there

### Requirement: Tracked repo-scope `.agents/agy-agents/` and legacy `.lotan/agy-agents/` retirement
`.lotan/adapters/adapter.toml` SHALL set `[targets.agy] personas = ".agents/agy-agents/agy-{name}.md"` and `.agents/agents.json` SHALL reference `.agents/agy-agents`, with a worktree fallback hint to `~/.lotan/personas/<name>.md` stripped in stealth renders. `ScopeRepo` verification SHALL flag marker-bearing `.lotan/agy-agents/agy-*.md` as `Unexpected` (ignoring unmarked files), and reconciliation SHALL unlink them via `O_NOFOLLOW` + inode/ctime checks once `.agents/agy-agents/` matches.

#### Scenario: Repository-scope render places tracked `agy` agents under `.agents/agy-agents/` and updates `.agents/agents.json`
- **WHEN** `adapters.Render` (or `mise run go:adapters:render`) runs for a repository
- **THEN** `.agents/agy-agents/agy-<name>.md` is emitted for every canonical and overlay persona plus `agy-lotan-research.md`, and `.agents/agents.json` lists `.agents/agy-agents` (not `.lotan/agy-agents`)

#### Scenario: Legacy generated `.lotan/agy-agents/` files are flagged by verify and retired safely on reconcile
- **WHEN** a repository checkout still contains a marker-bearing `.lotan/agy-agents/agy-mid-engineer.md` and an unmarked user file `.lotan/agy-agents/custom.md`
- **THEN** `lotan verify` flags `.lotan/agy-agents/agy-mid-engineer.md` as `Unexpected` while ignoring `custom.md`, and `lotan update --assets-only` removes `agy-mid-engineer.md` (recording it in `Retired`) once `.agents/agy-agents/agy-mid-engineer.md` matches on disk while leaving `custom.md` untouched

### Requirement: User-scope Pi persona agents under `$PI_CODING_AGENT_DIR/agents/lotan/`
`internal/adapters` SHALL render every canonical `.lotan/personas/*.md` to `.lotan/harness/pi/agents/lotan/<name>.md` with full Pi frontmatter and its frontmatter-stripped body inlined directly. `ScopeUser` SHALL install, refresh, and verify these under `$PI_CODING_AGENT_DIR/agents/lotan/<name>.md` using harness write rules (`0700` dirs, `O_NOFOLLOW`, atomic rename). `verify --user` SHALL judge unexpected files only inside `agents/lotan/`, leaving sibling user agents untouched.

#### Scenario: User-scope install writes inlined Pi personas without touching user-owned Pi agents
- **WHEN** `$PI_CODING_AGENT_DIR/agents/custom.md` already exists and `lotan init --user --yes` runs
- **THEN** `$PI_CODING_AGENT_DIR/agents/lotan/<name>.md` is written for every canonical persona with its body inlined, `$PI_CODING_AGENT_DIR/agents/custom.md` is untouched, and `lotan verify --user` exits `0`

#### Scenario: Stray file inside `$PI_CODING_AGENT_DIR/agents/lotan/` fails `verify --user` while sibling custom agent passes
- **WHEN** `$PI_CODING_AGENT_DIR/agents/custom.md` and `$PI_CODING_AGENT_DIR/agents/lotan/stray.md` both exist
- **THEN** `lotan verify --user` reports `$PI_CODING_AGENT_DIR/agents/lotan/stray.md` as `Unexpected`, exits non-zero, and does not report or modify `custom.md`

### Requirement: Bundled thin-mode supervisor skills implement active LLM unblocker and judge parity

The six bundled supervisor skills (`lotan-supervisor`, `unblock`, `deploy`, `closeout`, `alerts`, `vault`) SHALL verify wakes and worker questions via an isolated read-only `capable`-tier diagnostic subagent (read-only host tools, Hub read verbs, and ACP MCPs; zero mutations or secret reads), execute all mutations via governed server verbs, apply the 3-way judge, and manage `"triaging"` SLAs.

#### Scenario: Supervisor verifies a false worker claim, files and drains root-cause fix beads, and suppresses operator paging

- **WHEN** a thin supervisor receives a worker `lotan ask` or `deploy-failed` wake claiming a missing Vault secret while live evidence shows the secret exists and a repository config/image bug caused the failure
- **THEN** the supervisor delegates read-only diagnosis, does not echo the unverified claim to the operator, files and drains deduplicated bug fix bead(s), wires `--dep <fix>:blocks` and parks the blocked bead, answers the worker, and resolves or parks the `"triaging"` escalation without paging the operator

### Requirement: Bundled qa-breaker review persona with audited shell-review isolation

Payload SHALL bundle `.lotan/personas/qa-breaker.md` (`role = "review"`) across Pi, Claude, Codex, and Agy. Pi/Claude SHALL mask edit/write/spawn while keeping sandboxed shell; Agy SHALL grant `run_command` only via `review_shell` in `adapter.toml` while masking write/replace/spawn, verified by `personaaudit`. `qa-breaker` MUST receive only specs, public interfaces, and git diff (zero builder transcripts) and leave a clean tree.

#### Scenario: qa-breaker renders safely across all harnesses while other reviewers stay shell-masked on Agy
- **WHEN** `mise run go:adapters:render` and `mise run go:personas:lint` run
- **THEN** `qa-breaker` masks `edit`/`write` on Pi/Claude and receives `run_command` without `write_to_file`/`replace_file_content`/`invoke_subagent` on Agy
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
