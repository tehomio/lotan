## ADDED Requirements

### Requirement: Structured wake outcomes, consecutive-skip escalation, and host MCP health probes

`SupervisorAck` on `SupervisorConnect` SHALL carry optional `outcome` (`"ok"`, `"skipped"`, or `"degraded"`, with empty treated as `"ok"` for older runtimes) and bounded `reason`. `lotan-server` SHALL project `wakes_delivered`, `wakes_skipped`, and `wakes_dropped` counters on `SupervisorInfo`, SHALL escalate `supervisor-wake-skipped` after `N` (default `3`) consecutive skipped/degraded/dropped wakes for the same `(flow, target)`, and SHALL escalate `alert-watermark-stale` when an enabled alert source's watermark stops advancing beyond `watermark_stale_after`. On the supervisor host, `supervisorrun` SHALL periodically probe configured MCP servers and open/prune a `supervisor-mcp-unhealthy` level escalation on consecutive probe failures.

#### Scenario: Consecutive skipped wakes and unhealthy MCP server escalate deterministically

- **WHEN** a host MCP server fails consecutive health probes and the supervisor answers 3 consecutive alert wakes with `SupervisorAck{outcome: "skipped", reason: "mcp-server-unhealthy:zaphon"}`
- **THEN** `supervisorrun` opens `supervisor-mcp-unhealthy`, `GET /api/v1/supervisors` increments `wakes_skipped`, and `lotan-server` raises a `supervisor-wake-skipped` escalation
- **AND** once the MCP server recovers and the next wake returns `outcome: "ok"`, the escalation prunes and the consecutive-skip counter resets

### Requirement: Distributed hub lock serialization across leases and deploys

`lotan-server` SHALL persist TTL-backed mutual-exclusion locks in `hub_locks` keyed by `lock_key` across both `hubdispatch` leases (via `lock:<key>` bead labels) and `hubdeploy` adapters (via `lock_key`). At most one live lease or deploy job SHALL hold a given `lock_key` at a time; locks SHALL renew alongside `LeaseRenew`, release on lease/deploy completion or abort, and expire automatically if orphaned past `expires_at`. `GET /api/v1/locks` SHALL list live locks for `RoleAdmin` and scoped `RoleSupervisor`.

#### Scenario: Two Terraform beads carrying the same `lock:` label serialize cleanly

- **WHEN** two ready beads `B1` and `B2` both carry `lock:tf-homelab` alongside an unlocked bead `B3`
- **THEN** `hubdispatch` leases `B1` and `B3` concurrently while deferring `B2`, and a `POST /api/v1/repos/{repoId}/deploy` for an adapter with `lock_key = "tf-homelab"` returns HTTP `409 lock-held` until `B1`'s lease completes or expires

### Requirement: Timestamped hubstore migration registration without sequence collisions

`hubstore` SHALL keep `schema_migrations (version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)` unchanged and legacy sequential versions immutable, while registering all new migrations one-file-per-migration (`internal/hubstore/migration_<YYYYMMDDNN>_<slug>.go`) with `YYYYMMDDNN` integer versions executed in ascending version order. Duplicate or non-positive versions SHALL fail fast. The AST migration collision checker (`migrations_check.go`) SHALL scan all `internal/hubstore/migration*.go` files, validating both legacy sequential and `YYYYMMDDNN` integer versions for duplicates without requiring contiguity between timestamped versions.

#### Scenario: Parallel timestamped migrations apply in order and remain downgrade-safe

- **WHEN** two branches each add a distinct `migration_<YYYYMMDDNN>_<slug>.go` file
- **THEN** `hubstore` applies them in ascending integer order into existing `schema_migrations`, the AST detector reports zero collisions, and an older `lotan-server` binary continues to read `schema_migrations` without schema errors
