# lotan/admission/research-and-hub Specification

## Purpose
Research request eligibility, admission priority, bounds, and enrollment, plus centralized hub bead dispatch, capability-aware routing, lease TTL fencing, and hub-worker mode.

## Requirements
### Requirement: Research eligibility predicate

One predicate SHALL decide research eligibility, on a fresh tracker read, at request time (console) and at dispatch time (scheduler). It SHALL check, in this order: status `open` or `blocked`; carries `needs-spec`; not a molecule bead; no active run; no pending research request; no Research root, open or closed, names it as goal bead; a registered fleet serves its domain label. It SHALL return the first failing check's reason.

#### Scenario: Not open or blocked

- **WHEN** the bead is `in_progress`
- **THEN** the predicate refuses with `is not open or blocked (status "in_progress")`

### Requirement: Eligibility refusal reasons

The reasons SHALL be, for each check in order: `is not open or blocked (status "<status>")`, `does not carry needs-spec`, `is a molecule bead`, `already has a run`, `already has a pending research request`, `already has a Research root`, `carries no domain label a registered fleet serves`.

#### Scenario: Published Research

- **WHEN** a closed Research root carries the bead as its goal bead
- **THEN** the predicate refuses with `already has a Research root`

### Requirement: Epics, blocked status and the owning fleet

The predicate SHALL NOT refuse an epic for being an epic, nor a `needs-spec` bead whose tracker status is `blocked`. The owning fleet of an eligible bead SHALL be the first registered domain, in sorted order, that the bead's domain label matches.

#### Scenario: Blocked status is eligible

- **WHEN** a `needs-spec` bead with tracker status `blocked` in a registered domain, with no run, request or root, is checked
- **THEN** the predicate admits it

#### Scenario: Epic is eligible

- **WHEN** an open `needs-spec` epic in a registered domain, with no run, request or root, is checked
- **THEN** the predicate admits it

### Requirement: Research requests are admitted first

A pending `research.requested` whose domain a fleet selects SHALL be admitted by that fleet on its tick, in journal order, ahead of backlog selection and ahead of drain selection. For that one bead it SHALL be exempt from the `needs-spec` veto, the other parking-label vetoes, focus membership and the priority cutoff.

#### Scenario: Dispatch under a drain

- **WHEN** a drain is active and a research request for a bead in this fleet's domain is pending
- **THEN** the tick spawns the research pane for that bead first, then selects drain candidates with the remaining budget

#### Scenario: Another fleet's request

- **WHEN** a pending request names a domain this fleet does not select
- **THEN** this fleet's tick leaves it pending and journals nothing about it

### Requirement: Research requests stay bounded

A research request SHALL consume free pane slots and `max_spawns_per_tick`, which it shares with ordinary selection in the same tick. It SHALL be held by the usage throttle (a halted or reduced pane budget), the memory-pressure hold, `never_unattended`, and the worker-command and worktree guardrails. A request that is held, or whose start fails, SHALL stay pending for a later tick.

#### Scenario: Budget

- **WHEN** `max_spawns_per_tick = 1` and a research request is pending
- **THEN** only the research pane is spawned that tick

### Requirement: Research requests are re-checked at dispatch

At dispatch the fleet SHALL re-apply the research eligibility predicate. A request that no longer passes SHALL be withdrawn with `research.withdrawn{bead, domain, reason}` carrying the predicate's reason, and nothing SHALL be claimed.

#### Scenario: Withdrawn

- **WHEN** the requested bead was closed before the tick
- **THEN** `research.withdrawn` is journaled with reason `is not open or blocked (status "closed")` and nothing is claimed

### Requirement: Research eligibility needs only a registered fleet

In drains mode, and always after the contract phase, the scheduler-side Research eligibility predicate SHALL keep checks one to six of the Research eligibility predicate and SHALL replace the owning-fleet check with: a fleet is registered. A bead SHALL NOT be refused for carrying no domain label.

#### Scenario: No domain label
- **WHEN** a needs-spec bead with no domain label is dispatched for Research in drains mode
- **THEN** it is eligible

### Requirement: Accepted Research epics enroll safely and idempotently

Research auto-drain enrollment SHALL apply only under `handoff=planning-pr` when not opted out at `approval`, for `initial` and `amendment` modes, serialized under host `focus.lock`. Already-drained epics (preserving ceilings, notes, and allowances) and epics under an active parent drain SHALL be silent no-ops; contained-drain overlaps and childless epics SHALL warn and skip; failures SHALL warn with the manual `lotan drain add <epic>` command without failing publish.

#### Scenario: Amendment on an already-drained epic with a ceiling
- **WHEN** epic E is already an active drain with priority ceiling P1 and Research publishes an amendment to E under `handoff=planning-pr`
- **THEN** enrollment is a no-op, no `focus.set` event is journaled, and E keeps its P1 ceiling, note, and allowances

#### Scenario: Sub-epic published beneath an active parent drain
- **WHEN** epic P is already an active drain and Research publishes child epic C beneath P under `handoff=planning-pr`
- **THEN** enrollment is a no-op and no `focus.set` event is journaled

#### Scenario: Epic containing an active sub-epic drain is skipped with a warning
- **WHEN** sub-epic C is already an active drain and Research publishes ancestor epic P containing C under `handoff=planning-pr`
- **THEN** P is not added, C remains active unchanged, and a warning names C

#### Scenario: Childless epic is skipped with a warning
- **WHEN** Research publishes an epic E with zero unfinished non-epic descendants under `handoff=planning-pr`
- **THEN** E is not added to the drain list and a warning is emitted

#### Scenario: Non-planning-pr handoff or approval opt-out skips auto-drain
- **WHEN** Research publishes under `handoff=branch` or `handoff=local-copy`, or the requester opted out at `approval`
- **THEN** the epic is not added to the drain list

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
