# lotan/admission Specification Delta

## ADDED Requirements

### Requirement: Centralized hub bead dispatch and capability-aware routing
For shared remote Dolt repositories managed by `lotan-server`, the hub SHALL group workers by canonical cross-host `hub_repo_id` (normalized `owner/repo` or static config ID) and own the shared drain list, bead selection, and Dolt claiming. The hub SHALL route ready drained beads only to live worker-mode clients authorized for that repository with free slots whose advertised capabilities (harnesses, providers, models, OS, arch, and worker tags) satisfy the bead's requirements, enforcing at most one active lease per `(hub_repo_id, bead_id)`.

#### Scenario: Bead with capability requirement routes only to matching worker
- **WHEN** a drained bead carries `os:darwin` and two live workers have free slots (`worker-linux` with `os=linux`, `worker-mac` with `os=darwin`)
- **THEN** `lotan-server` leases and pushes `DispatchLease` exclusively to `worker-mac`

#### Scenario: Single active lease exclusivity per bead
- **WHEN** a bead already has a `pending_ack` or `active` lease in the hub store
- **THEN** subsequent dispatch ticks do not claim or lease that bead to another worker until the existing lease is released or expired

### Requirement: Lease TTL expiry, handoff release, and stale-worker fencing
Each dispatched bead SHALL carry a configurable lease TTL (default `5m`) and a monotonically increasing `fencing_token`. If the owning worker fails to renew before `expires_at`, the hub SHALL expire the lease, release the bead in Dolt with a handoff note, and make it eligible for re-dispatch to another eligible worker with an incremented `fencing_token`. If the previous worker later reconnects or attempts renewal, the hub SHALL instruct it to abort the stale lease without mutating Dolt.

#### Scenario: Crashed worker's lease expires and re-dispatches with fencing
- **WHEN** `worker-a` holds an active lease with `fencing_token = 1`, disconnects, and `lease_ttl` elapses without renewal
- **THEN** `lotan-server` marks lease 1 `expired`, releases the bead in Dolt with a `[hub-lease-expired]` handoff note, dispatches the bead to `worker-b` with `fencing_token = 2`, and sends `AbortLease` to `worker-a` upon reconnect

### Requirement: Explicit hub-worker mode without split-brain fallback
A `lotan loop` running in `[server] mode = "worker"` SHALL execute only hub-dispatched leases and SHALL NEVER fall back to local bead selection, local Dolt claiming, or local epic closeout when `lotan-server` is unreachable. Standalone loops (`mode = "standalone"`) SHALL remain unchanged.

#### Scenario: Hub outage does not cause worker-mode local claiming
- **WHEN** a worker-mode `lotan loop` loses connectivity to `lotan-server` while ready beads exist in Dolt
- **THEN** the worker finishes any active leased panes, buffers lease completion reports for reconnect, and issues zero local `Ready` or `Claim` calls

### Requirement: Server-side epic closeout for hub-managed repositories
`lotan-server` SHALL execute epic closeout (integration PR creation/tracking, release-gate confirmation, OpenSpec active-change verification, and bottom-up Dolt epic closing) directly from server-managed git mirrors using configured forge credentials, eliminating multi-worker closeout races.

#### Scenario: Hub closes a finished drained epic once its integration PR and release gate pass
- **WHEN** all children of a hub-drained epic are closed and its integration PR has merged with release confirmation
- **THEN** `lotan-server` closes the epic in Dolt, removes the completed drain entry, and broadcasts the updated drain state
