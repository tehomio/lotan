## ADDED Requirements

### Requirement: `lotan.hub.v1` gRPC service with Expand-phase `shachar.hub.v1` wire compatibility
The hub server binary SHALL be `lotan-server` (configured by `LOTAN_SERVER_*`, fallback `SHACHAR_SERVER_*` in Expand) exposing `lotan.hub.v1.HubService`. During Expand, `lotan-server` SHALL register both `/lotan.hub.v1.HubService/*` and `/shachar.hub.v1.HubService/*`, and clients SHALL fall back on `codes.Unimplemented`. In Contract, `proto/shachar/` and aliases SHALL be removed and minimum client version SHALL become `0.8.0`.

#### Scenario: Legacy `shachar` client registers against Expand-phase `lotan-server`
- **WHEN** a pre-rebrand client calls `/shachar.hub.v1.HubService/Register` against an Expand-phase `lotan-server`
- **THEN** the server authenticates and admits the client on the same registry as `lotan.hub.v1` clients

#### Scenario: Expand-phase `lotan` client connects to a legacy `shachar-server`
- **WHEN** an Expand-phase `lotan` client dials a legacy `shachar-server` that returns `Unimplemented` for `lotan.hub.v1.HubService/Register`
- **THEN** the client retries once over `shachar.hub.v1.HubService` and connects cleanly

### Requirement: Leading-`v` normalization in hub version admission
Hub version parsing and admission SHALL accept an optional leading `v` (normalizing `vX.Y.Z` identically to `X.Y.Z`) when ordering and admitting client release versions.

#### Scenario: `v`-prefixed and bare semver versions compare equal
- **WHEN** the hub evaluates admission for client version `"v0.8.0"` against minimum `"0.8.0"`
- **THEN** the client is admitted and orders equal to `"0.8.0"`

### Requirement: Browser session cookie, auto-start, machine-ID salt, and dashboard UI branding
`POST /api/v1/auth/session` SHALL set `lotan_session` (`lotan_session/v1`); during Expand, HTTP auth SHALL also accept legacy `shachar_session` and logout SHALL clear both. Auto-start SHALL launch `lotan-server` (fallback `shachar-server` in Expand) under the active home root. Client machine-ID hashing SHALL keep `"shachar-hub\x00"` in Expand and switch to `"lotan-hub\x00"` in Contract. Hub UI SHALL display `lotan hub` and `~/.lotan/server.token`.

#### Scenario: Existing `shachar_session` cookie stays authenticated during Expand
- **WHEN** a browser presents a valid `shachar_session` cookie to an Expand-phase `lotan-server`
- **THEN** `/api/v1/*` requests succeed until the user signs out (which clears both cookies) or Contract deploys
