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

- Open records, oldest first, capped at 32 (evicted in `Store.Update`: sev3,
  then `answered`, then `parked`, then sev2, oldest first; a sev1 is never
  evicted, so only sev1 records exceed the cap). Resolve or dismiss moves the
  record to `RuntimeState.RecentlyClosed` (24 h, 32 entries, `closed_at`,
  `close_reason`); every close path (resolve, level prune, cleared cause,
  approval decided, answered question) goes through `closeEscalation`.
- Severity (`sev1|sev2|sev3`) is derived from facts by
  `supervisorflows.Classify` (at_risk, blocking, alert severity/state), stored
  with those facts on the record and re-derived on every write; a legacy record
  re-derives it on load, except that a fact-less legacy `needs_decision` record
  that is not Renovate's stays sev1 until a write gives it facts. A sev1 wake seeds even when `actionable` and never
  triages (`seedsEscalation`, `triageSeedDeadline`); a triaging record that
  becomes sev1 is promoted.
- One subject is open once: `seedEscalation`, `Record` and
  `upsertQuestionEscalation` merge into the open record with the same id or
  `supervisorflows.Subject` (a missing repo matches any). A worker question
  (`question`/`worker-question`) keys `Subject` on `<repo>|question|<target>`
  so it never merges into an unrelated bead or epic escalation and preserves
  its own text. A merged wake's dedup
  key goes to `MergedKeys`, which the level prune treats as emitted too; the
  open record takes the new state only when `supervisorflows.Worse`; a parked
  record that gets worse reopens `needs_decision` with `what_changed`.
- Answer memory: `EscalationStore.Answer` (CLI `escalation answer`, hub
  command oneof 9 via `Dispatcher.AnswerEscalation`, which also forwards the
  text to the LLM) marks the record `answered` and stores
  `RuntimeState.Answers[subject]` (snapshot, cause, optional chore bead, 30 d,
  128 entries). A wake on a remembered subject that is not worse is quiet (log
  line, no record change, no LLM wake); a worse one reopens `needs_decision`
  with `what_changed` and one wake tagged `[worsened]`. `Record` on a
  remembered subject with no open record creates it `answered`. The memory
  survives a dismissal; `Resolve(..., causeGone=true)` and a cleared cause
  forget it.
- A local flow's `FlowReport.Cleared` causes close (cause_gone) the open
  records with that cause raised by the same flow or by the supervisor (no
  flow). An entry marked `supervisorflows.QuietCleared` (an alert quiet past
  its window) closes no sev1, runner- or hub-side (`ClosesOnClear`).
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
- Seeding leaves an existing record's text untouched (it may only worsen its state), so the supervisor's diagnosis and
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
  It also resolves a duplicate of a pending hub approval card (same repo and
  PR; never a sev1 or owner-decision escalation, which a bead mentioning its PR
  or closeout epic never parks either), a
  `workflow:<name>` cause whose latest default-branch run of that workflow
  passed after the record's `created_at`, and
  (`PruneCleared`) every cause a hub flow run or alert webhook batch reported
  cleared; it stamps every escalation it leaves open checked. The hub counts
  needs-you for a checked (or 15 s grace) unanswered sev1 alert OR owner-only
  decision (`supervisorflows.IsOwnerDecisionKind`: `worker-question`,
  `parked-needs-human`, `blocker-held`, `owner-decision`) — shown once with
  its own text and closed when answered or its cause clears; severity stays
  strictly for alerts. A new or worsened candidate is checked at once
  (`CheckOne`).
- `approval-decided` wakes never seed; they close the records about the
  decided card, its target, or its bead.
- The id is hex-safe and the only escalation datum allowed outside the
  untrusted envelope (wake line, bootstrap prompt, operator message). Target,
  summary, parked reason, resume condition and every supervisor-written field
  stay untrusted (including the answer text); `DefaultBootstrapPrompt` lists
  triaging, sev1, digest (non-sev1 and answered) and parked IDs separately, and the supervisor reads fields with `lotan supervisor escalation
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
2. Lifetime mirrors wake dedup, except for answered subjects: a dismissed
   card returns on a recurrence or a runner restart unless the operator
   answered its subject, whose answer memory keeps it quiet until its state is
   worse, its cause is gone, or 30 days pass. (Replaces the former "no
   tombstone" rule.)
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

Additive only: `escalations`, `recently_closed`, `answers` and the new record
fields are optional (`schema_version` stays 1; an older binary ignores them and
drops them on its next write). Non-goals: resolved history beyond 24 hours,
escalations for non-flow anomalies, auto-close for self-deduping flows beyond
the hub's bead/PR stale reconciler.
