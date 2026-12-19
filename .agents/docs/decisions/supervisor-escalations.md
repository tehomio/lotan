# Supervisor escalations live in the runtime state

## Decision

A condition the managed supervisor hands to the operator is a structured
escalation record in `runtime-state.json` (`RuntimeState.Escalations`), not
prose in the wake log. The runner seeds one for every flow wake whose severity
is not `actionable` (`escalate`, plus `approval` wakes, which have no approval
card), keyed by `EscalationID(dedup_key)`. The supervisor enriches or raises
records with `lotan supervisor escalation record|update|resolve`
(`supervisorrun.EscalationStore`), which write the store under its flock; the
Hub sees them on the existing `SupervisorConnect` state push and relays one
`resolve` command.

- Open records only, oldest first, capped at 32 (oldest `created_at` evicted in
  `Store.Update`). Resolve or dismiss deletes the record, with no tombstone; it
  returns only when the flow wakes the LLM for that key again.
- Seeding leaves an existing record untouched, so the supervisor's diagnosis
  survives a restart re-wake.
- A kind a flow re-emits on every tick is *tracked* when its flow lists it in
  `supervisorflows.LevelFlow.LevelKinds`. After a successful run, the runner
  removes tracked records of that flow whose dedup key is not in
  `FlowReport.Emitted`; a failed run changes nothing.
- The id is hex-safe and the only escalation datum allowed outside the
  untrusted envelope (wake line, bootstrap prompt, operator message). Target,
  summary and every supervisor-written field stay untrusted; the supervisor
  reads them with `lotan supervisor escalation list --json`.

## Rejected routes

- **Hub-owned store** (hubstore table and POST API): needs a schema and
  migration, gives the hub no pruning signal (flows run in the runner), the
  harness has no hub credentials, and it is dead with `[server] enabled =
  false`. Preferable only if escalations must outlive the supervisor host or
  need hub-side history.
- **`PendingApprovals` with a new kind**: would open approve/reject prompt panes
  and block session recycle for long-lived items, and has no diagnosis or action
  shape. Preferable only for strict yes/no decisions a flow resumes on.
- **UI-derived from the wake log and `fleet.attention`**: no diagnosis, a
  volatile transcript and string parsing. A stopgap only.
- **LLM-only recording**: visibility would depend on prompt compliance and
  there is no stable key to prune on.

## Assumptions (a wrong one forces a redesign)

1. Seeding every non-`actionable` wake is right; restricting to `escalate` is
   one condition in `onFlowResult`.
2. Lifetime mirrors wake dedup: no tombstone; a dismissed card returns on a
   recurrence or a runner restart.
3. `unblock`, `closeout` and `deploy` re-emit their level kinds every tick while
   the condition holds. **Invariant: a kind a flow re-emits every tick must be
   added to that flow's `LevelKinds`**, or its record never closes
   automatically; a self-deduping kind must not be, or it closes the moment the
   next tick stays quiet.
4. One `runtime-state.json` per host user, and the harness shares `HOME`, so a
   CLI write is seen by `Feed.Watch` and pushed to the Hub.
5. The unblock wake's `facts.client` is the Hub client id whenever the loop has
   one; otherwise the UI offers no Clear exhaustion.

## Consequences

Additive only: `escalations` is optional (`schema_version` stays 1; an older
binary ignores it and drops it on its next write). Non-goals: resolved history,
escalations for non-flow anomalies, auto-close for self-deduping flows.
