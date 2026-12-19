# lotan/web Specification Delta

## ADDED Requirements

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
