# shachar/cli Specification Delta

## ADDED Requirements

### Requirement: Zero-commit stealth onboarding (`shachar init --stealth`)
`shachar init` SHALL accept `--stealth` to initialize a repository in zero-commit mode, installing core assets under `~/.shachar/user-assets/`, initializing an externalized `bd` database under `~/.shachar/repos/<key>/tracker/.beads/`, rendering adapters under `~/.shachar/repos/<key>/rendered/`, and recording `[repo] mode = "stealth"` and `[tracker] shape = "local"` in `~/.shachar/repos/<key>/config.toml` without modifying or creating any file inside the repository checkout.

#### Scenario: `shachar init --stealth --yes` writes zero files inside the repository
- **WHEN** an operator runs `shachar init --stealth --yes` inside a clean git repository
- **THEN** the command exits `0`, reports `mode: stealth`, and creates no files or `.gitignore` edits inside the repository root

### Requirement: External issue tracker import (`shachar import`) and `external_ref` propagation
`shachar` SHALL provide `shachar import github` (built-in GitHub/GHES issue import via `gh`) and `shachar import external <REF>` (pluggable local-only `[tracker.external] fetch_command`), creating or updating deduplicated beads carrying `external_ref` and emitting `shachar.import/v1` JSON when `--json` is passed. Claimed runs SHALL propagate `external_ref` into `run.claimed`, `worktree` `{external_ref}`/`{external_slug}` templates, `SHACHAR_EXTERNAL_REF`, and PR title templates.

#### Scenario: Repeated GitHub issue import is idempotent by `external_ref`
- **WHEN** `shachar import github --issue 42 --json` runs twice against the same repository
- **THEN** the first run creates one bead with `external_ref = "gh-42"` and the second run updates or reports it as existing without creating a duplicate bead

#### Scenario: External CLI adapter imports a Jira ticket
- **WHEN** `[tracker.external]` configures `adapter = "command"` and `fetch_command` returning valid ticket JSON for `PROJ-123`, and an operator runs `shachar import external PROJ-123`
- **THEN** `shachar` creates a bead with `external_ref = "PROJ-123"` and spawns worktrees/branches using `{external_ref}` when configured

### Requirement: Non-fatal async notification hooks
`shachar` SHALL dispatch bounded-timeout (5s), strictly non-fatal notifications configured under local-only `[notifications]` (`desktop` via argv-safe `osascript`/`notify-send`, HTTPS/loopback `webhook` in `slack`/`teams`/`json` formats via `internal/netutil`, or custom `command` stdin JSON) for subscribed events (`ask`, `pr_ready`, `parked`, `budget_warn`, `budget_exceeded`).

#### Scenario: Unreachable notification webhook never fails `shachar ask`
- **WHEN** `[notifications]` configures a webhook URL that times out or returns HTTP `500` and a worker calls `shachar ask --no-wait --question "Proceed?"`
- **THEN** `shachar ask` still records `input.requested`, emits at most one sanitized warning without printing the webhook URL, and exits `0`
