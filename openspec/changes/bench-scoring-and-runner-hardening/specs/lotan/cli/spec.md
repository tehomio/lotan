## ADDED Requirements

### Requirement: Eval runner `--unsafe-no-sandbox` escape hatch
`lotan bench run`, `lotan skill eval run`, `lotan persona eval run`, and `lotan context eval run` SHALL enforce OS-level trial sandboxing (`bwrap` on Linux, `sandbox-exec` on macOS) fail-closed by default and SHALL accept `--unsafe-no-sandbox` to explicitly opt out when running in environments without OS sandbox support.

#### Scenario: Eval run refuses when OS sandbox is unavailable unless `--unsafe-no-sandbox` is passed
- **GIVEN** an environment where `bwrap` (Linux) or `sandbox-exec` (macOS) is absent or cannot create a sandbox
- **WHEN** an operator invokes `lotan bench run --approve-model-run` (or `skill|persona|context eval run --approve-model-run`) without `--unsafe-no-sandbox`
- **THEN** the command MUST refuse before spending any model calls, name the unavailable sandbox capability and `--unsafe-no-sandbox` in stderr, and exit `2`;
- **AND WHEN** `--unsafe-no-sandbox` is explicitly passed
- **THEN** the command MUST execute trials unsandboxed inside the `0700` scratch directory.

### Requirement: `lotan bench compare` accepts `--allow-version-mismatch`
`lotan bench compare <base> <head>` SHALL refuse with exit `2` when `base` and `head` differ in `dataset_version`, and SHALL accept `--allow-version-mismatch` to proceed with a visible warning on stderr and in the comparison output.

#### Scenario: Version-mismatched compare exits 2 by default and warns when overridden
- **GIVEN** two snapshots or runs for the same `dataset_id` whose `dataset_version` values differ
- **WHEN** `lotan bench compare <base> <head>` runs without `--allow-version-mismatch`
- **THEN** it MUST exit `2` with an error naming both versions and `--allow-version-mismatch`;
- **AND WHEN** `lotan bench compare --allow-version-mismatch <base> <head>` runs
- **THEN** it MUST emit a version-mismatch warning on stderr and include the warning in the comparison output and `lotan.bench.compare/v1` JSON.
