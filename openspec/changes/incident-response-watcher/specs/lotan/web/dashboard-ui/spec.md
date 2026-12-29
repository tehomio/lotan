## ADDED Requirements

### Requirement: Hub dashboard Incidents tab and incident-remediate approval cards

The embedded Hub Web UI SHALL add a repository `Incidents` tab (`RepoPage`) backed by the incident and check HTTP APIs and live `ChangeIncidents` SSE updates, displaying patrol check health, runner-offline status alerts, failure streaks, maintenance suppression badges, filterable incidents with parent/child blast-radius grouping, incident event/action timelines with correlated recent changes and postmortem bead links, and role-gated Resolve, Suppress, and Run Check actions. Pending `hub_approvals` cards of `kind = "incident-remediate"` SHALL render alongside pending PR and deploy approval cards with service, incident summary, playbook name, allowlisted parameters, runbook reference, and Approve/Reject controls, satisfying WCAG 2.2 AA across dark/light themes and desktop/mobile viewports with zero console errors.

#### Scenario: Repository Incidents tab renders live check health, incident timeline, and operator resolve/suppress/run-check controls with SSE refresh

- **WHEN** a user opens a repository's `Incidents` tab and a new patrol incident or check run arrives over `GET /api/v1/events` (`incidents`)
- **THEN** the check health strip and incident list update live without manual reload, selecting an incident shows its event and action timeline, and operator Resolve/Suppress/Run Check controls reflect role permissions

#### Scenario: Pending incident-remediate approval cards appear alongside deploy and PR approvals and pass WCAG 2.2 AA

- **WHEN** a Tier 1 playbook opens a pending `incident-remediate` approval card
- **THEN** the pending approvals queue displays it alongside deploy and PR cards with playbook details and Approve/Reject actions, and `mise run hubui:verify` passes WCAG 2.2 AA accessibility and clean-console checks in dark and light themes
