# Design: OpenSpec Standard Suite (`spec-standard-suite`)

## 1. Architecture Overview

```
internal/researchstd/                  # Shared compiled research registry (+ DomainSpec = "spec")
  sources.toml                         # + iso:29148, ietf:rfc8174, mavin:ears, adzic:sbe, evans:ddd, fowler:sdd, openspec:spec

internal/specstd/                      # Embedded spec standards manifest + .agents/spec-standards.toml overlay loader
internal/speclint/                     # Offline structural, taxonomy, link & path-leak linter (reuses internal/mdstruct)
internal/specaudit/                    # Standards-driven auditor (machine rules + waiver categories + --rubric)
internal/spectrace/                    # Existing bidirectional traceability (+ duplicate-requirement error)
internal/lifecycleconfig/spectests.go  # [spec_tests] + optional data-only check_command
internal/itaudit/specs.go              # Arbitrary-depth openspec/specs/lotan/**/spec.md indexing & drift

internal/cli/
  spec_cmd.go                          # lotan spec {check,standards,lint,audit,export-checker}
  standards_cmd.go                     # lotan standards {status,check} extended to 4 domains

.lotan/scripts/spec_check.py           # Single-source zero-dep Python 3.11+ checker (bundled in payload.tar.gz)
.lotan/skills/
  lotan-spec-author.md                 # Passively advertised router (registered in adapters.UserScopeSkills)
  lotan-spec-{create,audit,enforce}.md # Hidden siblings (disable-model-invocation: true)
```

All `lotan spec` actions remain strictly offline (`offlineCommands` in `internal/cli/dispatch.go`), telemetry-free, and use exit codes `0` (clean / warnings only / skipped), `1` (error findings), and `2` (usage, invalid overlay, refusal, or operational/git error). `lotan spec export-checker` reads `.lotan/scripts/spec_check.py` directly from `payload.Entries()`, guaranteeing a single source of truth with zero duplicated Python files.

## 2. Shared Research Catalog (`internal/researchstd`)

Add `DomainSpec = "spec"` to `internal/researchstd/types.go` (`Domains = []string{DomainSkill, DomainPersona, DomainContext, DomainSpec}`) and seed `internal/researchstd/sources.toml` (`catalog_version = "2026.12.2"`):

| Source ID | Reference | Key Standard Grounding |
|---|---|---|
| `iso:29148` | ISO/IEC/IEEE 29148:2018 | Individual/set requirement quality: singular, unambiguous, implementation-free, verifiable, traceable. |
| `ietf:rfc8174` | RFC 2119 + RFC 8174 (BCP 14) | Uppercase normative keywords (`SHALL`/`MUST`/`SHOULD`/`MAY`) carry binding force; lowercase is informative. |
| `mavin:ears` | Mavin et al., IEEE RE 2009/2016 | EARS 5 sentence patterns (`Ubiquitous`, `WHEN`, `WHILE`, `IF...THEN`, `WHERE`) eliminating compound requirements. |
| `adzic:sbe` | Gojko Adzic, *Specification by Example* | Concrete `GIVEN`/`WHEN`/`THEN` behavioral scenarios as living test oracles. |
| `evans:ddd` | Eric Evans, *Domain-Driven Design* | Bounded-context capability taxonomy (`domain/subdomain/capability`) over technical-layer splits or monoliths. |
| `fowler:sdd` | Birgitta Böckeler / Martin Fowler (2025) | Spec-anchored SDD: living specs co-evolving with code and guarded continuously by CI traceability. |
| `openspec:spec` | OpenSpec 2.x Specification Format | Canonical `openspec/specs/<path>/spec.md`, delta `ADDED`/`MODIFIED`/`REMOVED`/`RENAMED`, `### Requirement:` / `#### Scenario:`. |
| `chroma:context-rot` | Existing source (add `"spec"` domain) | Modular specs prevent context decay when agents load specifications. |

`internal/cli/standards_cmd.go` loads `specstd.Builtin()` in `builtinSuites()` and updates `standardsStatusText` to print `skill=%d persona=%d context=%d spec=%d`.

## 3. Specification Standard (`internal/specstd`)

Embedded `internal/specstd/standards.toml` (`schema_version = 1`, `standards_version = "2026.12"`):

### 3.1 Limits & Defaults
```toml
[limits]
min_path_depth = 2           # relative to openspec/specs/: <domain>/<cap>/spec.md
max_path_depth = 4           # <domain>/<sub1>/<sub2>/<cap>/spec.md
max_spec_lines = 500
max_requirements_per_spec = 30
max_requirement_chars = 500
max_readme_bytes = 24576
max_file_bytes = 1048576

waiver_categories = [
  "external-repo:",
  "ci-workflow:",
  "infra-or-deploy:",
  "non-runtime-doc:",
  "meta-or-migration:",
]
```

### 3.2 Rules Table
- **Locked machine errors (`severity = "error"`, `locked = true`):**
  1. `sections-required` — spec file has both `## Purpose` (non-empty) and `## Requirements` (fenced blocks ignored).
  2. `requirement-title-unique` — no duplicate normalized `### Requirement: <Title>` within one file.
  3. `scenario-required` — every `### Requirement:` has at least one `#### Scenario:`.
  4. `links-valid` — every relative Markdown link resolves inside repo root (`mdstruct.LinkChecker`).
  5. `path-leak` — no machine-local paths (`/home/...`, `/Users/...`, `C:\...`) via `mdstruct.CheckPathLeaks`.
  6. `secret-leak` — no PEM private-key headers (`BEGIN ... PRIVATE KEY`) or anchored token-shaped static credentials (`(?<![A-Za-z0-9._-])s\.[A-Za-z0-9]{24}\b`, `hvs\.[A-Za-z0-9_-]{20,}`, `ghp_[A-Za-z0-9]{36}`, `glpat-[A-Za-z0-9_-]{20,}`, `AKIA[0-9A-Z]{16}`, `sk-ant-[A-Za-z0-9_-]{20,}`) in spec text.
  7. `path-kebab-case` — directory segments under `openspec/specs/` match `^[a-z0-9]+(?:-[a-z0-9]+)*$`.
- **Advisory machine warnings (`severity = "warning"`, `locked = false`, promotable or suppressible via `.agents/spec-standards.toml`):**
  8. `rfc2119-keyword` — requirement prose includes an uppercase RFC 2119/8174 keyword (`SHALL`, `MUST`, `SHOULD`, `MAY`).
  9. `scenario-markers-bold` — scenario step bullets use bold `- **GIVEN**`/`- **WHEN**`/`- **THEN**`/`- **AND**` (catching unbolded `- WHEN`/`- THEN`).
  10. `requirement-length` — requirement statement body (excluding scenarios) stays within `max_requirement_chars`.
  11. `spec-monolith-size` — spec file stays within `max_spec_lines` and `max_requirements_per_spec`.
  12. `taxonomy-depth` — spec path depth under `openspec/specs/` lies in `[min_path_depth, max_path_depth]`.
  13. `taxonomy-leaf-only` — a directory holding `spec.md` has no nested descendant `spec.md` files.
  14. `readme-bloat` — optional domain `README.md` under `openspec/specs/` stays within `max_readme_bytes` and avoids append-only `Later delta:` changelog essays.
  15. `waiver-category` — when a waiver file or `@spec-waiver:` is audited, its reason begins with one of the configured `waiver_categories`.
- **Rubric criteria (`mode = "rubric"`, emitted with `lotan spec audit --rubric`):**
  - `ears-clarity`, `requirement-atomicity`, `contract-not-implementation` (no internal types, IPs, ports, sizing, or secret paths), `scenario-completeness` (happy + failure/boundary paths), `domain-cohesion`, `truthful-test-binding`.

### 3.3 Overlay Contract (`.agents/spec-standards.toml`)
Follows `contextstd.Load` exactly: overlays may tighten numeric `[limits]` (never loosen locked invariants), promote warnings to `error` or `suppress` unlocked warnings via `[[overrides]]`, and replace/extend `waiver_categories` (non-empty list of `<kebab>:` tokens). Relaxing a `locked = true` rule, setting negative limits, or unknown TOML keys fail closed with exit `2`.

`tehomio/lotan` commits `.agents/spec-standards.toml` configuring its 5 existing waiver categories (`external-repo:`, `ci-workflow:`, `repro-or-container:`, `skill-eval:`, `meta-or-one-time-migration:`) and promoting `rfc2119-keyword`, `scenario-markers-bold`, and `taxonomy-leaf-only` to `error` (clean after Phase 2; added in Phase 1 with `scenario-markers-bold` promoted in Phase 2 once the 4 legacy lines in `cli/spec.md` are fixed, OR fixing those 4 lines cleanly in Phase 2).

## 4. `internal/speclint`, `internal/specaudit`, `internal/spectrace` & CLI Contracts

### 4.1 `internal/speclint` & `internal/specaudit`
- Target accepts either a repository root (scanning `spec_glob`, default `openspec/specs/**/spec.md`, plus domain `README.md` files under `openspec/specs/` and resolved `waiver_file` when present) or a single `spec.md` file (file-local rules only; skips repo-wide taxonomy/waiver-file checks).
- `speclint.Lint(target, opts)` executes all 7 locked machine rules strictly on `spec_glob` files (`openspec/specs/**/spec.md`, leaving `openspec/specs/**/README.md` to `specaudit`'s `readme-bloat` rule so pre-Phase-2 `README.md` cleanup does not block Wave 3 CI) (`lotan.spec.lint/v1`).
- `specaudit.Audit(target, opts)` runs `specstd.Load` (built-in + optional `--standards <file>` or `<repo>/.agents/spec-standards.toml`), executes all machine rules (locked + advisory with overlay severities), auto-discovers `waiver_file` in repo mode from `.agents/lifecycle.toml` `[spec_tests]` (falling back to `.agents/spec-waivers.toml` if present) whenever `--waiver-file` is omitted, checks waiver reasons against `waiver_categories`, computes summary counts (`specs_total`, `requirements_total`, `scenarios_total`, `errors`, `warnings`), and attaches rubric criteria when `--rubric` is set (`lotan.spec.audit/v1`).

### 4.2 `internal/spectrace` & `internal/lifecycleconfig` Updates
- **`duplicate-requirement` error in `internal/spectrace/specs.go`:** Track duplicate normalized `### Requirement: <Title>` headings within one canonical spec file instead of silently skipping (`specs.go:167-169`); emit a `duplicate-requirement` error finding with file + line so `lotan spec check` fails closed (exit `1`).
- **`[spec_tests].check_command` in `internal/lifecycleconfig/spectests.go`:** Add optional `CheckCommand Point[*string]` (`check_command`, `singleLine` rule, data-only — never executed by Go code, layered `Core -> Global -> Repo -> HomeLocal`, empty string clears lower layer). Enables stealth consumer repos to configure `check_command = "python3 scripts/spec_check.py"` inside `~/.lotan/overlay/repos/<key>/lifecycle.toml` without committing `.agents/lifecycle.toml`.
- **`lotan spec check` CLI overrides (`internal/cli/spec_cmd.go`):** Add optional `--spec-glob GLOB`, repeatable `--test-glob GLOB`, and `--waiver-file PATH` flags. When any override flag is passed, check runs even if `[spec_tests] enabled` is `false` (and works without `.agents/lifecycle.toml` or when `test_globs` is passed on CLI). Invalid globs/paths exit `2`.

### 4.3 `lotan spec` CLI Subcommands
```
lotan spec check [--diff-base REF] [--all] [--require-every-spec]
                 [--spec-glob GLOB] [--test-glob GLOB]... [--waiver-file PATH] [--json]
lotan spec standards [--standards FILE] [--json]
lotan spec lint <path> [--spec-glob GLOB] [--json]
lotan spec audit <path> [--standards FILE] [--spec-glob GLOB] [--waiver-file PATH] [--rubric] [--json]
lotan spec export-checker [--out PATH] [--force] [--check] [--init-config] [--json]
```
- `export-checker` defaults to `--out scripts/spec_check.py` (refuses absolute/`..` escape outside cwd/repo, refuses overwriting an existing file without `--force` with exit `2`).
- `--check` compares `--out` against the embedded payload's `.lotan/scripts/spec_check.py` (exit `0` up-to-date, `1` missing or drifted, `2` usage/path error).
- `--init-config` writes `openspec/spec-check.toml` (refusing overwrite without `--force`) pre-populated with clean defaults and prints a ready-to-paste GitHub Actions CI step (never editing `.github/`).
- JSON schemas: `lotan.spec.check/v1`, `lotan.spec.standards/v1`, `lotan.spec.lint/v1`, `lotan.spec.audit/v1`, `lotan.spec.export-checker/v1`.

## 5. Standalone Python 3.11+ Checker (`.lotan/scripts/spec_check.py`)

Single-file Python 3.11+ stdlib-only script (`tomllib`, `pathlib`, `re`, `subprocess`, `json`, `argparse`) stamped with `# spec-checker-version: 1.0.0`:

- **Config resolution (precedence: CLI flags > `--config FILE` > `openspec/spec-check.toml` > `.agents/lifecycle.toml` `[spec_tests]` > defaults):**
  - `spec_glob` (default `openspec/specs/**/spec.md`), `test_globs` (list), `coverage_mode` (`diff` | `all`, default `diff`), `require_every_spec` (bool), `waiver_file` (optional TOML path), `waiver_categories` (optional allowlist), `lint` (bool, default `true`).
- **Two integrated passes (toggleable via `--no-lint` or `--lint-only`):**
  1. **Core structural spec lint:** `sections-required`, `requirement-title-unique`, `scenario-required`, `path-kebab-case`, `path-leak`, `secret-leak`, relative link existence (errors) + `rfc2119-keyword`, `scenario-markers-bold`, `taxonomy-leaf-only`, `taxonomy-depth`, `spec-monolith-size`, `waiver-category` (warnings, or errors with `--strict-warnings`).
  2. **Bidirectional traceability (1:1 parity with `internal/spectrace` for comment annotations):**
     - Indexes canonical `spec_glob` + active deltas `openspec/changes/<change>/specs/**/spec.md` (excluding `archive/`), ignoring fenced code blocks.
     - Scans `test_globs` across all languages for `@spec-ref:`, `@spec-waiver:`, `@spec-drift-reviewed:` inside `//`, `#`, `/* */`, `*`, `--`, `<!-- -->` comments.
     - Loads TOML `waiver_file` (`[[waiver]]` with strict keys, duplicate check, non-empty reason).
     - Runs `git` (scrubbing `GIT_DIR`, `GIT_WORK_TREE`, `GIT_INDEX_FILE`) for `--diff-base`: `merge-base`, `diff --name-only`, `diff -U0`, `show`, mapping `ADDED`/`MODIFIED`/`REMOVED` spans identically to `internal/spectrace/check.go`.
     - Emits `lotan.spec.check/v1` with `--json` (adding optional `lint_findings` when lint ran) and exits `0` clean, `1` error findings, `2` usage/config/git error.
- **Parity guarantee:** Two Go parity tests lock Go and Python together on every `mise run go:test`:
  1. `internal/spectrace/python_parity_test.go` (Wave 2) runs both Go `spectrace.Check` and `python3 .lotan/scripts/spec_check.py --no-lint --json` against shared traceability fixture repos (clean, dangling-ref, uncovered-requirement, duplicate-requirement, spec-drift `MODIFIED`/`REMOVED`, TOML + inline waivers, unarchived planning delta, nested 4-level spec) and asserts identical exit codes and finding rule sets.
  2. `internal/speclint/python_lint_parity_test.go` (Wave 3, once both `speclint` and `spec_check.py` exist) runs both Go `speclint.Lint` and `python3 .lotan/scripts/spec_check.py --lint-only --json` against shared structural lint fixtures and asserts matching error rules and exit codes.

## 6. `lotan-spec-*` Skill Family & Workflow Integration

### 6.1 Skills (`.lotan/skills/`)
Registered in `internal/adapters/skill.go` (`SpecAuthoringSkill = "lotan-spec-author"`, added to `UserScopeSkills`, 20 total lifecycle skills; only the 4 `*-author` routers are passively advertised, paying ~250 B of the 8,131 B available always-loaded context headroom):
- `lotan-spec-author.md` (advertised router): decides placement (canonical behavioral spec vs `design.md` vs `docs/` vs `AGENTS.md`), routes to exactly one hidden sibling:
  - `lotan-spec-create.md` (`disable-model-invocation: true`): reads `lotan spec standards`, chooses bounded-context `<domain>/<subdomain>/.../spec.md` leaf path, writes RFC 2119 + EARS + BDD scenarios, avoids internal symbols/IPs/secrets, hands off to audit + enforce.
  - `lotan-spec-audit.md` (`disable-model-invocation: true`): runs `lotan spec audit --rubric --json <path>` (or `python3 scripts/spec_check.py --lint-only` when `lotan` is absent), resolves errors/warnings, grades all 6 rubric criteria.
  - `lotan-spec-enforce.md` (`disable-model-invocation: true`): sets up and runs bidirectional spec-to-test enforcement — direct `lotan spec check` + `[spec_tests]` when using Lotan, OR `lotan spec export-checker --init-config` (`scripts/spec_check.py` + `openspec/spec-check.toml` + CI snippet) for stealth/non-Lotan repos; binds tests truthfully (`@spec-ref:` / `SpecRefs`) or justifies waivers with allowed categories.
- Every skill ships `<name>/evals/evals.json` and `<name>/tests/` passing `mise run go:skills:lint` and blast-radius `lotan skill eval`.

### 6.2 Workflow & Persona Touchpoints
- **`lotan-research.md`, `architect.md`, `plan-architect.md`:** Reference `lotan spec standards` / `lotan spec audit` when authoring or cold-reviewing `specs/**/spec.md` deltas (leaf-only bounded-context paths, RFC 2119 + EARS + bold scenarios, no monolith bloat, concise domain READMEs).
- **`lotan-build.md`, `lotan-epic-acceptance.md`, `sdet.md`, and `.beads/formulas/lotan-{build,build-direct,epic-acceptance}.formula.toml`:** Document and apply the dual-mode spec-check dispatch precedence:
  1. If `lotan` is on `PATH`: run resolved `[spec_tests].check_command` (with `--diff-base origin/<base>`) when set, else `lotan spec check --diff-base origin/<base>`.
  2. If `lotan` is NOT on `PATH`: if `scripts/spec_check.py` exists, run `python3 scripts/spec_check.py --diff-base origin/<base>`.
- **`lotan-frontier-research-update.md`:** Add `specstd` and `go:specs:lint` alongside `skill`/`persona`/`context`.

## 7. Phase 2: `tehomio/lotan` Monolith Spec Split & `README.md` Trim

### 7.1 `internal/itaudit/specs.go` & `.agents/lifecycle.toml` `**` Support
- Update `internal/itaudit/specs.go`: widen `specFilePattern` to `^openspec/specs/lotan/[a-z0-9-]+(?:/[a-z0-9-]+)*/spec\.md$` and replace `fs.Glob(fsys, specsDir+"/*/spec.md")` with `fs.WalkDir` collecting every `spec.md` under `openspec/specs/lotan/`.
- Update `.agents/lifecycle.toml`: `spec_glob = "openspec/specs/lotan/**/spec.md"`.

### 7.2 Target Nested Taxonomy for `openspec/specs/lotan/`
Every split directory is **leaf-only** (the old monolithic `<domain>/spec.md` is removed once all requirements move into `<domain>/<subdomain>/spec.md`). The 7 already-small capabilities (`journal`, `dashboard`, `harness`, `tiers`, `testing`, `bench`, `forge`, all <=309 lines / <=24 reqs) remain at 2 levels.

| Legacy Monolith (lines / reqs) | Target Subdomains (`openspec/specs/lotan/.../spec.md`) |
|---|---|
| `cli` (1,845 / 137) | `cli/core`, `cli/drains`, `cli/supervisor`, `cli/release`, `cli/suites` |
| `supervisor-server-actions` (1,386 / 80) | `supervisor-server-actions/auth-and-relay`, `supervisor-server-actions/release-control`, `supervisor-server-actions/defects-and-ops`, `supervisor-server-actions/security-and-vault` |
| `observability` (1,383 / 98) | `observability/tracing`, `observability/metrics-and-logs`, `observability/telemetry-config`, `observability/harness-extension` |
| `configuration` (1,359 / 96) | `configuration/core-and-layers`, `configuration/lifecycle`, `configuration/supervisor-and-server`, `configuration/tiers-and-usage` |
| `worker` (1,151 / 84) | `worker/multiplexer`, `worker/execution`, `worker/isolation` |
| `admission` (906 / 60) | `admission/drains-and-priority`, `admission/research-and-hub`, `admission/closeout-and-acceptance` |
| `throttling` (558 / 34) | `throttling/usage-and-fallback`, `throttling/disk-and-hygiene` |
| `web` (520 / 48) | `web/hub-api-and-auth`, `web/dashboard-ui` |
| `payload` (456 / 40) | `payload/install-and-rendering`, `payload/bundled-suites` |

### 7.3 Mechanical Rebinding & Zero-Drift Migration Protocol
Because every moved requirement keeps its exact `### Requirement: <Title>` verbatim and only changes its `<spec-file>` path:
- Each Phase 2 split task performs the split AND mechanically rewrites every affected `@spec-ref:`, Go `itest.Register` `SpecRefs`, `.agents/spec-waivers.toml` `spec_ref`, and doc reference in the same commit.
- Before removing a legacy monolith file, check any active unarchived changes in `openspec/changes/*/specs/` on the branch head and update any delta referencing the moved requirements' target paths so active changes stay resolvable.
- Fix the 4 unbolded scenario markers in `cli/drains` (formerly `cli/spec.md:650-686`), then promote `scenario-markers-bold` and `taxonomy-leaf-only` to `error` in `.agents/spec-standards.toml`.
- Trim `openspec/specs/lotan/README.md` from ~120 KB to a concise domain/subdomain table (<12 KB) listing ownership, public surfaces, spec path, and code paths, pointing to `openspec/changes/archive/` for historical deltas (fixing the stale 2-level OpenSpec 1.14.1 note).
- In the final Phase 2 task, sync `spec-standard-suite`'s own delta specs into the split canonical targets (`cli/suites/spec.md`, `configuration/lifecycle/spec.md`, `payload/bundled-suites/spec.md`, `testing/spec.md`) so `lotan spec check --all --require-every-spec`, `lotan spec audit`, `mise run go:specs:lint`, `mise run go:it:audit`, and `openspec validate --specs` all exit `0`.

## 8. Failure Modes & Mitigations

| Failure Mode | Mitigation |
|---|---|
| Duplicate `### Requirement:` silently masks an uncovered requirement | `spectrace` + `speclint` + `spec_check.py` all emit `duplicate-requirement` / `requirement-title-unique` errors (exit `1`). |
| Consumer repo without `lotan` cannot run spec checks in CI | `lotan spec export-checker --init-config` writes zero-dep Python 3.11+ `scripts/spec_check.py` + `openspec/spec-check.toml` and prints a CI snippet; workflows fall back to `scripts/spec_check.py` when `lotan` is absent. |
| Python checker silently drifts from Go `spectrace` / `speclint` | `python_parity_test.go` exercises both engines on shared fixtures on every `mise run go:test`; `# spec-checker-version:` + `--check` detects exported script drift in consumer repos. |
| Overlay tries to weaken locked structural errors | `specstd.Load` refuses relaxing any `locked = true` rule with exit `2`. |
| Phase 2 monolith split breaks 1,780 test refs or triggers `spec-drift` | Each split task moves verbatim requirement titles and rebinds all `@spec-ref:`, `SpecRefs`, and waivers in the same commit; `lotan spec check --diff-base origin/main --all --require-every-spec` and `mise run go:it:audit` gate every PR. |
| Active unarchived `openspec/changes/*` target a split spec | Phase 2 checks active `openspec/changes/*/specs/` on branch head and re-targets delta files to the corresponding split subdomain paths. |

## 9. Testing Strategy (per `docs/testing.md`)

- **Unit tests (`mise run go:test:race`):**
  - `internal/researchstd`: 4-domain catalog integrity & orphan checks.
  - `internal/specstd`: manifest load, `.agents/spec-standards.toml` overlay tightening/promotion/suppression, `waiver_categories` override, and exit-`2` refusal on locked-rule relaxation or unknown keys.
  - `internal/speclint` & `internal/specaudit`: every locked error and advisory warning rule, `--rubric`, repo-root vs single-file modes, symlink-escape refusal, waiver-category checks.
  - `internal/spectrace` & `internal/speclint`: `duplicate-requirement` error, arbitrary `**` depth specs, `internal/spectrace/python_parity_test.go` (Go `spectrace.Check` vs `spec_check.py --no-lint`), and `internal/speclint/python_lint_parity_test.go` (Go `speclint.Lint` vs `spec_check.py --lint-only`).
  - `internal/lifecycleconfig`: `[spec_tests].check_command` layering, empty-string clear, single-line validation in `internal/lifecycleconfig/acceptance_spectests_test.go` (updating `defaultSpecTests()` and `internal/cli/testdata/status-lifecycle.golden`).
  - `internal/cli`: `lotan spec {standards,lint,audit,export-checker,check}` flags, JSON schemas, exit codes `0`/`1`/`2`, `--check` drift detection, `--init-config`, and `lotan standards {status,check}` 4-domain output.
  - `internal/itaudit`: arbitrary-depth `openspec/specs/lotan/**/spec.md` indexing and drift checks.
- **Skill tests & mandatory blast-radius evals:** `mise run go:skills:lint` (`--require-evals`) + `lotan skill eval prepare --affected origin/main` / `run --approve-model-run --parallel 4 --max-cost-usd 25` / `score --json` (zero lint-only exemption).
- **Offline corpus gates:** `mise run go:standards:check`, `mise run go:specs:lint`, `mise run go:adapters:check`, `mise run go:context:lint`, `mise run go:it:audit`, `openspec validate --specs`.

### `## IT Impact`
- **update `IT-ISO-06`** (`internal/itest/seam_isolation_test.go`): extend the existing user-scope lifecycle skill verification from 16 to 20 skills (4 passively advertised `*-author` routers including `lotan-spec-author`, 16 hidden siblings including `lotan-spec-{create,audit,enforce}`) and verify `.lotan/scripts/spec_check.py` is bundled in user core.
- **update `IT-COND-11`** (`internal/itest/seam_conductor_test.go`, `condSpecCheck`): add a fast sub-check exercising the compiled `lotan` binary for `lotan spec audit`, `lotan spec export-checker --init-config`, `lotan spec export-checker --check`, and `python3 scripts/spec_check.py --json` in a temp git repo, and point `internal/itaudit/manifests.go` `"spec"` to `"it:IT-COND-11"`.
- **Net new Tier-1 scenarios:** `0` (stays at 54/60 budget).

### `[spec_tests]` Binding Plan
Every new/modified behavioral requirement in `cli`, `configuration`, `payload`, and `testing` binds via `@spec-ref:` on its Go unit/parity tests (`internal/cli/spec_cmd_test.go`, `internal/cli/standards_cmd_test.go`, `internal/lifecycleconfig/acceptance_spectests_test.go`, `internal/spectrace/python_parity_test.go`, `internal/speclint/python_lint_parity_test.go`, `internal/specaudit/audit_test.go`, `internal/itaudit/audit_test.go`) and `SpecRefs` on `IT-ISO-06` / `IT-COND-11` (added in Wave 8 once deltas sync into canonical specs so Wave 5 `go:it:audit` stays green standalone). Only pure skill-prose workflow dispatch (if no runtime surface covers it) uses a `skill-eval:` waiver in `.agents/spec-waivers.toml`; zero runtime Go or Python behavior is waived.
