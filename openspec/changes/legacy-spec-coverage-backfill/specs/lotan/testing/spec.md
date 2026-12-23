## MODIFIED Requirements

### Requirement: Cross-language spec-to-test annotations, bidirectional diff coverage, and per-spec floor

`internal/spectrace` and `lotan spec check` SHALL recognize universal source-comment annotations (`@spec-ref: <spec>#<Title>`, `@spec-waiver: <spec>#<Title> | <reason>`, `@spec-drift-reviewed: <id>`) in any language alongside Go `itest.Register` `SpecRefs` and optional structured TOML waivers (`waiver_file`). They SHALL enforce Test -> Spec resolution and drift (failing on dangling refs, referenced `REMOVED` requirements, or `MODIFIED` requirements without a changed test file or drift-review note) AND Spec -> Test coverage: failing on uncovered `ADDED`/`MODIFIED` requirements in `coverage_mode = "diff"`, failing on any uncovered requirement in `coverage_mode = "all"`, and failing on any 0%-covered unwaived spec file when `require_every_spec = true`. In both coverage modes, coverage and drift SHALL inspect only canonical `spec_glob` files and SHALL NOT count unarchived planning deltas under `openspec/changes/*/specs/` (which describe work not built yet) until they are synced or archived; such deltas stay indexed so a `@spec-ref:` to them resolves. `tehomio/lotan` SHALL enable `[spec_tests]` in `.agents/lifecycle.toml` with `coverage_mode = "all"`, `require_every_spec = true`, `run_command = "mise run go:test:it"`, and multi-boundary `test_globs` covering all CI-gated behavioral suites (`internal/**/*_test.go`, `.lotan/harness/lotan/test/*.test.ts`, `internal/hubui/web/test/*.test.ts`, `internal/hubui/web/test/*.test.tsx`, `internal/hubui/web/e2e/*.spec.ts`). Entries in `.agents/spec-waivers.toml` SHALL be restricted to five allowlisted non-unit/non-IT categories (`external-repo:`, `ci-workflow:`, `repro-or-container:`, `skill-eval:`, `meta-or-one-time-migration:`), each citing its concrete verifier; waiving live Go, TypeScript, or Hub UI runtime behavior SHALL be prohibited.

#### Scenario: Full-repo `coverage_mode = "all"` enforces 100% requirement coverage across multi-boundary suites

- **WHEN** `lotan spec check --all --require-every-spec --json` runs on `tehomio/lotan` with `[spec_tests] coverage_mode = "all"` and multi-boundary `test_globs`
- **THEN** every `### Requirement:` across `openspec/specs/lotan/*/spec.md` resolves either to >=1 genuine behavioral Go/TypeScript/Playwright test (`@spec-ref:` or `itest.Register` `SpecRefs`) or to an allowlisted entry in `.agents/spec-waivers.toml`, and `lotan spec check` exits `0`
- **AND** adding an uncovered `### Requirement:` or introducing a dangling `@spec-ref:` fails closed with exit `1`

#### Scenario: Unarchived planning deltas are not counted in either coverage mode

- **WHEN** an unarchived change under `openspec/changes/<change>/specs/` ADDs a requirement that no test binds yet
- **THEN** `lotan spec check` in `coverage_mode = "diff"` and in `coverage_mode = "all"` (or `--all`) neither counts nor reports that requirement, and exits `0`
- **AND** once the requirement is synced into the canonical `spec_glob` files it is counted, and an unbound one fails closed with exit `1`

#### Scenario: Language-agnostic `@spec-ref:` and `@spec-waiver:` satisfy bidirectional check

- **WHEN** a non-Go test file (such as Python, TypeScript, Rust, or SQL) annotates a test with `# @spec-ref: openspec/specs/app/auth/spec.md#Token rotation` or waives an external requirement with `# @spec-waiver: openspec/specs/app/auth/spec.md#External IdP | verified in IdP repo`
- **THEN** `lotan spec check` resolves both annotations against `spec_glob`, passes with exit `0`, and fails with exit `1` if any waiver omits its justification or targets a nonexistent requirement

#### Scenario: `require_every_spec = true` forbids zero-coverage capability specs

- **WHEN** `require_every_spec = true` is enabled and a spec file matched by `spec_glob` has zero linked tests and at least one unwaived requirement
- **THEN** `lotan spec check` reports an `uncovered-spec-file` finding naming that spec file and exits `1`
