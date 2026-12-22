## ADDED Requirements

### Requirement: Deterministic release-plan risk scoring and migration collision gate

`lotan-server` SHALL compute a deterministic risk profile for candidate pull requests and epics, classifying each release plan as `patch`, `batchable`, or `solo` in `hub_release_plans` (migration v7). It SHALL parse `internal/hubstore/migrations.go` via Go AST to detect duplicate or non-contiguous migration versions and SHALL refuse colliding or incompatible capability merges with HTTP `409` while a `solo` plan or active RC is in flight, honoring `RoleAdmin` overrides.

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
