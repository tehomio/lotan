# lotan/forge Specification Delta

## MODIFIED Requirements

### Requirement: Pure-Go server GitHub forge preserves scheduler isolation and PAT-safe CI reads

`lotan-server`'s `internal/hubforge` SHALL satisfy `supervisorforge.Client`, `forge.Forge`, and branch-sync REST calls (`PUT /pulls/{n}/update-branch`, `GET /git/ref/heads/{branch}`, `base.sha`) without invoking `gh` or referencing `statusCheckRollup` in non-test Go code. CI verdicts SHALL fold Actions runs and commit statuses pessimistically, `internal/forge.Forge` SHALL retain `NO MERGE BY DESIGN`, and `internal/scheduler` SHALL NOT import `internal/hubforge` or `internal/supervisorforge`.

#### Scenario: Server epic closeout reads PR and workflow state without `gh`

- **WHEN** `hubcloseout.Runner` evaluates a finished epic on `lotan-server` with `[forge]` configured and no `gh` binary on `PATH`
- **THEN** `internal/hubforge` answers pull-request, Actions workflow-run, and combined commit-status queries over HTTPS REST and never executes `gh`

#### Scenario: Server branch sync updates branches via pure-Go REST without `gh`

- **WHEN** `lotan-server` resolves a base branch SHA or updates a PR branch via `internal/hubforge` with no `gh` binary on `PATH`
- **THEN** `internal/hubforge` calls `GET /git/ref/heads/{branch}` and `PUT /pulls/{n}/update-branch` with `expected_head_sha`, mapping `422` conflicts, `422` head mismatches, and `403`/`429` rate limits to typed errors, and never executes `gh`

#### Scenario: Scheduler package graph excludes `internal/hubforge`

- **WHEN** the Go package import graph of `internal/scheduler` is checked
- **THEN** neither `internal/hubforge` nor `internal/supervisorforge` appears in its direct or transitive dependencies
