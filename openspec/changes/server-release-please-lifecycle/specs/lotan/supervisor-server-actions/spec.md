## ADDED Requirements

### Requirement: Server-side Release Please PR lifecycle manager

`lotan-server` SHALL run a background Release Please lifecycle manager for repositories configured with `mode = "release-please"` in trusted `--supervisor-config`, backed by the relational `hub_release_prs` table (migration v5, SQLite and Postgres). It SHALL match only open PRs targeting the repository's default branch whose head ref starts with `release-please--` or that carry the `autorelease: pending` label, ignoring legacy `release-bump/*` PRs. It SHALL call `UpdateBranch` when a matched PR is `BEHIND` (bounded per `(head, base)`), perform at most one close/reopen CI nudge per `head_sha` when `CIState == CiUnknown` after the grace window (persisted before calling the forge so restarts never duplicate nudges), enforce one-at-a-time merge serialization per repository while verifying the post-merge release workflow, and auto-merge green `release-patch` and `release-minor` PRs when effective `release_pr_merge = "auto"` and `release_hold` is false (requiring green CI by default, with explicit opt-in `allow_no_checks = true`). It SHALL expose `GET /api/v1/release-prs` (filterable by `repo` and `state`) and publish `ChangeReleasePRs` (`release-prs`) SSE events, rendered in both the per-repo and fleet-wide Hub UI surfaces.

#### Scenario: Behind and no-CI Release Please PR is synced, nudged once across restarts, and auto-merged

- **WHEN** a repository with `mode = "release-please"`, `release_pr_merge = "auto"`, and `allow_no_checks = false` has an open `release-please--branches--main` patch PR that is `BEHIND` with `CIState == CiUnknown`, alongside a legacy `release-bump/pkg/0.1.0` PR
- **THEN** `lotan-server` ignores `release-bump/pkg/0.1.0`, calls `UpdateBranch` pinned to `head_sha` for the Release Please PR, and after the grace window persists `nudge_sha` and performs exactly one close/reopen nudge without duplicating it across a server restart
- **AND** once CI turns green and mergeable, `lotan-server` merges the PR, transitions `hub_release_prs` through `verifying_release` to `released` when the configured release workflow succeeds, and publishes `release-prs` SSE updates

#### Scenario: Multi-component monorepo serializes Release Please merges one at a time

- **WHEN** a repository with `allow_no_checks = true` has two ready `release-please--branches--main--components--*` patch PRs open simultaneously
- **THEN** `lotan-server` merges only the first PR and holds the second until the first PR's post-merge release workflow concludes `success` and reaches `released`
- **AND** `GET /api/v1/release-prs?repo=<id>` reports the lifecycle state, component, version, bump kind, and release workflow URL for each tracked PR

### Requirement: Release Please merge approval cards and fail-closed server execution

Whenever effective `release_pr_merge = "human"` OR a Release Please PR is classified as `release-major`, `lotan-server` SHALL NOT auto-merge it and SHALL instead create a deterministic `hub_approvals` card with `kind = "release-pr-merge"` pinned to `repo`, `pr_number`, `head_sha`, and `merge_method`, withdrawing pending cards when the PR closes, merges, or moves to a new `head_sha` without reopening decided cards for the same SHA. When a human (`RoleAdmin`) approves a `release-pr-merge` card via `POST /api/v1/approvals/{approvalId}/decide`, `lotan-server` SHALL validate all merge preconditions (forge availability, payload/card match, no other Release Please PR `merging` or `verifying_release` in the same repo, open PR, matching `head_sha`, merge readiness honoring `allow_no_checks`, and `release_hold == false`) before resolving the card so any refusal returns HTTP `409` and leaves the card `pending` and retryable, then resolve the card and execute `PullRequests.MergePR` server-side, auditing both `approval.decide` and `pr.merge` in `hub_action_audit`.

#### Scenario: Major or human-gated Release Please PR requires approval card and fails closed on stale SHA or release hold

- **WHEN** a repository has an open `release-major` (`1.0.0`) Release Please PR (even with `release_pr_merge = "auto"`)
- **THEN** `lotan-server` creates a pending `release-pr-merge` approval card in `hub_approvals` instead of auto-merging
- **AND** if an admin approves the card while `release_hold` is active or after `head_sha` moved, `POST /api/v1/approvals/{approvalId}/decide` refuses with HTTP `409`, audits the refusal, and leaves the card `pending`
- **AND** once preconditions pass, approving the card resolves it to `approved`, merges the PR server-side, transitions `hub_release_prs` to `verifying_release`, publishes `approvals` and `release-prs` SSE events, and audits `approval.decide` and `pr.merge`

### Requirement: Trusted per-repo release policy and multi-component epic closeout

`lotan-server` SHALL load per-repository release policy exclusively from trusted `--supervisor-config` under `[repos."<id>".release]` (`mode`, `workflow_name`, `release_pr_merge`, `allow_no_checks`, `merge_method`, `timeout_minutes`, and `[repos."<id>".release.components]` allow/deny and per-component `release_pr_merge` overrides), failing startup with exit code `2` on unknown keys, invalid values, or `mode = "release-please"` without a configured server forge, and MUST NOT read repository `.agents/lotan.toml` files. `hubcloseout.Runner` SHALL resolve this trusted per-repo policy, and `closeout.Gate` SHALL match monorepo `--components--<component>` Release Please PRs against the epic merge commit's changed paths rather than binding blindly to the first open Release Please PR.

#### Scenario: Invalid or forge-less release policy fails closed at startup and epic closeout matches monorepo component

- **WHEN** `lotan-server serve` starts with `[repos."owner/repo".release] mode = "release-please"` and no `[forge]` or `--forge-*` configuration
- **THEN** `lotan-server` refuses to start and exits with code `2`
- **AND** during epic closeout in a multi-component monorepo where an epic modifies only `rust/crates/zaphon/**` (mapped to `asherah/zaphon` in `release-please-config.json`), `closeout.Gate` matches the `release-please--branches--main--components--asherah/zaphon` PR and ignores unrelated open component PRs
