## ADDED Requirements

### Requirement: Canonical runtime defect ingestion with secret/PII redaction and taint framing

`lotan-server` SHALL expose `POST /api/v1/defects/ingest/{source}` guarded by a route-scoped per-source Bearer token or `RoleAdmin`/`RoleSupervisor` and audited as `defect.ingest`. Mappers for Grafana/Alertmanager (unified with `AlertsFlow`), Sentry/GlitchTip, OTel/Loki/k8s, and inbound `git revert` SHALL emit `lotan.defect.event/v1`, applying secret/PII redaction and `<untrusted-flow-data>` framing before storage or LLM wake.

#### Scenario: Per-source webhook secret ingests redacted defect and is isolated to its route
- **WHEN** a caller posts a Sentry payload containing an email and Bearer token to `POST /api/v1/defects/ingest/sentry-prod` with that source's Bearer token
- **THEN** `lotan-server` scrubs secrets and PII before persisting to `hub_defects` and `hub_defect_events`, audits `defect.ingest` as `ok`, and returns `200`
- **AND** presenting that token to another source or `GET /api/v1/repos` fails with HTTP `401`

#### Scenario: Grafana webhook bridges cleanly with AlertsFlow without duplicate defect beads
- **WHEN** Grafana fires an alert to `POST /api/v1/alerts/webhook/grafana` targeting a repo with `[flows.defects]` enabled
- **THEN** `lotan-server` forwards the normalized defect event into `DefectsFlow` sharing fingerprint deduplication without creating duplicate beads

### Requirement: Post-deploy smoke verification, soak window, and autonomous roll-forward runtime rollback

Trusted `[deploy.adapters.<name>]` entries SHALL support `verify_command`, `rollback_command`, `soak_window`, and `soak_error_threshold`, never loaded from repos. On failed smoke verification or `deploy_sha`-correlated soak breach, `lotan-server` SHALL run `rollback_command` and re-verify, set `deploy_hold` and `release_hold`, and drain a forward-fix defect bead. Lotan SHALL roll forward on `main` and MUST NEVER revert commits on `main`.

#### Scenario: Failed post-deploy smoke or soak triggers runtime rollback, holds, and forward-fix bead
- **WHEN** a server-executed deploy succeeds at `deploy_sha` but `verify_command` fails or soak-correlated defects reach `soak_error_threshold`
- **THEN** `lotan-server` executes `rollback_command` targeting `previous_sha`, re-runs `verify_command`, sets `deploy_hold` and `release_hold`, and drains a forward-fix defect bead
- **AND** no commit on `main` is ever reverted

#### Scenario: Failed rollback trips circuit breaker and escalates to human
- **WHEN** `rollback_command` exits non-zero or post-rollback `verify_command` fails
- **THEN** `lotan-server` marks the soak `rollback_failed`, preserves `deploy_hold` and `release_hold`, emits a `defect-rollback-failed` `WakeEscalate`, and halts autonomous actions for that repo

### Requirement: Four deterministic defect circuit breakers and durable migration v5 store

`hubstore` migration v5 SHALL add dialect-neutral `hub_defects`, `hub_defect_events`, `hub_deploy_soaks`, and `hub_defect_retros` tables (SQLite and Postgres, cleaned in `DeleteRepo`). `DefectsFlow` SHALL enforce four hard breakers: repro-or-stop fail-closed gate (zero speculative patches), per-repo open-defect and daily auto-PR caps, deploy-soak alert collapse plus storm pause, and recurrence/oscillation or failed-rollback `needs-human` halts.

#### Scenario: Outage storm pauses auto-drain until operator clears or cooldown expires
- **WHEN** distinct defect fingerprints for a repository reach `storm_threshold` within `storm_window`
- **THEN** `DefectsFlow` records `storm_paused`, pauses new defect bead drains, and emits one `defect-storm-paused` escalation wake
- **AND** alerts correlated to an active `soaking` deploy collapse onto one deploy-regression defect record

#### Scenario: Recurring defect after fix deployment trips oscillation breaker
- **WHEN** a defect fingerprint recurs after its `fix_deploy_sha` deployed or reaches `max_fix_attempts`
- **THEN** `DefectsFlow` marks the defect `oscillating`, emits `defect-oscillation` (`needs-human`), and refuses further autonomous drains for that fingerprint

### Requirement: Mandatory originating-epic caused-by attribution on Dolt and defect beads

`doltbeads` and `POST/PATCH /api/v1/repos/{repoId}/beads` SHALL support non-blocking `caused-by` dependency edges (never marking issues blocked). Every pre-merge QA or runtime defect bead SHALL link via `caused-by` and `metadata.defect_origin` (`origin_epic`, `origin_bead`, `origin_commit`, `origin_confidence`) to its originating epic, falling back to `origin_commit` plus `legacy-unattributed` only when code predates any epic.

#### Scenario: Defect bead links caused-by to originating epic without blocking work
- **WHEN** a defect bead is created with `causedBy: ["lotan-epic1"]` and `metadata.defect_origin`
- **THEN** Dolt commits the `caused-by` edge atomically and `bd ready` / `BlockingEdges` still treat the bead as unblocked

#### Scenario: Pre-epic code falls back explicitly to legacy-unattributed
- **WHEN** provenance correlation traces a defect to a commit predating any epic
- **THEN** `metadata.defect_origin` records the exact `origin_commit` with `origin_confidence: "legacy-unattributed"` and label `legacy-unattributed`

### Requirement: Caused-by escape retro, sibling-defect sweep, and two-tier guardrail updater

After each confirmed escaped-defect fix deploys, `DefectsFlow` SHALL trigger a bounded read-only retro (`lotan.defect.retro/v1`) over the originating epic's spec, diff, tests, and sibling files, filing deduplicated `caused-by` sibling defect beads within caps. Tier-1 regression tests and static guards SHALL ship in the fix PR; Tier-2 factory guardrails (P0/P1 or >=2 escapes) SHALL open a separate human-gated Draft/Ready PR, never auto-merged.

#### Scenario: Confirmed escape retro files capped sibling beads and human-gated Tier-2 proposal
- **WHEN** a P1 escaped-defect fix finishes soak and its read-only retro identifies a latent sibling defect and a missing factory guard
- **THEN** `lotan-server` persists `lotan.defect.retro/v1`, files one deduplicated sibling defect bead linked `caused-by` to the same `origin_epic` within caps, and opens a Tier-2 guardrail bead labelled `gate:ready-pr` and `guardrail:tier2` that is never auto-merged

### Requirement: Authenticated defect, soak, retro, storm-resume, and runtime rollback HTTP APIs

`lotan-server` SHALL expose read-only `GET /api/v1/repos/{repoId}/defects`, `/defects/{defectId}`, and `/soaks` plus `POST /api/v1/repos/{repoId}/defects/{defectId}/retro` and `/rollback` to `RoleAdmin` and repo-scoped `RoleSupervisor` (refusing `RoleWorker` 403), and `RoleAdmin`-only `POST /api/v1/repos/{repoId}/defects/resume`. Mutations SHALL append `hub_action_audit` rows and publish `ChangeDefects` SSE events.

#### Scenario: Storm resume is human-admin only while supervisor reads defects and triggers trusted rollback
- **WHEN** a repo-scoped `RoleSupervisor` requests `GET /api/v1/repos/{repoId}/defects` and `POST /api/v1/repos/{repoId}/defects/resume`
- **THEN** the `GET` succeeds with `200` and `POST /defects/resume` fails with HTTP `403` and a `denied` audit row
- **AND** a `RoleAdmin` calling `POST /defects/resume` clears `storm_paused`, audits `ok`, and publishes a `defects` SSE event
