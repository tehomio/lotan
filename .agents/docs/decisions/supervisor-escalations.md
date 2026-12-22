# Supervisor escalations live in the runtime state

## Decision

A condition the managed supervisor hands to the operator is a structured
escalation record in `runtime-state.json` (`RuntimeState.Escalations`), not
prose in the wake log. The runner seeds one for every flow wake whose severity
is not `actionable` (`escalate`, plus `approval` wakes, which have no approval
card), keyed by `EscalationID(dedup_key)`. The supervisor enriches or raises
records with `lotan supervisor escalation record|update|park|unpark|resolve`
(`supervisorrun.EscalationStore`), which write the store under its flock; the
Hub sees them on the existing `SupervisorConnect` state push and relays
`resolve`, `park`, and `unpark` commands without waking the runner.

- Open records only, oldest first, capped at 32 (evicted in `Store.Update`,
  preferring oldest `parked` records before active `needs_decision` ones).
  Resolve or dismiss deletes the record, with no tombstone; it returns only when
  the flow wakes the LLM for that key again.
- Each record carries an additive `disposition` (`needs_decision` default/empty
  or `parked`, plus optional `parked_reason`, `resume_condition`, and
  `parked_at`). `Park` and `Unpark` write the store directly with zero LLM
  turns; `Record` upserts, `Update`, and `seedEscalation` preserve existing
  parked state.
- A judgeable server wake (`supervisorrun.JudgeableWakeKinds`) seeds
  `triaging` (hidden from `ActiveEscalations` and the operator) with a
  delivery-anchored deadline; it fails open to `needs_decision` on timeout,
  undelivered wake or harness down, and `ExtendTriage` moves the deadline once.
  A headless runner's question hand-off is a `needs_decision` record (flow
  `question`, kind `worker-question`) resolved with the question.
- Seeding leaves an existing record untouched, so the supervisor's diagnosis and
  parked disposition survive a restart re-wake.
- A kind a flow re-emits on every tick is *tracked* when its flow lists it in
  `supervisorflows.LevelFlow.LevelKinds`. After a successful run, the runner
  removes tracked records (including parked ones) of that flow whose dedup key
  is not in `FlowReport.Emitted`; a failed run changes nothing, and a record
  of a repository in `FlowReport.Unobserved` (or every record, when `""` is
  in it: e.g. a rate-limit backoff) is kept. A flow reports such a gap with
  `Env.Unobserved` instead of failing its tick.
- Hub-run flows (thin mode) prune hub-side: after a successful run of a
  `LevelFlow`, `hubsupervisor.Host` resolves (over `SupervisorConnect`) the
  open escalations of that flow's level kinds, in a hub repository, whose key
  the run no longer emitted (or, with no repository, of the hub-wide `vault`
  flow), skipping what the run did not observe; seeded server-wake records are never `tracked`
  runner-side. `hubsupervisor.StaleReconciler` also resolves records whose
  bead closed or PR merged/closed, and parks (`auto: superseded by active fix
  bead <id>`) those an active fix bead drains, unparking only its own parks.
- `approval-decided` wakes never seed; they close the records about the
  decided card, its target, or its bead.
- The id is hex-safe and the only escalation datum allowed outside the
  untrusted envelope (wake line, bootstrap prompt, operator message). Target,
  summary, parked reason, resume condition and every supervisor-written field
  stay untrusted; `DefaultBootstrapPrompt` lists active and parked IDs
  separately, and the supervisor reads fields with `lotan supervisor escalation
  list --json`.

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
escalations for non-flow anomalies, auto-close for self-deduping flows beyond
the hub's bead/PR stale reconciler.
