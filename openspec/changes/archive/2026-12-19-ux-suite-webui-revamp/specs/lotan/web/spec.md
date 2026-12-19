# lotan/web Specification Delta

## ADDED Requirements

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
