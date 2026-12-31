# `lotan/cli` Delta Specification

## ADDED Requirements

### Requirement: `lotan spec` standards, lint, audit, and export-checker subcommands

`lotan` SHALL expose offline `spec standards`, `spec lint`, `spec audit`, and `spec export-checker` subcommands alongside `spec check`, installing no telemetry and exiting `0` when clean (or warnings only), `1` on error findings or checker drift, and `2` on usage, invalid overlay, or operational errors.

#### Scenario: `lotan spec standards` and `audit` inspect specifications against resolved standards

- **WHEN** `lotan spec standards --json` and `lotan spec audit --rubric --json <path>` run against a repository
- **THEN** `standards` emits `lotan.spec.standards/v1` with hydrated `researchstd` sources and resolved limits, rules, and waiver categories
- **AND** `audit` emits `lotan.spec.audit/v1` with machine findings, counts, and rubric criteria, exiting `1` on any error finding

#### Scenario: `lotan spec export-checker` scaffolds and drift-checks the standalone Python script

- **WHEN** `lotan spec export-checker --init-config --json` runs in a repository
- **THEN** it writes the embedded zero-dependency Python checker to `scripts/spec_check.py` (refusing overwrite without `--force`) and writes `openspec/spec-check.toml` without modifying `.github/`
- **AND** `lotan spec export-checker --check` exits `0` when the exported file matches the bundled script and `1` when missing or modified

## MODIFIED Requirements

### Requirement: `lotan spec check` enforces cross-language bidirectional spec-to-test traceability

`lotan` SHALL expose offline `spec check` with `--diff-base`, `--all`, `--require-every-spec`, `--spec-glob`, repeatable `--test-glob`, `--waiver-file`, and `--json`. CLI overrides SHALL take precedence over `[spec_tests]`; disabled `[spec_tests]` without strict or override flags SHALL skip cleanly (exit `0`). Duplicate `### Requirement:` titles in one file SHALL emit `duplicate-requirement` (exit `1`). Output SHALL use `lotan.spec.check/v1`, exiting `0` clean, `1` findings, or `2` error.

#### Scenario: `lotan spec check` passes on covered requirements and fails on uncovered or dangling references

- **WHEN** a repository enables `[spec_tests]` and adds a new `### Requirement:` without a matching `@spec-ref:`, Go `itest.Register` `SpecRef`, or justified waiver
- **THEN** `lotan spec check --diff-base origin/main --json` emits `lotan.spec.check/v1` naming the `uncovered-requirement` finding and exits `1`
- **AND** once a matching `@spec-ref:` or `SpecRef` is added, `lotan spec check --diff-base origin/main --json` exits `0`

#### Scenario: Disabled `[spec_tests]` skips cleanly

- **WHEN** `lotan spec check --json` runs in a repository whose resolved `[spec_tests] enabled` is `false` without `--all` or `--require-every-spec`
- **THEN** it emits `lotan.spec.check/v1` with `enabled: false`, `skipped: true`, and exits `0`

#### Scenario: Standalone CLI overrides run `lotan spec check` without `.agents/lifecycle.toml`

- **WHEN** `lotan spec check --spec-glob 'openspec/specs/**/spec.md' --test-glob 'tests/**/*.py' --all --json` runs in a repository without `[spec_tests]` enabled
- **THEN** it executes bidirectional traceability against the supplied globs and emits `lotan.spec.check/v1` without requiring `.agents/lifecycle.toml`

#### Scenario: Duplicate requirement titles in one spec file fail closed

- **WHEN** a canonical spec file defines two `### Requirement:` headings with the same normalized title
- **THEN** `lotan spec check --json` reports a `duplicate-requirement` error finding naming the file and line and exits `1`

### Requirement: `lotan standards` cross-suite integrity and staleness subcommand family

`lotan` SHALL provide an offline `standards` subcommand family (`status` and `check`) backed by the shared compiled research registry (`internal/researchstd`) across all four embedded domain suites (`skill`, `persona`, `context`, and `spec`), emitting `lotan.standards.<action>/v1` JSON when `--json` is passed.

#### Scenario: `lotan standards check` verifies cross-suite citation integrity

- **WHEN** `lotan standards check --json` runs
- **THEN** it verifies that every rule across `skill`, `persona`, `context`, and `spec` standards cites an active source in the shared registry and that no active source is orphaned, exiting `0` when valid and `1` on any integrity violation

#### Scenario: `lotan standards status` reports review freshness and domain coverage

- **WHEN** `lotan standards status --stale-days 180 --json` runs
- **THEN** it reports each source's `id`, `reviewed_at`, `status`, citing rule counts per domain (`skill`, `persona`, `context`, `spec`), and staleness flag, and exits `0`
