# shachar/web Specification Delta

## ADDED Requirements

### Requirement: `shachar-server` loopback default, bearer authentication, and legacy opt-in
`shachar-server serve` SHALL default `--listen` to `127.0.0.1:7420` and enforce per-user bearer auth backed by a `0600` token file (default `~/.shachar/server.token`, auto-generated with 32 random bytes if absent). All `/api/v1/*` routes (except `/api/v1/auth/session` and `/healthz`) and `HubService` gRPC RPCs SHALL require a constant-time-verified bearer token or `HttpOnly; SameSite=Strict` cookie (`Secure` when `r.TLS != nil`) unless `--insecure-no-auth` is passed.

#### Scenario: Unauthenticated API and gRPC requests are rejected by default
- **WHEN** `shachar-server serve` runs without `--insecure-no-auth` and receives an HTTP request to `GET /api/v1/clients` or a gRPC `Register` call with no bearer token or cookie
- **THEN** the server responds `401 Unauthorized` on HTTP and `codes.Unauthenticated` on gRPC

#### Scenario: Browser authenticates via session cookie without token in URL query
- **WHEN** the Hub UI posts the token to `POST /api/v1/auth/session`
- **THEN** the server sets an `HttpOnly; SameSite=Strict` cookie (`Secure` gated on `r.TLS != nil`) and subsequent `fetch`, SSE (`/api/v1/events`), and WebSocket attach requests succeed

#### Scenario: Explicit `--insecure-no-auth` preserves legacy homelab access
- **WHEN** `shachar-server serve --listen :7420 --insecure-no-auth` starts
- **THEN** it logs a startup warning and accepts unauthenticated HTTP API and gRPC client connections

### Requirement: WebSocket `Origin` guard before terminal attach
`GET /api/v1/clients/{clientId}/terminals/attach` SHALL validate authentication and check that the HTTP `Origin` header has scheme `http` or `https` and matches the request `Host` (or an explicit `--allowed-origins` entry) BEFORE invoking `OpenTerminal` or upgrading to WebSocket.

#### Scenario: Cross-origin WebSocket attach is refused before spawning a terminal stream
- **WHEN** an attacker page sends a WebSocket upgrade request to `/api/v1/clients/<id>/terminals/attach` with `Origin: http://evil.example` or no `Origin` header
- **THEN** `shachar-server` responds `403 Forbidden` and does NOT invoke `OpenTerminal` on the connected client
