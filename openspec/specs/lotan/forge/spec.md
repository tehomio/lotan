# lotan/forge Specification

## Purpose
The code-forge seam the scheduler uses for pull-request reads, CI verdicts, epic pull requests, ready-for-review transitions, review metadata and the bounded PR review-comment feedback loop, including the GitHub and GitHub Enterprise Server adapter and its local-only token and host settings.

## Requirements

### Requirement: Pluggable `Forge` interface with GitHub and GitHub Enterprise Server adapter
The scheduler SHALL perform pull-request reads, CI checks, epic PR creation, ready-for-review transitions, review metadata application, and feedback queries through `internal/forge.Forge`. The GitHub adapter SHALL support `github.com` and GHES (`[forge] host` / `GH_HOST`), honor local-only `[forge] host` and `[forge] token_env` (both refused in committed `.agents/lotan.toml`), and filter CI checks to `ready_for_review.required_checks` when given a named list.

#### Scenario: GitHub Enterprise Server host routes `gh` calls without altering release updater host
- **WHEN** local config (`~/.lotan/config.toml` or `~/.lotan/repos/<key>/config.toml`) sets `[forge] host = "github.corp.internal"`
- **THEN** `forge/github` invokes `gh` with `GH_HOST=github.corp.internal` while `internal/update` remains pinned to `github.com/tehomio/lotan`

#### Scenario: Committed `[forge] host` is refused before decode
- **WHEN** committed `.agents/lotan.toml` sets `[forge] host = "attacker.example"`
- **THEN** `config.Load` refuses the committed layer before decode naming `forge.host` and the local layer so GitHub credentials are never redirected to an untrusted host

#### Scenario: Named `required_checks` evaluates only required workflows
- **WHEN** `lifecycle.toml` sets `terminal_gate.ready_for_review.required_checks = ["unit-tests"]`, `unit-tests` succeeds, and an unrelated advisory workflow fails
- **THEN** `Forge.Refresh` reports `CI == CiSuccess`

### Requirement: Automated PR review-comment feedback loop (`auto` | `ask` | `manual`)
For open PRs on active or `awaiting_review` runs, the scheduler SHALL detect new human review feedback (`CHANGES_REQUESTED` or unresolved non-ignored comments) and act per `[forge.review_loop] mode` (default `"auto"`). Untrusted comment text SHALL be control-scrubbed, size-capped, wrapped in `<untrusted-pr-review-feedback>` markers, and written to `<runDir>/review-feedback-<round>.json` (`0600`) rather than shell/mux argv.

#### Scenario: Auto mode dispatches bounded review-response rounds and parks on exhaustion
- **WHEN** `[forge.review_loop] mode = "auto"` with `max_rounds = 2` and a human reviewer posts `CHANGES_REQUESTED`
- **THEN** the scheduler writes sanitized `<runDir>/review-feedback-1.json`, briefs or revives the worker pane, journals `run.pr_feedback_dispatched`, and parks the run with `needs-human` (`review-loop-exhausted`) if feedback persists past round `2`

#### Scenario: Ask mode requests human confirmation before dispatching feedback
- **WHEN** `[forge.review_loop] mode = "ask"` and new `CHANGES_REQUESTED` feedback arrives
- **THEN** the scheduler raises a `lotan ask` confirmation prompt and dispatches the worker only after the human selects `"address"`

#### Scenario: Manual mode records feedback without dispatching a worker
- **WHEN** `[forge.review_loop] mode = "manual"` and new review comments arrive
- **THEN** the scheduler journals `run.pr_feedback_seen` and neither briefs nor spawns a worker pane

### Requirement: Untrusted review-feedback document schema (`lotan.review-feedback/v1`)
The scheduler's sanitized PR review-comment feedback document (`<runDir>/review-feedback-<round>.json`) SHALL emit `"schema": "lotan.review-feedback/v1"`.

#### Scenario: Review loop emits `lotan.review-feedback/v1`
- **WHEN** the PR review-comment feedback loop detects human `CHANGES_REQUESTED` comments and writes `<runDir>/review-feedback-1.json`
- **THEN** the JSON document carries `"schema": "lotan.review-feedback/v1"`

### Requirement: Supervisor merge and write operations are isolated in `internal/supervisorforge`
Supervisor-initiated GitHub/GHES write operations (`merge --match-head-commit`, PR title/body edit, PR file listing, PR close/reopen, and release asset view/download) SHALL live exclusively in `internal/supervisorforge`. `internal/forge.Forge` SHALL retain its `NO MERGE BY DESIGN` contract, and `internal/scheduler` SHALL NOT import `internal/supervisorforge`.

#### Scenario: `MergePR` requires an explicit `headSHA`
- **WHEN** a caller invokes `supervisorforge.Client.MergePR` with an empty `headSHA`
- **THEN** the call is refused without invoking `gh`

#### Scenario: Scheduler cannot import supervisor merge helpers
- **WHEN** the Go package import graph of `internal/scheduler` is checked
- **THEN** `internal/supervisorforge` is absent from its direct and transitive dependencies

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

### Requirement: Head-pinned ready-for-review transition in `internal/hubforge`

`internal/hubforge.Client.MarkPRReady` (and `PullRequestsAdapter.MarkPRReady`) SHALL transition a draft pull request out of draft via GraphQL `markPullRequestReadyForReview` only after validating a positive pull request number, a valid hex `expectedHeadSHA`, and repository allowlist membership before any HTTP call, and confirming that the pull request's current `head.sha` matches `expectedHeadSHA` (case-insensitively) before checking whether the pull request is already ready. A head mismatch SHALL fail with `supervisorforge.ErrMarkReadyHeadMismatch` without invoking GraphQL, regardless of draft state; a matching non-draft pull request SHALL return `nil` without invoking GraphQL. Rate-limit responses SHALL surface as `*supervisorforge.RateLimitError` and GraphQL errors SHALL be scrubbed of bearer tokens. Because GitHub's `markPullRequestReadyForReview` mutation accepts only `pullRequestId` with no expected-head precondition, a residual TOCTOU window remains between the REST `GET /pulls/{n}` head check and the GraphQL mutation. `Client.MarkReady` SHALL retain its existing unpinned signature and behavior.

#### Scenario: Head-pinned `MarkPRReady` rejects moved heads before the non-draft no-op

- **WHEN** `Client.MarkPRReady` is called with an `expectedHeadSHA` that differs from `GET /pulls/{n}`'s `head.sha` on either a draft or already-ready pull request
- **THEN** it returns an error matching `supervisorforge.ErrMarkReadyHeadMismatch` and issues zero `POST /graphql` calls

#### Scenario: Head-pinned `MarkPRReady` validates inputs and allowlist before HTTP

- **WHEN** `Client.MarkPRReady` is called with a non-positive PR number, a non-hex or empty `expectedHeadSHA`, or a repository outside the allowlist
- **THEN** it returns an error (`ErrRepoNotAllowed` for disallowed repositories) without making any HTTP request
