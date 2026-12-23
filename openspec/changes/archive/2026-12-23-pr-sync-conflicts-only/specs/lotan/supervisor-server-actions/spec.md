# lotan/supervisor-server-actions Specification Delta

## MODIFIED Requirements

### Requirement: Release-train capability gate and PR classification

New repos SHALL default to `patch-only`, preserving existing `accepting-capabilities` rows on upgrade. On a newer `.0` tag, `ReleaseTrainWatcher` SHALL silently return a repo to `patch-only` (recording `last_major_tag`, audit, and SSE) without approval cards or wakes. Patch/Minor Release Please PRs SHALL auto-merge unless `release_hold` is set; Major (`X.0.0`) PRs SHALL require human merge. Admin `override` merges SHALL require green CI, `MERGEABLE` (not `DIRTY`/`BLOCKED`; `BEHIND` allowed), matching `headSha`, and no `release_hold`.

#### Scenario: Capability PR is held during `patch-only` window

- **WHEN** a repository is in `patch-only` mode after `v0.14.0` and a merge is requested for a PR titled `feat(hub): add widget` or an untyped title `update widget`
- **THEN** `lotan-server` refuses the merge with HTTP `409` citing `patch-only` mode

#### Scenario: Patch-safe PR merges during `patch-only` window

- **WHEN** a repository is in `patch-only` mode and a merge is requested for a green PR titled `fix(hub): handle nil lease` with matching head SHA
- **THEN** `lotan-server` merges the PR using `--match-head-commit` and records an `ok` audit entry

#### Scenario: Human opens capability window

- **WHEN** an operator with `RoleAdmin` calls `POST /api/v1/repos/{repoId}/release-train/open` (or resolves any legacy `release-train` card)
- **THEN** the repository transitions to `accepting-capabilities` and pending capability PRs become eligible to merge

#### Scenario: New repository defaults to `patch-only` and `.0` release returns silently without approval cards

- **WHEN** a repository has no `hub_release_train` row
- **THEN** `lotan-server` treats it as `patch-only`
- **AND** when a repository in `accepting-capabilities` publishes a newer `.0` tag (such as `v0.15.0`), `ReleaseTrainWatcher` returns it to `patch-only`, records `last_major_tag` and a `release_train.auto_close` audit row, publishes SSE `release-train`, and creates zero `hub_approvals` cards and zero wakes

#### Scenario: Patch and Minor Release Please PRs auto-merge while Major requires explicit human merge

- **WHEN** a repository is in `patch-only` mode without `release_hold` and receives automated merges for Release Please PRs `0.14.1` (patch), `0.14.0` (minor), and `1.0.0` (major)
- **THEN** `0.14.1` and `0.14.0` are permitted to merge while `1.0.0` is refused with HTTP `409` citing `major_release_requires_human`
- **AND** even after entering `accepting-capabilities`, an automated merge of `1.0.0` is still refused with HTTP `409`

#### Scenario: Human direct merge override lands one held PR while keeping `patch-only`

- **WHEN** an admin (`RoleAdmin`) posts `POST /api/v1/repos/{repoId}/prs/{number}/merge` with `override: true` and matching `headSha` for a held `feat:` PR or Major Release Please PR
- **THEN** `lotan-server` refuses with HTTP `409` while CI is pending/failing, the PR is a draft, the branch is conflicting (`CONFLICTING`/`DIRTY`) or `BLOCKED`, or `release_hold` is active
- **AND** when CI is `SUCCESS`, the branch is `MERGEABLE` (`CLEAN` or `BEHIND`), and `release_hold` is false, it merges the PR, records `override: true` in audit, and leaves the repository in `patch-only`
- **AND** a `RoleSupervisor` sending `override: true` is refused with HTTP `403` and a `denied` audit row

### Requirement: Server-side async PR closeout worker over detached mirror worktrees

When forge access is configured, `POST /api/v1/repos/{repoId}/prs/{number}/closeout` SHALL enqueue a per-`(repo, PR)` deduped worker over a hookless mirror worktree, including held PRs in `patch-only`. It SHALL verify `pr.HeadSHA`, archive active PR OpenSpec changes Go-natively, merge `origin/<default>` (no rebase) ONLY when GitHub reports `CONFLICTING`/`DIRTY` and `!isAncestor`, and fast-forward push `pr.HeadRef` if commits were created without merging the PR. Outcomes SHALL be audited, with wakes on conflict or refusal.

#### Scenario: PR closeout archives active change, merges default branch, and pushes without merging the PR

- **WHEN** an authorized caller posts `POST /api/v1/repos/{repoId}/prs/{number}/closeout` for an open PR carrying a synced active OpenSpec change behind `origin/main`
- **THEN** `lotan-server` answers `202 Accepted`, archives the change Go-natively with hooks disabled, skips merging `origin/main` when non-conflicting (merging `origin/main` only when GitHub reports `CONFLICTING` or `DIRTY`), fast-forward pushes any new commits to the PR head branch, records an `ok` `pr.closeout.run` audit row, and leaves the PR open for explicit merge

#### Scenario: PR closeout prepares a held capability PR in `patch-only` mode without merging

- **WHEN** a repository is in `patch-only` mode and an authorized caller posts `POST /api/v1/repos/{repoId}/prs/{number}/closeout` for an open non-conflicting `feat:` PR carrying a synced active OpenSpec change behind `origin/main`
- **THEN** `lotan-server` answers `202 Accepted`, archives the change Go-natively with hooks disabled, skips merging `origin/main`, fast-forward pushes the archive commit to the PR head branch, records an `ok` `pr.closeout.run` audit row, and leaves the PR open and held

#### Scenario: Merge conflict or archive refusal aborts cleanly and wakes supervisors

- **WHEN** the async PR closeout worker encounters an unsynced delta spec or a `CONFLICTING`/`DIRTY` PR whose merge against `origin/main` conflicts
- **THEN** it aborts without pushing, records a `failed` `pr.closeout.run` audit row, and emits a `SupervisorWake` delivered live or replayed when a supervisor reconnects

### Requirement: Server-side continuous branch sync for held pull requests

When forge access is active (unless `[release_train] sync_held_prs = false`), `lotan-server` SHALL watch non-draft held/human-gated PRs for merge conflicts (`CONFLICTING`/`DIRTY`), excluding Renovate/Dependabot and Release Please PRs, without calling `PUT /pulls/{n}/update-branch` on `BEHIND` PRs. Conflicts SHALL persist in `hub_pr_sync_state` per `(headSha, baseSha)`, emit one `branch-sync-conflict` wake, and clear once `MERGEABLE` (`CLEAN` or `BEHIND`). `POST /api/v1/repos/{repoId}/prs/{number}/update-branch` SHALL trigger sync on demand.

#### Scenario: Background sync updates behind held capability PR and skips bot and Release Please PRs

- **WHEN** a repo in `patch-only` has `BEHIND` non-conflicting non-draft PRs for a `feat:` change, a `renovate[bot]` update, and a `release-please--branches--main` PR
- **THEN** `BranchSyncer` makes zero `PUT .../update-branch` calls for any of them and clears any stale persisted conflict on the now-`MERGEABLE` `feat:` PR

#### Scenario: Conflicting held PR enters persisted per-pair backoff and wakes once

- **WHEN** a held `feat:` PR is reported `CONFLICTING` or `DIRTY` against base at `(headSha, baseSha)`
- **THEN** `BranchSyncer` persists `status = "conflict"` in `hub_pr_sync_state`, emits one `branch-sync-conflict` `SupervisorWake`, surfaces conflict status in `GET /prs` and `GET /release-train`, makes zero `PUT .../update-branch` calls, and skips further conflict wakes until either `headSha` or `baseSha` changes

#### Scenario: Manual update-branch endpoint triggers on-demand sync or reports conflict

- **WHEN** an authorized admin or repo-scoped supervisor posts `POST /api/v1/repos/{repoId}/prs/{number}/update-branch`
- **THEN** `lotan-server` calls `PUT .../update-branch` with the PR's current `headSha` and responds `202 Accepted` on success (or `409 merge-conflict` / `409 head-moved`), recording a `pr.update_branch` audit row

### Requirement: Server-side Release Please PR lifecycle manager

`lotan-server` SHALL run a background Release Please lifecycle manager for repositories configured with `mode = "release-please"` in trusted `--supervisor-config`, backed by the relational `hub_release_prs` table (migration v6, SQLite and Postgres). It SHALL match only open PRs targeting the repository's default branch whose head ref starts with `release-please--` or that carry the `autorelease: pending` label, ignoring legacy `release-bump/*` PRs. It SHALL NOT call `UpdateBranch` on `BEHIND` PRs; it SHALL detect `CONFLICTING`/`DIRTY` PRs (marking them `failed` and emitting one `release-pr-conflict` wake per `(head, base)` pair), perform at most one close/reopen CI nudge per `head_sha` when `CIState == CiUnknown` after the grace window (persisted before calling the forge so restarts never duplicate nudges; workflow runs that GitHub only holds for approval as `action_required` SHALL count as `CiUnknown`, never as passing), enforce one-at-a-time merge serialization per repository while verifying the post-merge release workflow, and auto-merge green `MERGEABLE` (`CLEAN` or `BEHIND`) `release-patch` and `release-minor` PRs when effective `release_pr_merge = "auto"` and `release_hold` is false (requiring green CI by default, with explicit opt-in `allow_no_checks = true`). It SHALL expose `GET /api/v1/release-prs` (filterable by `repo` and `state`) and publish `ChangeReleasePRs` (`release-prs`) SSE events, rendered in both the per-repo and fleet-wide Hub UI surfaces.

#### Scenario: Behind and no-CI Release Please PR is synced, nudged once across restarts, and auto-merged

- **WHEN** a repository with `mode = "release-please"`, `release_pr_merge = "auto"`, and `allow_no_checks = false` has an open `release-please--branches--main` patch PR that is `MERGEABLE` and `BEHIND` with `CIState == CiUnknown`, alongside a legacy `release-bump/pkg/0.1.0` PR
- **THEN** `lotan-server` ignores `release-bump/pkg/0.1.0`, makes zero `UpdateBranch` calls for the Release Please PR, and after the grace window persists `nudge_sha` and performs exactly one close/reopen nudge without duplicating it across a server restart
- **AND** once CI turns green while still `MERGEABLE` and `BEHIND`, `lotan-server` merges the PR directly, transitions `hub_release_prs` through `verifying_release` to `released` when the configured release workflow succeeds, and publishes `release-prs` SSE updates

#### Scenario: Multi-component monorepo serializes Release Please merges one at a time

- **WHEN** a repository with `allow_no_checks = true` has two ready `release-please--branches--main--components--*` patch PRs open simultaneously
- **THEN** `lotan-server` merges only the first PR and holds the second until the first PR's post-merge release workflow concludes `success` and reaches `released`
- **AND** `GET /api/v1/release-prs?repo=<id>` reports the lifecycle state, component, version, bump kind, and release workflow URL for each tracked PR
