# lotan/web Specification

## Purpose
The browser-facing fleet console lotan serves over the LAN: what it shows, the HTTP endpoints behind it, the Host and Origin guard, and the two actions it exposes (answering a pending question and requesting Research for an eligible `needs-spec` bead).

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

### Requirement: `lotan-server` loopback default, bearer authentication, and legacy opt-in
`lotan-server serve` SHALL default `--listen` to `127.0.0.1:7420` and enforce per-user bearer auth backed by a `0600` token file (default `~/.lotan/server.token`, auto-generated with 32 random bytes if absent). All `/api/v1/*` routes (except `/api/v1/auth/session`, `/api/v1/auth/methods`, the OIDC sign-in and callback routes, CORS preflight, and `/healthz`) and `HubService` gRPC RPCs SHALL require a constant-time-verified bearer token or `HttpOnly; SameSite=Strict` admin-token cookie, or a valid OIDC session cookie (`HttpOnly; SameSite=Lax`), each `Secure` when `r.TLS != nil` or the configured public URL is HTTPS, unless `--insecure-no-auth` is passed.

#### Scenario: Unauthenticated API and gRPC requests are rejected by default
- **WHEN** `lotan-server serve` runs without `--insecure-no-auth` and receives an HTTP request to `GET /api/v1/clients` or a gRPC `Register` call with no bearer token or cookie
- **THEN** the server responds `401 Unauthorized` on HTTP and `codes.Unauthenticated` on gRPC

#### Scenario: Browser authenticates via session cookie without token in URL query
- **WHEN** the Hub UI posts the token to `POST /api/v1/auth/session`
- **THEN** the server sets an `HttpOnly; SameSite=Strict` cookie (`Secure` when `r.TLS != nil` or the configured public URL is HTTPS) and subsequent `fetch`, SSE (`/api/v1/events`), and WebSocket attach requests succeed

#### Scenario: Explicit `--insecure-no-auth` preserves legacy homelab access
- **WHEN** `lotan-server serve --listen :7420 --insecure-no-auth` starts
- **THEN** it logs a startup warning and accepts unauthenticated HTTP API and gRPC client connections

### Requirement: WebSocket `Origin` guard before terminal attach
`GET /api/v1/clients/{clientId}/terminals/attach` SHALL validate authentication and check that the HTTP `Origin` header has scheme `http` or `https` and matches the request `Host` (or an explicit `--allowed-origins` entry, the same list that governs cookie-authenticated changes) BEFORE invoking `OpenTerminal` or upgrading to WebSocket.

#### Scenario: Cross-origin WebSocket attach is refused before spawning a terminal stream
- **WHEN** an attacker page sends a WebSocket upgrade request to `/api/v1/clients/<id>/terminals/attach` with `Origin: http://evil.example` or no `Origin` header
- **THEN** `lotan-server` responds `403 Forbidden` and does NOT invoke `OpenTerminal` on the connected client

### Requirement: `lotan.hub.v1` gRPC service
The hub server binary SHALL be `lotan-server` (configured by `LOTAN_SERVER_*`) exposing `lotan.hub.v1.HubService`, with no `shachar.hub.v1` alias. The minimum client version SHALL be `0.8.0`.

#### Scenario: Legacy `shachar.hub.v1` call is not served
- **WHEN** a pre-rebrand client calls `/shachar.hub.v1.HubService/Register` against `lotan-server`
- **THEN** the call is answered `Unimplemented` and the client is not admitted

### Requirement: Leading-`v` normalization in hub version admission
Hub version parsing and admission SHALL accept an optional leading `v` (normalizing `vX.Y.Z` identically to `X.Y.Z`) when ordering and admitting client release versions.

#### Scenario: `v`-prefixed and bare semver versions compare equal
- **WHEN** the hub evaluates admission for client version `"v0.8.0"` against minimum `"0.8.0"`
- **THEN** the client is admitted and orders equal to `"0.8.0"`

### Requirement: Browser session cookie, auto-start, machine-ID salt, and dashboard UI branding
`POST /api/v1/auth/session` SHALL set `lotan_session` (`lotan_session/v1`) and HTTP auth SHALL accept no legacy `shachar_session`. Auto-start SHALL launch `lotan-server` under `~/.lotan`. Client machine-ID hashing SHALL use the `"lotan-hub\x00"` salt. The Hub UI SHALL display `lotan hub` and `~/.lotan/server.token`.

#### Scenario: Session cookie is `lotan_session`
- **WHEN** a browser signs in through `POST /api/v1/auth/session`
- **THEN** the response sets the `lotan_session` cookie and a `shachar_session` cookie is not accepted by `/api/v1/*`

### Requirement: Hub `RepoState` and SSE stream propagate `supervisor_skill_fingerprint`
`lotan.hub.v1.RepoState` SHALL carry an additive `string supervisor_skill_fingerprint = 4` field without raising `hubversion.Min()`. `hubclient.StateSource.Compose` SHALL populate `supervisor_skill_fingerprint` from `prompts.Resolve(cfg).SupervisorSkill`, so any change to the supervisor skill surface triggers a client state push and an immediate Hub SSE `event: state` (`GET /api/v1/events`) carrying `supervisorSkillFingerprint` to connected supervisors.

#### Scenario: Supervisor skill edit triggers a Hub SSE `state` event
- **WHEN** a connected repository's `.lotan/skills/lotan-supervisor-alerts.md` changes while the board is otherwise unchanged
- **THEN** `StateSource.Compose` returns a new `supervisor_skill_fingerprint`, `hubclient` treats the state as changed and pushes it to `lotan-server`, and subscribers on `GET /api/v1/events` receive an `event: state` carrying the updated `supervisorSkillFingerprint`

### Requirement: Hub gRPC `SupervisorConnect` relay and per-supervisor HTTP+SSE API
`lotan-server` SHALL accept outbound `HubService.SupervisorConnect` gRPC streams authenticated with the hub bearer token, and SHALL expose authenticated HTTP and SSE routes under `/api/v1/supervisors/{supervisorId}/` (`GET .../runtime`, `GET .../events`, `POST .../messages`, `POST .../approvals/{approvalId}`, `POST .../control`) relaying commands to the connected supervisor and streaming live supervisor state and events to browsers. Legacy `POST /api/v1/supervisors/heartbeat` callers SHALL continue to work unchanged.

#### Scenario: Unauthenticated supervisor API requests are refused
- **WHEN** a client requests `GET /api/v1/supervisors/sup-1/runtime` or `POST /api/v1/supervisors/sup-1/messages` without a valid session cookie or bearer token (and `--insecure-no-auth` is not set)
- **THEN** the hub responds `401 Unauthorized`

#### Scenario: Operator approval relays to a connected managed supervisor
- **WHEN** an authenticated operator sends `POST /api/v1/supervisors/sup-1/approvals/apr-1` with a valid decision while `sup-1` has an open `SupervisorConnect` stream
- **THEN** `lotan-server` relays the approval command over gRPC and returns `204 No Content` once acknowledged

### Requirement: Native Supervisor screen in `hubui`
The Hub web UI SHALL provide a native Supervisor screen (`/supervisors`, `/supervisors/:id`) rendering the live chat and wake stream, inline deploy/release approval controls, context token meter, active skills and plugins, in-flight subagents, latest periodic status snapshot, and manual trim and recycle controls.

#### Scenario: Supervisor screen renders runtime state and dispatches manual controls
- **WHEN** a managed supervisor is connected and the operator views `/supervisors/:id` and triggers a manual recycle or approves a pending prompt
- **THEN** the UI displays the context meter, active skills/plugins, in-flight subagents, status snapshot, and dispatches the corresponding `/control` or `/approvals/{id}` API request

### Requirement: Authenticated Hub gRPC relay for remote-host supervisor actions
`HubService.Connect` SHALL support additive `ClearExhausted`, `DrainAdd`, and `KillPane` commands, and `lotan-server` SHALL expose authenticated HTTP relay routes `POST /api/v1/clients/{clientId}/{clear-exhausted,drain-add,kill-pane}` behind `requireAuth`. Target `lotan loop` clients SHALL enforce local guardrails before mutating state (`DrainAdd` refuses `needs-spec`, `needs-human`, and `never_unattended`; `KillPane` targets only run-owned panes).

#### Scenario: Remote `DrainAdd` refuses `never_unattended` or `needs-human` beads
- **WHEN** an authenticated caller posts `POST /api/v1/clients/{clientId}/drain-add` for a bead labeled `needs-human`
- **THEN** the target client refuses the command with `ERROR_CODE_REFUSED` without modifying the drain list

#### Scenario: Older client returns `ERROR_CODE_UNSUPPORTED` without breaking the hub
- **WHEN** `lotan-server` relays `ClearExhausted` to an older `lotan loop` that does not implement the command
- **THEN** the hub returns a structured unsupported error and the supervisor escalates cleanly instead of crashing

### Requirement: Hub self-release control action and deploy blast-radius approval cards
`POST /api/v1/supervisors/{supervisorId}/control` SHALL accept `action: "self_release"` to trigger Flow #4 explicitly, and `hubui`'s Supervisor screen SHALL render structured `blast_radius.py` summaries on deploy `pending_approvals` cards alongside an explicit self-release trigger control.

#### Scenario: Operator triggers self-release from Hub control API
- **WHEN** an authenticated operator posts `{"action":"self_release"}` to `/api/v1/supervisors/sup-1/control`
- **THEN** `lotan-server` relays the control command over `SupervisorConnect` and returns `204 No Content` once acknowledged

### Requirement: Persistent hub store and per-worker credential RBAC
`lotan-server` SHALL persist hub repository mappings, shared drains, bead leases, and hashed worker credentials in a configurable database (SQLite by default, Postgres supported). `lotan-server` SHALL authenticate per-worker bearer tokens by SHA-256 hash, enforce repository-level RBAC (`["owner/repo", ...]` or `["*"]`) on gRPC `Register` and `Connect`, reject worker tokens on HTTP `/api/*` with `403 Forbidden`, and keep `--token-file` as the admin/UI credential (and legacy wildcard worker credential unless `--strict-worker-auth` is enabled). Declarative worker token entries in `--auth-config` SHALL be synced idempotently on startup.

#### Scenario: Worker token is restricted to its authorized repositories
- **WHEN** a worker registers for `org/repo-b` using a worker token scoped to `["org/repo-a"]`
- **THEN** `lotan-server` refuses `Register` with gRPC `PermissionDenied`

#### Scenario: Strict worker auth rejects the shared admin token file for workers
- **WHEN** `lotan-server` is started with `--strict-worker-auth` and a worker calls `Register` using the `--token-file` bearer token
- **THEN** `lotan-server` refuses `Register` with gRPC `PermissionDenied`, while HTTP `/api/*` requests with the `--token-file` token continue to succeed

#### Scenario: Worker token cannot call HTTP admin routes
- **WHEN** a client sends `GET /api/v1/tokens` or `POST /api/v1/repos/r1/drains` with a worker bearer token
- **THEN** `lotan-server` responds `403 Forbidden`

### Requirement: Hub dispatch HTTP+SSE API and dashboard views
`lotan-server` SHALL expose authenticated admin HTTP endpoints for hub-managed repositories (`GET /api/v1/repos`), shared drains (`GET|POST /api/v1/repos/{repoId}/drains`, `DELETE .../drains/{beadId}`, `POST .../drains/{beadId}/allow`), leases (`GET /api/v1/leases`, `POST /api/v1/leases/{leaseId}/abort`), and worker tokens (`GET|POST /api/v1/tokens`, `DELETE /api/v1/tokens/{tokenId}`), and SHALL publish `drains` and `leases` SSE updates on `/api/v1/events`. `hubui` SHALL display worker capabilities and free slots, repo-grouped shared drains and active leases with abort controls, and a `/tokens` management screen.

#### Scenario: Operator mints and revokes a worker token through the Hub API
- **WHEN** an authenticated admin posts to `POST /api/v1/tokens` with `{"name":"w1","repos":["org/repo-a"]}` and later calls `DELETE /api/v1/tokens/{tokenId}`
- **THEN** the mint response returns the raw token once (while `GET /api/v1/tokens` never returns raw secrets), and after revocation gRPC calls using that token fail with `Unauthenticated`

### Requirement: Hub `PaneDigest` gRPC RPC and HTTP relay returning SHA-256 screen hashes only
`HubService` SHALL expose an authenticated unary gRPC RPC `PaneDigest(PaneDigestRequest) returns (PaneDigestResponse)` relayed via `Request.pane_digest` (tag 16) and `Reply.pane_digest` (tag 17) over `Connect`, plus an authenticated HTTP route `GET /api/v1/clients/{clientId}/pane-digests`. Each `PaneScreenDigest` SHALL carry only `run_id`, `pane_id`, lowercase 64-hex `sha256` (empty when unreadable), and `pending_question`, never raw screen text.

#### Scenario: Authenticated `PaneDigest` returns SHA-256 hash without leaking screen text
- **WHEN** an authenticated caller invokes `HubService.PaneDigest` (or `GET /api/v1/clients/{clientId}/pane-digests`) for a live client whose active pane displays `"secret-output-line"`
- **THEN** the response carries `sha256` equal to the SHA-256 hex digest of `"secret-output-line"` and `pending_question`, and `"secret-output-line"` never appears on the wire

#### Scenario: Unauthenticated `PaneDigest` call is rejected
- **WHEN** a caller invokes `HubService.PaneDigest` without a valid bearer token while Hub authentication is enabled
- **THEN** `lotan-server` rejects the call with `codes.Unauthenticated` without contacting the client

### Requirement: Graceful `PaneDigest` downgrade for older conductors
When a conductor predating `Request.pane_digest` replies `ERROR_CODE_UNSUPPORTED`, `lotan-server` SHALL map it to gRPC `codes.Unimplemented` and HTTP `501 unsupported`, and the supervisor SHALL skip remote stall reaping for that client without failing ticks.

#### Scenario: Older conductor returns `Unimplemented` cleanly
- **WHEN** `lotan-server` relays `PaneDigest` to a conductor that predates `Request.pane_digest`
- **THEN** `HubService.PaneDigest` returns `codes.Unimplemented` (HTTP `501 unsupported`) and the supervisor skips remote stall reaping for that client while continuing other unblock actions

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

### Requirement: Distroless `lotan-server` container image with `git`, CA roots, and read-only rootfs contract

`cmd/lotan-server/Dockerfile` SHALL build on a digest-pinned distroless `cgr.dev/chainguard/git` base running as non-root `65532:65532` with `git` and system CA certificates and without `gh` or a shell. `lotan-server serve` SHALL run cleanly under a read-only root filesystem with writable workspace and temp directories and with `HOME` unset or `/`. Renovate SHALL track the Dockerfile base digest, and PR CI SHALL build and smoke-test the container image.

#### Scenario: Container image serves healthz under read-only rootfs with empty `HOME`

- **WHEN** the built `lotan-server` container image runs with a read-only root filesystem, dropped capabilities, writable workspace and temp mounts, and empty `HOME`
- **THEN** it runs as UID/GID `65532:65532`, provides `git`, lacks `/bin/sh` and `gh`, and answers `GET /healthz` with `200 ok`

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

### Requirement: Optional OpenID Connect sign-in for people
`lotan-server` SHALL support browser sign-in through a configured OpenID Connect provider and SHALL create a session only for a verified
identity whose groups map to a role. Without that configuration it SHALL serve no OIDC route.

#### Scenario: A mapped user signs in
- **WHEN** a user in a group mapped to `operator` completes sign-in
- **THEN** the hub creates an `operator` session and returns the browser to the page it started from

#### Scenario: Return address is not allowed
- **WHEN** sign-in was started with a return address that is neither a path on the hub nor a page on an allowed origin
- **THEN** the browser is returned to the hub's root

#### Scenario: Hub served under two hosts
- **WHEN** a person signs in on one of two configured hosts
- **THEN** the callback and the session use that host

#### Scenario: An unmapped user is refused
- **WHEN** a user in no mapped group completes sign-in with the provider
- **THEN** no session is created and the hub says that the account has no access

#### Scenario: A forged response is refused
- **WHEN** the callback carries a wrong state, nonce, issuer, audience or signature
- **THEN** no session is created

#### Scenario: Required second factor is missing
- **WHEN** a user mapped to a role that requires a second factor signs in without one
- **THEN** no session is created

#### Scenario: Unfinished sign-ins do not block others
- **WHEN** any number of sign-ins are started and never finished
- **THEN** a later sign-in still completes

#### Scenario: A finished sign-in is not accepted twice
- **WHEN** a callback that already signed someone in is presented again
- **THEN** no session is created

### Requirement: Human roles are denied by default
A `viewer` or `operator` session SHALL be allowed only the routes classified for that role. An unclassified route SHALL be allowed only to
`admin`.

#### Scenario: Viewer attempts a change
- **WHEN** a `viewer` session sends any state-changing request
- **THEN** the hub answers `403` and changes nothing

#### Scenario: Operator attempts an administrative action
- **WHEN** an `operator` session tries to mint a token or attach to a terminal
- **THEN** the hub answers `403` and does neither

#### Scenario: Operator handles a supervisor escalation
- **WHEN** an `operator` session answers, resolves, parks or unparks a supervisor escalation
- **THEN** the hub relays it to the supervisor, and the same request from a `viewer` session is answered `403`
- **AND** an operator's answer reaches the supervisor marked non-authorizing, with the person and role stamped by the hub

### Requirement: Human sessions expire and can be revoked
Sign-in sessions SHALL end after a configured idle time and absolute time and SHALL be revocable by session or by person. The hub SHALL NOT
store a usable session id.

#### Scenario: An administrator revokes a person
- **WHEN** an administrator revokes all sessions of a person
- **THEN** that person's next request is answered `401`

### Requirement: Dangerous actions need a recent sign-in
Token administration, terminal start and attach, deploy, rollback, merge, waiver, approving any card (including approval of release
contents), supervisor messages and control, an admin's escalation answer, release-owner changes, bead edits (create, update, close),
release-run resume and release step confirm SHALL require a sign-in within a configured recent period for OIDC sessions.

#### Scenario: Stale sign-in
- **WHEN** an `admin` who signed in two hours ago starts a terminal
- **THEN** the hub answers `403` with `step-up-required` and starts nothing, and the action succeeds after signing in again

### Requirement: Cookie-authenticated changes are bound to an allowed origin
The hub SHALL refuse a cookie-authenticated state-changing request whose `Origin` is missing or is neither the request host nor an allowed
origin. Bearer-authenticated requests SHALL NOT need an `Origin`.

#### Scenario: Another site submits a request
- **WHEN** a page on an origin that is not allowed submits a change with the user's valid cookie
- **THEN** the hub answers `403` and changes nothing

#### Scenario: Command-line client is unaffected
- **WHEN** a client sends the same change with a bearer token and no `Origin`
- **THEN** the hub processes it as before

### Requirement: Human actions are audited by person
Every action by an OIDC session, and every sign-in, re-authentication, token change, terminal start or attach and use of the admin token in a
browser SHALL be recorded with who did it. An admin-token sign-in SHALL proceed, and log an error, when its audit row cannot be written.

#### Scenario: Operator action names the person
- **WHEN** a person signed in through OIDC answers an approval
- **THEN** the audit row holds `oidc:<username>` and their provider subject instead of `dashboard`

#### Scenario: A provider username imitates the hub
- **WHEN** a person whose provider username is `lotan-server` acts
- **THEN** the audit row holds `oidc:lotan-server`, which no hub or token actor can hold

### Requirement: The admin token remains a fallback
Signing in with the admin token SHALL keep working when OIDC is configured or the provider is unavailable.

#### Scenario: Provider outage
- **WHEN** the provider is unreachable and an operator signs in with the admin token
- **THEN** the session is created and the sign-in is audited

### Requirement: Clients can discover sign-in methods and version
`GET /api/v1/auth/methods` SHALL answer without authentication with the server version, available sign-in methods and capabilities, and
nothing else.

#### Scenario: Dashboard checks compatibility
- **WHEN** a signed-out dashboard requests the sign-in methods
- **THEN** it learns whether SSO is offered and which server version answers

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
