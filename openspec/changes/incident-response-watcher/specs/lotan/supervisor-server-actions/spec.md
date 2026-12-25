## ADDED Requirements

### Requirement: Durable incident ledger (migration v15) and subscriber-based DefectsFlow integration

`lotan-server` SHALL persist proactive patrol checks, reactive webhook/poll incidents, incident timelines, remediation action attempts, and outbound notification records in dialect-neutral SQLite and Postgres tables (`hub_incidents`, `hub_incident_events`, `hub_incident_checks`, `hub_incident_actions`, `hub_notification_log`) keyed by `UNIQUE (hub_repo_id, fingerprint)`. `AlertsFlow` SHALL remain the canonical owner of `IngestAlertWebhook` and patrol check results even when `flows.defects` is enabled; `DefectsFlow` SHALL receive normalized alert and incident updates through an `IncidentSubscriber` hook rather than bypassing `AlertsFlow`. Incident state, pending approval cards, and held quiet-hours notifications SHALL survive `lotan-server` restarts without creating duplicate incidents, duplicate approval cards, or blind re-execution of expired in-flight actions.

#### Scenario: Migration v15 persists incidents, events, checks, actions, and notifications on SQLite and Postgres

- **WHEN** `lotan-server` runs migration `v15` against SQLite or Postgres and processes a failing check followed by recovery and repository deletion
- **THEN** `hub_incidents`, `hub_incident_events`, `hub_incident_checks`, `hub_incident_actions`, and `hub_notification_log` record the full lifecycle, enforce `UNIQUE (hub_repo_id, fingerprint)`, prune expired rows via `PruneIncidents` while retaining latest check streaks, and delete cleanly on `DeleteRepo`

#### Scenario: Webhook alerts flow through AlertsFlow incident ledger and notify DefectsFlow without hijacking

- **WHEN** both `flows.alerts` and `flows.defects` are enabled for a repository and a firing alert arrives at `POST /api/v1/alerts/webhook/{source}`
- **THEN** `AlertsFlow` records the canonical `hub_incidents` row and notifies `DefectsFlow` via `IncidentSubscriber` for regression correlation without bypassing `AlertsFlow` or filing duplicate beads

#### Scenario: Incident state, pending approvals, and held notifications survive server restart idempotently

- **WHEN** `lotan-server` restarts while an incident is `awaiting_approval`, a `hub_incident_actions` row is past its deadline, and a notification is `held_quiet`
- **THEN** the reopened server preserves the single incident and pending approval card without duplication, reconciles the expired action to `aborted` without blind retry, and flushes the held notification once `hold_until` passes

### Requirement: Push-based beadless WatchJob dispatch over HubService.Connect

`HubService.Register` and `HubService.Connect` SHALL accept additive `WatchRunnerCapabilities`, `WatchRunnerCapacity`, `WatchJob`, `WatchJobAck`, `WatchJobResult`, and `AbortWatchJob` messages so `lotan-server` dispatches beadless probe, log-query, metric-query, silence-check, and Tier 1 remediation jobs to connected runners without opening new internal network egress or Kubernetes RBAC on `lotan-server`. A client registering with `mode = "watcher-runner"` SHALL authenticate with a `RoleWorker` token, SHALL be repo-scoped fail-closed, SHALL never be enrolled in `hubdispatch.Dispatcher` for bead leases, and SHALL execute tag- and plugin-matched `WatchJob`s. A `mode = "worker"` client advertising `watch_capabilities` SHALL handle both bead leases and `WatchJob`s concurrently.

#### Scenario: Dedicated watcher-runner registers with RoleWorker token and executes WatchJobs without receiving bead leases

- **WHEN** a `lotan watcher runner` client authenticates with a repo-scoped `RoleWorker` token, registers `mode = "watcher-runner"` with plugins and tags, and a drained bead exists in the same repository
- **THEN** `lotan-server` dispatches matching `WatchJob` frames over `HubService.Connect`, records scrubbed `WatchJobResult` outcomes, and never dispatches a `DispatchLease` bead to that runner

#### Scenario: Repo-scoped watcher-runner token is refused for foreign repositories and denied Hub HTTP admin APIs

- **WHEN** a `watcher-runner` holding a token scoped to repository A attempts to register for repository B or invoke `POST /api/v1/approvals/{approvalId}/decide`
- **THEN** `lotan-server` rejects the registration and returns HTTP `403` on the approval route with a `denied` audit entry

#### Scenario: Watch-capable LAN worker runs both bead leases and tag-matched WatchJobs concurrently

- **WHEN** a `mode = "worker"` client advertises both build capabilities and `watch_capabilities`
- **THEN** `lotan-server` routes build bead leases through `hubdispatch.Dispatcher` and tag-matched `WatchJob`s through `WatchDispatcher` over the same authenticated `Connect` stream without blocking heartbeats

### Requirement: Three-tier incident autonomy with approval-gated Tier 1 remediation by default

`flows.alerts` SHALL enforce a three-tier autonomy ladder: Tier 0 (observe and diagnose via pluggable probe, log-query, and metric-query providers), Tier 1 (bounded idempotent runtime remediations declared strictly in trusted operator config with `PreCheck`, `Execute`, `PostVerify`, exponential backoff cooldown, rolling attempt-window cap, and circuit breaker), and Tier 2 (deduplicated bead filing and operator escalation). Tier 1 playbooks SHALL default to `require_approval = true`, creating a `hub_approvals` decision card (`kind = "incident-remediate"`) and pushing an `approval_pending` notification rather than executing immediately; `RoleAdmin` approval (with OIDC step-up when browser-authenticated) SHALL dispatch the Tier 1 `WatchJob`, while `RoleSupervisor` and `RoleWorker` SHALL be refused HTTP `403`. Only an explicit `require_approval = false` in trusted server config SHALL permit unattended Tier 1 execution. Rejected approvals, failed `PreCheck`/`PostVerify`, or open circuit breakers SHALL escalate to Tier 2. Every Tier 1 parameter SHALL be validated against a typed `ParamSchema` allowlist rejecting shell metacharacters on both hub and runner.

#### Scenario: Eligible Tier 1 playbook opens an incident-remediate approval card by default and dispatches only after RoleAdmin approval

- **WHEN** a failing check linked to a Tier 1 playbook (with default `require_approval = true`) opens an incident
- **THEN** `lotan-server` sets the incident to `awaiting_approval`, creates one `hub_approvals` card with `kind = "incident-remediate"`, sends an `approval_pending` notification, refuses `RoleSupervisor` and `RoleWorker` approval attempts with HTTP `403`, and dispatches `WatchJob(kind="remediate")` only after `RoleAdmin` approves
- **AND** when `PreCheck`, `Execute`, and `PostVerify` succeed on the runner, `lotan-server` marks the incident `resolved` and records `hub_incident_actions` and `hub_action_audit` rows

#### Scenario: Explicitly opted-in Tier 1 playbook with require_approval=false executes PreCheck, Execute, and PostVerify unattended

- **WHEN** a Tier 1 playbook explicitly sets `require_approval = false` in trusted `--supervisor-config` and is neither silenced, in cooldown, nor circuit-open
- **THEN** `lotan-server` dispatches `WatchJob(kind="remediate")` directly, runs `PreCheck`, `Execute`, and `PostVerify`, and resolves the incident on success

#### Scenario: Failed Tier 1 remediation or tripped circuit breaker escalates to a deduplicated Tier 2 bead and operator notification

- **WHEN** a Tier 1 remediation fails `PostVerify` or exceeds `max_attempts_per_window`
- **THEN** `lotan-server` opens the circuit breaker for `circuit_breaker_duration`, blocks further Tier 1 dispatches, escalates to Tier 2 by filing or updating a single deduplicated bead with forensic evidence, and sends an `incident_escalated` notification

#### Scenario: Rejected Tier 1 approval card escalates to Tier 2 without executing the playbook

- **WHEN** an operator or admin rejects a pending `incident-remediate` approval card
- **THEN** `lotan-server` dispatches zero remediation `WatchJob`s, records `status = "rejected"` in `hub_incident_actions`, and escalates the incident to Tier 2

#### Scenario: Unlisted or malformed Tier 1 parameters are rejected fail-closed on both hub and runner

- **WHEN** a remediation request contains an unlisted parameter key, regex mismatch, or shell metacharacter
- **THEN** validation fails closed before approval card creation on the hub and before plugin execution on the runner, recording a failed/denied audit event

### Requirement: Pluggable maintenance silence suppression and quiet-hours notification holding

Before opening patrol incidents, dispatching Tier 1 remediations, or sending alerts, `flows.alerts` SHALL consult the configured `SilencePlugin` (such as an Alertmanager silences provider matching operator maintenance tags). Active maintenance silences SHALL record checks as `suppressed` and emit zero remediations or alerts. During configured quiet hours, `flows.alerts` SHALL continue Tier 0 observation/diagnosis and Tier 1 evaluation while holding non-`sev1` outbound notifications in `hub_notification_log` with `status = "held_quiet"` until the quiet window ends; `sev1` notifications SHALL bypass quiet hours and page immediately.

#### Scenario: Active maintenance silence suppresses patrol incidents, Tier 1 remediations, and outbound alerts

- **WHEN** a configured `SilencePlugin` reports an active maintenance silence matching a failing check's labels or tag prefix
- **THEN** `lotan-server` records `hub_incident_checks.status = "suppressed"` with `suppressed_by`, opens no new incident or approval card, dispatches no remediation, and sends no outbound notification

#### Scenario: Quiet hours run Tier 0 and Tier 1 evaluation while holding non-sev1 notifications until morning and paging sev1 immediately

- **WHEN** a `sev3` incident and a `sev1` incident occur during configured quiet hours
- **THEN** Tier 0 checks and Tier 1 evaluation execute for both, the `sev1` notification is delivered immediately, the `sev3` notification is stored with `status = "held_quiet"` and `hold_until` equal to quiet-window end, and the held notification flushes once quiet hours conclude

### Requirement: Reusable server-side NotifierPlugin plane with SSRF protection

`lotan-server` SHALL provide a pluggable outbound `NotifierPlugin` plane (compiled-in `discord`, `slack`, `webhook`, plus generic `external-http`) backed by `hub_notification_log` for deduplication, retry tracking, and quiet-hours holding. `NotifierHub` SHALL deliver incident lifecycle notifications (`incident_opened`, `incident_escalated`, `incident_resolved`), pending approval notifications (`approval_pending`), and thin-supervisor `needs_decision` escalations (`escalation_needs_decision`, deduplicated per `dedup_key` and priority-ordered). Server-side notifier HTTP clients SHALL enforce a dial-time SSRF guard refusing private RFC1918, loopback, link-local, CGNAT, and multicast addresses fail-closed.

#### Scenario: Outbound notifiers deliver incident escalations, needs-decision escalations, and pending approval cards over public HTTPS

- **WHEN** an incident escalates, a `hub_approvals` card is created, or a new `needs_decision` escalation is recorded
- **THEN** `NotifierHub` delivers exactly one deduplicated notification per configured matching notifier within `repeat_interval` and records `status = "sent"` in `hub_notification_log`

#### Scenario: Server-side notifier refuses private, loopback, and link-local destinations fail-closed

- **WHEN** a server-side `NotifierPlugin` targets an endpoint resolving to loopback, RFC1918, link-local, or CGNAT address space
- **THEN** the dial guard refuses the connection fail-closed, records `status = "failed"` in `hub_notification_log`, and performs zero network I/O to the private host

### Requirement: Blast-radius correlation, automatic recent-change correlation, postmortem toil loop, and watcher self-monitoring

`flows.alerts` SHALL support four SRE intelligence controls: (1) declarative `[watcher.topology]` service dependency correlation linking downstream child incidents to an active root incident via `parent_incident_id` (including retroactive adoption within `storm_window`) and suppressing duplicate child approval cards, beads, and outbound alerts while the root remains open; (2) automatic Tier 0 recent-change correlation combining hub-native deploy/PR history and pluggable `ChangeProvider` `WatchJob`s (`change_query`) over `change_lookback` into `evidence_json.recent_changes`; (3) `[watcher.postmortem]` learning triggers that file or update one deduplicated preventative engineering bead (`postmortem_bead_id`) and emit `postmortem_due` when a root incident resolves with severity in `on_severities` or reaches `recurrence_threshold` within `recurrence_window`; and (4) `[watcher.self_monitor]` hub-side meta-monitoring opening a `source_kind = "self"` `sev1` incident when required watcher runners are offline past `runner_offline_after` (or `sev2` when an enabled check is stale past `check_stale_multiplier * interval`) and auto-resolving on recovery.

#### Scenario: Root service outage suppresses downstream child storm under parent_incident_id

- **WHEN** a root service configured in `[watcher.topology]` opens an incident and two dependent child services fail within `storm_window`
- **THEN** the child incidents record `parent_incident_id` pointing to the root incident and emit zero duplicate approval cards, Tier 2 beads, or outbound notifications while the root remains open

#### Scenario: New root incident automatically attaches correlated recent changes from hub and ChangeProvider

- **WHEN** a new root incident opens and a recent deploy, merged PR, or `ChangeProvider` rotation/reconcile occurred within `change_lookback`
- **THEN** `lotan-server` persists those scrubbed change entries in `evidence_json.recent_changes`, logs a `change_correlated` event, and includes them in notifications and approval cards

#### Scenario: Resolved sev1 or recurring incident triggers one deduplicated postmortem toil-reduction bead

- **WHEN** a root `sev1` incident resolves (or a recurring incident hits `recurrence_threshold` within `recurrence_window`)
- **THEN** `lotan-server` records `postmortem_requested`, files or updates a single deduplicated preventative engineering bead in `postmortem_bead_id`, and emits a `postmortem_due` notification

#### Scenario: Offline watcher runners open a hub-side sev1 self-incident and auto-resolve on reconnect

- **WHEN** all runners matching an enabled check's `runner_tags` remain disconnected beyond `runner_offline_after`
- **THEN** `lotan-server` opens a `source_kind = "self"` `sev1` incident that bypasses quiet hours to page via `NotifierHub`, and automatically resolves it once a matching runner reconnects

### Requirement: Authenticated incident, check, and watcher-runner HTTP/SSE APIs

`lotan-server` SHALL expose repo-scoped HTTP APIs and SSE `ChangeIncidents` updates for inspecting and managing incidents, patrol checks, and connected watcher runners: `GET /api/v1/repos/{repoId}/incidents`, `GET /api/v1/repos/{repoId}/incidents/{incidentId}`, `GET /api/v1/repos/{repoId}/watcher/checks`, `GET /api/v1/watcher/runners`, `POST /api/v1/repos/{repoId}/incidents/{incidentId}/resolve`, `POST /api/v1/repos/{repoId}/incidents/{incidentId}/suppress`, `POST /api/v1/repos/{repoId}/watcher/run-check`, and `POST /api/v1/repos/{repoId}/incidents/{incidentId}/remediate`. Read routes SHALL admit `viewer`, `operator`, `admin`, and repo-scoped `RoleSupervisor`; resolve, suppress, and on-demand check triggers SHALL admit `operator`, `admin`, and repo-scoped `RoleSupervisor` with audit rows; manual remediation triggers SHALL be strictly `RoleAdmin`-only (with OIDC step-up) and audited.

#### Scenario: Viewers and repo-scoped supervisors read incidents, checks, and runners while operators resolve/suppress/trigger and only admins invoke manual remediation

- **WHEN** requests hit the incident and watcher routes across `viewer`, `operator`, `admin`, `RoleSupervisor`, and `RoleWorker` credentials
- **THEN** `RoleWorker` is refused HTTP `403` on all routes, `viewer` reads only and receives HTTP `403` on mutations, `operator` and scoped `RoleSupervisor` may resolve/suppress/trigger checks and receive HTTP `403` on manual `remediate`, and `RoleAdmin` succeeds across all routes with `hub_action_audit` entries written
