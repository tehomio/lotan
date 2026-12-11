# shachar/forge Specification

## Purpose
The code-forge seam the scheduler uses for pull-request reads, CI verdicts, epic pull requests, ready-for-review transitions, review metadata and the bounded PR review-comment feedback loop, including the GitHub and GitHub Enterprise Server adapter and its local-only token and host settings.

## Requirements

### Requirement: Pluggable `Forge` interface with GitHub and GitHub Enterprise Server adapter
The scheduler SHALL perform pull-request reads, CI checks, epic PR creation, ready-for-review transitions, review metadata application, and feedback queries through `internal/forge.Forge`. The GitHub adapter SHALL support `github.com` and GHES (`[forge] host` / `GH_HOST`), honor local-only `[forge] token_env`, and filter CI checks to `ready_for_review.required_checks` when given a named list.

#### Scenario: GitHub Enterprise Server host routes `gh` calls without altering release updater host
- **WHEN** `[forge] host = "github.corp.internal"` is configured on a repository
- **THEN** `forge/github` invokes `gh` with `GH_HOST=github.corp.internal` while `internal/update` remains pinned to `github.com/tehomio/lotan`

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
- **THEN** the scheduler raises a `shachar ask` confirmation prompt and dispatches the worker only after the human selects `"address"`

#### Scenario: Manual mode records feedback without dispatching a worker
- **WHEN** `[forge.review_loop] mode = "manual"` and new review comments arrive
- **THEN** the scheduler journals `run.pr_feedback_seen` and neither briefs nor spawns a worker pane
