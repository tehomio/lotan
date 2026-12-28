# Tasks: OpenSpec Standard Suite & Lotan Spec Migration (`spec-standard-suite`)

Parallel waves are strictly file-disjoint. Phase 1 (Waves 1–5) delivers the complete `lotan-spec-*` standard, Go suite, standalone Python checker, skills, and workflow wiring. Phase 2 (Waves 6–8) migrates `tehomio/lotan`'s own monolith specs into nested subdomains, rebinds all tests/waivers, and trims `openspec/specs/lotan/README.md`.

```yaml
packages:
  # ============================================================================
  # PHASE 1: OpenSpec Standard, Go Suite, Standalone Python Checker & Skills
  # ============================================================================

  # ---- Wave 1: Research Foundations, Spec Standards, Lifecycle & itaudit ** (3 parallel, file-disjoint) ----
  - id: researchstd-and-specstd
    title: Add DomainSpec to researchstd and implement internal/specstd standards manifest and overlay loader
    owner: mid-engineer
    depends_on: []
    files:
      - internal/researchstd/types.go
      - internal/researchstd/sources.toml
      - internal/researchstd/check_test.go
      - internal/specstd/standards.toml
      - internal/specstd/types.go
      - internal/specstd/load.go
      - internal/specstd/load_test.go
      - internal/cli/standards_cmd.go
      - internal/cli/standards_cmd_test.go
    spec: |
      - `internal/researchstd/types.go`: add `DomainSpec = "spec"` and append it to `Domains` (`skill`, `persona`, `context`, `spec`).
      - `internal/researchstd/sources.toml`: bump `catalog_version` to `"2026.12.2"`; add `"spec"` to `chroma:context-rot` domains; add active primary sources `iso:29148`, `ietf:rfc8174`, `mavin:ears`, `adzic:sbe`, `evans:ddd`, `fowler:sdd`, `openspec:spec` with accurate `org`, `title`, `year`, `ref`, `reviewed_at`, `status = "active"`, `domains = ["spec"]`, and concise `key_findings`.
      - `internal/specstd/`: create embedded `standards.toml` (`schema_version = 1`, `standards_version = "2026.12"`), `[limits]` (`min_path_depth = 2`, `max_path_depth = 4`, `max_spec_lines = 500`, `max_requirements_per_spec = 30`, `max_requirement_chars = 500`, `max_readme_bytes = 24576`, `max_file_bytes = 1048576`), default `waiver_categories` (`external-repo:`, `ci-workflow:`, `infra-or-deploy:`, `non-runtime-doc:`, `meta-or-migration:`), 7 locked machine error rules (`sections-required`, `requirement-title-unique`, `scenario-required`, `links-valid`, `path-leak`, `secret-leak`, `path-kebab-case`), 8 advisory warning rules (`rfc2119-keyword`, `scenario-markers-bold`, `requirement-length`, `spec-monolith-size`, `taxonomy-depth`, `taxonomy-leaf-only`, `readme-bloat`, `waiver-category`), and 6 rubric rules (`ears-clarity`, `requirement-atomicity`, `contract-not-implementation`, `scenario-completeness`, `domain-cohesion`, `truthful-test-binding`).
      - Implement `specstd.Builtin()`, `specstd.Load(overlayPath string)`, and `(Standards).Suite() researchstd.DomainSuite` mirroring `internal/contextstd`: hydrate cited sources from `researchstd.Load()`, allow overlays to tighten limits, promote warnings to `error`, suppress unlocked warnings, and customize `waiver_categories`, and fail closed on unknown keys, invalid category tokens, negative limits, or attempted relaxation of any `locked = true` rule.
      - `internal/cli/standards_cmd.go` & `standards_cmd_test.go`: include `specstd.Builtin()` in `builtinSuites()`, print `spec=%d` in `standardsStatusText`, and update tests for 4 domains (`skill`, `persona`, `context`, `spec`).
      - Annotate behavioral unit tests with `@spec-ref:` to the new/updated requirements.
    acceptance_tests: |
      `mise run go:test:race`, `mise run go:standards:check`, and `mise run go:lint` pass.

  - id: lifecycle-spectests-and-spectrace-dups
    title: Add [spec_tests].check_command and duplicate-requirement detection in internal/spectrace
    owner: mid-engineer
    depends_on: []
    files:
      - internal/lifecycleconfig/spectests.go
      - internal/lifecycleconfig/acceptance_spectests_test.go
      - internal/cli/testdata/status-lifecycle.golden
      - internal/spectrace/specs.go
      - internal/spectrace/check.go
      - internal/spectrace/check_test.go
    spec: |
      - `internal/lifecycleconfig/spectests.go`: add optional `CheckCommand Point[*string]` (`check_command` JSON/TOML key, initialized to `{nil, Core}`, validated with `singleLine`, empty string clears lower layer, layered `Core -> Global -> Repo -> HomeLocal`, data-only — never executed by Go).
      - `internal/lifecycleconfig/acceptance_spectests_test.go`: update `defaultSpecTests()` and `want` in `TestResolveAcceptanceAndSpecTestsLayerPrecedence` to include `CheckCommand: Point[*string]{nil, Core}`, and add unit tests covering `check_command` layering, empty-string clear, newline refusal, and `@spec-ref:` binding.
      - `internal/cli/testdata/status-lifecycle.golden`: update line 12 to include `"check_command":{"value":null,"source":"core"}` matching `"run_command"` so `TestStatusPrintsEffectiveLifecycleAndSources` passes.
      - `internal/spectrace/specs.go` & `check.go`: add `RuleDuplicateRequirement = "duplicate-requirement"`. Record duplicate normalized `### Requirement: <Title>` headings within one canonical spec file (with file, line, and spec_ref) instead of silently skipping them in `buildIndex`, and emit `SeverityError` findings so `spectrace.Check` exits `1`.
      - Add unit tests in `internal/spectrace/check_test.go` verifying duplicate requirement detection (including whitespace-normalized duplicates and ignoring headings inside fenced code blocks) and nested 3–4 level `openspec/specs/a/b/c/spec.md` indexing & diff checks.
    acceptance_tests: |
      `mise run go:test:race` and `mise run go:lint` pass.

  - id: itaudit-arbitrary-depth-specs
    title: Support arbitrary nested openspec/specs/lotan/**/spec.md paths in internal/itaudit
    owner: junior-engineer
    depends_on: []
    files:
      - internal/itaudit/specs.go
      - internal/itaudit/audit_test.go
    spec: |
      - `internal/itaudit/specs.go`: widen `specFilePattern` from `^openspec/specs/lotan/[a-z0-9-]+/spec\.md$` to `^openspec/specs/lotan/[a-z0-9-]+(?:/[a-z0-9-]+)*/spec\.md$`.
      - Replace `fs.Glob(fsys, specsDir+"/*/spec.md")` in `indexSpecs` with `fs.WalkDir(fsys, specsDir, ...)` collecting every regular `spec.md` matching `specFilePattern` in deterministic sorted order (returning an empty index if `specsDir` does not exist).
      - Update the format error message in `checkScenarios` to reference `openspec/specs/lotan/<path>/spec.md#<Requirement Title>`.
      - Add behavioral unit tests in `internal/itaudit/audit_test.go` verifying 2-level, 3-level, and 4-level `SpecRefs` resolution, `spec-drift` detection on nested specs, and rejection of invalid paths (`..`, uppercase segments, non-`spec.md` files), annotated with `@spec-ref:`.
    acceptance_tests: |
      `mise run go:test:race`, `mise run go:it:audit`, and `mise run go:lint` pass.

  # ---- Wave 2: Go Speclint/Specaudit Engine & Standalone Python Checker (2 parallel, file-disjoint) ----
  - id: speclint-and-specaudit
    title: Implement internal/speclint and internal/specaudit engines
    owner: mid-engineer
    depends_on:
      - researchstd-and-specstd
    files:
      - internal/speclint/doc.go
      - internal/speclint/lint.go
      - internal/speclint/report.go
      - internal/speclint/lint_test.go
      - internal/specaudit/doc.go
      - internal/specaudit/audit.go
      - internal/specaudit/checks.go
      - internal/specaudit/report.go
      - internal/specaudit/audit_test.go
    spec: |
      - `internal/speclint/`: implement `Lint(target string, opts Options) (Report, error)` emitting schema `"lotan.spec.lint/v1"`.
        - Accept either a repo root (walking `spec_glob`, default `openspec/specs/**/spec.md`, skipping `.git`, `.worktrees`, `node_modules`, `vendor`, refusing symlinks escaping root via `os.Root`) or a single `spec.md` file.
        - Enforce all 7 locked machine rules strictly on `spec_glob` files (`openspec/specs/**/spec.md`, NOT `README.md`, which is audited only by `readme-bloat` in `specaudit`): `sections-required` (`## Purpose` non-empty + `## Requirements`, ignoring fenced code), `requirement-title-unique`, `scenario-required` (`>=1` `#### Scenario:` per requirement), `links-valid` (`mdstruct.LinkChecker` confined to repo root), `path-leak` (`mdstruct.CheckPathLeaks`), `secret-leak` (PEM private-key headers and anchored token-shaped credential regexes: `(?<![A-Za-z0-9._-])s\.[A-Za-z0-9]{24}\b`, `hvs\.[A-Za-z0-9_-]{20,}`, `ghp_[A-Za-z0-9]{36}`, `glpat-[A-Za-z0-9_-]{20,}`, `AKIA[0-9A-Z]{16}`, `sk-ant-[A-Za-z0-9_-]{20,}` — never unanchored `s.`), and `path-kebab-case`.
        - Exit `0` clean, `1` errors, `2` invalid path/unreadable/oversize (> `max_file_bytes`).
      - `internal/specaudit/`: implement `Audit(target string, opts Options) (Report, error)` emitting schema `"lotan.spec.audit/v1"`.
        - Load `specstd.Load(overlay)` (explicit `--standards`, else `<repo>/.agents/spec-standards.toml` if present, else builtin).
        - In repo mode, when `opts.WaiverFile == ""`, auto-discover `waiver_file` from `.agents/lifecycle.toml` `[spec_tests]` (falling back to `.agents/spec-waivers.toml` if present).
        - Run all locked rules from `speclint` plus all 8 advisory rules (`rfc2119-keyword`, `scenario-markers-bold`, `requirement-length`, `spec-monolith-size`, `taxonomy-depth`, `taxonomy-leaf-only`, `readme-bloat` on `openspec/specs/**/README.md`, and `waiver-category` over `waiver_file` TOML entries when present/provided) honoring overlay severity promotions and unlocked warning suppressions.
        - Populate summary counters (`specs_total`, `requirements_total`, `scenarios_total`, `errors`, `warnings`) and attach `rubric` criteria when `opts.IncludeRubric` is true.
      - Write comprehensive behavioral tests in `lint_test.go` and `audit_test.go` covering every rule, single-file vs repo mode, overlay tightening/promotion/suppression, and symlink confinement, annotated with `@spec-ref:`.
    acceptance_tests: |
      `mise run go:test:race` and `mise run go:lint` pass.

  - id: standalone-python-spec-checker
    title: Implement zero-dependency Python 3.11+ standalone checker and Go/Python parity tests
    owner: mid-engineer
    depends_on:
      - lifecycle-spectests-and-spectrace-dups
    files:
      - .lotan/scripts/spec_check.py
      - internal/spectrace/python_parity_test.go
    spec: |
      - Create `.lotan/scripts/spec_check.py`: pure Python 3.11+ stdlib-only (`tomllib`, `pathlib`, `re`, `subprocess`, `json`, `argparse`, `fnmatch`), executable header `#!/usr/bin/env python3` and version stamp `# spec-checker-version: 1.0.0`.
      - Config precedence: CLI flags (`--spec-glob`, repeatable `--test-glob`, `--waiver-file`, `--diff-base`, `--all`, `--require-every-spec`, `--coverage-mode`, `--waiver-category`, `--no-lint`, `--lint-only`, `--strict-warnings`, `--json`, `--config`) > `--config FILE` > `openspec/spec-check.toml` > `.agents/lifecycle.toml` `[spec_tests]` > built-in defaults.
      - Bidirectional traceability (matching `internal/spectrace`):
        - Custom `**` repo-relative glob matching (skipping `.git`), ignoring fenced code blocks (` ``` ` / `~~~`).
        - Canonical `spec_glob` + active deltas `openspec/changes/<change>/specs/**/spec.md` (excluding `archive/`), keyed by canonical target path; planning deltas indexed for resolution only, never counted in coverage/drift.
        - Comment scanner across all languages (`//`, `#`, `/* */`, `*`, `--`, `<!-- -->`) for `@spec-ref:`, `@spec-waiver:`, `@spec-drift-reviewed:`.
        - TOML waiver loader (`[[waiver]]` with strict keys, duplicate check, non-empty reason) + optional `waiver_categories` warning (error under `--strict-warnings`).
        - Git diff runner (scrubbing `GIT_DIR`, `GIT_WORK_TREE`, `GIT_INDEX_FILE`) implementing `merge-base`, `diff --name-only`, `diff -U0`, `show`, and `ADDED`/`MODIFIED`/`REMOVED` requirement classification.
        - Emits `lotan.spec.check/v1` JSON with `--json` (plus `lint_findings` when lint ran); exits `0` clean/skipped, `1` error findings, `2` usage/config/git error.
      - Core structural spec lint (enabled unless `--no-lint`, scanning `spec_glob` files): `sections-required`, `requirement-title-unique`, `scenario-required`, `path-kebab-case`, `path-leak`, `secret-leak` (using the same anchored token-shaped regexes as `internal/speclint`, never unanchored `s.`), relative link existence (errors), plus `rfc2119-keyword`, `scenario-markers-bold`, `taxonomy-leaf-only`, `taxonomy-depth`, `spec-monolith-size`, `waiver-category` (warnings, or errors with `--strict-warnings`).
      - Create `internal/spectrace/python_parity_test.go`: run both Go `spectrace.Check` and `python3 .lotan/scripts/spec_check.py --no-lint --json` on shared temp fixture git repos (clean, dangling-ref, uncovered-requirement, duplicate-requirement, spec-drift `MODIFIED`/`REMOVED`, waiver file + inline waiver, unarchived planning delta, 4-level nested spec), plus test Python lint & `openspec/spec-check.toml` discovery, annotated with `@spec-ref:`. (Go `speclint.Lint` vs Python `--lint-only` parity test lands in Wave 3 once both packages exist.)
    acceptance_tests: |
      `mise run go:test:race`, `mise run repo:lint`, and `mise run go:lint` pass.

  # ---- Wave 3: CLI Integration, Payload Export, Repo Config & Mise/CI (1 task) ----
  - id: cli-spec-commands-and-ci
    title: Extend lotan spec CLI (standards, lint, audit, export-checker, check flags) and wire repo mise/CI
    owner: mid-engineer
    depends_on:
      - speclint-and-specaudit
      - standalone-python-spec-checker
      - itaudit-arbitrary-depth-specs
    files:
      - internal/cli/spec_cmd.go
      - internal/cli/spec_cmd_test.go
      - internal/speclint/python_lint_parity_test.go
      - internal/payload/payload.go
      - .agents/lifecycle.toml
      - .agents/spec-standards.toml
      - .config/mise/conf.d/go.toml
      - .github/workflows/ci.yml
    spec: |
      - `internal/payload/payload.go`: add helper `Entry(rel string) ([]byte, bool, error)` reading a single entry from `Entries()` so `export-checker` loads `.lotan/scripts/spec_check.py` straight from the embedded `payload.tar.gz`.
      - `internal/speclint/python_lint_parity_test.go` (NEW): run both Go `speclint.Lint` and `python3 .lotan/scripts/spec_check.py --lint-only --json` against shared structural lint fixtures (missing `## Purpose`, duplicate requirement, missing scenario, non-kebab path, path leak, secret leak, broken relative link, clean nested spec) and assert matching exit codes and error rule sets, annotated with `@spec-ref:`.
      - `internal/cli/spec_cmd.go`:
        - Extend `lotan spec check` with optional `--spec-glob GLOB`, repeatable `--test-glob GLOB`, and `--waiver-file PATH` (enabling check when any override is set, even without `[spec_tests] enabled = true` or `.agents/lifecycle.toml`; invalid flags/globs exit `2`).
        - Add `lotan spec standards [--standards FILE] [--json]` (`lotan.spec.standards/v1`).
        - Add `lotan spec lint <path> [--spec-glob GLOB] [--json]` (`lotan.spec.lint/v1`).
        - Add `lotan spec audit <path> [--standards FILE] [--spec-glob GLOB] [--waiver-file PATH] [--rubric] [--json]` (`lotan.spec.audit/v1`).
        - Add `lotan spec export-checker [--out PATH] [--force] [--check] [--init-config] [--json]` (`lotan.spec.export-checker/v1`): default `--out scripts/spec_check.py`; refuse path traversal outside cwd/repo; refuse overwriting without `--force` (exit `2`); `--check` compares `--out` against embedded `.lotan/scripts/spec_check.py` (exit `0` match, `1` missing/drifted); `--init-config` writes `openspec/spec-check.toml` (refusing overwrite without `--force`) and prints a copy-paste GitHub Actions CI snippet (never touching `.github/`).
      - `.agents/lifecycle.toml`: widen `spec_glob` from `"openspec/specs/lotan/*/spec.md"` to `"openspec/specs/lotan/**/spec.md"`.
      - `.agents/spec-standards.toml` (NEW): configure `tehomio/lotan`'s 5 existing waiver categories (`external-repo:`, `ci-workflow:`, `repro-or-container:`, `skill-eval:`, `meta-or-one-time-migration:`) and promote `rfc2119-keyword` and `taxonomy-leaf-only` to `error` (keep `scenario-markers-bold` as warning until Phase 2 fixes the 4 legacy lines in `cli/spec.md`).
      - `.config/mise/conf.d/go.toml` & `.github/workflows/ci.yml`: add `mise run go:specs:lint` running `go run ./cmd/lotan spec audit {{config_root}}` and wire it into `go-lint` in `.github/workflows/ci.yml` alongside `go:context:lint` and `go:standards:check`; add `python` to `setup-ci` tools in `go-test` and `go-integration` so pinned Python 3.12 is guaranteed for parity and integration tests.
      - Add thorough behavioral tests in `internal/cli/spec_cmd_test.go`, annotated with `@spec-ref:`.
    acceptance_tests: |
      `mise run go:generate`, `mise run go:test:race`, `mise run go:specs:lint`, `mise run go:standards:check`, `mise run go:lint`, and `mise run repo:lint` pass.

  # ---- Wave 4: New lotan-spec-* Skill Family, Adapters, Workflow Touchpoints & Mandatory Skill Evals (1 task) ----
  - id: skills-spec-family-and-workflows
    title: Add lotan-spec-* skill family, register UserScopeSkills, wire workflow touchpoints, and run skill evals
    owner: mid-engineer
    depends_on:
      - cli-spec-commands-and-ci
    files:
      - internal/adapters/skill.go
      - .lotan/skills/lotan-spec-author.md
      - .lotan/skills/lotan-spec-author/evals/
      - .lotan/skills/lotan-spec-author/tests/
      - .lotan/skills/lotan-spec-create.md
      - .lotan/skills/lotan-spec-create/evals/
      - .lotan/skills/lotan-spec-create/tests/
      - .lotan/skills/lotan-spec-audit.md
      - .lotan/skills/lotan-spec-audit/evals/
      - .lotan/skills/lotan-spec-audit/tests/
      - .lotan/skills/lotan-spec-enforce.md
      - .lotan/skills/lotan-spec-enforce/evals/
      - .lotan/skills/lotan-spec-enforce/tests/
      - .lotan/skills/lotan-frontier-research-update.md
      - .lotan/skills/lotan-research.md
      - .lotan/workflows/lotan-build.md
      - .lotan/workflows/lotan-epic-acceptance.md
      - .lotan/personas/architect.md
      - .lotan/personas/plan-architect.md
      - .lotan/personas/sdet.md
      - .beads/formulas/lotan-research.formula.toml
      - .beads/formulas/lotan-build.formula.toml
      - .beads/formulas/lotan-build-direct.formula.toml
      - .beads/formulas/lotan-epic-acceptance.formula.toml
      - .agents/skills/
      - .agents/agents/
      - .agents/agy-agents/
    spec: |
      - `internal/adapters/skill.go`: add `SpecAuthoringSkill = "lotan-spec-author"` and append `lotan-spec-{author,create,audit,enforce}` to `UserScopeSkills` (20 total lifecycle skills; only the 4 `*-author` routers omit `disable-model-invocation: true`).
      - Author 4 concise skills following `.agents/skill-standards.toml` (distinct third-person descriptions with anti-triggers, progressive disclosure, exact commands):
        - `.lotan/skills/lotan-spec-author.md` (passively advertised router): placement gate (canonical behavioral spec vs `design.md` vs `docs/` vs `AGENTS.md`) and dispatch to exactly one hidden sibling (`create`, `audit`, `enforce`).
        - `.lotan/skills/lotan-spec-create.md` (`disable-model-invocation: true`): read `lotan spec standards`, select leaf-only bounded-context `<domain>/<subdomain>/.../spec.md` path, author RFC 2119 + EARS + bold `WHEN`/`THEN` scenarios, keep IPs/ports/secrets/internal types out, hand off to audit + enforce.
        - `.lotan/skills/lotan-spec-audit.md` (`disable-model-invocation: true`): run `lotan spec audit --rubric --json <path>` (or `python3 scripts/spec_check.py --lint-only` when `lotan` is absent), fix errors/warnings, grade all 6 rubric criteria.
        - `.lotan/skills/lotan-spec-enforce.md` (`disable-model-invocation: true`): configure and run bidirectional spec-to-test enforcement in either mode — direct `lotan spec check` + `[spec_tests]` when using Lotan, OR `lotan spec export-checker --init-config` (`scripts/spec_check.py` + `openspec/spec-check.toml` + CI snippet) for stealth/non-Lotan repos; bind tests truthfully (`@spec-ref:` / `SpecRefs`) and justify waivers under allowed categories.
      - Create complete `evals/evals.json` (trigger, anti-trigger, loaded, and parent-router delegation cases for every hidden sibling) and `tests/` grader/shim contract tests for all 4 new skills.
      - Update `.lotan/skills/lotan-frontier-research-update.md` to include `specstd`, `lotan spec audit`, and `mise run go:specs:lint`.
      - Wire lightweight touchpoints:
        - `lotan-research.md`, `lotan-research.formula.toml`, `architect.md`, `plan-architect.md`: follow `lotan spec standards` and run `lotan spec lint`/`audit` on authored/reviewed specs. Reference `lotan-spec-*` from `lotan-research.md` via backticked names/commands (NEVER `./lotan-spec-*.md` Markdown links, which would trigger `internal/skilltest/completeness.go` `isParentRouter` delegation rules), and keep edits to `architect.md` (currently 109 lines) and `sdet.md` (currently 101 lines) terse within `personastd`'s 110-line target.
        - `lotan-build.md`, `lotan-epic-acceptance.md`, `lotan-build*.formula.toml`, `lotan-epic-acceptance.formula.toml`, `sdet.md`: apply dual-mode dispatch — if `lotan` exists, run `[spec_tests].check_command` if set else `lotan spec check --diff-base origin/<base>`; if no `lotan` binary exists, look for and run `python3 scripts/spec_check.py --diff-base origin/<base>`.
      - Run `mise run go:adapters:render && mise run go:adapters:check`, `mise run go:skills:lint`, `mise run go:personas:lint`, and `mise run go:context:lint`.
      - **Mandatory skill evaluation gate (per AGENTS.md — no lint-only exemption):** run `lotan skill eval prepare --affected origin/main`, `lotan skill eval run --plan <dir> --approve-model-run --parallel 4 --max-cost-usd 25`, and `lotan skill eval score --plan <dir> --json`; attach the passing score report to the PR/bead (stop and block if credentials or budget are unavailable).
    acceptance_tests: |
      `mise run go:generate`, `mise run go:adapters:check`, `mise run go:skills:lint`, `mise run go:personas:lint`, `mise run go:context:lint`, `mise run go:test:race`, and `lotan skill eval score --plan <dir> --json` all pass.

  # ---- Wave 5: Integration Test Updates & Phase 1 Documentation (1 task) ----
  - id: itest-and-phase1-docs
    title: Update IT-ISO-06 and IT-COND-11 for spec suite and document dual-mode enforcement
    owner: mid-engineer
    depends_on:
      - skills-spec-family-and-workflows
    files:
      - internal/itest/seam_isolation_test.go
      - internal/itest/seam_conductor_test.go
      - internal/itaudit/manifests.go
      - AGENTS.md
      - docs/testing.md
      - docs/agent-tooling.md
      - docs/scheduler-lifecycle-selection.md
    spec: |
      - `internal/itest/seam_isolation_test.go` (`IT-ISO-06`): extend the user-scope lifecycle skill check to assert all 20 lifecycle skills (4 passively advertised `*-author` routers including `lotan-spec-author`; 16 hidden siblings including `lotan-spec-{create,audit,enforce}`) and assert `.lotan/scripts/spec_check.py` exists in the user core. Keep existing canonical `SpecRefs` intact in Wave 5 (deferring new `ADDED` `SpecRefs` to Wave 8 when canonical specs sync, so `mise run go:it:audit` passes standalone in Wave 5).
      - `internal/itest/seam_conductor_test.go` (`IT-COND-11`, `condSpecCheck`): add a fast sub-check exercising the compiled `lotan` binary on a temp git repo (`lotan spec audit`, `lotan spec export-checker --init-config`, `lotan spec export-checker --check`, and `python3 scripts/spec_check.py --json`), keeping existing canonical `SpecRefs` in Wave 5 (net 0 new Tier-1 scenarios).
      - `internal/itaudit/manifests.go`: update `"spec"` CLI command coverage from `"it:IT-COND-09"` to `"it:IT-COND-11"`.
      - Update `AGENTS.md` (add `mise run go:specs:lint` under Key Commands, staying within context budget), `docs/testing.md` (document `[spec_tests].check_command`, `lotan spec standards|lint|audit|export-checker`, standalone `scripts/spec_check.py`, `.agents/spec-standards.toml`), `docs/agent-tooling.md` (document the 4 `lotan-spec-*` lifecycle skills), and `docs/scheduler-lifecycle-selection.md` (document `[spec_tests].check_command`).
    acceptance_tests: |
      `mise run go:generate`, `mise run go:test:it`, `mise run go:it:audit`, `mise run go:context:lint`, `mise run go:specs:lint`, and `mise run go:lint` pass.

  # ============================================================================
  # PHASE 2: Migrate tehomio/lotan Monolith Specs & Trim openspec/specs/lotan/README.md
  # ============================================================================

  # ---- Wave 6: Split First Batch of Monoliths (2 sequential/safe tasks — note shared waiver/test files require strict sequencing, not parallel overlap) ----
  - id: migrate-lotan-specs-cli-config-payload
    title: Split cli, configuration, and payload monolith specs into leaf-only subdomains and rebind tests
    owner: mid-engineer
    depends_on:
      - itest-and-phase1-docs
    files:
      - openspec/specs/lotan/cli/
      - openspec/specs/lotan/configuration/
      - openspec/specs/lotan/payload/
      - .agents/spec-waivers.toml
      - internal/
      - .lotan/harness/lotan/test/
      - openspec/changes/
    spec: |
      - Split the three monolith specs into leaf-only subdomains (removing each legacy 2-level `spec.md` once emptied; every moved `### Requirement: <Title>` stays verbatim so bindings map 1:1):
        - `openspec/specs/lotan/cli/spec.md` -> `cli/{core,drains,supervisor,release,suites}/spec.md` (and fix the 4 legacy unbolded `- GIVEN`/`- WHEN`/`- THEN` lines in `cli/drains/spec.md`).
        - `openspec/specs/lotan/configuration/spec.md` -> `configuration/{core-and-layers,lifecycle,supervisor-and-server,tiers-and-usage}/spec.md`.
        - `openspec/specs/lotan/payload/spec.md` -> `payload/{install-and-rendering,bundled-suites}/spec.md`.
      - Mechanically rebind EVERY `@spec-ref:`, Go `itest.Register` `SpecRefs`, and `.agents/spec-waivers.toml` entry referencing those three legacy spec files to their exact new subdomain `spec.md` path in the same commit — explicitly including `spec-standard-suite`'s own delta `ADDED` requirement titles referenced by Waves 1–3 `@spec-ref:` comments (leaving zero `dangling-ref` and zero `spec-drift`).
      - Check any still-unarchived active changes under `openspec/changes/*/specs/lotan/{cli,configuration,payload}/spec.md` (including `spec-standard-suite` itself, moving its deltas to `cli/suites/spec.md`, `configuration/lifecycle/spec.md`, and `payload/bundled-suites/spec.md`) and re-target their delta files so active deltas remain valid.
      - Verify every split file is <=500 lines (or cohesive leaf capability) and passes `openspec validate --specs`, `lotan spec check --diff-base origin/main --all --require-every-spec`, `lotan spec audit`, and `mise run go:it:audit`.
    acceptance_tests: |
      `openspec validate --specs`, `mise run go:specs:lint`, `mise run go:it:audit`, `lotan spec check --diff-base origin/main --all --require-every-spec`, and `mise run go:test` pass.

  # ---- Wave 7: Split Remaining Monoliths (sequential after Wave 6 to avoid waiver/test merge conflicts) ----
  - id: migrate-lotan-specs-runtime-and-hub
    title: Split supervisor-server-actions, observability, worker, admission, throttling, and web monolith specs and rebind tests
    owner: mid-engineer
    depends_on:
      - migrate-lotan-specs-cli-config-payload
    files:
      - openspec/specs/lotan/supervisor-server-actions/
      - openspec/specs/lotan/observability/
      - openspec/specs/lotan/worker/
      - openspec/specs/lotan/admission/
      - openspec/specs/lotan/throttling/
      - openspec/specs/lotan/web/
      - .agents/spec-waivers.toml
      - internal/
      - .lotan/harness/lotan/test/
      - openspec/changes/
    spec: |
      - Split the remaining six oversized specs into leaf-only subdomains (removing each legacy 2-level `spec.md` once emptied; every moved `### Requirement: <Title>` stays verbatim):
        - `supervisor-server-actions/spec.md` -> `supervisor-server-actions/{auth-and-relay,release-control,defects-and-ops,security-and-vault}/spec.md`
        - `observability/spec.md` -> `observability/{tracing,metrics-and-logs,telemetry-config,harness-extension}/spec.md`
        - `worker/spec.md` -> `worker/{multiplexer,execution,isolation}/spec.md`
        - `admission/spec.md` -> `admission/{drains-and-priority,research-and-hub,closeout-and-acceptance}/spec.md`
        - `throttling/spec.md` -> `throttling/{usage-and-fallback,disk-and-hygiene}/spec.md`
        - `web/spec.md` -> `web/{hub-api-and-auth,dashboard-ui}/spec.md`
      - Leave the 7 already-focused specs (`journal`, `dashboard`, `harness`, `tiers`, `testing`, `bench`, `forge`) untouched at 2 levels.
      - Mechanically rebind EVERY `@spec-ref:`, Go `itest.Register` `SpecRefs`, and `.agents/spec-waivers.toml` entry (including `internal/hubui/web/{test,e2e}/` if referencing `web/spec.md`) in the same commit.
      - Check any still-unarchived active changes under `openspec/changes/*/specs/` and re-target delta files pointing at the 6 split specs.
      - Verify `openspec validate --specs`, `lotan spec check --diff-base origin/main --all --require-every-spec`, `lotan spec audit`, and `mise run go:it:audit` all exit `0`.
    acceptance_tests: |
      `openspec validate --specs`, `mise run go:specs:lint`, `mise run go:it:audit`, `lotan spec check --diff-base origin/main --all --require-every-spec`, `mise run go:test`, and `mise run hubui:test` pass.

  # ---- Wave 8: Trim README.md, Tighten Repo Overlay, Sync Delta Specs & Full Verification (1 task) ----
  - id: trim-spec-readme-sync-and-verify
    title: Trim openspec/specs/lotan/README.md, tighten .agents/spec-standards.toml, sync specs, and run full verification
    owner: mid-engineer
    depends_on:
      - migrate-lotan-specs-runtime-and-hub
    files:
      - openspec/specs/lotan/README.md
      - .agents/spec-standards.toml
      - openspec/specs/lotan/cli/suites/spec.md
      - openspec/specs/lotan/configuration/lifecycle/spec.md
      - openspec/specs/lotan/payload/bundled-suites/spec.md
      - openspec/specs/lotan/testing/spec.md
      - .agents/spec-waivers.toml
      - internal/itest/seam_isolation_test.go
      - internal/itest/seam_conductor_test.go
      - internal/cli/standards_cmd_test.go
      - internal/cli/spec_cmd_test.go
      - internal/lifecycleconfig/acceptance_spectests_test.go
      - internal/install/expected_test.go
    spec: |
      - Trim `openspec/specs/lotan/README.md` from ~120 KB of append-only `Later delta:` history to a concise domain/subdomain index (<12 KB) documenting the multi-level `lotan/<domain>/<subdomain>` layout (removing the stale OpenSpec 1.14.1 2-level note and the broken `../infra/README.md` link), ownership, public surfaces, spec paths, and code paths, with a single pointer to `openspec/changes/archive/` for historical deltas.
      - Sync the `spec-standard-suite` delta requirements into their final canonical specs (`cli/suites/spec.md`, `configuration/lifecycle/spec.md`, `payload/bundled-suites/spec.md`, `testing/spec.md`).
      - Add the final split-path `ADDED` `SpecRefs` to `IT-ISO-06` (`seam_isolation_test.go`) and `IT-COND-11` (`seam_conductor_test.go`), stamp `@spec-drift-reviewed: spec-standard-suite` / `// itaudit:drift-reviewed=spec-standard-suite` on tests bound to `MODIFIED` requirements (`standards_cmd_test.go`, `spec_cmd_test.go`, `acceptance_spectests_test.go`, `expected_test.go`, `seam_isolation_test.go`, `seam_conductor_test.go`) so PR CI passes with zero `spec-drift`, and add any justified `skill-eval:` waiver (for prose-only workflow dispatch) to `.agents/spec-waivers.toml`.
      - Tighten `.agents/spec-standards.toml` to also promote `scenario-markers-bold`, `readme-bloat`, and `waiver-category` to `error` now that `tehomio/lotan`'s specs and README are clean.
      - Run the full repository verification gate: `mise run go:generate`, `mise run go:test:race`, `mise run go:test:it`, `mise run go:it:audit`, `mise run go:specs:lint`, `mise run go:standards:check`, `mise run go:skills:lint`, `mise run go:personas:lint`, `mise run go:context:lint`, `mise run go:adapters:check`, `mise run go:lint`, `mise run repo:lint`, `lotan spec check --diff-base origin/main --all --require-every-spec --json`, and `openspec validate --specs`.
    acceptance_tests: |
      All listed verification commands exit `0` with zero error findings.

consolidation_docs: []
requires_deploy: false
```
