# lotan/forge Specification Delta

## ADDED Requirements

### Requirement: Supervisor merge and write operations are isolated in `internal/supervisorforge`
Supervisor-initiated GitHub/GHES write operations (`merge --match-head-commit`, PR title/body edit, PR file listing, PR close/reopen, and release asset view/download) SHALL live exclusively in `internal/supervisorforge`. `internal/forge.Forge` SHALL retain its `NO MERGE BY DESIGN` contract, and `internal/scheduler` SHALL NOT import `internal/supervisorforge`.

#### Scenario: `MergePR` requires an explicit `headSHA`
- **WHEN** a caller invokes `supervisorforge.Client.MergePR` with an empty `headSHA`
- **THEN** the call is refused without invoking `gh`

#### Scenario: Scheduler cannot import supervisor merge helpers
- **WHEN** the Go package import graph of `internal/scheduler` is checked
- **THEN** `internal/supervisorforge` is absent from its direct and transitive dependencies
