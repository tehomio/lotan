## ADDED Requirements

### Requirement: `lotan spec check` enforces cross-language bidirectional spec-to-test traceability

`lotan` SHALL expose the offline `spec check [--diff-base <ref>] [--all] [--require-every-spec] [--json]` subcommand. It SHALL resolve lifecycle `[spec_tests]`, skip cleanly with exit `0` when `[spec_tests]` is disabled and no explicit strict flag is set, and otherwise run bidirectional Spec <-> Test verification (`lotan.spec.check/v1` JSON schema), exiting `0` when clean, `1` on coverage/dangling/drift findings, and `2` on invalid flags, configuration, or git errors.

#### Scenario: `lotan spec check` passes on covered requirements and fails on uncovered or dangling references

- **WHEN** a repository enables `[spec_tests]` and adds a new `### Requirement:` without a matching `@spec-ref:`, Go `itest.Register` `SpecRef`, or justified waiver
- **THEN** `lotan spec check --diff-base origin/main --json` emits `lotan.spec.check/v1` naming the `uncovered-requirement` finding and exits `1`
- **AND** once a matching `@spec-ref:` or `SpecRef` is added, `lotan spec check --diff-base origin/main --json` exits `0`

#### Scenario: Disabled `[spec_tests]` skips cleanly

- **WHEN** `lotan spec check --json` runs in a repository whose resolved `[spec_tests] enabled` is `false` without `--all` or `--require-every-spec`
- **THEN** it emits `lotan.spec.check/v1` with `enabled: false`, `skipped: true`, and exits `0`

### Requirement: `lotan supervisor epic waive` records `head_sha`-pinned acceptance waivers

`lotan supervisor` SHALL provide `epic waive --hub-repo R --head-sha SHA --reason TEXT [--json] EPIC_ID` (calling the hub's `RoleAdmin`-only waiver endpoint) and `epic waive --local --head-sha SHA --reason TEXT [--json] EPIC_ID` (updating local epic bead metadata `acceptance_json` and journalling `epic.acceptance_waived` in standalone mode). Empty reasons or non-40-hex SHAs SHALL exit `2`.

#### Scenario: Local standalone waiver unblocks an epic for the waived `head_sha`

- **WHEN** an operator runs `lotan supervisor epic waive --local --head-sha <40-hex> --reason "Emergency hotfix verified manually" --json lotan-abc`
- **THEN** `lotan-abc`'s metadata `acceptance_json` records `status = "waived"` with the exact `head_sha`, reason, and timestamp, `epic.acceptance_waived` is journalled on `_scheduler`, and the command exits `0`

### Requirement: `status` surfaces resolved lifecycle `[acceptance]` and `[spec_tests]` policy

`lotan status` (text and `--json`) SHALL include resolved `acceptance` and `spec_tests` objects under `lifecycle` (each field carrying its `value` and `source`) whenever lifecycle configuration is present.

#### Scenario: Status JSON and text expose lifecycle `[acceptance]` and `[spec_tests]`

- **WHEN** `.agents/lifecycle.toml` configures `[acceptance]` and `[spec_tests]`
- **THEN** `lotan --json status` includes `.lifecycle.acceptance` and `.lifecycle.spec_tests` with their resolved values and layer sources
- **AND** `lotan status` text renders `acceptance [<source>]: ...` and `spec_tests [<source>]: ...` lines under `lifecycle:`
