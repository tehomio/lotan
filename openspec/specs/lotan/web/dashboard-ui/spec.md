# lotan/web/dashboard-ui Specification

## Purpose
Console and Hub Web UI views: workspace navigation, drain progress, question/research consoles, Supervisor workstation, Releases, Dependencies, Defects/Soak/Retro, Velocity, Security, blanket deploy authorization UI, and Playwright/WCAG 2.2 AA verification.

## Requirements
### Requirement: Mode and drain progress

The console and Hub dashboard SHALL show the admission mode and each drain entry's progress and active `closeout` status from `drainstatus.Measure`. `lotan.hub.v1.DrainView` SHALL use only 32-bit integers, booleans, and strings, adding `post_merge = 21`, `wedged = 22`, and `wedged_reason = 23` without bumping `hubversion.Min()`, and `webview.DrainView` SHALL serialize them directly. Active closeouts (including `post-merge`) SHALL keep `done: false` and remain counted in `active drains`.

#### Scenario: Drain mode

- **WHEN** two drain entries are active
- **THEN** `/api/board` carries the admission mode `drains` and two `drains` entries in rank order, each with its id, kind, rank, ceiling and the progress counts `lotan drain status` reports for it

#### Scenario: Drain mode with active closeout

- **WHEN** epic drain E has all children closed and is in closeout stage `awaiting-release` (or `release-failed`)
- **THEN** `/api/board` and Hub `BoardView` emit E with `done: false` and `closeout` populated, `ClosedDrains` renders the closeout stage and links without the `done` class, and `Overview` counts E in `active drains`

#### Scenario: Hub drain progress carries `post_merge`, `wedged`, and `wedged_reason`

- **WHEN** a Hub-managed or standalone epic drain E has unfinished `post-merge` children or is wedged with zero workable and zero `in_progress` work
- **THEN** `GET /api/v1/repos/{repoId}/drains` (`progress`), `GET /api/v1/clients/{clientId}/state` (`board.drains`), `SupervisorStatusSnapshot.instances`, and SSE `event: state` carry `postMerge`, `wedged`, and `wedgedReason`, and during `closeout.stage == "post-merge"` E stays `done: false` and active across the dashboard (while older clients omitting fields 21–23 decode cleanly as empty/false)

#### Scenario: Domain mode

- **WHEN** no drain entry is active
- **THEN** `/api/board` carries the admission mode `drains` (never `domain`) and an empty `drains` list, and shows no backlog counts

### Requirement: Per-fleet sections

The console shows one fleet: a single fleet section with its runs, questions and the drain list (each entry with id, kind, rank, ceiling and progress). Questions outside every fleet are shown in that section.

The view SHALL carry exactly one fleet section, holding in-progress runs, runs needing attention (blocked, exhausted, stalled or handoff-stuck, each with its reason), pending questions with their options, pending research requests and research-eligible beads, and SHALL show the scheduler's failing-tick state; it SHALL carry no per-domain section and no unowned-runs list.

#### Scenario: Unowned run listed

- **WHEN** a run's journal record carries a domain written by an earlier binary that names no registration
- **THEN** it appears in the one fleet section, and the view carries no unowned-runs list

### Requirement: Questions outside every fleet

Questions asked by the scheduler itself, and questions on runs matching no fleet, SHALL be listed with their options in a separate questions section.

#### Scenario: Scheduler question

- **WHEN** the scheduler has a pending question of its own
- **THEN** it is listed, with its options, in the separate questions section and can be answered

### Requirement: Tracker failure and hostile text

A tracker failure SHALL be shown on the page and SHALL NOT hide the board's runs or questions. All text from the tracker or the journal SHALL be escaped for its HTML context.

#### Scenario: Tracker down

- **WHEN** the tracker listing fails
- **THEN** `tracker.ok` is false with the error shown, runs and questions are still listed, and the tracker-backed counts and eligible beads are empty

#### Scenario: Hostile text is escaped

- **WHEN** a bead title contains `<script>`
- **THEN** the page renders it as escaped text

### Requirement: Answering a question from the console

`POST /actions/answer` with form fields `run`, `question_id` and `answer` SHALL append to that run's journal exactly the record `lotan answer --run RUN --question-id ID --answer TEXT` appends: `input.answered` with actor `human`. It SHALL then redirect `303` to `/`.

#### Scenario: Answer

- **WHEN** a pending question is answered from the page
- **THEN** that run's journal gains one `input.answered` with actor `human`, and a `lotan ask` waiting in the pane returns the answer

### Requirement: Answer refusals

The answer action SHALL refuse with no write: an invalid run id (`404`), a run not on the board (`404`), a question not pending on that run (`409`), and an answer over 16 KiB (`413`).

#### Scenario: Stale answer

- **WHEN** the question was already answered
- **THEN** the console responds `409` and writes nothing

### Requirement: Requesting Research from the console

A Research request from the console SHALL be accepted when a fleet is registered for the repository and the scheduler's eligibility veto passes; no fleet serving a domain label is needed.

#### Scenario: Eligible

- **WHEN** an open `needs-spec` bead with no `domain:*` label, no run, no pending request and no Research root is requested while the repository's one fleet is registered
- **THEN** one `research.requested` is journaled and the page lists it as pending

#### Scenario: Already has a run

- **WHEN** the requested bead has an active run
- **THEN** the console responds `409` with `already has a run` and writes nothing

#### Scenario: Already researched

- **WHEN** a Research root, open or published, already names the bead as its goal
- **THEN** the console responds `409` with `already has a Research root` and writes nothing

### Requirement: Research approval queue view

The web console SHALL list every Research run waiting at the approval step with its open review finding beads inline, built from the scheduler's run state and the finding beads under the research root.

#### Scenario: Open findings shown inline
- **WHEN** a Research run waits at approval with open findings
- **THEN** the view lists the run with each open finding and omits closed ones

### Requirement: Native Supervisor screen in `hubui`
The Hub web UI SHALL provide a native Supervisor screen (`/supervisors`, `/supervisors/:id`) rendering the live chat and wake stream, inline deploy/release approval controls, context token meter, active skills and plugins, in-flight subagents, latest periodic status snapshot, and manual trim and recycle controls.

#### Scenario: Supervisor screen renders runtime state and dispatches manual controls
- **WHEN** a managed supervisor is connected and the operator views `/supervisors/:id` and triggers a manual recycle or approves a pending prompt
- **THEN** the UI displays the context meter, active skills/plugins, in-flight subagents, status snapshot, and dispatches the corresponding `/control` or `/approvals/{id}` API request

### Requirement: Hub Web UI workspace navigation, theme toggle, and command palette

The embedded Hub dashboard (`internal/hubui/web/`) SHALL render a collapsible persistent navigation sidebar (with a responsive mobile drawer) separating workspaces (`Overview`, `Supervisors`, `Terminals`, `Tokens`) from a searchable repository switcher. It SHALL provide a Dark/Light theme toggle (dark-first with `prefers-color-scheme` and `localStorage` persistence) and a `Cmd/Ctrl+K` command palette.

#### Scenario: Many repositories do not overflow the top bar

- **WHEN** the hub reports ten registered clients across desktop and mobile viewports
- **THEN** navigation remains accessible via the sidebar/switcher without multi-row top-bar wrapping, and the command palette filters and navigates to any repository by keyboard

#### Scenario: Theme preference switches and persists

- **WHEN** the operator toggles between dark and light themes
- **THEN** the root document theme and embedded xterm.js terminal palette update immediately and persist across reloads

### Requirement: Hub Web UI wires existing session, client, supervisor, and drain routes

Without modifying Hub protobuf or server wire contracts, the Hub dashboard SHALL expose Sign out (`DELETE /api/v1/auth/session`), Forget stale client (`DELETE /api/v1/clients/{clientId}`), Delete stale supervisor (`DELETE /api/v1/supervisors/{supervisorId}`), Allow shared `no-auto` drain (`POST /api/v1/repos/{repoId}/drains/{beadId}/allow`), and standalone live-client `clear-exhausted`, `drain-add`, and `kill-pane` actions.

#### Scenario: Operator signs out from an authenticated session

- **WHEN** an authenticated operator clicks Sign out in the Hub UI
- **THEN** the UI sends `DELETE /api/v1/auth/session` and re-probes `/api/v1/hub`, returning to `AuthGate` on `401`

#### Scenario: Operator allows a `no-auto` bead on a shared hub drain

- **WHEN** a shared hub drain lists a `noAuto` bead and the operator clicks Allow
- **THEN** the UI sends `POST /api/v1/repos/{repoId}/drains/{beadId}/allow` and refreshes the shared drains list

### Requirement: Accessible confirmation dialogs for destructive Hub UI actions

Every destructive action in the Hub dashboard (Forget stale client, Delete stale supervisor, Abort lease, Kill/Remove terminal, Kill worker pane, Revoke token, Supervisor recycle/self-release) SHALL require confirmation through an accessible modal dialog rather than `window.confirm()`.

#### Scenario: Operator forgets a stale client via accessible confirmation modal

- **WHEN** a client has status `CLIENT_STATUS_STALE` and the operator chooses Forget and confirms in the modal dialog
- **THEN** the UI sends `DELETE /api/v1/clients/{clientId}` without calling `window.confirm()`

### Requirement: Hub Web UI Supervisor workstation, inline findings, live timestamps, and Pareto chart

`/supervisors/:id` SHALL use a responsive two-column workstation pairing an auto-scrolling safe-markdown chat stream (`Cmd/Ctrl+Enter` submit) with sticky context, controls, approvals (rendering visible semantic danger badges for dangerous deploy approvals), active questions, and status panels. `/repos/:client/questions` SHALL render `ApprovalView.findings` inline. `Ago` timestamps SHALL tick periodically. `ParetoChart` SHALL support keyboard/hover inspection without overlapping arm labels.

#### Scenario: Research approval displays open findings inline

- **WHEN** a live client's `FleetView.researchApprovals` includes an approval with two open findings
- **THEN** the Questions & research tab renders both finding IDs, severities, and titles inline beneath that approval

#### Scenario: Dangerous deploy approval renders visible danger badge

- **WHEN** a supervisor pending approval has `kind: "deploy"` with `details` JSON `{"dangerous": true, ...}`
- **THEN** the approval card displays a styled danger badge with semantic error colors and WCAG AA contrast

### Requirement: Deterministic Playwright and WCAG 2.2 AA verification suite (`mise run hubui:verify`)

The repository SHALL provide a `@playwright/test` and `@axe-core/playwright` suite under `internal/hubui/web/e2e/`, run by `mise run hubui:verify` and CI (`web-and-harness`). Using mocked Hub SSE and JSON fixtures, it SHALL verify all primary routes across desktop and mobile viewports in dark and light themes with zero console/page errors and zero serious/critical WCAG 2.2 AA violations, while `internal/hubui/web/build.sh` SHALL NOT download Playwright browsers.

#### Scenario: Playwright verification suite validates routes, themes, viewports, and WCAG 2.2 AA

- **WHEN** `mise run hubui:verify` runs in a checkout or CI runner
- **THEN** Playwright serves the built Hub UI with mocked Hub fixtures, verifies desktop and mobile layouts in dark and light themes with zero console/page errors and zero serious/critical WCAG 2.2 AA violations, and writes screenshots to `internal/hubui/web/test-results/screenshots`

### Requirement: Hub Web UI surfaces wedged drains, post-merge beads, and `post-merge` closeout

`internal/hubui/web/` SHALL type optional `postMerge`, `wedged`, and `wedgedReason` on `DrainView` and surface them across `SharedDrainRow`, `DrainItem`, and `CompactDrainRow` (`post-merge` `"accent"`, `awaiting-release-pr` `"warn"`, `wedged` `"danger"` with visible reason), mark `RepoPage`'s `Closed & drains` tab badge `hot` on `wedged` or `release-failed` drains without changing `Overview` `KpiStrip`, and pass `mise run hubui:verify` (WCAG 2.2 AA).

#### Scenario: Shared and standalone drain rows display wedged reason and post-merge phase

- **WHEN** a shared Hub drain or standalone drain has `wedged: true`, `wedgedReason`, and `postMerge` beads (or `closeout.stage == "post-merge"` with an integration PR link)
- **THEN** `SharedDrainRow` renders the `wedged` danger indicator with `wedgedReason`, `postMerge` / `blocked` / `needs-human` IDs, and closeout links; `DrainItem` renders `postMerge` IDs and `wedged` with `wedgedReason`; `CompactDrainRow` renders a concise `wedged` indicator (with accessible reason) and post-merge count across worker, standalone, and snapshot drains; and `RepoPage` marks the `Closed & drains` tab badge hot with zero WCAG 2.2 AA violations

### Requirement: Inverted per-repository release-train controls and actionable held PR list

`RepoPage` SHALL display `ReleaseTrainPanel` with inverted controls (`Patch-only (default)` ↔ `Enter capability mode` / `Return to patch-only`), separate `Deploy hold` and `Release hold` switches, and a held/human-gated PR list with GitHub links, hold reasons, CI & sync/conflict badges (neutral `Behind <base>`), manual `Update branch`, and modal-confirmed `Merge` (enabled for green `MERGEABLE` PRs including `BEHIND`, disabled with reason on pending/failing CI or conflict/block), verified by `mise run hubui:verify`.

#### Scenario: ReleaseTrainPanel shows inverted controls and actionable held PRs

- **WHEN** an operator views a hub-managed repository in `patch-only` mode with a held `feat:` PR and a held Major Release Please PR
- **THEN** `ReleaseTrainPanel` displays `Patch-only (default)`, an `Enter capability mode` button, separate `Deploy hold` and `Release hold` checkboxes, and both held PRs with GitHub links, CI & sync/conflict badges (`Behind <base>` in neutral tone), `Update branch`, and `Merge` (opening an accessible confirmation dialog before posting `override: true` for green `MERGEABLE` PRs including `BEHIND`, or disabled with a clear reason while CI is pending/failing or the branch is conflicting/blocked)

### Requirement: Per-repository Dependencies tab for pending dependency updates

`RepoPage` SHALL include a dedicated `Dependencies` tab (`/repos/:client/dependencies`) with a live count badge listing pending dependency-update PRs with semver bump kind (`major`/`minor`/`patch`/`digest`), draft badge, CI and mergeability/behind state (`Behind <base>` in neutral informational tone without disabling `Merge`), safe GitHub links, and admin `Merge` & `Update branch` buttons, passing `mise run hubui:verify` (WCAG 2.2 AA and zero console errors).

#### Scenario: Dependencies tab renders count badge, semver bumps, and admin controls with WCAG 2.2 AA compliance

- **WHEN** a hub-managed repository has pending Renovate and Dependabot PRs and the operator opens `/repos/:client/dependencies`
- **THEN** the `Dependencies` tab displays a live count badge and lists each PR with its semver bump kind (`major`/`minor`/`patch`/`digest`), draft badge, CI and mergeability/behind state (with `Behind <base>` in neutral tone and `Merge` enabled when green and `MERGEABLE`), GitHub link, and manual `Merge` and `Update branch` controls, passing `mise run hubui:verify` with zero console errors and zero serious/critical WCAG 2.2 AA violations

### Requirement: Hub UI excludes `triaging` escalations from operator attention badges

`SupervisorInfo` SHALL expose `triaging_escalations` separately from `open_escalations`, and `SupervisorEscalation` SHALL expose `triage_delivered_at`, `triage_deadline_at`, and `triage_extended`. The Hub Web UI SHALL exclude `"triaging"` escalations from operator attention badges and Needs Decision panels, and SHALL display them in a quiet, collapsible secondary section meeting WCAG 2.2 AA.

#### Scenario: Active triaging escalation does not trigger operator attention badges

- **WHEN** a supervisor reports 0 `"needs_decision"`, 1 `"parked"`, and 2 `"triaging"` escalations
- **THEN** the Hub UI shows 0 operator attention items in `Overview` and `Supervisors` badges and renders the 2 items inside the collapsed secondary Triaging section with their deadlines and extended indicator

### Requirement: The dashboard shows the release owner and the supervisor's credential

The Release Train view SHALL show who owns the release and since when, and SHALL offer take over and return with a confirmation dialog. The supervisor view SHALL show a text warning while a supervisor is connected with an admin token.

#### Scenario: Ownership changes live

- **WHEN** an admin takes over a release from the CLI
- **THEN** the open Release Train view shows the new owner without a reload

### Requirement: Read-only Defects, Soak, and Retro repository view in Hub Web UI

The Hub Web UI SHALL add a read-only `Defects` tab (`/repos/:client/defects`) on `RepoPage` subscribed to SSE `defects` (`ChangeDefects`), displaying active deploy soak windows, rollback/breaker states, deduplicated defects with `caused-by` epic provenance, and escape retro/sibling/guardrail reports. It SHALL expose no mutation controls, render explicit standalone/`501`, empty, and retryable error states, and pass Playwright/axe-core WCAG 2.2 AA checks.

#### Scenario: Defects tab updates live on SSE defects events and degrades cleanly on standalone clients
- **WHEN** the Hub UI opens `/repos/:client/defects` for a hub-managed repository and receives a `defects` SSE event
- **THEN** it re-fetches defects and soak state read-only with zero mutation buttons and displays active soaks, circuit-breaker badges, `caused-by` epic attribution, and retro reports
- **AND** on a standalone client or `501` backend it renders an explicit inline state without breaking other tabs

### Requirement: Hub Web UI Releases tab, RC qualification view, and `release-pipeline` SSE

The Hub Web UI SHALL expose a `Releases` repository tab (`/repos/:client/releases`) subscribed to `release-pipeline` SSE (`ChangeReleasePipeline`) with zero `hub.proto` changes. It SHALL render the active Release Plan risk and collision state, RC Qualification `ReleaseReadiness` attestation status (with admin Waive/Promote dialogs), Ring 0/1/2 soak state, and enriched `release-plan-approve`/`release-promote` cards, passing `mise run hubui:verify` WCAG 2.2 AA checks.

#### Scenario: Releases tab updates live on SSE and enforces confirmation on destructive/promotion actions

- **WHEN** `lotan-server` emits a `release-pipeline` SSE event after a qualification passes or a soak freezes the train
- **THEN** the Hub Web UI `Releases` screen refreshes plan, attestation, Golden Tier A/B summary, and ring state without a manual reload, requires confirmation dialogs for Promote/Freeze/Waive actions, and passes `mise run hubui:verify` with zero console or WCAG 2.2 AA violations

### Requirement: The Releases tab shows the running release

The Releases tab SHALL show the run's steps, attempt, soak signals against the baseline and lagging hosts, updated live. The plan approval card SHALL list companion pull requests, operator steps and host settings, and SHALL state for every Terraform root that any planned change will be applied, including deletions.

#### Scenario: Approving a plan with a Terraform root

- **WHEN** an admin opens the approval card of a plan that names `tevel/tf/vault-prod`
- **THEN** the card names the root and shows the deletion warning in text before the approve button

### Requirement: Read-only Velocity tab on Hub Web UI RepoPage

The Hub Web UI SHALL provide a read-only `Velocity` tab on `RepoPage` (`/repos/:client/velocity`) querying `GET /api/v1/repos/{repoId}/devops/{summary,series,regressions}` and refreshing on SSE `devops` events. It SHALL expose no mutation controls, handle `501`/empty/error states inline, render SLO KPIs, an accessible SVG trend chart with SLO overlay, change-point markers, and tabular fallback, plus Regressions and Flakes tables, passing WCAG 2.2 AA via `mise run hubui:verify`.

#### Scenario: Velocity tab renders trends and handles `501` unsupported cleanly

- **WHEN** an operator opens `/repos/:client/velocity` on a hub whose DevOps store is enabled
- **THEN** the tab displays SLO compliance, CI execution vs. queue latency trends with change-point markers, confirmed regressions, and top flaky tests across dark/light themes and desktop/mobile viewports with zero WCAG 2.2 AA or console violations
- **AND** when the hub returns HTTP `501` (`unsupported`), the tab renders an inline informational state while all other repository tabs continue working

### Requirement: Read-only Security tab and ChangeSecurity SSE updates in Hub Web UI
The Hub Web UI SHALL expose a read-only `Security` tab (`/repos/:client/security`) subscribed to `event: security` SSE updates displaying KPI counts, P0 secret-leak banners (zero raw secrets), filterable redacted findings, rotation status, and AppSec audits with standalone/empty/error states meeting WCAG 2.2 AA.

#### Scenario: Security tab renders redacted findings and updates on SSE security event
- **WHEN** a browser views `/repos/:client/security` and `lotan-server` emits a `security` SSE event
- **THEN** the tab refreshes without full reload, renders zero mutation controls or raw secrets, and passes `mise run hubui:verify` WCAG 2.2 AA checks

### Requirement: Hub shows only sev1 as needs-you, digest separately

The Hub Web UI SHALL count only `needs_you_escalations` — checked `sev1` alerts OR owner-only decisions (worker questions, parked runs needing a human, held blockers, `owner-decision` action) whatever their severity, flagged `needs_you` by the hub, shown once with the question's own text and removed when answered — in the Supervisors navigation badge and the Overview "Needs you" KPI; raw client questions, approvals and every other escalation SHALL keep neutral counts. Severity stays for alerts: non-sev1 owner decisions in Needs you SHALL carry a "Decision needed" badge rather than `sev1` and omit an empty "At risk" section unless impact or at-risk classes are stated. It SHALL show needs-you escalations first, on the Overview (fetched from `GET /api/v1/supervisors/{id}/runtime`, tolerating `404` and `409`) and on the supervisor workstation, each with what happened, what is at risk (when stated or `sev1`), the one thing to do and, when set, what changed. It SHALL list everything else in a separate, quiet Digest (not-urgent decisions, overdue chores, items in hand, answered items with the operator's answer, and recently closed items with their reason) that counts as nothing waiting. The escalation answer box SHALL post `{"text"}` to `POST /api/v1/supervisors/{id}/escalations/{escalationId}/answer`. These views SHALL meet WCAG 2.2 AA.

#### Scenario: The 2026-12-24 escalations show one sev1 and a digest

- **WHEN** a supervisor reports 1 needs-you escalation (a failing disk) and 9 digest escalations
- **THEN** the Supervisors badge and the Overview "Needs you" KPI show 1, the failing-disk card renders first with its impact and "Do this" action, and the Digest lists the other 9 without adding to any count
- **AND** an answer typed on an escalation posts to its answer route

#### Scenario: Non-sev1 owner decisions render in Needs you with a Decision needed badge

- **WHEN** a supervisor reports a checked non-sev1 owner-only decision (worker question, parked run needing a human, held blocker, or `owner-decision` action) flagged `needs_you` alongside a `sev1` alert
- **THEN** both render in Needs you on the Overview and supervisor workstation, the owner decision carries a "Decision needed" badge (not `sev1`) with the question's own text and no empty "At risk" section, and it is removed from Needs you once answered

### Requirement: Hub UI surfaces and manages repo-level blanket deploy authorization

`GET /api/v1/repos` (`HubRepoInfo.deploy_auth`) and `GET /api/v1/repos/{repoId}/drains` (`HubDrainList.deploy_auth`) SHALL include `HubDeployAuthStatus`, and `/api/v1/events` SHALL emit `event: deploy-auth`. `Overview` and `RepoPage` SHALL display a WCAG 2.2 AA badge with non-color cue, live remaining countdown (or `"No expiry"`), blocked-by-hold callout, and admin grant (presets `1h`/`4h`/`8h`/`24h`, custom, confirmed `"No expiry"`, note) and revoke controls.

#### Scenario: Overview and RepoPage update live on grant, revoke, and deploy_hold toggle

- **WHEN** an operator grants a 4h blanket deploy authorization from `RepoPage` (or via CLI)
- **THEN** SSE `deploy-auth` updates both `RepoPage` and `Overview` without reload, showing the active badge, countdown, and Revoke action; toggling `deploy_hold` switches the indicator to blocked-by-hold immediately

### Requirement: Hub dashboard Incidents tab and incident-remediate approval cards

The embedded Hub Web UI SHALL add a repository `Incidents` tab (`RepoPage`) backed by the incident and check HTTP APIs and live `ChangeIncidents` SSE updates, displaying patrol check health, runner-offline status alerts, failure streaks, maintenance suppression badges, filterable incidents with parent/child blast-radius grouping, incident event/action timelines with correlated recent changes and postmortem bead links, and role-gated Resolve, Suppress, and Run Check actions. Pending `hub_approvals` cards of `kind = "incident-remediate"` SHALL render alongside pending PR and deploy approval cards with service, incident summary, playbook name, allowlisted parameters, runbook reference, and Approve/Reject controls, satisfying WCAG 2.2 AA across dark/light themes and desktop/mobile viewports with zero console errors.

#### Scenario: Repository Incidents tab renders live check health, incident timeline, and operator resolve/suppress/run-check controls with SSE refresh

- **WHEN** a user opens a repository's `Incidents` tab and a new patrol incident or check run arrives over `GET /api/v1/events` (`incidents`)
- **THEN** the check health strip and incident list update live without manual reload, selecting an incident shows its event and action timeline, and operator Resolve/Suppress/Run Check controls reflect role permissions

#### Scenario: Pending incident-remediate approval cards appear alongside deploy and PR approvals and pass WCAG 2.2 AA

- **WHEN** a Tier 1 playbook opens a pending `incident-remediate` approval card
- **THEN** the pending approvals queue displays it alongside deploy and PR cards with playbook details and Approve/Reject actions, and `mise run hubui:verify` passes WCAG 2.2 AA accessibility and clean-console checks in dark and light themes

### Requirement: Hub UI guards sev1 escalation parking with expiry or operator acknowledgement

`internal/hubui/web/` SHALL keep the Park action available on `sev1` (and unknown-severity) escalations while guarding `ParkEscalationDialog` with a warning callout, an accessible expiry radio group (`4h`, `24h` default, `72h` minus a 5-minute clock-skew margin, `Custom` RFC 3339 future timestamp whose unacknowledged upper bound shares the same 72h-minus-margin limit, and `No expiry`), and an `Acknowledge SEV1 park` checkbox that posts `acknowledge: true` (never `operatorAck`). Non-`sev1` (`sev2`/`sev3`) escalations SHALL remain unchanged and allow blank `{}` parking. Submitting without a valid in-cap expiry or acknowledgement SHALL be disabled with an inline message; a server `409 refused` error SHALL render inline without closing the dialog, and closing SHALL reset form state. `ParkedEscalationCard` SHALL display `Expires` (`parkedUntil`) and `Acknowledged by` (`parkedAckBy`) when present.

#### Scenario: Operator parks a sev1 escalation with a preset expiry or explicit acknowledgement

- **WHEN** an operator opens Park on a `sev1` escalation
- **THEN** the dialog defaults to `24h` and posts `{reason, resumeCondition, expiresAt}` within the 72h unacknowledged cap without `acknowledge` or `operatorAck`, disables Park with an inline message on `No expiry` or custom expiries beyond 72h minus the 5-minute margin until `Acknowledge SEV1 park` is checked (then posting `acknowledge: true`), displays any `409 refused` error inline without closing, renders `Expires` and `Acknowledged by` on `ParkedEscalationCard`, and passes `mise run hubui:verify` WCAG 2.2 AA and horizontal-scroll checks across dark and light themes
