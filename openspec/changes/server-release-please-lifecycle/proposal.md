# Change: Server-Side Release Please PR Lifecycle (`server-release-please-lifecycle`)

## Why

`lotan-server` currently handles Release Please pull requests only as a side effect of `CloseoutFlow` when an epic drain is in `CloseoutAwaitingReleasePR`. Standalone merges to `main` (hotfixes, Renovate merges, direct PRs) and multi-component monorepos with `separate-pull-requests: true` have no server-side lifecycle manager, leaving Release Please PRs stuck indefinitely in `BEHIND`, `UNSTABLE` (no checks triggered by `GITHUB_TOKEN`), or unmerged states.

Additionally:
1. `hubcloseout.Runner` (`internal/hubcmd/hubcmd.go:428`) resolves release policy only from user-global `lifecycleconfig`, ignoring per-repo trusted server configuration, and `closeout.Gate.releasePleasePRs` (`internal/closeout/gate.go:369`) picks the first open Release Please PR without matching monorepo components.
2. There is no durable relational state, API, SSE stream, or Hub UI visibility for active Release Please PRs, nor a server-side `release-pr-merge` approval card for human-gated or major (`X.0.0`) releases.

## What Changes

- **Durable Release Please lifecycle store (`hubstore` migration v6)**: Add `hub_release_prs` (SQLite + Postgres dual-dialect) tracking per-`(hub_repo_id, pr_number)` lifecycle state, nudge/sync idempotency, 1-at-a-time per-repo merge serialization, approval linkage, and post-merge release workflow verification.
- **Trusted per-repo release policy (`--supervisor-config`)**: Add `[repos."<id>".release]` (`mode`, `workflow_name`, `release_pr_merge`, `allow_no_checks`, `merge_method`, `timeout_minutes`, and `[repos."<id>".release.components]` allow/deny + per-component `release_pr_merge` overrides) and top-level `[release_prs]` cadence settings. Never read untrusted repo `.agents/lotan.toml` on `lotan-server`.
- **Server-hosted `ReleasePRManager` (`internal/hubsupervisor`)**: Periodic loop in `hubsupervisor.Host` that discovers Release Please PRs (`release-please--*` or `autorelease: pending`, ignoring legacy `release-bump/*`), syncs `BEHIND` branches via `UpdateBranch`, performs at most one durable close/reopen CI nudge per `head_sha` when `CIState == CiUnknown`, enforces 1-at-a-time merge serialization per repo, auto-merges green patch/minor PRs when policy allows, creates/withdraws `release-pr-merge` approval cards for human-gated or major PRs, and verifies the post-merge release workflow.
- **Fail-closed `release-pr-merge` approval execution (`internal/hubserver`)**: Handle `kind = "release-pr-merge"` in `POST /api/v1/approvals/{approvalId}/decide`, validating all preconditions before resolving the card and executing server-side merge audited in `hub_action_audit`.
- **Read API, SSE, and Hub UI**: Add `GET /api/v1/release-prs` (filterable by `?repo=<id>&state=...`), `ChangeReleasePRs` (`release-prs`) SSE events, a per-repo Release PRs panel in `RepoPage.tsx`, and a fleet-wide active Release PRs panel alongside `ServerApprovals` in `Supervisors.tsx`.
- **Multi-component epic closeout parity**: Wire trusted per-repo release policy into `hubcloseout.Runner` and match monorepo `--components--<comp>` Release Please PRs against the epic merge commit's changed paths in `closeout.Gate`.

## Non-Goals

- Running `release-please` CLI or computing changelogs/version bumps inside `lotan-server` (GitHub Actions `release-please` remains the producer).
- Managing legacy `release-bump/*` PRs (explicitly ignored).
- Reading `.agents/lotan.toml` or `release-please-config.json` from untrusted repository checkouts on `lotan-server`.
- Modifying `BranchSyncer` to handle Release Please PRs (`BranchSyncer` continues excluding them; `ReleasePRManager` owns Release Please PR syncing).

## Settled decisions

1. **Auto-merge vs approval cards & release-train enforcement**: Match existing `releasetrain.AllowsMerge`: auto-merge green `release-patch` and `release-minor` when effective `release_pr_merge = "auto"` and `release_hold` is false; create a `hub_approvals` card (`kind = "release-pr-merge"`, pinned to `repo`, `pr_number`, `head_sha`, `merge_method`) whenever `release_pr_merge = "human"` OR the PR is `release-major`. Approving the card executes the server-side squash-merge in `POST /api/v1/approvals/{id}/decide` (failing closed if `head_sha` moved, CI/merge readiness fails, or `release_hold` is active), audited in `hub_action_audit`.
2. **CI trigger & BEHIND handling**: Automatically run `UpdateBranch` when an open Release Please PR is `BEHIND` (bounded per `(head, base)`), and perform at most 1 close/reopen nudge per `head_sha` when `CIState == CiUnknown` after the grace window, persisted durably in Postgres/SQLite so restarts never duplicate nudges. Fail closed by default (require green CI checks for unattended auto-merge), with an explicit per-repo opt-in `allow_no_checks = true` for repos without PR checks.
3. **Durable state, API & multi-component epic closeout**: Add a dedicated relational table `hub_release_prs` (hubstore migration v6, SQLite + Postgres dual-dialect) to track per-repo/per-PR Release Please lifecycle state, nudge/sync tracking, 1-at-a-time merge serialization per repo, and post-merge release workflow verification. Expose `GET /api/v1/release-prs` (filterable by `?repo=<id>&state=...`) and a `ChangeReleasePRs` SSE event, rendered in both `RepoPage` (Release PRs panel/section) and `Supervisors` overview (fleet-wide active release PRs alongside Server Approvals). Also fix `hubcloseout` / `closeout.Gate` to resolve trusted per-repo release config and support multi-component monorepo epic matching.
4. **Trusted server policy boundary**: Store per-repo release policy exclusively in trusted `--supervisor-config` under `[repos."<id>".release]` (`mode`, `workflow_name`, `release_pr_merge`, `allow_no_checks`, `merge_method`, `components` allow/deny, `timeout_minutes`, plus optional per-component `release_pr_merge` overrides). Never read untrusted repo `.agents/lotan.toml` on `lotan-server`.
5. **Legacy PRs & rollout scope**: Ignore legacy `release-bump/*` PRs (match only `release-please--*` branches or `autorelease: pending` label). Document Helm values / `--supervisor-config` rollout criteria for `tehomio/zaphon` and `tehomio/lotan` (executed in `tehomio/tevel` after `lotan-server` deploys).

## Live evidence

- `tehomio/zaphon` open PRs: `#360` (`release-please--branches--main--components--mods/tehomio-link`, 1.0.1), `#359` (`mods/ae2otel`, 1.0.1), `#330` (`asherah/moloch`, 0.2.2), `#329` (`asherah/zaphon`, 0.3.4), `#328` (`baal`, 0.2.3) — all `UNSTABLE`, `statusCheckRollup: []`, `labels: ["autorelease: pending"]`; plus legacy `#324` (`release-bump/zaphon/0.3.3`, `labels: []`). `release-please-config.json` has `separate-pull-requests: true`, 6 packages, workflow `name: release_please`, no branch protection.
- `tehomio/lotan` open PR `#507` (`release-please--branches--main`, 0.14.8) — `BEHIND`, `statusCheckRollup: []`, `labels: ["autorelease: pending"]`, workflow `name: release-please`.

## Rollout Criteria (`tehomio/tevel` HelmRelease)

Executed in `tehomio/tevel` **after** the `lotan-server` image containing migration v6 and `ReleasePRManager` is deployed and healthy:

1. **Migration health**: Verify `schema_migrations` contains version `6` on the production Postgres store and `GET /api/v1/release-prs` returns `200 {"releasePrs":[]}`.
2. **Initial `--supervisor-config` values in `tehomio/tevel` HelmRelease** (start `tehomio/lotan` in `human` or `auto` with checks required; enable `allow_no_checks = true` on `tehomio/zaphon` only because it has no PR checks):

```toml
[release_prs]
poll_interval = "2m"
nudge_after = "60s"
sync_cooldown = "2m"

[repos."tehomio/lotan".release]
mode = "release-please"
workflow_name = "release-please"
release_pr_merge = "auto"
allow_no_checks = false
merge_method = "squash"
timeout_minutes = 45

[repos."tehomio/zaphon".release]
mode = "release-please"
workflow_name = "release_please"
release_pr_merge = "auto"
allow_no_checks = true
merge_method = "squash"
timeout_minutes = 45
# Optional per-component override:
# [repos."tehomio/zaphon".release.components]
# allow = []
# deny = []
# release_pr_merge = { "baal" = "human" }
```

3. **Verification gates**:
   - `tehomio/lotan#507` is discovered, synced out of `BEHIND` via `UpdateBranch`, nudged once if CI does not start, and auto-merged once CI turns green, followed by `verifying_release` -> `released` on the `release-please` workflow run.
   - `tehomio/zaphon` PRs `#328`, `#329`, `#330`, `#359`, `#360` are discovered and merged **one at a time** (waiting for `release_please` workflow completion between merges); legacy `#324` (`release-bump/zaphon/0.3.3`) is completely ignored.
   - Hub UI shows active Release PRs in both `RepoPage` and `Supervisors` with live SSE updates.
