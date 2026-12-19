# lotan/web Specification

## Purpose
The browser-facing fleet console lotan serves over the LAN: what it shows, the HTTP endpoints behind it, the Host and Origin guard, and the two actions it exposes (answering a pending question and requesting Research for an eligible `needs-spec` bead).

## Requirements

### Requirement: One view of the shared state dir

`lotan web` SHALL serve one HTML page at `GET /` and one JSON document at `GET /api/board`. Both SHALL carry the same view, built by one pure mapping from the board, the fleet registrations and the tracker listings of the repo root and state dir. It SHALL resolve those the same way every other subcommand does. `GET /healthz` SHALL answer `200 ok`, and the page SHALL refresh itself every `[web] refresh_seconds`.

#### Scenario: Page and document agree

- **WHEN** the page and `/api/board` are fetched from one refresh
- **THEN** the document decodes to the view the page rendered

### Requirement: Mode and drain progress

The console and Hub dashboard SHALL show the admission mode and each drain entry's progress and active `closeout` status from the same measurement as `lotan drain status`; new protobuf `DrainView` fields SHALL use only 32-bit integers and strings. While `closeout` is active, `done` SHALL be `false`, `Closed & drains` SHALL keep the row active (highlighting `release-failed`) with stage and links, and `Overview` SHALL count it in `active drains`.

#### Scenario: Drain mode

- **WHEN** two drain entries are active
- **THEN** `/api/board` carries the admission mode `drains` and two `drains` entries in rank order, each with its id, kind, rank, ceiling and the progress counts `lotan drain status` reports for it

#### Scenario: Drain mode with active closeout

- **WHEN** epic drain E has all children closed and is in closeout stage `awaiting-release` (or `release-failed`)
- **THEN** `/api/board` and Hub `BoardView` emit E with `done: false` and `closeout` populated, `ClosedDrains` renders the closeout stage and links without the `done` class, and `Overview` counts E in `active drains`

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

### Requirement: The console acts only through the journal

The console SHALL start no process, SHALL touch no pane, SHALL create no bead and SHALL require no authentication. Its only writes SHALL be the two journal appends above.

#### Scenario: Request does not spawn

- **WHEN** a research request is accepted
- **THEN** no pane or process is started by the console, and the scheduler journal gains exactly one record

### Requirement: Host allowlist on actions

The Host allowlist SHALL hold `localhost`, `127.0.0.1`, `::1`, the hostname, its first label, `<hostname>.local`, its fully qualified name, every interface address, a non-wildcard listen host and every `[web] hosts` entry, matched ASCII case-insensitively without the port. A request to `POST /actions/*` whose `Host` is not on the list SHALL be refused with `421`, naming `[web] hosts` as the fix, and nothing SHALL be written. Read routes SHALL answer for any `Host`.

#### Scenario: Rebinding

- **WHEN** a POST to `/actions/research` carries `Host: evil.example`
- **THEN** the console responds `421` and the journal is unchanged

#### Scenario: Reads by any name

- **WHEN** `GET /` carries a `Host` the allowlist does not hold
- **THEN** the page is served

### Requirement: Same-origin mutations

Every mutating request SHALL carry an `Origin` whose scheme is `http` and whose host and port equal the request's `Host`. Otherwise it SHALL be refused with `403` before its body is read, and nothing SHALL be written. Every response SHALL carry `X-Frame-Options: DENY` and `Content-Security-Policy: frame-ancestors 'none'`, so another site cannot frame the console's forms.

#### Scenario: Cross-site form

- **WHEN** a POST arrives with `Origin: http://attacker.example`, or with no `Origin`
- **THEN** the console responds `403` and the journal is unchanged

#### Scenario: Framed

- **WHEN** any route answers
- **THEN** the response carries `X-Frame-Options: DENY` and `Content-Security-Policy: frame-ancestors 'none'`

#### Scenario: Same origin

- **WHEN** a POST carries the console's own origin and an allowlisted `Host`
- **THEN** it is processed

### Requirement: Research approval queue view

The web console SHALL list every Research run waiting at the approval step with its open review finding beads inline, built from the scheduler's run state and the finding beads under the research root.

#### Scenario: Open findings shown inline
- **WHEN** a Research run waits at approval with open findings
- **THEN** the view lists the run with each open finding and omits closed ones

### Requirement: `lotan-server` loopback default, bearer authentication, and legacy opt-in
`lotan-server serve` SHALL default `--listen` to `127.0.0.1:7420` and enforce per-user bearer auth backed by a `0600` token file (default `~/.lotan/server.token`, auto-generated with 32 random bytes if absent). All `/api/v1/*` routes (except `/api/v1/auth/session` and `/healthz`) and `HubService` gRPC RPCs SHALL require a constant-time-verified bearer token or `HttpOnly; SameSite=Strict` cookie (`Secure` when `r.TLS != nil`) unless `--insecure-no-auth` is passed.

#### Scenario: Unauthenticated API and gRPC requests are rejected by default
- **WHEN** `lotan-server serve` runs without `--insecure-no-auth` and receives an HTTP request to `GET /api/v1/clients` or a gRPC `Register` call with no bearer token or cookie
- **THEN** the server responds `401 Unauthorized` on HTTP and `codes.Unauthenticated` on gRPC

#### Scenario: Browser authenticates via session cookie without token in URL query
- **WHEN** the Hub UI posts the token to `POST /api/v1/auth/session`
- **THEN** the server sets an `HttpOnly; SameSite=Strict` cookie (`Secure` gated on `r.TLS != nil`) and subsequent `fetch`, SSE (`/api/v1/events`), and WebSocket attach requests succeed

#### Scenario: Explicit `--insecure-no-auth` preserves legacy homelab access
- **WHEN** `lotan-server serve --listen :7420 --insecure-no-auth` starts
- **THEN** it logs a startup warning and accepts unauthenticated HTTP API and gRPC client connections

### Requirement: WebSocket `Origin` guard before terminal attach
`GET /api/v1/clients/{clientId}/terminals/attach` SHALL validate authentication and check that the HTTP `Origin` header has scheme `http` or `https` and matches the request `Host` (or an explicit `--allowed-origins` entry) BEFORE invoking `OpenTerminal` or upgrading to WebSocket.

#### Scenario: Cross-origin WebSocket attach is refused before spawning a terminal stream
- **WHEN** an attacker page sends a WebSocket upgrade request to `/api/v1/clients/<id>/terminals/attach` with `Origin: http://evil.example` or no `Origin` header
- **THEN** `lotan-server` responds `403 Forbidden` and does NOT invoke `OpenTerminal` on the connected client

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
