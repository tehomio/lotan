# lotan/forge Specification Delta

## ADDED Requirements

### Requirement: Pure-Go server GitHub forge preserves scheduler isolation and PAT-safe CI reads

`lotan-server`'s pure-Go GitHub REST client (`internal/hubforge`) SHALL satisfy both `supervisorforge.Client` and `forge.Forge` (for server-side epic closeout) without invoking `gh` and without referencing `statusCheckRollup` in non-test Go code. CI verdicts SHALL fold REST Actions runs and combined commit statuses pessimistically, `internal/forge.Forge` SHALL retain `NO MERGE BY DESIGN`, and `internal/scheduler` SHALL NOT import `internal/hubforge` or `internal/supervisorforge`.

#### Scenario: Server epic closeout reads PR and workflow state without `gh`

- **WHEN** `hubcloseout.Runner` evaluates a finished epic on `lotan-server` with `[forge]` configured and no `gh` binary on `PATH`
- **THEN** `internal/hubforge` answers pull-request, Actions workflow-run, and combined commit-status queries over HTTPS REST and never executes `gh`

#### Scenario: Scheduler package graph excludes `internal/hubforge`

- **WHEN** the Go import graph of `internal/scheduler` is checked
- **THEN** neither `internal/hubforge` nor `internal/supervisorforge` appears in its direct or transitive dependencies
