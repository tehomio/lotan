# lotan/web Specification Delta

## ADDED Requirements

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
