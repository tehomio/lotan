# `lotan/configuration` Delta Specification

## ADDED Requirements

### Requirement: Optional `.agents/spec-standards.toml` repository standards overlay

Repositories MAY commit `.agents/spec-standards.toml` (or pass `--standards <file>`) to tighten `[limits]`, promote advisory spec rules to `error`, suppress unlocked warnings, or configure `waiver_categories`. Loading SHALL fail closed with exit `2` on unknown keys, invalid category tokens, negative limits, or any attempt to weaken a `locked = true` invariant.

#### Scenario: Overlay customizes waiver categories and promotes warnings without relaxing locks

- **WHEN** `.agents/spec-standards.toml` configures custom `waiver_categories` and promotes `rfc2119-keyword` to `error`
- **THEN** `lotan spec audit` applies the customized categories and fails on missing RFC 2119 keywords
- **AND** an overlay attempting to suppress or downgrade a locked rule such as `sections-required` is refused with exit `2`

## MODIFIED Requirements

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
