## ADDED Requirements

### Requirement: Benchmark JSON document schemas (`lotan.bench.*/v1`)
From Phase 1B (`v0.8.0`) onward, all benchmark JSON documents (`init`, `validate`, `plan`, `run`, `judgment`, `snapshot`, `report`, `compare`) and committed golden snapshots SHALL use the `lotan.bench.<kind>/v1` schema identifier. During Expand, readers SHALL accept both `lotan.bench.<kind>/v1` and legacy `shachar.bench.<kind>/v1`; in Contract, readers SHALL accept `lotan.bench.<kind>/v1` only.

#### Scenario: Contract benchmark validator rejects legacy `shachar.bench.snapshot/v1`
- **WHEN** a dataset snapshot carries `"schema": "shachar.bench.snapshot/v1"` under the Contract binary
- **THEN** `lotan bench validate` rejects the snapshot with a schema mismatch error
