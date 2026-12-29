# lotan/web/hub-api-and-auth Specification

## Purpose
`lotan-server` loopback/bearer authentication, OIDC human sign-in and session RBAC, Origin guards, `lotan.hub.v1` gRPC/HTTP/SSE relays, persistent hub store, `PaneDigest`, and the distroless container contract.

## Requirements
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

### Requirement: Distroless `lotan-server` container image with `git`, CA roots, and read-only rootfs contract

`cmd/lotan-server/Dockerfile` SHALL build on a digest-pinned distroless `cgr.dev/chainguard/git` base running as non-root `65532:65532` with `git` and system CA certificates and without `gh` or a shell. `lotan-server serve` SHALL run cleanly under a read-only root filesystem with writable workspace and temp directories and with `HOME` unset or `/`. Renovate SHALL track the Dockerfile base digest, and PR CI SHALL build and smoke-test the container image.

#### Scenario: Container image serves healthz under read-only rootfs with empty `HOME`

- **WHEN** the built `lotan-server` container image runs with a read-only root filesystem, dropped capabilities, writable workspace and temp mounts, and empty `HOME`
- **THEN** it runs as UID/GID `65532:65532`, provides `git`, lacks `/bin/sh` and `gh`, and answers `GET /healthz` with `200 ok`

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
