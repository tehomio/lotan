# lotan/supervisor-server-actions/release-control Specification

## Purpose
Server-side release train, Release Please lifecycle, release plans, release runs, ownership, holds/freezes, RC qualification, ringed promotions, Renovate/branch sync, and epic acceptance merge gates.

## Requirements
### Requirement: Release-train capability gate and PR classification

New repos SHALL default to `patch-only`, preserving existing `accepting-capabilities` rows on upgrade. On a newer `.0` tag, `ReleaseTrainWatcher` SHALL silently return a repo to `patch-only` (recording `last_major_tag`, audit, and SSE) without approval cards or wakes. Patch/Minor Release Please PRs SHALL auto-merge unless `release_hold` is set; Major (`X.0.0`) PRs SHALL require human merge. A capability PR named in an approved release plan with release control enabled SHALL be mergeable in `patch-only`, and approving that plan SHALL NOT open `accepting-capabilities`. Admin `override` merges SHALL require green CI, `MERGEABLE` (not `DIRTY`/`BLOCKED`; `BEHIND` allowed), matching `headSha`, and no `release_hold`. A hold set by a failed soak SHALL admit only the fix and release PRs of the run that caused it.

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

#### Scenario: A planned capability PR merges while the train stays closed

- **WHEN** an approved plan names a green `feat:` PR in a `patch-only` repository with release control enabled
- **THEN** the hub merges it without `override`, the repository stays in `patch-only` and another `feat:` PR is still refused

### Requirement: Server-enforced epic acceptance merge gate on pull-request merge and closeout

`lotan-server` (`POST /api/v1/repos/{repoId}/prs/{number}/merge`, `hubcloseout.CheckMerge`, and server-hosted `CloseoutFlow`) SHALL refuse to merge any `epic/<id>` integration pull request whose epic carries `openspec_change` and resolves `[acceptance] mode == "required"` unless the epic bead's `metadata.acceptance_json` records a `passed` verdict or `RoleAdmin` waiver matching the exact `headSha` of the pull request. Refusals SHALL occur before any forge merge call, answer HTTP `409 Conflict` with error code `"acceptance-blocked"` and a stable reason (`acceptance_missing`, `acceptance_running`, `acceptance_remediating`, `acceptance_stale`, or `acceptance_escalated`), and record a `denied` row in `hub_action_audit`.

#### Scenario: Epic PR merge without `head_sha` acceptance pass or waiver is refused `409`

- **WHEN** an authorized caller posts `POST /api/v1/repos/{repoId}/prs/{number}/merge` for an `epic/<id>` PR whose epic has `openspec_change` and no `acceptance_json` pass or waiver for `headSha`
- **THEN** `lotan-server` refuses the merge with HTTP `409` (`error: "acceptance-blocked"`), executes zero forge merge calls, and writes a `denied` `pr.merge` entry to `hub_action_audit`

### Requirement: `RoleAdmin`-only audited epic acceptance waiver endpoint

`lotan-server` SHALL expose `POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive` accepting `{"headSha": "<40-hex>", "reason": "<non-empty>"}` (disallowing unknown fields). The route SHALL be restricted exclusively to `RoleAdmin` tokens; `RoleSupervisor` and `RoleWorker` tokens SHALL be refused with HTTP `403` and a `denied` audit row. On success, `lotan-server` SHALL merge the `head_sha`-pinned waiver into the epic bead's `metadata.acceptance_json` in Dolt without clobbering sibling keys, append an `ok` `epic.acceptance.waive` row in `hub_action_audit`, and return HTTP `200` with the updated acceptance state.

#### Scenario: `RoleSupervisor` is denied waiver while `RoleAdmin` waives exact `head_sha`

- **WHEN** a `RoleSupervisor` token posts `POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive`
- **THEN** `lotan-server` refuses with HTTP `403` and records a `denied` audit entry
- **AND** when a `RoleAdmin` token posts a valid `headSha` and `reason`, `lotan-server` persists the waiver in `metadata.acceptance_json`, records an `ok` `epic.acceptance.waive` audit row, and a subsequent `POST /api/v1/repos/{repoId}/prs/{number}/merge` at that exact `headSha` passes the acceptance gate

### Requirement: Renovate merge approvals and server-side execution

`sensitivePath` (shared by `RenovateFlow` and `DeployFlow` via `guardrailHit`) SHALL match dedicated `secret` or `secrets` path segments or secret-material basenames (containing `secret`, `.sops.`, or ending in `.sops`, `.pem`, or `.key`), and MUST NOT treat arbitrary component directory names containing `"secret"` (such as `vault-secrets-operator/values.yaml`) as secrets paths. `RenovateFlow` SHALL file `renovate-fix` beads with `gate:ready-pr` and explicit instructions not to merge; `POST /api/v1/repos/{repoId}/beads` SHALL automatically add `gate:ready-pr` when `renovate-fix` is present without a `gate:*` label and refuse `gate:merged-pr` on `renovate-fix` beads; workers, `CloseoutFlow`, and non-override `POST /api/v1/repos/{repoId}/prs/{number}/merge` calls naming a `renovate-fix` bead MUST NOT merge the Renovate PR. Under `auto_merge_majors = true`, a major Renovate update MAY auto-merge only when the repository does not deploy on merge (neither `continuous-gitops`, `staged-monorepo`, deploy-enabled/adapter-configured via global or per-repo config, nor a `release_control.rollout_repo` target), every changed file is a recognised library-dependency manifest/lockfile (or toolchain version / `.github/workflows/*` file), and no stateful/live component token matches; any other major update (including unavailable or unreadable changed files) SHALL require a human `renovate-merge` approval card, and non-admin direct merges of those PRs SHALL be refused with `409 major-approval-required`. When `RenovateFlow` blocks a PR on `renovate-guardrail` or a green PR on `renovate-major-approval` and `RenovateApprovals` is wired, it SHALL ensure a deterministic `renovate-merge` approval card in `hub_approvals` pinned to repository, PR number, `head_sha`, `merge_method`, and gate, and SHALL withdraw pending `renovate-merge` cards when a PR closes, merges, or moves to a new head SHA without reopening decided cards for the same SHA. Renovate merges (both `RenovateFlow` auto-merges and approved `renovate-merge` card executions) SHALL be held while `release_hold`, `deploy_hold`, an active deploy soak, or any non-terminal post-merge release run (`rolling_out`, `soaking`, `updating_fleet`, `rolling_back`, `needs_human`, `fixing`, `retrying`) affecting the repository (including upstream runs targeting the repository as their rollout repository) is active, failing closed when that state is unreadable. When a human (`RoleAdmin`) approves a `renovate-merge` card via `POST /api/v1/approvals/{approvalId}/decide`, `lotan-server` SHALL validate all merge preconditions (forge availability, payload/card match, open PR, matching `head_sha`, merge readiness, `release_hold`, `deploy_hold`, active deploy soaks, and non-terminal post-merge release runs) before resolving the card so any refusal leaves the card `pending` and retryable, then resolve the card and execute `PullRequests.MergePR` pinned to the approved `head_sha` and `merge_method`, auditing both `approval.decide` and `pr.merge` in `hub_action_audit`; rejecting a `renovate-merge` card SHALL skip merge execution.

#### Scenario: Component path containing `secret` substring is not blocked by secrets guardrail

- **WHEN** `RenovateFlow` evaluates a green minor Renovate PR touching `infra/instances/infra/vault-secrets-operator/values.yaml`
- **THEN** it does not trigger `renovate-guardrail` and merges the PR normally
- **AND** a PR touching `deploy/secrets/prod.env` or `infra/app/values.sops.yaml` still triggers `renovate-guardrail`

#### Scenario: Operator approval merges a gated Renovate PR server-side and retries after transient readiness refusal

- **WHEN** `RenovateFlow` opens a pending `renovate-merge` card for a gated Renovate PR and an operator approves it while checks are still pending
- **THEN** `POST /api/v1/approvals/{approvalId}/decide` refuses with HTTP `409`, audits the refusal, and leaves the card `pending`
- **AND** once the PR is green and mergeable at the same `head_sha`, approving the same card resolves it to `approved`, merges the PR server-side pinned to `head_sha` and `merge_method`, and records `ok` audit rows for `approval.decide` and `pr.merge`

### Requirement: Server-side continuous branch sync for held pull requests

When forge access is active (unless `[release_train] sync_held_prs = false`), `lotan-server` SHALL watch non-draft held/human-gated PRs for merge conflicts (`CONFLICTING`/`DIRTY`), excluding Renovate/Dependabot and Release Please PRs, without calling `PUT /pulls/{n}/update-branch` on `BEHIND` PRs. Conflicts SHALL persist in `hub_pr_sync_state` per `(headSha, baseSha)`, emit one `branch-sync-conflict` wake, and clear once `MERGEABLE` (`CLEAN` or `BEHIND`). `POST /api/v1/repos/{repoId}/prs/{number}/update-branch` SHALL trigger sync on demand.

#### Scenario: Background sync leaves behind held capability PRs untouched and skips bot and Release Please PRs

- **WHEN** a repo in `patch-only` has `BEHIND` non-conflicting non-draft PRs for a `feat:` change, a `renovate[bot]` update, and a `release-please--branches--main` PR
- **THEN** `BranchSyncer` makes zero `PUT .../update-branch` calls for any of them and clears any stale persisted conflict on the now-`MERGEABLE` `feat:` PR

#### Scenario: Conflicting held PR enters persisted per-pair backoff and wakes once

- **WHEN** a held `feat:` PR is reported `CONFLICTING` or `DIRTY` against base at `(headSha, baseSha)`
- **THEN** `BranchSyncer` persists `status = "conflict"` in `hub_pr_sync_state`, emits one `branch-sync-conflict` `SupervisorWake`, surfaces conflict status in `GET /prs` and `GET /release-train`, makes zero `PUT .../update-branch` calls, and skips further conflict wakes until either `headSha` or `baseSha` changes

#### Scenario: Manual update-branch endpoint triggers on-demand sync or reports conflict

- **WHEN** an authorized admin or repo-scoped supervisor posts `POST /api/v1/repos/{repoId}/prs/{number}/update-branch`
- **THEN** `lotan-server` calls `PUT .../update-branch` with the PR's current `headSha` and responds `202 Accepted` on success (or `409 merge-conflict` / `409 head-moved`), recording a `pr.update_branch` audit row

### Requirement: Configurable pending dependency-update pull request view

`--supervisor-config` SHALL accept an optional `[dependencies]` table (`authors` defaulting to `["renovate[bot]", "dependabot[bot]"]`, optional `labels`). `GET /release-train` and `GET /prs` SHALL tag matching open PRs with `isDependency: true` and `depBumpKind` (`major`/`minor`/`patch`/`digest`/`unknown`), separating `dependencyPrs` from `heldPrs` and supporting `?kind=held|dependencies`.

#### Scenario: Default and custom dependency matchers classify bump kinds and separate held PRs

- **WHEN** a repository has an open `feat:` PR, an open `renovate[bot]` major bump PR, and an open `dependabot[bot]` patch bump PR
- **THEN** `GET /api/v1/repos/{repoId}/release-train` lists only the `feat:` PR in `heldPrs` and lists both bot PRs in `dependencyPrs` with `depBumpKind: "major"` and `"patch"`
- **AND** invalid `[dependencies]` entries fail `lotan-server` startup with exit code `2`

### Requirement: Server-side Release Please PR lifecycle manager

`lotan-server` SHALL run a background Release Please lifecycle manager for repositories configured with `mode = "release-please"` in trusted `--supervisor-config`, backed by the relational `hub_release_prs` table (migration v6, SQLite and Postgres). It SHALL match only open PRs targeting the repository's default branch whose head ref starts with `release-please--` or that carry the `autorelease: pending` label, ignoring legacy `release-bump/*` PRs. It SHALL NOT call `UpdateBranch` on `BEHIND` PRs; it SHALL detect `CONFLICTING`/`DIRTY` PRs (marking them `failed` and emitting one `release-pr-conflict` wake per `(head, base)` pair), perform at most one close/reopen CI nudge per `head_sha` when `CIState == CiUnknown` after the grace window (persisted before calling the forge so restarts never duplicate nudges; workflow runs that GitHub only holds for approval as `action_required` SHALL count as `CiUnknown`, never as passing), enforce one-at-a-time merge serialization per repository while verifying the post-merge release workflow, and auto-merge green `MERGEABLE` (`CLEAN` or `BEHIND`) `release-patch` and `release-minor` PRs when effective `release_pr_merge = "auto"` and `release_hold` is false or was set by the failed soak of the release run that owns the PR (requiring green CI by default, with explicit opt-in `allow_no_checks = true`). It SHALL expose `GET /api/v1/release-prs` (filterable by `repo` and `state`) and publish `ChangeReleasePRs` (`release-prs`) SSE events, rendered in both the per-repo and fleet-wide Hub UI surfaces.

#### Scenario: Behind and no-CI Release Please PR skips branch sync, is nudged once across restarts, and auto-merges

- **WHEN** a repository with `mode = "release-please"`, `release_pr_merge = "auto"`, and `allow_no_checks = false` has an open `release-please--branches--main` patch PR that is `MERGEABLE` and `BEHIND` with `CIState == CiUnknown`, alongside a legacy `release-bump/pkg/0.1.0` PR
- **THEN** `lotan-server` ignores `release-bump/pkg/0.1.0`, makes zero `UpdateBranch` calls for the Release Please PR, and after the grace window persists `nudge_sha` and performs exactly one close/reopen nudge without duplicating it across a server restart
- **AND** once CI turns green while still `MERGEABLE` and `BEHIND`, `lotan-server` merges the PR directly, transitions `hub_release_prs` through `verifying_release` to `released` when the configured release workflow succeeds, and publishes `release-prs` SSE updates

#### Scenario: Multi-component monorepo serializes Release Please merges one at a time

- **WHEN** a repository with `allow_no_checks = true` has two ready `release-please--branches--main--components--*` patch PRs open simultaneously
- **THEN** `lotan-server` merges only the first PR and holds the second until the first PR's post-merge release workflow concludes `success` and reaches `released`
- **AND** `GET /api/v1/release-prs?repo=<id>` reports the lifecycle state, component, version, bump kind, and release workflow URL for each tracked PR

#### Scenario: A retry's release PR passes only its own run's hold

- **WHEN** a failed soak set `release_hold` for a release run and that run's retry reaches its green release PR
- **THEN** the hub merges it, while release PRs of other plans stay held
- **AND** once an admin sets the hold through `POST /api/v1/repos/{repoId}/release-train/holds`, the retry's PR is held too

### Requirement: Release Please merge approval cards and fail-closed server execution

Whenever effective `release_pr_merge = "human"` OR a Release Please PR is classified as `release-major`, `lotan-server` SHALL NOT auto-merge it, unless an approved release plan with release control enabled covers a PR that is not `release-major`, and SHALL instead create a deterministic `hub_approvals` card with `kind = "release-pr-merge"` pinned to `repo`, `pr_number`, `head_sha`, and `merge_method`, withdrawing pending cards when the PR closes, merges, or moves to a new `head_sha` without reopening decided cards for the same SHA. When a human (`RoleAdmin`) approves a `release-pr-merge` card via `POST /api/v1/approvals/{approvalId}/decide`, `lotan-server` SHALL validate all merge preconditions (forge availability, payload/card match, no other Release Please PR `merging` or `verifying_release` in the same repo, open PR, matching `head_sha`, merge readiness honoring `allow_no_checks`, and `release_hold == false` or a hold set by the failed soak of the run that owns the PR) before resolving the card so any refusal returns HTTP `409` and leaves the card `pending` and retryable, then resolve the card and execute `PullRequests.MergePR` server-side, auditing both `approval.decide` and `pr.merge` in `hub_action_audit`.

#### Scenario: Major or human-gated Release Please PR requires approval card and fails closed on stale SHA or release hold

- **WHEN** a repository has an open `release-major` (`1.0.0`) Release Please PR (even with `release_pr_merge = "auto"`)
- **THEN** `lotan-server` creates a pending `release-pr-merge` approval card in `hub_approvals` instead of auto-merging
- **AND** if an admin approves the card while `release_hold` is active or after `head_sha` moved, `POST /api/v1/approvals/{approvalId}/decide` refuses with HTTP `409`, audits the refusal, and leaves the card `pending`
- **AND** once preconditions pass, approving the card resolves it to `approved`, merges the PR server-side, transitions `hub_release_prs` to `verifying_release`, publishes `approvals` and `release-prs` SSE events, and audits `approval.decide` and `pr.merge`

#### Scenario: An approved plan replaces the card for a minor release

- **WHEN** a release run with an approved plan reaches its minor Release Please PR under `release_pr_merge = "human"`
- **THEN** the hub merges it at the green, qualified head without a `release-pr-merge` card and audits the plan as the authority

### Requirement: Pending release-pr-merge approval views report queued state

When `GET /api/v1/approvals` returns a `pending` approval card with `kind = "release-pr-merge"` and another tracked Release Please PR of the same repository (excluding the card's own `pr_number` from `details`) is in state `merging` or `verifying_release`, `lotan-server` SHALL include `queued: true` and `queuedReason` formatted as `queued behind release PR #<N> (<state>)` on that approval view. When no other release PR of the repository is in flight, when the card is not `pending` or not `release-pr-merge` (including decided views returned by `POST /api/v1/approvals/{approvalId}/decide`), or when the in-flight lookup fails, `lotan-server` SHALL omit `queued` and `queuedReason` (failing open for display while merge approval enforcement remains fail-closed).

#### Scenario: Pending release-pr-merge cards surface queued state behind an in-flight release PR of the same repo

- **WHEN** repository A has release PR `#11` in `verifying_release` (or `merging`), pending `release-pr-merge` cards for `#10` and `#11` in repository A, a pending `deploy` card in repository A, and a pending `release-pr-merge` card for `#20` in repository B
- **THEN** `GET /api/v1/approvals` reports `queued: true` and `queuedReason: "queued behind release PR #11 (verifying_release)"` on repository A's `#10` card
- **AND** omits `queued` and `queuedReason` on `#11` itself, on repository A's `deploy` card, on repository B's `#20` card, on decided `release-pr-merge` cards (and decide responses), and on `#10` once `#11` reaches `released`

### Requirement: Trusted per-repo release policy and multi-component epic closeout

`lotan-server` SHALL load per-repository release policy exclusively from trusted `--supervisor-config` under `[repos."<id>".release]` (`mode`, `workflow_name`, `release_pr_merge`, `allow_no_checks`, `merge_method`, `timeout_minutes`, and `[repos."<id>".release.components]` allow/deny and per-component `release_pr_merge` overrides), failing startup with exit code `2` on unknown keys, invalid values, or `mode = "release-please"` without a configured server forge, and MUST NOT read repository `.agents/lotan.toml` files. `hubcloseout.Runner` SHALL resolve this trusted per-repo policy, and `closeout.Gate` SHALL match monorepo `--components--<component>` Release Please PRs against the epic merge commit's changed paths rather than binding blindly to the first open Release Please PR.

#### Scenario: Invalid or forge-less release policy fails closed at startup and epic closeout matches monorepo component

- **WHEN** `lotan-server serve` starts with `[repos."owner/repo".release] mode = "release-please"` and no `[forge]` or `--forge-*` configuration
- **THEN** `lotan-server` refuses to start and exits with code `2`
- **AND** during epic closeout in a multi-component monorepo where an epic modifies only `rust/crates/zaphon/**` (mapped to `asherah/zaphon` in `release-please-config.json`), `closeout.Gate` matches the `release-please--branches--main--components--asherah/zaphon` PR and ignores unrelated open component PRs

### Requirement: Deterministic release-plan risk scoring and migration collision gate

`lotan-server` SHALL compute a deterministic risk profile for candidate pull requests and epics, classifying each release plan as `patch`, `batchable`, or `solo` in `hub_release_plans` (migration v9). It SHALL parse `internal/hubstore/migrations.go` via Go AST to detect duplicate migration versions (a gap is not a collision: a version may stay reserved for a change that lands later, and a candidate may fill it after higher versions are live; only a version already on main or claimed by two candidates collides) and SHALL refuse colliding or incompatible capability merges with HTTP `409` while a `solo` plan or active RC is in flight, honoring `RoleAdmin` overrides.

#### Scenario: Migration version collision and solo train block incompatible capability merges

- **WHEN** a candidate capability PR adds a `hubstore` migration version that duplicates another open PR or while an active `solo` release plan is in flight
- **THEN** `POST /api/v1/repos/{repoId}/release-plans` classifies the migration PR as `solo` and records `migration-version-collision`
- **AND** `POST /api/v1/repos/{repoId}/prs/{number}/merge` refuses an incompatible capability PR with HTTP `409` (`release-plan-blocked` or `migration-version-collision`) and audits `AuditDenied`

### Requirement: Pre-release RC qualification gate before stable Release Please merge

When `[release_pipeline]` is enabled, `lotan-server` SHALL block `#519` `ReleasePRManager` and server PR merges from merging a stable Release Please PR unless `hub_release_qualifications` holds a `passed` or `RoleAdmin`-waived `ReleaseReadiness` attestation pinned to the exact lowercase full-length `head_sha` (40 or 64 hex characters; abbreviated SHAs SHALL be rejected with HTTP `400`). Moving `head_sha` SHALL supersede prior non-waived attestations and re-engage the gate while leaving waived rows untouched (pinned to their exact `head_sha`, never superseded or overwritten by non-admin callers). RC runs SHALL enforce `<=20m` Layer 1, `<=15m` Layer 2, and `<=2` fix-retest cycles before escalating `needs_human`. For a repository with release control enabled, the release run's limit of 3 attempts SHALL replace the fix-retest cycle limit.

#### Scenario: Stable Release PR stays held until head_sha attestation passes and re-locks on SHA move

- **WHEN** a repository with `[release_pipeline] enabled = true` has a green Release Please PR at `SHA1` with no `ReleaseReadiness` attestation
- **THEN** `ReleasePRManager` holds the PR without merging and reports `rc-qualification-required`
- **AND** after `POST /api/v1/repos/{repoId}/release-qualifications` records a passing attestation for `SHA1` (or `RoleAdmin` posts `/waive` with a reason), the gate opens for `SHA1`, while a new commit moving the PR to `SHA2` marks non-waived `SHA1` rows `superseded` and blocks merge again (existing admin waivers remain pinned to `SHA1` without being superseded and do not satisfy `SHA2`)

#### Scenario: Release control counts qualification failures as attempts

- **WHEN** a repository with release control enabled fails qualification twice for the same plan
- **THEN** the plan starts a third attempt after the fix merges, and escalates `needs_human` only if that attempt fails too

### Requirement: Risk-tiered release approval cards and human-only promotion or waiver

`lotan-server` SHALL auto-admit `patch` plans on RC pass, require `RoleAdmin` approval of `release-plan-approve` for `batchable` minor plans, and require both `release-plan-approve` and `release-promote` for `solo` or major plans. The `/release-plans/{planId}/promote` and `/release-qualifications/{qualId}/waive` routes SHALL be `humanOnlyRoute` endpoints refusing `RoleSupervisor` with HTTP `403` and recording `hub_action_audit` rows.

#### Scenario: Supervisor token is refused on promote and waive while admin approval unblocks solo promotion

- **WHEN** a `RoleSupervisor` token calls `POST /api/v1/repos/{repoId}/release-plans/{planId}/promote` or `POST /api/v1/repos/{repoId}/release-qualifications/{qualId}/waive`
- **THEN** `lotan-server` responds HTTP `403` and records an `AuditDenied` entry in `hub_action_audit`
- **AND** when a `RoleAdmin` approves the `release-promote` card with a passing `head_sha` attestation, the plan transitions to `promoting` and emits a `release-pipeline` SSE event

### Requirement: Ringed post-release promotion and automatic train freeze on soak failure

`lotan-server` SHALL track rollout rings (`ring0_rc`, `ring0_staging`, `ring1_prod_soak`, `ring2_fleet`) in `hub_release_promotions`. When Ring 1 soak reports `failed` via `/release-promotions/{promoId}/soak-result`, `lotan-server` SHALL trigger rollback, engage `release_hold = true` and `mode = "patch-only"`, freeze queued `hub_release_plans`, file and drain a repro-first `bug` bead linked `caused-by` the originating epic, and emit `release-soak-freeze`. For a repository with release control enabled, only the hub's own soak measurement SHALL record `healthy` or `failed` (a soak fails through its release run), and the failed plan SHALL move to `retrying` instead of `frozen` while it has attempts left.

#### Scenario: Ring 1 production soak failure rolls back, freezes trains, and drains a caused-by fix bead

- **WHEN** a released build in `ring1_prod_soak` reports `status = "failed"` while another release plan is queued
- **THEN** `lotan-server` invokes the trusted rollback adapter, engages `release_hold = true` and `mode = "patch-only"`, transitions queued plans to `frozen`, creates a `defect:repro-required` bug bead linked `caused-by` the originating epic, and publishes `release-pipeline` and `release-train` SSE events

#### Scenario: A supervisor cannot pass a soak

- **WHEN** a `RoleSupervisor` token posts `healthy` to `/release-promotions/{promoId}/soak-result` for a repository with release control enabled
- **THEN** the hub answers `403`, records the denial and keeps soaking

#### Scenario: A failed soak is reported on the release run

- **WHEN** a token posts `failed` to `/release-promotions/{promoId}/soak-result` for a repository with release control enabled
- **THEN** the hub answers `403 release-control-soak`, sets no hold and freezes no plan, and the run's soak is failed through `POST .../release-runs/{runId}/soak` instead

### Requirement: One transition table for release plans and promotions

Every state change of a release plan (`hub_release_plans.state`) and of a release promotion (`hub_release_promotions.status`) SHALL go through one transition table (`internal/releaseplan`): from state, event, to state, the actors that may cause it (`supervisor`, `admin`, `hub`), and whether the release owner gates it. Every route under `/api/v1/repos/{repoId}/release-plans`, `/release-qualifications` and `/release-promotions`, both release approval kinds, and every step of `ReleasePipelineManager` SHALL consult it. A route SHALL refuse a transition the table does not admit with HTTP `409` (`invalid-plan-state`, `release-promotion-conflict`, `head-mismatch`, `approval-required` or `release-promotion-not-current`) and change nothing; `ReleasePipelineManager` SHALL skip it and record the reason as a `release_pipeline.transition_skipped` audit row. The table SHALL hold these rules: only a person moves a plan past an approval it requires, and recording evidence never creates, replaces or skips plan or promote approval; a promote approval is valid for exactly the `head_sha` on its card, a `promoting` or `soaking` plan that requires promote approval never changes its `head_sha`, a new head needs a new qualification and a new approval, every merge gate (the hub merge route and `ReleasePipelineManager` alike) compares with the head on the approved card and governs a head by the `promoting` or `soaking` plan of the pull request's component (or of no component) whose card approved it, so a newer plan still qualifying or awaiting its own promote card never displaces it and another component's card never satisfies it, while a `frozen` or `cancelled` plan governing that head (the plan its qualification names, or the component's active plan) holds it whatever card approved it, and a qualification recorded for another head never supersedes the qualification of the head a `promoting` or `soaking` plan is pinned to; `frozen`, `cancelled` and `released` plans have no transition out (only an explicit human action touches them, and a freeze keeps them frozen); only the current Ring 1 promotion becomes `healthy` or triggers a rollback, where the current Ring 1 promotion is one that no other Ring 1 promotion of the same repository and component started strictly later than, ignoring a promotion whose linked plan has not reached promotion (`draft`, `awaiting_plan_approval`, `active`, `qualifying` or `awaiting_promotion_approval`, or `frozen` while that promotion is still `pending`), whatever plan (or no plan) the promotion belongs to; while an admin owns the release only the owner moves it forward, while stopping and recording facts stay possible; an admin waiver holds for its exact `head_sha` until an admin changes it, and a later non-admin row for the same `head_sha` is recorded without shadowing it. A rollback is due only for a failed soak of the current Ring 1 promotion while it is `deploying` or `soaking`; whether it is current SHALL be decided before the failed soak freezes the repository's queued plans, and that freeze SHALL move each plan through the table. `rolled_back` SHALL record a rollback that ran and restored the runtime; `rollback_failed` SHALL record a due rollback that did not restore the runtime, whether it ran and failed or could not run at all (no linked soak id, an unreadable or foreign soak record, no rollback runner, a soak-failure handler error before a rollback result is known), and SHALL wake a person. When no rollback is due (a late or repeated report on a healthy, superseded or finished promotion) the promotion SHALL become or stay `frozen`, or keep its earlier failure state, and SHALL NEVER become `rollback_failed`, also when the handler errors or answers a status the table does not admit for that case. No answer of these routes SHALL carry raw database error text.

#### Scenario: A qualification record never moves a promoting plan past its approved head

- **WHEN** a solo plan was promoted after its `release-promote` card for `SHA1` was approved and a caller posts a passing qualification for `SHA2` to `POST /api/v1/repos/{repoId}/release-qualifications`
- **THEN** the qualification row is recorded (`201 Created`) but the plan stays `promoting` at `rcHeadSha = SHA1` with its `SHA1` card
- **AND** a merge of the Release Please PR at `SHA2` is refused with `409 release-promote-approval-required`, while `SHA1` still merges
- **AND** the same holds when the `SHA2` qualification belongs to a newer plan awaiting its own `release-promote` card: `SHA1` merges and `SHA2` is refused with `409 release-promote-approval-required`

#### Scenario: Qualification records move only qualifiable plans

- **WHEN** a qualification naming a plan is recorded while that plan is `draft`, `awaiting_plan_approval`, `promoting`, `soaking`, `released`, `frozen` or `cancelled`
- **THEN** the qualification row is recorded and the plan's state, `rcHeadSha` and approval ids stay unchanged; only `active`, `qualifying`, `awaiting_promotion_approval` and `needs_human` plans follow RC evidence
- **AND** `POST /api/v1/repos/{repoId}/release-promotions/{promoId}/soak-result` with `result = "healthy"` releases only a `promoting` or `soaking` plan (a retry on an already `released` plan answers `200` without a plan write) and refuses any other plan state with `409 invalid-plan-state`

#### Scenario: qualId is validated like planId and storage errors are never echoed

- **WHEN** a caller posts a qualification whose `qualId` is blank after trimming, over 128 bytes, a dot path segment, or contains a control character, NUL or path separator
- **THEN** the hub answers `400 bad-request` and records nothing
- **AND** a `qualId` that collides with a stored row answers `409 qualification-conflict` on every store backend, and any storage failure of these routes answers `500` with the message `internal error` without database error text

#### Scenario: Promote approval is valid only for the head on its card

- **WHEN** an admin approves a `release-promote` card whose `head_sha` is not the plan's current `rcHeadSha`, also when the qualification of the card's head was superseded since
- **THEN** the hub answers `409 head-mismatch`, the card stays pending and the plan does not move

#### Scenario: A superseded Ring 1 promotion of another plan is not current

- **WHEN** a `healthy` soak result is reported for a soaking Ring 1 promotion (of a plan or of none) while a newer Ring 1 promotion of the same repository and component and of another plan is rolling out
- **THEN** the route answers `409 release-promotion-not-current` and `ReleasePipelineManager` skips the step: the promotion and its plan do not move and no Ring 2 promotion opens for the older tag

#### Scenario: An admin waiver holds until an admin changes it

- **WHEN** an admin waived the qualification of `SHA1` and a supervisor later posts another qualification row for `SHA1` (a new `qualId`, a higher `cycle`, `status = "failed"`)
- **THEN** the row is recorded (`201 Created`) but the waiver stays the effective qualification of `SHA1`: the plan does not move and the merge gate verdict for `SHA1` is unchanged
- **AND** only an admin's change of the waived row ends the waiver

#### Scenario: rollback_failed is recorded only when a due rollback did not restore the runtime

- **WHEN** a failed soak is reported for a Ring 1 promotion that is `healthy`, superseded by a newer Ring 1 promotion, or already finished, and the soak-failure handler errors
- **THEN** the promotion becomes or stays `frozen` (or keeps its earlier failure state), no rollback command runs, and the promotion is not recorded `rollback_failed`
- **AND** for the current Ring 1 promotion while `deploying` or `soaking`, a handler error or a missing linked soak id records `rollback_failed` and wakes a person

#### Scenario: A failed soak rolls back the live promotion although it freezes a newer unpromoted plan

- **WHEN** a failed soak is reported for the soaking current Ring 1 promotion while another plan of the repository, not yet promoted, has a newer `pending` Ring 1 promotion
- **THEN** the other plan is frozen, and the failed promotion's rollback runs: it becomes `rolled_back` or `rollback_failed`, never `frozen`

#### Scenario: Promote card storage failures are never echoed

- **WHEN** a storage failure occurs while a person rejects a `release-promote` card or lists approvals
- **THEN** the hub answers `500` with the message `internal error` without database error text

#### Scenario: Every state, event and actor is checked against the table

- **WHEN** every plan state and promotion state is driven with every event by a supervisor, the release owner, another admin and the hub, owned and not owned
- **THEN** each stored plan and promotion row, the merge gate verdict, and the number of deploy and rollback commands match the transition table, and a state or event without a table entry fails the check

### Requirement: One recorded release owner per repository

`lotan-server` SHALL keep at most one release owner record per repository, with the supervisor as owner when none exists. Only `RoleAdmin` SHALL take or return ownership. Every change SHALL be audited and SHALL wake the connected supervisor.

#### Scenario: Taking over and returning

- **WHEN** `aaron` takes over the release and later returns it
- **THEN** `GET /api/v1/repos/{repoId}/release-owner` shows `aaron` and then the supervisor, and the supervisor receives a `release-owner-changed` wake each time

#### Scenario: A supervisor token cannot change the owner

- **WHEN** a `RoleSupervisor` token calls `PUT` or `DELETE` on the owner route
- **THEN** the hub answers `403` and audits the refusal as `denied`

### Requirement: Release actions respect the recorded owner

Principle: while an admin owns the release, only the owner moves it forward; stopping it and recording facts stay possible. While an admin owns the release, the hub SHALL refuse a `RoleSupervisor` token's forward-moving release actions with `409 release-owned-by-other`: merge, closeout and update-branch of listed and Release Please pull requests, fix beads for listed epics, deploys and manual rollbacks of that repository, `POST /api/v1/repos/{repoId}/release-plans`, and `POST /api/v1/repos/{repoId}/release-promotions/{promoId}/soak-result` with `result = "healthy"`. Hub flows and `ReleasePipelineManager` SHALL NOT merge those pull requests or execute automatic admit, staging deploy, promote, or Ring 2 fleet promotion steps while owned, and SHALL record the waiting reason (`waitingReason`) in the plan status. Manual freeze (`POST /api/v1/repos/{repoId}/release-plans/{planId}/freeze`), recording qualification evidence (`POST /api/v1/repos/{repoId}/release-qualifications`, with automatic advance suppressed), recording a failed soak result (`result = "failed"`), hub-initiated rollback and auto-freeze after a failed soak, and all read routes SHALL NOT be refused for a supervisor. For a repository without release control, the hub's own rollback of a failed soak SHALL NOT be gated by the owner (for a repository with release control, its release run's rollback instead waits while an admin owns the release, as "A person's hold, freeze or ownership stops every release action" requires), and SHALL run ONLY when the promotion is the current Ring 1 promotion, its status is `soaking` or `deploying`, and its own linked deploy soak (`soakId`, with no fallback to another soak) is still running; an empty `soakId` SHALL NOT trigger an automatic rollback and SHALL escalate to a human. For any other promotion (such as an already-healthy, frozen, or superseded release), a `failed` soak report SHALL NOT change what is deployed: it SHALL record and audit the failure, set `release_hold`, freeze queued plans, and wake a person, leaving any rollback to `POST /rollback` with its owner check; repeated `failed` reports SHALL remain idempotent. An admin who is not the owner SHALL be warned in the reply (`warnings: ["release-owned-by:<owner>"]`) and the audit row (`ownerConflict: true`), not refused.

#### Scenario: The supervisor is refused while a person owns the release

- **WHEN** `aaron` owns the release with epic `lotan-lgw5` and the supervisor files a fix bead for that epic
- **THEN** the hub answers `409 release-owned-by-other` naming `aaron`, creates no bead and audits the refusal as `denied`

#### Scenario: A manual rollback is a release action

- **WHEN** `aaron` owns the release and the supervisor calls `POST /api/v1/repos/{repoId}/rollback`
- **THEN** the hub answers `409 release-owned-by-other`, runs no rollback command, sets no holds and audits the refusal as `denied`, while a failed soak is still rolled back by the hub

#### Scenario: A second admin is warned, not refused

- **WHEN** another admin merges a listed pull request while `aaron` owns the release
- **THEN** the merge proceeds under the normal gates, the reply carries `release-owned-by:aaron` and the audit row has `ownerConflict` true

#### Scenario: Plan create is gated while an admin owns the release

- **WHEN** `aaron` owns the release and a `RoleSupervisor` token or a non-owner admin calls `POST /api/v1/repos/{repoId}/release-plans`
- **THEN** the supervisor token is refused with `409 release-owned-by-other` and an `AuditDenied` row, while the non-owner admin succeeds with `warnings` containing `release-owned-by:aaron` and an audit row with `ownerConflict: true`

#### Scenario: Manager writes a draft plan without auto-admitting while owned

- **WHEN** `aaron` owns the release and `ReleasePipelineManager` processes a patch candidate that would otherwise auto-admit
- **THEN** the plan stays in `draft` without auto-admitting or activating and sets `waitingReason` naming `aaron`

#### Scenario: Manual freeze is allowed for a supervisor while undoing a freeze is gated

- **WHEN** `aaron` owns the release and a `RoleSupervisor` token or a non-owner admin calls `POST /api/v1/repos/{repoId}/release-plans/{planId}/freeze`
- **THEN** the supervisor is not refused: the plan transitions to `frozen`, the audit row records `ownerName: "aaron"`, and the hub emits a `release-plan-frozen` wake on flow `release-owner`; a non-owner admin is warned with `release-owned-by:aaron` and `ownerConflict: true`
- **AND** undoing a freeze moves the release forward and is therefore gated by release ownership: only an admin undoes a plan's freeze, through `POST /api/v1/repos/{repoId}/release-plans/{planId}/unfreeze`, and an admin who is not the owner is warned with `release-owned-by:aaron`

#### Scenario: Auto-freeze and rollback after a failed soak are ungated

- **WHEN** `aaron` owns the release and Ring 1 soak reports `result = "failed"` via `POST /api/v1/repos/{repoId}/release-promotions/{promoId}/soak-result` or `ReleasePipelineManager.HandleSoakFailure`
- **THEN** the hub does not refuse the call, runs rollback, engages `release_hold` and `patch-only`, and auto-freezes queued plans

#### Scenario: Qualifications are recorded ungated while auto-advance is suppressed until owner promotes or returns

- **WHEN** `aaron` owns the release and a caller posts a passing attestation to `POST /api/v1/repos/{repoId}/release-qualifications`
- **THEN** the qualification row is recorded (`201 Created`) without refusal, but automatic advance of the plan to `promoting` is suppressed while owned
- **AND** the owner may still advance the plan by an explicit promote, and after ownership returns to the supervisor, `ReleasePipelineManager` resumes on its next pass using the recorded evidence that is still valid for the same `head_sha`

#### Scenario: Promote, waive, healthy soak-result, and release approval cards obey the release owner

- **WHEN** `aaron` owns the release and callers invoke `/release-plans/{planId}/promote`, `/release-qualifications/{qualId}/waive`, `/release-promotions/{promoId}/soak-result` (`result = "healthy"`), or `POST /api/v1/approvals/{approvalId}/decide` (`decision = "approved"` on `release-plan-approve` or `release-promote`)
- **THEN** `/promote` and `/waive` remain `humanOnlyRoute` (`403` for supervisor) and warn a non-owner admin with `release-owned-by:aaron` and `ownerConflict: true`
- **AND** healthy `soak-result` refuses a `RoleSupervisor` token with `409 release-owned-by-other` and warns a non-owner admin
- **AND** approving `release-plan-approve` or `release-promote` warns a non-owner admin and refreshes owner activity when the owner approves

#### Scenario: Automatic manager merge, deploy, and promote steps are skipped while owned

- **WHEN** `aaron` owns the release and `ReleasePipelineManager` runs a reconciliation pass or `HandleSoakHealthy`
- **THEN** every automatic staging deploy, auto-advance to `promoting`, and Ring 2 fleet promotion step is skipped while owned, `waitingReason` is recorded in the plan status, and `waitingReason` is cleared when ownership returns

#### Scenario: Reads are never gated by release ownership

- **WHEN** `aaron` owns the release and a `RoleSupervisor` token or non-owner admin calls `GET` on `/release-owner`, `/release-plans`, `/release-plans/{planId}`, `/release-qualifications`, or `/release-promotions`
- **THEN** the hub answers `200 OK` without refusal or owner-conflict warning

### Requirement: Persisted release runs that survive restarts

With `[repos."<id>".release_control] enabled = true`, `lotan-server` SHALL run each approved release plan as a persisted run of ordered steps for the `versioned-artifact`, `staged-monorepo` and `continuous-gitops` types. It SHALL save each step's intent before acting and SHALL look up the outside result of an unfinished step before repeating it. While an admin owns the release, it SHALL start no new step.

#### Scenario: The server is replaced by its own rollout

- **WHEN** the hub restarts after it merged the rollout pull request and before it recorded the merge
- **THEN** the new server finds the merged pull request, records it and continues with verification, without opening or merging a second one

#### Scenario: A person takes over during a run

- **WHEN** an admin takes over the release while a step is in flight
- **THEN** that step finishes and is recorded without merging, reverting or dispatching anything more, and no further step starts until the release is returned

### Requirement: A person's hold, freeze or ownership stops every release action

Directly before each merge, revert, operator dispatch and fleet target a release run makes, `lotan-server` SHALL read again the release owner, any `release_hold` a person set on the released or the target repository, and the plan. While an admin owns the release, such a hold stands, the plan is frozen or cancelled, or another open plan that is not frozen has an unresolved migration collision (never for a rollback), the run SHALL act on nothing and wait, and a waiting rollback SHALL escalate.

#### Scenario: A person says no while the run merges

- **WHEN** a person sets `release_hold`, freezes the plan or takes over the release, or a migration collision appears, after the run merged one of its planned pull requests
- **THEN** the run merges none of the others and waits

#### Scenario: A release hold or a freeze stops the rollout, operator steps and the fleet

- **WHEN** a person sets `release_hold` on the released repository or freezes the plan after the release was published
- **THEN** the hub merges no rollout, dispatches no operator job and publishes no fleet target until the person lifts it

#### Scenario: A person takes over to repair production

- **WHEN** an admin owns the release and its soak fails
- **THEN** the hub opens and merges no revert, escalates, and rolls back only once the release is returned

### Requirement: One approval covers the declared contents of a release plan

A plan SHALL declare for every item whether settings must ship with it, and SHALL list companion pull requests, operator steps, host settings and soak length. An undeclared item SHALL block approval. The approval SHALL be bound to a digest of these contents and SHALL authorize only them. A change to the contents, a new migration or a higher risk class SHALL require a new approval.

#### Scenario: An undeclared coupling blocks approval

- **WHEN** a plan item does not say whether settings must ship with it
- **THEN** approving the plan is refused with `409` naming the item

#### Scenario: A new migration voids the approval

- **WHEN** a planned pull request gains a database migration after approval
- **THEN** the hub does not merge it and opens a new approval card showing the change

#### Scenario: Single-gate plan approval authorizes a controlled run end to end

- **WHEN** `[repos."<id>".release_control]` sets `approval_mode = "single_gate"` and a person approves the release plan card (`relplan-*`) for a non-major release on the plan's first controlled run
- **THEN** the hub persists an attempt-1 `approval_grant` bound to the control digest and the planned-PR and main head SHAs pinned when the grant binds (when the run attaches after plan approval, not at card-click time; if the default-branch tip cannot be read at bind, no grant is created and the run falls back to `per_step`), advances the expected main SHA only to each of the run's own merge results, and automatically authorizes `relctl-*`, `relprom-*`, and non-major `release-pr-merge` without opening extra approval cards, recording grant provenance in `hub_action_audit` (an unpinned `relplan-*` approval auto-binds only contents limited to the plan's listed items with no companions, operator steps, host settings, early host group, or `needs-human` / `claim-replication-halted` labels, falling back to `per_step` binding — eligible patch-plan binding without a grant, or an explicit `relctl-*` card — otherwise; any second or later controlled run of the same plan takes `per_step` with no grant)

#### Scenario: Single-gate mode still gates major Release Please pull requests on a person

- **WHEN** a controlled run holds an intact `single_gate` grant and the Release Please pull request is classified as a major release
- **THEN** the hub does not auto-merge it and opens an explicit human `release-pr-merge` card

#### Scenario: Single-gate grant fails closed on SHA drift, RC failure, soak breach, or digest mutation

- **WHEN** a controlled run with `approval_mode = "single_gate"` encounters an RC qualification failure, a soak breach, any new commit on a planned PR after the grant binds (including run-made fix commits) or on the default branch invalidating the pinned bind tip or the run's own merge result (checked before each of the run's own merges, during main CI, and before promotion or release-PR merge), a planned PR gaining a guarded label (`needs-human` or `claim-replication-halted`) after bind before merging, a control digest mutation, or a rejected approval card (`relctl-*`, `relprom-*`, or `release-pr-merge`)
- **THEN** the hub atomically revokes the grant (`succeeded -> cancelled`), audits `release_run.grant_revoked`, requires explicit human approval cards for all subsequent gates including every Release Please pull request for the plan (even when `release_pr_merge = "auto"`), and never binds via `single_gate` on any later run of that plan (whether an earlier run was cancelled, failed, or completed, with or without a grant)

### Requirement: The release control document is attached to a plan through the hub

`lotan-server` SHALL accept a release plan's `lotan.release.control/v1` document at `POST /api/v1/repos/{repoId}/release-plans/{planId}/control` from the supervisor or a person, within the token's repositories and obeying the release owner. It SHALL decode strictly, validate against the trusted configuration, audit every outcome as `release_run.attach` and never answer with database error text. A plan SHALL have at most one live run, which its first document creates in `preparing`.

#### Scenario: The supervisor attaches the contents of an approved plan

- **WHEN** the supervisor posts the control document of an approved plan that has no release run
- **THEN** the hub creates the plan's run in `preparing`, audits the attach and opens a `release-control-approve` card for the contents (a patch plan that names nothing outside its repository is bound without one only when every item is a pull request the plan lists, scores patch with no migration and carries no `needs-human` label, and no person rejected a contents card of the run)

#### Scenario: The document changes while its card is pending

- **WHEN** the supervisor posts a changed document before a person approved the first one
- **THEN** the hub replaces the run's contents, withdraws the card for the old contents and opens a card for the new ones, and an approval of the old contents binds nothing

#### Scenario: A plan card binds only the contents it showed

- **WHEN** the plan approval card was opened with the attached contents, the document is replaced, and a person then approves the plan card
- **THEN** the plan is approved, the new contents are not bound, and a `release-control-approve` card for the new contents opens

#### Scenario: Approved contents are not replaced

- **WHEN** a document is posted for a run whose contents a person approved
- **THEN** the hub answers `409 release-contents-approved`, audits the refusal and leaves the run unchanged; changing approved contents takes an admin cancel and a new attach

#### Scenario: A repeat or a race creates one run

- **WHEN** the same document is posted again, or two documents for one plan arrive at once
- **THEN** the plan has one live run, and the repeat changes nothing

#### Scenario: Closed and foreign plans are refused

- **WHEN** a document is posted for a released, cancelled or frozen plan, for an unknown plan, or for another repository's plan
- **THEN** the hub answers `409 release-plan-state` for the first three and the same `404` for the other two

### Requirement: Planned pull requests get conflicts resolved and combined changes reviewed

After approval, the hub SHALL file one drained fix bead for a planned pull request that conflicts with its base, and SHALL escalate after 2 failed tries. When a sync had conflicts, or both sides changed the same package, or one side changed a risk path, the merge SHALL also require a passing combined-change review at the exact head.

#### Scenario: Two safe branches combine into an unsafe one

- **WHEN** one side adds a gate that reads bead metadata, the other lets supervisor tokens edit that metadata, and the review reports it
- **THEN** the pull request is not merged and a fix bead is filed with the finding

#### Scenario: A new head needs a new review

- **WHEN** the head moves after a passing review
- **THEN** the merge waits for a review of the new head

### Requirement: Rollout and rollback move a version and its settings together

The hub SHALL roll out through one pull request in the configured GitOps repository that holds the version and every declared setting. It SHALL close a version-only pull request when settings are declared. It SHALL verify the running version before the soak starts. A rollback SHALL revert that pull request as a whole, and SHALL NOT run automatically when the database rollback is unproven or an operator step has already run.

#### Scenario: A version-only pull request is not used

- **WHEN** Flux opens a pull request with only the new image tag and the plan declares a companion with settings
- **THEN** the hub closes it with a comment and adds the tag to the companion pull request

#### Scenario: An unproven database rollback asks first

- **WHEN** a soak fails for a release whose database rollback is unproven
- **THEN** the hub does not roll back, freezes the other plans and escalates with the current state

#### Scenario: A deploy hold stops the rollout

- **WHEN** a person sets `deploy_hold` on the released repository or its rollout repository before the rollout merges, or before an operator step is dispatched
- **THEN** the hub merges no rollout and dispatches no operator job, records that the step waits on the hold, and continues once the hold is lifted

### Requirement: Operator steps run only in authorized CI jobs

The hub SHALL run operator steps only as configured GitHub workflows on the default branch, never holding their credentials. A job SHALL claim its step with a valid GitHub OIDC token for the hub and the step's one-time nonce. The hub SHALL release the target once, only when repository, workflow, ref and event match, the approved digest has the target and the run is at that step. Without a configured workflow the run SHALL pause for a person's confirmation. A failed one SHALL NOT be retried.

#### Scenario: A job outside the plan is refused

- **WHEN** a workflow on `main` claims a step whose target is not in the approved plan, or claims a step twice
- **THEN** the hub refuses the claim, audits it as `denied` and releases no target

#### Scenario: Another run of the same workflow cannot claim the step

- **WHEN** someone starts the same workflow by hand on `main` and it claims a waiting step without the step's nonce
- **THEN** the hub refuses the claim, and only the run that claimed a step can report its result

#### Scenario: An approved Terraform root applies its whole plan

- **WHEN** an approved plan names a Terraform root and the job's Terraform plan deletes a resource
- **THEN** the job reports the address to the hub and applies the plan without a further approval

### Requirement: The hub measures the soak and the supervisor can only be stricter

The hub SHALL compare fixed signals with a baseline taken before the rollout, for 60 minutes by default and 120 for high-risk releases. Missing data SHALL extend the soak and SHALL never pass it. A supervisor SHALL be able to extend a soak, up to twice its planned length in total, or fail it, with a reason, and SHALL NOT be able to shorten or pass it.

#### Scenario: Runs that never finish fail the soak

- **WHEN** acceptance runs pass their time limit during a soak and none did in the baseline
- **THEN** the soak fails even though the server is healthy and logs no errors

#### Scenario: Missing data extends the soak

- **WHEN** a signal cannot be read for 10 minutes
- **THEN** the soak end moves and the run does not become `healthy`

### Requirement: A failed release retries at most twice before a human decides

A release SHALL have at most 3 attempts including the first. A retry SHALL proceed without a new approval only when it adds nothing but the run's fix pull requests, and SHALL pass every gate again. Only those fixes and the run's release pull request SHALL pass the hold set by its own failed soak; other plans SHALL stay frozen. The hub SHALL stop for a human after the last attempt, and for any gate or limit change, waiver, unplanned content, failed operator step or failed rollback.

#### Scenario: A fix-only retry succeeds

- **WHEN** a soak fails, the rollback is verified, one fix merges and every gate passes again
- **THEN** the second attempt releases without a new approval, and the frozen plans return to their earlier states

#### Scenario: Raising a test limit asks

- **WHEN** the proposed fix for a failed attempt changes a CI timeout
- **THEN** the hub does not merge it for the retry and escalates to the operator

#### Scenario: A hold set by a person has no exception

- **WHEN** an admin sets `release_hold` during a retry
- **THEN** the run's fix pull requests are refused like all others

#### Scenario: A blanket deploy grant does not deploy around the freeze

- **WHEN** a failed soak froze the train with `release_hold` and the repository has an active blanket deploy grant
- **THEN** no deploy runs under the grant until the hold is lifted, the grant reads `effective: false`, and a deploy a person approved still runs

### Requirement: A release run never takes over a person's hold or leaves a freeze behind

A run SHALL NOT take over or lift a `release_hold` a person set, and SHALL write the release train only under the hub's release-state lock. It SHALL record the plans it freezes before freezing them, and SHALL lift its own hold and return those plans before it records the run `released`. An admin SHALL be able to undo the freeze of a cancelled or released run. Deciding a run's contents card SHALL NOT close its needs-human or freeze escalation.

#### Scenario: A person's hold stays the person's

- **WHEN** an admin sets `release_hold` during the soak and the soak then fails
- **THEN** the hold keeps the admin's name and reason with no `hold_run_id`, the run goes to `needs_human`, and no retry of the run takes the hold over or lifts it

#### Scenario: A cancelled run's freeze is undone by a person

- **WHEN** an admin cancels a run whose failed soak froze another plan, then posts `unfreeze` for it
- **THEN** the plan returns to its earlier state and the run's own hold is lifted; a supervisor token, or a run still in progress, is refused

### Requirement: A stopped release run always has a card

A run SHALL store the escalations it raises, and after a restart SHALL raise again, once, those of a run that is stopped, rolling back, retrying or waiting on a step that the run still stands behind. A rollout or rollback pull request with failed checks, or one not merged an hour after the hub first waited on its head, SHALL stop the run for a person. The hub SHALL write a run only while its state and `updated_at` are the ones it read.

#### Scenario: A card survives a restart

- **WHEN** a run stops for a person while no supervisor is connected, and the hub restarts before one connects
- **THEN** the restarted hub raises the run's escalation again on its first pass, once

#### Scenario: Red checks on a rollback ask a person

- **WHEN** the checks of the rollback pull request fail
- **THEN** the hub does not merge it, and the run goes to `needs_human` with an escalation

### Requirement: A release run's escalations close once the run moves on

A release run's escalations SHALL close as cause_gone, before the pass's wakes go out, once the run no longer stands behind them. A run SHALL stand behind its needs-human escalations while it needs a human, its train freeze while it retries or rolls back, and a missing diagnosis, combined-change review or operator confirmation while that persists. A missing diagnosis SHALL escalate again once its last fix pull request closes unmerged.

#### Scenario: A resumed run's sev1 closes when it releases

- **WHEN** a run that needs a human raised its sev1, a person answered it, and later resumes the run, which then releases
- **THEN** the escalation stays open while the run needs the human, and closes as cause_gone, forgetting the answer, on the pass that sees the run move on

#### Scenario: A missing diagnosis escalates again when its fix closes unmerged

- **WHEN** a retrying run escalated its missing diagnosis, a fix pull request labelled for the run then opened, and that pull request later closed without merging
- **THEN** the escalation closes as cause_gone while the fix is open, and is open again on the pass that sees the run left without a fix

### Requirement: A release run stops at once when a person cancels or resumes it

Directly before each merge, revert, operator dispatch and fleet target, a release run SHALL read itself again. When a person cancelled or resumed it, or it moved to another attempt, since the pass read it, the pass SHALL act on nothing more and SHALL write nothing to the run.

#### Scenario: Cancelling stops the pass at once

- **WHEN** an admin cancels the run after the first of its five planned pull requests merged in the same pass
- **THEN** the hub merges none of the others, dispatches nothing and writes nothing more to the run

### Requirement: A rollback never waits on a migration collision

A release run's rollback SHALL NOT wait on a migration collision. A frozen plan SHALL NOT stop any action of another plan's run. An open plan that is not frozen and has an unresolved migration collision SHALL still stop every forward action of the run.

#### Scenario: A plan the failed soak froze does not hold the rollback

- **WHEN** a plan with the same migration version is created during the soak, the soak fails and the run freezes that plan
- **THEN** the rollback opens and merges its revert

#### Scenario: An open colliding plan still stops a forward merge

- **WHEN** another plan that is open and not frozen has a migration collision while the run merges its planned pull requests
- **THEN** the run merges none of them and waits

### Requirement: Operator claims and release pull request merges read the holds at that moment

The claim of an operator step SHALL be refused with `409`, audited as `denied`, under a `deploy_hold`, a `release_hold` other than the one the run's own failed soak set, the run's plan frozen or cancelled, or an open colliding plan that is not frozen, on the run's or the workflow's repository, and with `503` when any of them cannot be read. The release pull request manager SHALL read the holds, the plan and the owner again directly before it merges under a release plan.

#### Scenario: A hold set after the dispatch refuses the claim

- **WHEN** a person sets `release_hold` or `deploy_hold` or freezes the plan, or a colliding plan appears, after an operator step was dispatched and before its job claims it
- **THEN** the hub refuses the claim with `409`, audits it as `denied` and the step stays dispatched, while a retry's claim under the run's own hold is accepted

#### Scenario: A release pull request merge reads the hold again

- **WHEN** a person sets `release_hold` or takes over the release after the hub read the release pull request's checks under a release plan
- **THEN** the hub does not merge it and records it as held

### Requirement: The hub stores a run's hold in one write and keeps a person's hold theirs

A run SHALL write its `release_hold` and its `hold_run_id` in one statement. The release train watcher SHALL write the train only under the release-state lock and SHALL keep its `updated_by` while a hold is set. A person's holds call that sets only `deploy_hold` while a run holds the train SHALL keep the run's `release_hold`, `hold_run_id` and hold reason, and SHALL audit the person.

#### Scenario: A failed write never makes the run's hold a person's

- **WHEN** the store fails while the run writes its hold
- **THEN** either the hold and its `hold_run_id` are both stored or neither is

#### Scenario: The release train watcher keeps a person's hold theirs

- **WHEN** a person holds the release during the soak and the watcher then records a new `.0` release
- **THEN** the hold still names the person, and the run does not take it over when its soak fails

#### Scenario: Setting only deploy_hold keeps the run's hold

- **WHEN** a person sets only `deploy_hold` during the run's rollback and later lifts it
- **THEN** the run's `release_hold`, `hold_run_id` and reason stay the run's, and the rollback merges once `deploy_hold` is lifted

### Requirement: Held time is not counted and a resume restarts a failed rollback

Time a rollout or rollback waits on a person's hold, a freeze or an admin's ownership SHALL NOT count towards its merge wait. A person's resume of a run whose rollback failed SHALL start that rollback again with the same revert pull request, never the forward step that failed before it.

#### Scenario: Held time is not counted

- **WHEN** a person holds the rollback for more than an hour, lifts the hold, and the next merge gets a passing GitHub error
- **THEN** the rollback waits and merges on a later pass instead of failing

#### Scenario: A resume restarts a failed rollback

- **WHEN** a red check failed the rollback and an admin resumes the run without a retry once the check passes
- **THEN** the run goes back to `rolling_back`, the same revert pull request merges and is verified, and the failed soak does not run again

### Requirement: A lost card is rebuilt and the wait for Flux is bounded

A run that needs a human with no stored escalation for its last failure SHALL get one built from its stored state, once. The hub SHALL wait at most an hour for Flux's pull request of the new version, not counting held time, and SHALL then stop the run for a person.

#### Scenario: A lost card is built from the run's state

- **WHEN** the hub stopped after it recorded the run as `needs_human` and before it raised the escalation
- **THEN** the next pass raises the escalation from the stored failure and stores it, and later passes raise no duplicate

#### Scenario: No Flux pull request stops the run

- **WHEN** Flux opens no pull request for the new version within an hour
- **THEN** the run goes to `needs_human` with an escalation

### Requirement: Only a checked fix pull request passes the run's hold

A pull request SHALL count as one of the run's fixes, and pass the hold its failed soak set, only after its files were read and passed the change checks. A refused one SHALL be recorded as refused only.

#### Scenario: An unchecked fix does not pass the hold

- **WHEN** the hub cannot read the files of a pull request labelled as the run's fix
- **THEN** it is not stored with the run's fixes, the run's merge authorization leaves it out, and the run waits

### Requirement: An admin can always leave a release run, plan or freeze

A person's no SHALL always win and an admin SHALL always have a way out: no state of a release run, plan, hold or freeze SHALL be one an admin cannot leave through the hub's routes. An admin SHALL be able to cancel a run in every state that has not ended, `fixing` included. The hub SHALL NOT drive a run in `fixing` and SHALL NOT attach a second run to its plan.

#### Scenario: Every state has a way out

- **WHEN** a run is in any stored state, with no hold, a person's `release_hold` or `deploy_hold`, or its own hold, with its own or another plan frozen or not, with an open, a frozen or no colliding plan, and with or without another admin owning the release
- **THEN** the admin lifts the person's hold, cancels the run, undoes its freeze, unfreezes and rejects the remaining plans and returns the release without any call refused, and the run ends cancelled or released with no plan frozen and no hold left

#### Scenario: A run found in fixing is cancelled

- **WHEN** a run is stored in `fixing`
- **THEN** the hub does not drive it and attaches no second run to its plan, and an admin's cancel ends it

### Requirement: An admin unfreezes any frozen release plan

An admin SHALL be able to move a frozen plan out of its freeze with `POST /api/v1/repos/{repoId}/release-plans/{planId}/unfreeze`: human admins only, with step-up, `409 release-control-disabled` without release control, `409` for a plan that is not frozen, audited as `release_plan.unfreeze` with actor and reason. Every freeze (whoever froze the plan, without overwriting the earlier state on a repeat freeze) SHALL record the plan's pre-freeze state, and an admin unfreeze SHALL restore that recorded state (falling back to the state a freezing release run recorded for pre-existing frozen plans), else `awaiting_plan_approval` when the plan has a migration collision or was never approved, else `needs_human`.

#### Scenario: An admin unfreezes the run's own plan

- **WHEN** a supervisor froze the run's own plan and the soak then failed, so the rollback waits on the freeze
- **THEN** an admin's plan unfreeze restores the state recorded before the freeze and the rollback proceeds, while a supervisor or operator token is refused with `403` and an OIDC admin past the reauthentication window with `403 step-up-required`

#### Scenario: A frozen colliding plan can be rejected

- **WHEN** an admin unfreezes a frozen plan with a migration collision and no recorded pre-freeze state
- **THEN** the plan goes to `awaiting_plan_approval`, where rejecting its card cancels it

#### Scenario: An unapproved plan frozen and rejected returns to plan approval and cancels

- **WHEN** a supervisor freezes a plan in `awaiting_plan_approval` (including a repeat freeze) and an admin rejects its approval card while frozen, or after unfreezing it
- **THEN** an admin's unfreeze restores `awaiting_plan_approval` (never `needs_human`) and the rejection cancels the plan

#### Scenario: Unfreezing a run's own plan during qualifying or soaking resumes without stalling

- **WHEN** a supervisor freezes a run's own plan while it is `qualifying` or `soaking` and an admin unfreezes it
- **THEN** the plan returns to `qualifying` or `soaking` so passed qualification auto-promotes and a healthy soak releases the plan
