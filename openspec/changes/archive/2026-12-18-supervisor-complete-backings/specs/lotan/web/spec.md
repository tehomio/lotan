# lotan/web Specification Delta

## ADDED Requirements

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
