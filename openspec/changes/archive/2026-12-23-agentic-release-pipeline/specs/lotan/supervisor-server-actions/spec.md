## ADDED Requirements

### Requirement: Deterministic release-plan risk scoring and migration collision gate

`lotan-server` SHALL compute a deterministic risk profile for candidate pull requests and epics, classifying each release plan as `patch`, `batchable`, or `solo` in `hub_release_plans` (migration v9). It SHALL parse `internal/hubstore/migrations.go` via Go AST to detect duplicate or non-contiguous migration versions and SHALL refuse colliding or incompatible capability merges with HTTP `409` while a `solo` plan or active RC is in flight, honoring `RoleAdmin` overrides.

#### Scenario: Migration version collision and solo train block incompatible capability merges

- **WHEN** a candidate capability PR adds a `hubstore` migration version that duplicates another open PR or while an active `solo` release plan is in flight
- **THEN** `POST /api/v1/repos/{repoId}/release-plans` classifies the migration PR as `solo` and records `migration-version-collision`
- **AND** `POST /api/v1/repos/{repoId}/prs/{number}/merge` refuses an incompatible capability PR with HTTP `409` (`release-plan-blocked` or `migration-version-collision`) and audits `AuditDenied`

### Requirement: Pre-release RC qualification gate before stable Release Please merge

When `[release_pipeline]` is enabled, `lotan-server` SHALL block `#519` `ReleasePRManager` and server PR merges from merging a stable Release Please PR unless `hub_release_qualifications` holds a `passed` or `RoleAdmin`-waived `ReleaseReadiness` attestation pinned to the exact `head_sha`. Moving `head_sha` SHALL supersede prior attestations and re-engage the gate. RC runs SHALL enforce `<=20m` Layer 1, `<=15m` Layer 2, and `<=2` fix-retest cycles before escalating `needs_human`.

#### Scenario: Stable Release PR stays held until head_sha attestation passes and re-locks on SHA move

- **WHEN** a repository with `[release_pipeline] enabled = true` has a green Release Please PR at `SHA1` with no `ReleaseReadiness` attestation
- **THEN** `ReleasePRManager` holds the PR without merging and reports `rc-qualification-required`
- **AND** after `POST /api/v1/repos/{repoId}/release-qualifications` records a passing attestation for `SHA1` (or `RoleAdmin` posts `/waive` with a reason), the gate opens for `SHA1`, while a new commit moving the PR to `SHA2` marks `SHA1` `superseded` and blocks merge again

### Requirement: Risk-tiered release approval cards and human-only promotion or waiver

`lotan-server` SHALL auto-admit `patch` plans on RC pass, require `RoleAdmin` approval of `release-plan-approve` for `batchable` minor plans, and require both `release-plan-approve` and `release-promote` for `solo` or major plans. The `/release-plans/{planId}/promote` and `/release-qualifications/{qualId}/waive` routes SHALL be `humanOnlyRoute` endpoints refusing `RoleSupervisor` with HTTP `403` and recording `hub_action_audit` rows.

#### Scenario: Supervisor token is refused on promote and waive while admin approval unblocks solo promotion

- **WHEN** a `RoleSupervisor` token calls `POST /api/v1/repos/{repoId}/release-plans/{planId}/promote` or `POST /api/v1/repos/{repoId}/release-qualifications/{qualId}/waive`
- **THEN** `lotan-server` responds HTTP `403` and records an `AuditDenied` entry in `hub_action_audit`
- **AND** when a `RoleAdmin` approves the `release-promote` card with a passing `head_sha` attestation, the plan transitions to `promoting` and emits a `release-pipeline` SSE event

### Requirement: Ringed post-release promotion and automatic train freeze on soak failure

`lotan-server` SHALL track rollout rings (`ring0_rc`, `ring0_staging`, `ring1_prod_soak`, `ring2_fleet`) in `hub_release_promotions`. When Ring 1 soak reports `failed` via `/release-promotions/{promoId}/soak-result`, `lotan-server` SHALL trigger rollback, engage `release_hold = true` and `mode = "patch-only"`, freeze queued `hub_release_plans`, file and drain a repro-first `bug` bead linked `caused-by` the originating epic, and emit `release-soak-freeze`.

#### Scenario: Ring 1 production soak failure rolls back, freezes trains, and drains a caused-by fix bead

- **WHEN** a released build in `ring1_prod_soak` reports `status = "failed"` while another release plan is queued
- **THEN** `lotan-server` invokes the trusted rollback adapter, engages `release_hold = true` and `mode = "patch-only"`, transitions queued plans to `frozen`, creates a `defect:repro-required` bug bead linked `caused-by` the originating epic, and publishes `release-pipeline` and `release-train` SSE events

## MODIFIED Requirements

### Requirement: Every audited action names its actor

Every `hub_action_audit` row SHALL carry a non-empty `actorName`. Actions made with the admin token file SHALL be recorded as `admin-token-file`, actions made with the dashboard session as `dashboard`, actions on a server without authentication as `insecure-no-auth`, and hub-initiated work under a reserved hub actor name (`lotan-server`, `hubsupervisor`, `hubcloseout`, or `lotan-server:reconcile`) — never empty and never `unauthenticated`; token creation SHALL refuse all reserved names. A valid `X-Lotan-Actor` header SHALL be recorded as `detail.declaredActor` and SHALL NOT affect authorization.

#### Scenario: The supervisor and a person are told apart

- **WHEN** a supervisor with the token `sup-arinn-desktop` creates a bead and a person with the admin token `aaron` merges a pull request
- **THEN** the two audit rows carry those names with roles `supervisor` and `admin`

#### Scenario: A supervisor on the admin token file is still visible

- **WHEN** the supervisor runtime acts with the admin token file
- **THEN** the row has `actorName` `admin-token-file` and `detail.declaredActor` `supervisor/<id>`

#### Scenario: Hub-initiated audit rows use a reserved actor name

- **WHEN** the hub initiates a background action such as a post-deploy rollout hold or appends an audit row with no caller principal
- **THEN** the recorded `hub_action_audit` row carries a reserved hub actor name (such as `lotan-server` with role `system`), never an empty string and never `unauthenticated`, and `POST /api/v1/tokens` refuses those reserved names

### Requirement: Release actions respect the recorded owner

Principle: while an admin owns the release, only the owner moves it forward; stopping it and recording facts stay possible. While an admin owns the release, the hub SHALL refuse a `RoleSupervisor` token's forward-moving release actions with `409 release-owned-by-other`: merge, closeout and update-branch of listed and Release Please pull requests, fix beads for listed epics, deploys and manual rollbacks of that repository, `POST /api/v1/repos/{repoId}/release-plans`, and `POST /api/v1/repos/{repoId}/release-promotions/{promoId}/soak-result` with `result = "healthy"`. Hub flows and `ReleasePipelineManager` SHALL NOT merge those pull requests or execute automatic admit, staging deploy, promote, or Ring 2 fleet promotion steps while owned, and SHALL record the waiting reason (`waitingReason`) in the plan status. Manual freeze (`POST /api/v1/repos/{repoId}/release-plans/{planId}/freeze`), recording qualification evidence (`POST /api/v1/repos/{repoId}/release-qualifications`, with automatic advance suppressed), recording a failed soak result (`result = "failed"`), hub-initiated rollback and auto-freeze after a failed soak, and all read routes SHALL NOT be refused for a supervisor. An admin who is not the owner SHALL be warned in the reply (`warnings: ["release-owned-by:<owner>"]`) and the audit row (`ownerConflict: true`), not refused.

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
- **AND** undoing a freeze moves the release forward and is therefore gated by release ownership (no unfreeze route exists on `release-plans` today)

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
