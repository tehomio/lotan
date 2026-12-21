## ADDED Requirements

### Requirement: Lifecycle `[acceptance]` table fields, defaults, and layering

`.lotan/adapters/lifecycle.toml`, `.agents/lifecycle.toml`, `~/.lotan/lifecycle.toml`, and `~/.lotan/repos/<key>/lifecycle.toml` SHALL accept an optional `[acceptance]` table with `mode` (`"required"` default, or `"off"`) and `max_remediation_rounds` (integer `0..5`, default `2`). `lifecycleconfig.ResolveLayered` SHALL merge fields in `Core -> Global -> Repo -> HomeLocal` order with per-field `Source` attribution and refuse unknown keys or out-of-range values naming `acceptance.<key>`.

#### Scenario: Absent `[acceptance]` table resolves default-on core policy

- **WHEN** no lifecycle layer overrides `[acceptance]`
- **THEN** `lifecycleconfig.ResolveLayered` returns `acceptance.mode = "required"` and `acceptance.max_remediation_rounds = 2` with `source = "core"`

#### Scenario: Invalid `[acceptance]` values fail closed naming the key

- **WHEN** a lifecycle layer sets `acceptance.mode = "advisory"` or `acceptance.max_remediation_rounds = 9`
- **THEN** `lifecycleconfig.ResolveLayered` fails with an error naming `acceptance.mode` or `acceptance.max_remediation_rounds`

### Requirement: Lifecycle `[spec_tests]` table fields, validation, and layering

`.lotan/adapters/lifecycle.toml`, `.agents/lifecycle.toml`, `~/.lotan/lifecycle.toml`, and `~/.lotan/repos/<key>/lifecycle.toml` SHALL accept an optional `[spec_tests]` table (`enabled` default `false`, `spec_glob` default `"openspec/specs/**/spec.md"`, `test_globs` default `[]`, optional single-line `run_command`, `coverage_mode` `"diff"` default or `"all"`, `require_every_spec` default `false`, and optional repo-relative `waiver_file`). `lifecycleconfig.ResolveLayered` SHALL layer fields in `Core -> Global -> Repo -> HomeLocal` order, never execute `run_command`, validate all globs and paths as clean repo-relative paths without `..`, and refuse `enabled = true` when effective `test_globs` is empty.

#### Scenario: Enabled `[spec_tests]` without `test_globs` is refused

- **WHEN** `.agents/lifecycle.toml` sets `[spec_tests] enabled = true` and omits or empties `test_globs`
- **THEN** `lifecycleconfig.ResolveLayered` fails naming `spec_tests.test_globs` and `lotan verify` reports a lifecycle finding

#### Scenario: Valid `[spec_tests]` declaration resolves layered policy

- **WHEN** `.agents/lifecycle.toml` configures `[spec_tests]` with `enabled = true`, `spec_glob = "openspec/specs/lotan/*/spec.md"`, `test_globs = ["internal/itest/**/*_test.go"]`, `run_command = "mise run go:test:it"`, `coverage_mode = "diff"`, `require_every_spec = true`, and `waiver_file = ".agents/spec-waivers.toml"`
- **THEN** `lifecycleconfig.ResolveLayered` resolves every field with `source = "repo"` and never executes `run_command`

### Requirement: Optional local-only `[worker] acceptance_command` configuration

The `[worker]` table SHALL accept an optional local-only `acceptance_command` argv list (refused in the committed `.agents/lotan.toml` layer like `command` and `research_command`). When unset, acceptance panes SHALL fall back to `[worker] command` with `AcceptanceGrantsSentence` expanded into `{grants}`. Both `acceptance_command` and `AcceptanceGrantsSentence` SHALL contribute to the worker prompt fingerprint.

#### Scenario: Committed `[worker] acceptance_command` is refused

- **WHEN** committed `.agents/lotan.toml` sets `[worker] acceptance_command = ["pi", "..."]`
- **THEN** configuration loading refuses it naming `worker.acceptance_command`
