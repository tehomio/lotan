## MODIFIED Requirements

### Requirement: CI and nightly workflows gate PRs on Tier-1 race runs and audit

`.github/workflows/ci.yml` SHALL run `go:it:audit` (with `-diff-base` on PRs) and `lotan spec check` (with `--diff-base` on PRs) inside `go-lint` and run `mise run go:test:it` (`-race`) in a dedicated parallel `go-integration` job required by the `ci` aggregator. `.github/workflows/nightly_tests.yml` SHALL run `mise run go:test:it:flake` (`-count=3 -race`) and Tier-2 `nightly_go_it_live`.

#### Scenario: PR CI gates on integration audit, bidirectional spec check, and race-enabled Tier-1 execution
- **WHEN** a pull request runs `.github/workflows/ci.yml`
- **THEN** `go-lint` executes `go:it:audit -diff-base origin/<base>` and `lotan spec check --diff-base origin/<base>`, and parallel job `go-integration` executes `mise run go:test:it` (`-race`) before the required `ci` aggregator succeeds

### Requirement: Agent workflows enforce freshness and active retirement of integration tests

`lotan-research` `design.md` SHALL require an `## IT Impact` section (`add`/`update`/`retire`/`none`, including `[spec_tests]` binding plans when enabled). `lotan-build`, `lotan-build-direct`, and `lotan-epic-acceptance` review/audit gates SHALL include `sdet`, trigger seam verification (`go:test:it`/`go:it:audit` when `internal/itest` and `internal/itaudit` exist) on seam or spec diffs, and run `lotan spec check` plus `[spec_tests] run_command` whenever lifecycle `[spec_tests] enabled` is true, skipping cleanly when neither applies. `test-verifier` SHALL allow flagging superseded pre-existing ITs in the same subsystem, and read-only `lotan-it-audit` SHALL support pre-minor-release audits.

#### Scenario: Seam or `[spec_tests]`-enabled PR triggers `sdet` verification while non-seam disabled PR skips cleanly
- **WHEN** a Build or Epic Acceptance branch modifies `internal/hubserver/`, `internal/supervisorrun/`, or `openspec/specs/lotan/`, or the repository enables `[spec_tests]`
- **THEN** the review/acceptance gate runs `go:test:it` and `go:it:audit` (when present) and `lotan spec check` plus `[spec_tests] run_command` (when enabled) and spawns `sdet` to verify coverage and retirement
- **AND** when a branch touches only non-seam files in a repo with `[spec_tests]` disabled, the gate records `it_seam_touched=false` and skips cleanly

## ADDED Requirements

### Requirement: Cross-language spec-to-test annotations, bidirectional diff coverage, and per-spec floor

`internal/spectrace` and `lotan spec check` SHALL recognize universal source-comment annotations (`@spec-ref: <spec>#<Title>`, `@spec-waiver: <spec>#<Title> | <reason>`, `@spec-drift-reviewed: <id>`) in any language alongside Go `itest.Register` `SpecRefs` and optional structured TOML waivers (`waiver_file`). They SHALL enforce Test -> Spec resolution and drift (failing on dangling refs, referenced `REMOVED` requirements, or `MODIFIED` requirements without a changed test file or drift-review note) AND Spec -> Test coverage: failing on uncovered `ADDED`/`MODIFIED` requirements in `coverage_mode = "diff"`, failing on any uncovered requirement in `coverage_mode = "all"`, and failing on any 0%-covered unwaived spec file when `require_every_spec = true`. `tehomio/lotan` SHALL enable `[spec_tests]` in `.agents/lifecycle.toml` with `coverage_mode = "diff"` and `require_every_spec = true`.

#### Scenario: Language-agnostic `@spec-ref:` and `@spec-waiver:` satisfy bidirectional check

- **WHEN** a non-Go test file (such as Python, TypeScript, Rust, or SQL) annotates a test with `# @spec-ref: openspec/specs/app/auth/spec.md#Token rotation` or waives an external requirement with `# @spec-waiver: openspec/specs/app/auth/spec.md#External IdP | verified in IdP repo`
- **THEN** `lotan spec check` resolves both annotations against `spec_glob`, passes with exit `0`, and fails with exit `1` if any waiver omits its justification or targets a nonexistent requirement

#### Scenario: `require_every_spec = true` forbids zero-coverage capability specs

- **WHEN** `require_every_spec = true` is enabled and a spec file matched by `spec_glob` has zero linked tests and at least one unwaived requirement
- **THEN** `lotan spec check` reports an `uncovered-spec-file` finding naming that spec file and exits `1`
