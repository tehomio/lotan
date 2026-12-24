# lotan/web Specification

## ADDED Requirements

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

### Requirement: Human sessions expire and can be revoked
Sign-in sessions SHALL end after a configured idle time and absolute time and SHALL be revocable by session or by person. The hub SHALL NOT
store a usable session id.

#### Scenario: An administrator revokes a person
- **WHEN** an administrator revokes all sessions of a person
- **THEN** that person's next request is answered `401`

### Requirement: Dangerous actions need a recent sign-in
Token administration, terminal start and attach, deploy, rollback, merge, waiver and dangerous approval SHALL require a sign-in within a
configured recent period for OIDC sessions.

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
browser SHALL be recorded with who did it.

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

## MODIFIED Requirements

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
