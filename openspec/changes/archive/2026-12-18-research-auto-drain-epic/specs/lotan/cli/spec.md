# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: `drain add --if-absent` enrolls safely and idempotently

`lotan drain add` SHALL accept `--if-absent` without changing non-`--if-absent` behavior. On an epic, `--if-absent` SHALL exit 0 as a no-op if already drained (preserving ceilings, notes, and allowances) or beneath an active parent drain, and SHALL exit 0 with a stderr warning without writing on contained-drain overlap or zero unfinished non-epic descendants. `--json` with `--if-absent` SHALL include `skipped: true` and `skip_reason` on skips and omit both otherwise.

#### Scenario: `--if-absent` preserves an active epic drain and its ceiling
- **WHEN** epic E is already an active drain with ceiling P2 and allowances, and `lotan drain add --if-absent E --note "research:demo"` runs
- **THEN** the command exits 0, journals no `focus.set` event, and E keeps ceiling P2, its original note, and its allowances

#### Scenario: `--if-absent` skips an epic beneath an active parent drain
- **WHEN** epic P is an active drain and `lotan drain add --if-absent C` runs for descendant epic C
- **THEN** the command exits 0, journals nothing, and reports C is already covered by P

#### Scenario: `--if-absent` warns and skips on contained drain or zero unfinished children
- **WHEN** `lotan drain add --if-absent E` runs for an epic E that contains an active sub-epic drain or has zero unfinished non-epic descendants
- **THEN** the command exits 0, journals nothing, and prints a warning to stderr naming the reason

#### Scenario: `--if-absent` skips an already-covered one-bead drain
- **WHEN** bead B is already a one-bead drain or sits beneath an active epic drain and `lotan drain add --if-absent B` runs
- **THEN** the command exits 0, journals nothing, and preserves other refusals such as closed status or `--max-priority`

#### Scenario: `--if-absent --json` reports skip metadata without altering plain `--json`
- **WHEN** `lotan --json drain add --if-absent E` skips an already-drained epic E
- **THEN** stdout is JSON with `"skipped": true` and `"skip_reason": "already-drained"`
- **AND** `lotan --json drain add F` without `--if-absent` omits `skipped` and `skip_reason`
