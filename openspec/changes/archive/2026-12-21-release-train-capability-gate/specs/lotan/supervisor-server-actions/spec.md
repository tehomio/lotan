# lotan/supervisor-server-actions Specification Delta

## MODIFIED Requirements

### Requirement: Release-train capability gate and PR classification

New repos SHALL default to `patch-only`, preserving existing `accepting-capabilities` rows on upgrade. On a newer `.0` tag, `ReleaseTrainWatcher` SHALL silently return a repo to `patch-only` (recording `last_major_tag`, audit, and SSE) without approval cards or wakes. Patch/Minor Release Please PRs SHALL auto-merge unless `release_hold` is set; Major (`X.0.0`) PRs SHALL always require human merge. Admin `override` merges SHALL require green CI, clean mergeability, matching `headSha`, and no `release_hold`.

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
- **THEN** `lotan-server` refuses with HTTP `409` while CI is pending/failing, the PR is a draft, the branch is behind/conflicting, or `release_hold` is active
- **AND** when CI is `SUCCESS`, the branch is `MERGEABLE`/`CLEAN`, and `release_hold` is false, it merges the PR, records `override: true` in audit, and leaves the repository in `patch-only`
- **AND** a `RoleSupervisor` sending `override: true` is refused with HTTP `403` and a `denied` audit row

### Requirement: Server-side async PR closeout worker over detached mirror worktrees

When forge access is configured, `POST /api/v1/repos/{repoId}/prs/{number}/closeout` SHALL enqueue a per-`(repo, PR)` deduped worker over a hookless mirror worktree, including held PRs in `patch-only` mode. It SHALL verify `pr.HeadSHA`, archive active PR OpenSpec changes Go-natively, merge `origin/<default>` without rebasing, and fast-forward push `pr.HeadRef` without merging. Outcomes SHALL be audited, with wakes on conflict or refusal.

#### Scenario: PR closeout archives active change, merges default branch, and pushes without merging the PR

- **WHEN** an authorized caller posts `POST /api/v1/repos/{repoId}/prs/{number}/closeout` for an open PR carrying a synced active OpenSpec change behind `origin/main`
- **THEN** `lotan-server` answers `202 Accepted`, archives the change Go-native with hooks disabled, merges `origin/main`, fast-forward pushes to the PR head branch, records an `ok` `pr.closeout.run` audit row, and leaves the PR open for explicit merge

#### Scenario: PR closeout prepares a held capability PR in `patch-only` mode without merging

- **WHEN** a repository is in `patch-only` mode and an authorized caller posts `POST /api/v1/repos/{repoId}/prs/{number}/closeout` for an open `feat:` PR carrying a synced active OpenSpec change behind `origin/main`
- **THEN** `lotan-server` answers `202 Accepted`, archives the change Go-natively with hooks disabled, merges `origin/main`, fast-forward pushes to the PR head branch, records an `ok` `pr.closeout.run` audit row, and leaves the PR open and held

#### Scenario: Merge conflict or archive refusal aborts cleanly and wakes supervisors

- **WHEN** the async PR closeout worker encounters an unsynced delta spec or a merge conflict against `origin/main`
- **THEN** it aborts without pushing, records a `failed` `pr.closeout.run` audit row, and emits a `SupervisorWake` delivered live or replayed when a supervisor reconnects

## ADDED Requirements

### Requirement: Server-side continuous branch sync for held pull requests

When forge access is active (unless `[release_train] sync_held_prs = false`), `lotan-server` SHALL keep non-draft held/human-gated PRs synced via `PUT /pulls/{n}/update-branch` with `expected_head_sha` (merge commit, never rebase), excluding Renovate/Dependabot and Release Please PRs. Conflicts SHALL persist in `hub_pr_sync_state` per `(headSha, baseSha)` and emit one `branch-sync-conflict` wake. `POST /api/v1/repos/{repoId}/prs/{number}/update-branch` SHALL trigger sync on demand.

#### Scenario: Background sync updates behind held capability PR and skips bot and Release Please PRs

- **WHEN** a repo in `patch-only` has behind non-draft PRs for a `feat:` change, a `renovate[bot]` update, and a `release-please--branches--main` PR
- **THEN** `BranchSyncer` calls `PUT .../update-branch` with `expected_head_sha` only for the `feat:` PR, persists `synced` state, audits `pr.sync`, and never calls `update-branch` for the Renovate or Release Please PRs

#### Scenario: Conflicting held PR enters persisted per-pair backoff and wakes once

- **WHEN** a held `feat:` PR conflicts with base at `(headSha, baseSha)`
- **THEN** `BranchSyncer` persists `status = "conflict"` in `hub_pr_sync_state`, emits one `branch-sync-conflict` `SupervisorWake`, surfaces conflict status in `GET /prs` and `GET /release-train`, and skips further `PUT .../update-branch` attempts until either `headSha` or `baseSha` changes

#### Scenario: Manual update-branch endpoint triggers on-demand sync or reports conflict

- **WHEN** an authorized admin or repo-scoped supervisor posts `POST /api/v1/repos/{repoId}/prs/{number}/update-branch`
- **THEN** `lotan-server` calls `PUT .../update-branch` with the PR's current `headSha` and responds `202 Accepted` on success (or `409 merge-conflict` / `409 head-moved`), recording a `pr.update_branch` audit row

### Requirement: Configurable pending dependency-update pull request view

`--supervisor-config` SHALL accept an optional `[dependencies]` table (`authors` defaulting to `["renovate[bot]", "dependabot[bot]"]`, optional `labels`). `GET /release-train` and `GET /prs` SHALL tag matching open PRs with `isDependency: true` and `depBumpKind` (`major`/`minor`/`patch`/`digest`/`unknown`), separating `dependencyPrs` from `heldPrs` and supporting `?kind=held|dependencies`.

#### Scenario: Default and custom dependency matchers classify bump kinds and separate held PRs

- **WHEN** a repository has an open `feat:` PR, an open `renovate[bot]` major bump PR, and an open `dependabot[bot]` patch bump PR
- **THEN** `GET /api/v1/repos/{repoId}/release-train` lists only the `feat:` PR in `heldPrs` and lists both bot PRs in `dependencyPrs` with `depBumpKind: "major"` and `"patch"`
- **AND** invalid `[dependencies]` entries fail `lotan-server` startup with exit code `2`
