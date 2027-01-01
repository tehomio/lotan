// Package events holds the event vocabulary written to a run's JSONL
// journal.
//
// The journal is the *only* durable state the scheduler keeps: every field
// of the scheduler's run state is folded out of these events. That is what
// makes recovery a non-feature — a restarted scheduler replays the journals
// and knows everything the dead one did.
//
// Names are `<subject>.<past-tense-fact>`. Add events; never repurpose one,
// or old journals start meaning something new.
package events

import (
	"sort"
	"strings"
)

// Actor constants: who wrote a journal line. The string values are
// written to the journal as is.
const (
	ActorScheduler = "scheduler"
	ActorWorker    = "worker"
	ActorHuman     = "human"
)

// --- scheduler-side facts ---------------------------------------------
const (
	RunClaimed       = "run.claimed"
	RunWorktreeReady = "run.worktree_ready"
	RunSpawned       = "run.spawned"
	RunAdopted       = "run.adopted"

	// RunAttributed is the scheduler naming itself the owner of a run: this
	// run belongs to the fleet serving `domain`, and no other scheduler
	// sharing the state directory may mark it lost, revive it, reap it,
	// retitle its pane — or, the dead-worker phase being ownership-gated the
	// same way, release the run and block its bead.
	//
	// Distinct from RunAdopted, which marries a run to a *pane* —
	// attribution names an *owner*. A run can be adopted without being
	// attributed (a journal written before this event existed) or
	// attributed with no live pane at all.
	RunAttributed = "run.attributed"

	RunLost    = "run.lost"
	RunRevived = "run.revived"
	RunPRState = "run.pr_state"

	// RunBeadClosed is `bd` confirming the run's bead is closed — the signal
	// to cull the pane. The pane's own agent closes it; the scheduler only
	// observes.
	RunBeadClosed = "run.bead_closed"

	RunReaped   = "run.reaped"
	RunArchived = "run.archived"
	RunReleased = "run.released"

	// RunBlocked: the run cannot proceed because its bead has an open
	// blocking dependency. Written by the pane's own agent the moment it
	// discovers it, and independently by the scheduler when `bd` says so —
	// an agent that dies without reporting must not leave the fact
	// undiscovered. Not a lifecycle: a blocked run still holds its pane and
	// its claim, it just has nothing it can legally do next.
	//
	// Data may carry the optional boolean off_workflow
	// (RunBlockedOffWorkflowKey), written only by the scheduler: true marks a block for a Build run that left its workflow
	// ("Off-workflow detection reads the whole run"); absent means false.
	RunBlocked = "run.blocked"

	// RunUnblocked: the block is gone — the blocker closed, the dependency
	// was dropped, or a human cleared it by hand. The escape hatch that
	// keeps a marker from becoming permanent.
	RunUnblocked = "run.unblocked"

	// RunExhausted: the run gave up short of its goal and nothing will move
	// it on its own — a bounded loop ran out of rounds, or it hit a fork it
	// had no grant to resolve. The third sibling of RunBlocked and
	// InputRequested, and distinct from both: no answer helps (unlike a
	// question) and no bead landing helps (unlike a block) — a person has to
	// look at what it reported. Written by the pane's own agent as its last
	// act, and on behalf of an agent that signed off with a bead it never
	// closed. A spawn-budget exhaustion carries step, persona,
	// budget_seconds and elapsed_seconds.
	RunExhausted = "run.exhausted"

	// RunResumed: the exhaustion was dealt with — the underlying problem
	// fixed, or a human judged the run worth another go. The escape hatch,
	// so a run that gave up once is not barred from a pane forever.
	RunResumed = "run.resumed"

	// RunStalled is the scheduler's own inference, made from OUTSIDE the
	// pane: the agent in there has stopped doing anything. Unlike
	// RunBlocked and RunExhausted — and unlike InputRequested — NOBODY
	// reported this, and nobody could: an agent frozen at a prompt is not
	// running, so the one thing it cannot do is say so. Written only by the
	// scheduler, only for a run whose pane has both gone quiet in this
	// journal and stopped repainting.
	RunStalled = "run.stalled"

	// RunRespawned: a persona spawn whose wall-clock budget expired was
	// re-spawned once, by the pane or by the scheduler backstop. Data: run,
	// step, persona, budget_seconds, elapsed_seconds, by (pane|scheduler). The
	// scheduler's worker-health watchdog also writes it, with by "watchdog",
	// when it ends the pane of a crashed or unresponsive worker for revive to
	// replace: run, by, state (crashed|unresponsive), reason, quiet_seconds,
	// replacement (1-based count in the current episode), max_replacements.
	RunRespawned = "run.respawned"

	// RunSummary: one terminal summary of a Build run (lotan-build or
	// lotan-build-direct) carrying its lane and packages, written by the
	// scheduler when the run ends. Data: run, formula, lane, outcome,
	// wall_clock_seconds, step_durations (map step -> seconds), stalls,
	// lost, respawns, adherence. adherence is the run's orchestration
	// adherence score as a map ("Orchestration adherence score is recorded
	// on the run summary").
	RunSummary = "run.summary"

	// RunRecord: the compact header of a finished run's performance record,
	// written by the scheduler (actor scheduler) once the run's record.json
	// exists. Data is the header only, under exactly the RunRecord*Key keys:
	// schema_version (int, 1), workflow (research|build|deploy), lane
	// (direct|single|multi|unknown; empty for research and deploy), outcome
	// (string), the six wall-time numbers wall_seconds, human_wait_seconds,
	// ci_merge_wait_seconds, scheduler_overhead_seconds, agent_active_seconds
	// and unattributed_seconds (a class the fold left null is omitted, never
	// zero-filled), fingerprint (12 lowercase hex, composite12) and file
	// (always RunRecordFileName). No other key: never a token row, step row,
	// finding text or id list; the record file carries those.
	RunRecord = "run.record"

	// RunReviewFindings: a count-only sample of a run's review findings,
	// written by the scheduler (actor scheduler). Data: counts (object from
	// "<source>:<severity>" to an int >= 0; for this event only the keys
	// RunReviewFindingsBuildMustFix, RunReviewFindingsBuildShouldFix and
	// RunReviewFindingsBuildNit) and rounds (int >= 0, the review disposition
	// rounds the ledger records). Never a finding id or text.
	RunReviewFindings = "run.review_findings"

	// RunUnstalled: the pane is moving again, or something somebody
	// actually reported now explains the silence. The escape hatch, so an
	// inference can never become a permanent marker.
	RunUnstalled = "run.unstalled"

	// RunMemoryWedged: the pane's memory ceiling has become arithmetically
	// unsatisfiable. Swap is forbidden for its scope and the memory that
	// cannot be reclaimed without swap — anonymous AND shared, which is the
	// part that surprises — already meets MemoryHigh on its own, so no amount
	// of reclaim brings it under. The kernel throttles it in
	// __mem_cgroup_handle_over_high indefinitely and it never dies, because
	// memory.high does not kill.
	//
	// Written by the SCHEDULER, like RunStalled and unlike anything in
	// WorkerEvents. It must never join that set: it is what resets the
	// silent-pane clock, and a scheduler observation counting as the pane
	// proving itself alive would stop the stall detector firing on the very
	// wedge this event exists to explain.
	RunMemoryWedged = "run.memory_wedged"

	// RunMemoryRecovered: the scope can satisfy its ceiling again, or stopped
	// being observable as unable to. The escape hatch, on the same principle
	// as RunUnstalled — a measurement must never become a permanent marker.
	RunMemoryRecovered = "run.memory_recovered"

	// RunHandoffStuck: a forced usage-throttle handoff is pending on a present
	// pane the scheduler never closes (kind "not-worker-pane" | "home-pane");
	// data {kind, reason, pane_id, tab}. Written by the SCHEDULER, edge-
	// triggered: once per episode, again only when the kind changes. Like
	// RunMemoryWedged it must never join WorkerEvents: a scheduler observation
	// is not the pane proving itself alive.
	RunHandoffStuck = "run.handoff_stuck"

	// RunHandoffUnstuck: the retraction of RunHandoffStuck; data {reason}.
	RunHandoffUnstuck = "run.handoff_unstuck"
	// RunParked: a blocked or exhausted run was flagged and taken out of the pane pool — the bead
	// stays in_progress with branch and worktree kept and was flagged for a person (a comment, and
	// the follow-up label unless it already carried it). The pane cull is attempted
	// (terminate-first) and may be refused, e.g. the home pane or a pane outside the worker tabs.
	// Data {label, label_pending, reason, node, blocked_by}, and optional human_gate {kind, action, blockers}:
	// kind is one of needs-spec, excluded-label, outside-focus, exhausted, unnamed-block, strand;
	// blockers is a list of bead ids. Absent means the park is not human-gated, so a record written
	// before it existed folds unchanged. label is "" when the scheduler did not claim
	// it. label_pending is true when label is non-empty: the record is journaled BEFORE bd label
	// add, so the journal owns the label even if the add then fails or the process dies;
	// run.park_labeled confirms the add. A record without label_pending (written before it existed)
	// means the label was already added.
	// Written by the SCHEDULER, once per parking episode; must never join WorkerEvents.
	RunParked = "run.parked"
	// RunUnparked: the parking episode ended — the run resumed in a pane, or its bead was handed
	// back or its journal archived — and the scheduler removed the label if it added one.
	// Data {label}; label is "" when the scheduler had no label of its own to remove. A label
	// journaled as pending that bd never added is still named here: the removal ran, and bd
	// treats removing an absent label as success. Written by the SCHEDULER; must never join WorkerEvents.
	RunUnparked = "run.unparked"
	// RunParkLabeled: bd added the label a run.parked record journaled as pending (label_pending). Data
	// {label}. Written by the SCHEDULER after the add succeeds, at most once per parking episode (a
	// crash between the add and this record re-runs the idempotent add, then writes it once); must
	// never join WorkerEvents.
	RunParkLabeled = "run.park_labeled"
	// RunHumanAlerted: the scheduler surfaced a human-gated park on the home pane. Data {run_id,
	// parked_at, channel}; channel is "home_pane"; parked_at is the TS of the run.parked record that
	// opened the episode. Written by the SCHEDULER, at most once per parking episode (keyed by
	// parked_at); must never join WorkerEvents.
	RunHumanAlerted = "run.human_alerted"
	// RunBlockerCommented: the scheduler commented on a blocker bead of a human-gated park. Data
	// {run_id, blocker_id, parked_at}. Written by the SCHEDULER, at most once per blocker per parking
	// episode (keyed by parked_at); must never join WorkerEvents.
	RunBlockerCommented = "run.blocker_commented"

	// RunBriefed: text was typed into a live pane — either the standing
	// notice sent after the scheduler reloaded into new code, or an
	// instruction pushed by hand. Carries the source fingerprint it was
	// sent for, which is what makes the automatic one idempotent — a pane
	// is briefed once per version of the scheduler, not once per tick for
	// as long as it is running.
	RunBriefed = "run.briefed"

	// RunRebased: the run's branch was moved onto the base ref, because
	// agent-facing files had landed on it that this worktree did not have.
	// Carries the base ref, how many such commits there were, and the head
	// the branch ended up on. Written only for a rebase that SUCCEEDED —
	// one that was refused, or that failed and was aborted, left the branch
	// exactly where it was, and a journal that recorded either would be
	// claiming a move that did not happen.
	RunRebased = "run.rebased"

	// RunRebaseConflicted: a rebase of this run's branch onto the base ref
	// would not apply and was aborted, leaving the branch where it was.
	// Terminal for the run's participation in the refresh phase — the same
	// rebase would conflict the same way next interval, and retrying it
	// means checking the base ref out over a working agent's tree once per
	// interval for the rest of the run. Carries the base ref and git's own
	// complaint. Deliberately without a paired retraction.
	RunRebaseConflicted = "run.rebase_conflicted"

	// RunSynced: Phase 13 committed a targeted skill sync onto the run's
	// branch — the watched paths (`[refresh] paths`) that changed on the base
	// ref, copied in as one commit instead of rebasing the branch. Data
	// {base, base_sha, head, updated} plus `skipped` when any watched path was
	// left alone (branch-modified or dirty). Written by the SCHEDULER, only for
	// a sync that SUCCEEDED. HISTORY, not state, like RunRebased, which it
	// replaces for new journals; run.rebased and run.rebase_conflicted stay
	// valid so existing journals replay.
	RunSynced = "run.synced"

	// RunPRFeedbackSeen: the scheduler found new human review feedback on the
	// run's open pull request and recorded it without dispatching it — the
	// [forge.review_loop] mode is "manual", the mode is "ask" and the question
	// is pending (question_id), or the person answered "ignore". Data: cursor
	// (RFC 3339 time of the newest feedback seen), round, file, count, mode,
	// and optional question_id. Written only by the scheduler.
	RunPRFeedbackSeen = "run.pr_feedback_seen"
	// RunPRFeedbackDispatched: the scheduler pointed the run's pane at a
	// sanitized review-feedback file, one review-loop round. Data: cursor,
	// round, file, count. Written only by the scheduler.
	RunPRFeedbackDispatched = "run.pr_feedback_dispatched"

	// BudgetWarn: in usage.mode = "api" a run's spend reached
	// [usage.api_budget] warn_ratio of a cap. Written once per run by the
	// scheduler; the fold sets RunState.BudgetWarned so a restart does not
	// warn again. Data: cap, used, limit and optional detail.
	BudgetWarn = "budget.warn"
	// BudgetExceeded: a run's spend passed a [usage.api_budget] cap, or the
	// UTC-day spend passed a daily cap, and the scheduler ended and parked
	// the run (run.exhausted, reason api-budget-exceeded). Data: cap, used,
	// limit. A record for the journal reader; the park itself is folded from
	// run.exhausted.
	BudgetExceeded = "budget.exceeded"
	// UsageAPIBackoff: a worker exited rate-limited (HTTP 429) in API mode
	// and its provider is held for an exponentially growing window. Data:
	// provider, consecutive, window_seconds, until. The backoff itself lives
	// in <stateDir>/budget/api-backoff.json, not in the journal fold.
	UsageAPIBackoff = "usage.api_backoff"

	// UsageAgyFallbackActivated: the user-wide google-ai-ultra -> agy fallback
	// latch (~/.lotan/agy-fallback.json) became effective. Written on
	// _scheduler. Data: source, reason, expires_at, recycled_runs. A record for
	// the journal reader; the latch itself lives in the file, not the fold.
	UsageAgyFallbackActivated = "usage.agy_fallback_activated"
	// UsageAgyFallbackCleared: the fallback stopped being effective (auto-latch
	// expiry at the month reset, or a manual clear). Written on _scheduler.
	// Data: reason ("month-reset", ...).
	UsageAgyFallbackCleared = "usage.agy_fallback_cleared"

	// DiskHoldEntered: the scheduler's disk hygiene phase reclaimed what it
	// could and a monitored mount is still below the hard floor, so new
	// spawns and hub-worker leases are held (running workers are left
	// alone). Written on _scheduler, only on the transition. Data: reason,
	// tier, reclaimed_bytes. A record for the journal reader; the hold itself
	// lives in <stateDir>/disk-state.json, not in the fold.
	DiskHoldEntered = "disk.hold_entered"
	// DiskHoldCleared: free space recovered past the hard floor plus the
	// recovery hysteresis and the disk hold lifted. Written on _scheduler,
	// only on the transition. Data: tier.
	DiskHoldCleared = "disk.hold_cleared"

	// RunRefreshHeld records a run-scoped refresh hold.
	RunRefreshHeld = "run.refresh_held"
	// RunRefreshHoldReleased records release of a hold with a nonblank reason.
	RunRefreshHoldReleased = "run.refresh_hold_released"
)

// --- worker-side facts --------------------------------------------------
const (
	WorkerStarted = "worker.started"
	WorkerPhase   = "worker.phase"
	WorkerPR      = "worker.pr"

	// WorkerCompleted is the pane reporting that it has landed its PR and
	// closed its bead. The authority is still `bd`, but this arrives
	// immediately and without polling.
	WorkerCompleted = "worker.completed"

	WorkerFinished = "worker.finished"
	WorkerFailed   = "worker.failed"

	// WorkerLimits: what the wrapper managed to impose on itself and its
	// children before starting the agent, and — the point of the event —
	// what it asked for and did NOT get. `systemd-run --user --scope` exits
	// 0 and creates a scope with no `memory.max` file at all when the
	// controllers are not delegated to the user session, so a memory limit
	// that was silently ignored is indistinguishable from one that took,
	// unless the cgroup is read back and reported. The CHILD's cgroup, not
	// the wrapper's: `--scope` moves the spawned command into the new scope
	// and leaves the wrapper itself outside it, so the read-back is against
	// the child pid — and, since cgroup v2 reports only a cgroup's local
	// setting, against the `<unit>.scope` the child sits at or below rather
	// than whatever leaf the kernel actually parked it in.
	//
	// A limit that exits 0 and does nothing is worse than no limit, because
	// max_panes gets raised on the strength of it.
	WorkerLimits = "worker.limits"

	// WorkerSandbox: the OS sandbox the wrapper put around the agent
	// ([worker.sandbox]) — which backend, the network posture, whether a
	// wrapper is active, and the spawn token. Written by the wrapper before
	// the agent starts, so like worker.limits it is NOT the agent speaking
	// and never clears AwaitingFirstReport.
	WorkerSandbox = "worker.sandbox"
)

// workerEvents holds the 8 event names only a process inside a pane can
// write: the wrapper itself (worker.started, worker.limits, worker.sandbox,
// worker.finished, worker.failed) or its agent through the worker CLI (worker.phase,
// worker.pr, worker.completed). Any one of them proves that wrapper got as
// far as running, which is what tells a working pane apart from one whose
// command never started. The narrower set the wrapper writes ITSELF, which
// does not count as the agent reporting, is wrapperOnlyEvents in
// internal/model/fold.go; it stays there because it also holds worker.usage,
// which is deliberately not part of this vocabulary (internal/telemetry).
//
// Unexported map behind an exported lookup (Go has no frozenset) so a
// caller cannot mutate the vocabulary's own membership set.
var workerEvents = map[string]struct{}{
	WorkerStarted:   {},
	WorkerPhase:     {},
	WorkerPR:        {},
	WorkerCompleted: {},
	WorkerFinished:  {},
	WorkerFailed:    {},
	WorkerLimits:    {},
	WorkerSandbox:   {},
}

// IsWorkerEvent reports whether name is one of the 8 events only a process
// inside a pane (the wrapper or its agent) writes.
func IsWorkerEvent(name string) bool {
	_, ok := workerEvents[name]
	return ok
}

// --- molecules ------------------------------------------------------------
const (
	// MoleculePoured: an agent reporting that it poured a `bd` molecule,
	// naming its root, the beads it created and, as poured_by, the run that
	// poured it. Recorded against the scheduler's own run rather than the
	// pouring run's, so it outlives it: a poured molecule is persistent, and
	// its steps sit open in `bd ready` long after the pane that owns them is
	// reaped.
	MoleculePoured = "molecule.poured"

	// MoleculeForgotten: the molecule is over and its beads may be
	// considered again — the escape hatch, so a durable ignore list can
	// never become a permanent trap.
	MoleculeForgotten = "molecule.forgotten"
)

// --- per-bead facts that outlive any one run -------------------------------
const (
	// BeadAttemptFailed: a run of this bead ended with its worker dead and
	// its bead still open, and the scheduler released it. Recorded against
	// the SCHEDULER's own run, not the released one: the release archives
	// the run's journal, so a tally kept there would be destroyed by the
	// very event it counts. `bead.` is its own subject for the same reason
	// — this is a fact about a BEAD across every run of it, which is what
	// makes the circuit breaker on the release loop possible at all.
	// Carries the bead, the attempt number the scheduler acted on, the
	// reason, the wrapper's exit code, the run id, and where that run's
	// journal was archived to.
	BeadAttemptFailed = "bead.attempt_failed"

	// BeadAttemptsCleared: the tally above is void. Written on the two
	// occasions that end it: the bead completed normally — the escape
	// hatch that stops an intermittent failure accumulating across
	// unrelated successes and eventually tripping the breaker on a bead
	// that mostly works — and the breaker firing, since the count's whole
	// job was to decide that block and a bead reopened afterwards must
	// start from zero rather than be blocked again on its first death.
	BeadAttemptsCleared = "bead.attempts_cleared"
)

// --- focus: draining a set of epics on purpose -----------------------------
const (
	// FocusSet: a human pointed the fleet at an epic or one-bead drain, and only the focused
	// epics, until they are drained. Recorded against the SCHEDULER's own
	// run, like the ignore list and the attempt tallies, because it is a fact
	// about the fleet rather than about any one run — and because that
	// journal is never archived, so a focus set on Monday survives every run
	// that finishes under it, every reload, and every restart.
	//
	// Carries the epic, who asked, and the note they gave. A focus.set whose
	// data carries FocusSetModeKey = FocusSetModeAdd adds the epic as one
	// more drain, and is a no-op when that epic is already a drain. A
	// focus.set without that mode replaces the whole set of drains with this
	// one epic and drops every allowance (the legacy single-focus meaning).
	// With FocusSetModeKey = FocusSetModeAdd AND FocusSetUpdateKey = true it
	// instead updates an active drain's ceiling (FocusSetMaxPriorityKey) and is
	// a no-op for any other epic. Without mode add, update is ignored and the
	// legacy replace applies.
	FocusSet = "focus.set"

	// FocusBeadAllowed: a human cleared ONE named bead inside a focused
	// epic for unattended work. The counterpart to FocusSet, and the reason
	// focus is not a blanket waiver: `no-auto` is somebody having looked at
	// that specific bead and said *not without me*, which is a narrower and
	// later statement than "work this epic", so focusing the epic does not
	// overturn it. Carries the bead, who cleared it, and the note they
	// gave.
	//
	// Names its drain through FocusAllowedEpicKey and attaches only to that
	// active drain; one without the key attaches only when exactly one drain
	// is active. Scoped to the drain it was given under, so a bead cleared
	// for one drain is not silently cleared for the next one months later.
	FocusBeadAllowed = "focus.bead_allowed"

	// FocusCleared: a focus is over. Written on all three ways that
	// happens: a human clearing it by hand, the epic closing, and the
	// scheduler finding nothing open left under it — the last two being the
	// "until completion" half of the mode, and the reason it cannot
	// silently outlive the work it was aimed at. Carries the reason it
	// ended. A focus.cleared naming an epic ends that drain only; one with
	// no epic ends every drain. When present,
	// FocusClearedAboveCeilingKey counts the beads left above the ceiling of a
	// drain the scheduler retired under it.
	FocusCleared = "focus.cleared"
)

// --- epic closes: the scheduler closing a finished epic ---------------------
const (
	// EpicClosed: the scheduler closed an epic it found finished (nothing
	// unfinished beneath it; a childless epic counts as finished) - during a
	// focus drain, a ceiling drain (sub-epics only) or backlog admission.
	// Recorded against the SCHEDULER's own run (config.SchedulerRunID) with
	// ActorScheduler.
	//
	// Data: {epic: string, reason: string, focus_epic?: string}; focus_epic
	// names the drain's focused epic and is omitted outside drains. The reason
	// values are whatever the scheduler passes; this vocabulary does not
	// enumerate them. It is a record for a person reading the journal and for
	// the tick report, not run state: nothing is folded out of it.
	// focus.cleared is unchanged and still ends a drain on its own.
	EpicClosed = "epic.closed"
)

// --- epic closeout: the scheduler's durable merge-and-release gate ---------
//
// All three are recorded against the SCHEDULER's own run
// (config.SchedulerRunID) with ActorScheduler, for the reasons FocusSet is:
// the state is about the session rather than any one run, and that journal is
// never archived, so a closeout in flight survives every reload and restart.
// The fold keeps one entry per epic (model.EpicCloseout).
const (
	// EpicCloseoutUpdated: an epic's closeout entered or advanced a stage.
	// Data: {epic: string, stage: string, pr_number?: int, pr_url?, pr_ci?,
	// merge_sha?, release_mode?, release_pr_merge?, release_pr_number?: int,
	// release_pr_url?, release_pr_merge_sha?, release_run_id?, release_run_url?,
	// release_tag?, detail?}. stage is one of "pr-open", "awaiting-release-pr",
	// "awaiting-release", "release-failed"; a record with no epic or another
	// stage folds nothing. Each record is a full snapshot: an absent key is
	// empty, so a writer repeats what it still wants carried. The fold keeps
	// started_at across same-stage updates and resets it on a new stage.
	EpicCloseoutUpdated = "epic.closeout_updated"

	// EpicCloseoutCleared: an epic's closeout is over (closed, or handed back
	// to the OpenSpec hold). Data: {epic: string, reason: string}. Removes the
	// entry; a clear for an epic with none folds nothing.
	EpicCloseoutCleared = "epic.closeout_cleared"

	// EpicCloseoutAlerted: the home pane was alerted about a closeout episode.
	// Data: {epic: string, updated_at: string, channel: string}. Marks the
	// episode alerted only when updated_at equals the entry's current
	// UpdatedAt, mirroring RunHumanAlerted.
	EpicCloseoutAlerted = "epic.closeout_alerted"

	// EpicAcceptanceWaived: a human operator waived the epic acceptance gate
	// for a specific head_sha in standalone local mode. Recorded against the
	// scheduler's own run with ActorHuman as an audit record; the active waiver
	// itself lives in the epic bead's acceptance_json metadata.
	EpicAcceptanceWaived = "epic.acceptance_waived"
)

// --- pause: an operator stopping admission while runs in flight drain ------
const (
	// PauseSet: a human stopped a fleet, or every fleet, admitting new work.
	// Recorded against the SCHEDULER's own run for the same reasons FocusSet
	// is: it is a fact about the session rather than about any one run, and
	// that journal is never archived, so a pause outlives every reload and
	// restart until somebody lifts it.
	//
	// Data: {domain?: string, set_by: string, note: string}. An absent or
	// empty domain (PauseDomainKey) is a pause on every fleet; a named domain
	// pauses that fleet only. A pause.set for a scope that is already paused
	// changes nothing: the first set's time, actor and note stand.
	PauseSet = "pause.set"

	// PauseCleared: a pause is lifted. Data: {domain?: string, reason:
	// string}. An absent or empty domain lifts every pause, the global one
	// and every fleet's own; a named domain lifts that fleet's own pause only
	// and never the pause on every fleet.
	PauseCleared = "pause.cleared"
)

// The focus and pause data keys and values below are not event names, so they
// are not in knownEvents.
const (
	// FocusSetDrainKindKey identifies a one-bead drain.
	FocusSetDrainKindKey = "drain_kind"
	// FocusSetDrainKindBead denotes a one-bead drain.
	FocusSetDrainKindBead = "bead"

	// FocusSetModeKey is the focus.set data key naming how the set combines
	// with the active drains.
	FocusSetModeKey = "mode"

	// FocusSetModeAdd is the FocusSetModeKey value that adds the epic as one
	// more drain.
	FocusSetModeAdd = "add"

	// FocusSetMaxPriorityKey is the focus.set data key carrying a drain's
	// priority ceiling: a JSON integer 0..4 (0 highest). Absent, null, out of
	// range, a non-integer number or a string means no ceiling. Read only on
	// the FocusSetModeAdd path; a focus.set without that mode ignores it.
	FocusSetMaxPriorityKey = "max_priority"

	// FocusSetUpdateKey is the focus.set data key (JSON bool) that, with
	// FocusSetModeKey = FocusSetModeAdd on an epic that is already a drain,
	// replaces only that drain's ceiling (FocusSetMaxPriorityKey; absent or invalid
	// (see FocusSetMaxPriorityKey) means remove it) and keeps its position, set time, setter, note and allowances.
	// It is a separate key rather than a new mode value ON PURPOSE: a binary
	// from before this key folds mode add on an epic that is still a drain as
	// a no-op, so a rolled-back fleet ignores the update while the drain lives;
	// a new mode value would fall into the legacy no-mode branch, which
	// replaces the whole set and drops every allowance. RESIDUAL RACE: the
	// writer decides to update from a board read, so a focus.cleared for that
	// epic can land between the read and the append, leaving focus.cleared
	// then focus.set{add, update}. An older binary replaying that folds the
	// update as a plain add and revives a ceiling-less drain. The current fold
	// still no-ops it: an update never creates a drain.
	FocusSetUpdateKey = "update"

	// FocusAllowedEpicKey is the focus.bead_allowed data key naming the
	// drain the allowance belongs to.
	FocusAllowedEpicKey = "epic"

	// FocusClearedAboveCeilingKey is the focus.cleared data key (JSON integer)
	// counting the beads under a ceiling drain's epic that were above its
	// ceiling when the scheduler's ceiling retirement ended it. When present
	// it is that count; a clear without it carries no such count.
	FocusClearedAboveCeilingKey = "above_ceiling"

	// EpicClosedEpicKey is the epic.closed data key naming the closed epic.
	EpicClosedEpicKey = "epic"

	// EpicClosedReasonKey is the epic.closed data key carrying why it was closed.
	EpicClosedReasonKey = "reason"

	// EpicClosedFocusEpicKey is the epic.closed data key naming the focused
	// drain epic; omitted outside drains.
	EpicClosedFocusEpicKey = "focus_epic"

	// PauseDomainKey is the pause.set and pause.cleared data key naming the
	// fleet the pause applies to; absent or empty means every fleet.
	PauseDomainKey = "domain"
)

// --- research requests -------------------------------------------------------
const (
	// ResearchRequested: a person asked, from the console, for a Research run on
	// one needs-spec bead. Recorded against the SCHEDULER's own run, with actor
	// human, for the reasons FocusSet is: it is intent about the session rather
	// than about any run, and that journal is never archived, so a request
	// outlives every reload and restart until a fleet admits or withdraws it.
	//
	// Data: {bead, title, domain, requested_by}. The fold keeps one pending
	// request per bead, in journal order.
	ResearchRequested = "research.requested"

	// ResearchDispatched: the fleet owning the request admitted it and spawned
	// a workflow=research run for the bead. Written by the scheduler after the
	// run's run.spawned. Data: {bead, run, domain}. Removes the pending request.
	ResearchDispatched = "research.dispatched"

	// ResearchWithdrawn: a pending request failed the eligibility predicate
	// at dispatch, and nothing was claimed. Written by the scheduler. Data:
	// {bead, domain, reason}, reason being the predicate's own refusal.
	// Removes the pending request.
	ResearchWithdrawn = "research.withdrawn"
)

// The research data keys and values below are not event names, so they are
// not in knownEvents.
const (
	// ResearchBeadKey names the requested bead on all three research events.
	ResearchBeadKey = "bead"
	// ResearchTitleKey is the research.requested data key carrying the bead's
	// title as the console saw it.
	ResearchTitleKey = "title"
	// ResearchDomainKey names the fleet domain that owns the request, on all
	// three research events.
	ResearchDomainKey = "domain"
	// ResearchRequestedByKey is the research.requested data key naming who
	// asked.
	ResearchRequestedByKey = "requested_by"
	// ResearchRunKey is the research.dispatched data key naming the run the
	// request became.
	ResearchRunKey = "run"
	// ResearchReasonKey is the research.withdrawn data key carrying the
	// eligibility predicate's refusal.
	ResearchReasonKey = "reason"

	// The run.record data keys; see RunRecord.
	RunRecordSchemaVersionKey            = "schema_version"
	RunRecordWorkflowKey                 = "workflow"
	RunRecordLaneKey                     = "lane"
	RunRecordOutcomeKey                  = "outcome"
	RunRecordWallSecondsKey              = "wall_seconds"
	RunRecordHumanWaitSecondsKey         = "human_wait_seconds"
	RunRecordCIMergeWaitSecondsKey       = "ci_merge_wait_seconds"
	RunRecordSchedulerOverheadSecondsKey = "scheduler_overhead_seconds"
	RunRecordAgentActiveSecondsKey       = "agent_active_seconds"
	RunRecordUnattributedSecondsKey      = "unattributed_seconds"
	RunRecordFingerprintKey              = "fingerprint"
	RunRecordFileKey                     = "file"
	// RunRecordFileName is the only value the file key ever carries.
	RunRecordFileName = "record.json"

	// The run.review_findings data keys and the only counts keys it carries;
	// see RunReviewFindings.
	RunReviewFindingsCountsKey      = "counts"
	RunReviewFindingsRoundsKey      = "rounds"
	RunReviewFindingsBuildMustFix   = "build:must-fix"
	RunReviewFindingsBuildShouldFix = "build:should-fix"
	RunReviewFindingsBuildNit       = "build:nit"

	// RunClaimedWorkflowKey is the additive run.claimed data key naming the
	// workflow the run executes. Absent or empty means WorkflowBuild, so a
	// journal written before the key existed folds exactly as it always did.
	RunClaimedWorkflowKey = "workflow"

	// RunClaimedTerminalGateKey is the additive run.claimed data key naming the
	// lifecycle terminal gate (commit, draft-pr, ready-pr or merged-pr) the run
	// was claimed under. It is written for Build claims only. Absent or empty
	// means the claim did not record one, so a journal written before the key
	// existed folds exactly as it always did.
	RunClaimedTerminalGateKey = "terminal_gate"

	// RunClaimedExternalRefKey is the additive run.claimed data key carrying
	// the bead's external tracker reference (for example "PROJ-123" or
	// "gh-42"). It is written only when the bead has one; absent or empty means
	// the claim recorded none, so a journal written before the key existed folds
	// exactly as it always did.
	RunClaimedExternalRefKey = "external_ref"

	// RunClaimedLeaseIDKey and RunClaimedFencingTokenKey are the additive
	// run.claimed data keys a hub-worker loop ([server] mode = "worker")
	// writes for a run started from a lotan-server DispatchLease: the hub's
	// lease id and its fencing token. Absent means a locally claimed run, so a
	// journal written before the keys existed folds exactly as it always did.
	RunClaimedLeaseIDKey      = "lease_id"
	RunClaimedFencingTokenKey = "fencing_token"

	// RunClaimedVaultTokenFileKey and RunClaimedVaultTokenExpiresAtKey are the
	// additive, non-secret run.claimed data keys a hub-worker loop writes when
	// a dispatched lease carries a brokered Vault token: the basename (never a
	// path) of the staged vault-token-* file in the run directory, and its
	// initial RFC 3339 UTC expiry. Raw token bytes are never written to the
	// journal. Absent means no Vault token or a run started before these keys
	// existed.
	RunClaimedVaultTokenFileKey      = "vault_token_file"
	RunClaimedVaultTokenExpiresAtKey = "vault_token_expires_at"

	// RunClaimedClaimerPIDKey, RunClaimedClaimerTokenKey and
	// RunClaimedClaimerStartKey are the additive run.claimed data keys naming
	// the process that is starting the run: its pid, a random per-process-image
	// token, and (Linux only) its boot id and start time. A claim with no pane
	// is handed back only once that process is gone (scheduler phase 1.6).
	// Absent means a claim recorded before the keys existed, treated as
	// stranded.
	RunClaimedClaimerPIDKey   = "claimer_pid"
	RunClaimedClaimerTokenKey = "claimer_token"
	RunClaimedClaimerStartKey = "claimer_start"

	// RunWorktreeReadyBaseRefKey and RunWorktreeReadyTargetBranchKey are the
	// optional run.worktree_ready data keys recording the ref the worktree was
	// branched off and the branch its pull request targets. Absent or empty
	// means the configured [worktree] base_ref and its branch, so a journal
	// written before the keys existed folds exactly as it always did.
	RunWorktreeReadyBaseRefKey      = "base_ref"
	RunWorktreeReadyTargetBranchKey = "target_branch"
	// RunSpawnedProviderKey is the Pi auth key (Build only) or native agy
	// quota pool (Build and Research) of the pane on run.spawned/run.revived.
	// Pi Research does not carry it. Absent reads as ProviderAnthropic.
	RunSpawnedProviderKey = "provider"
	// RunSpawnedCrossFamilyKey is the bool run.spawned/run.revived key saying
	// the reviewer family the pane actually gets, written for Build and
	// scheduler-dispatched Research runs alike by one rule: false when the
	// same-family swap was applied to the pane's run worktree or the binding
	// has no agentOverridesByProvider table for the other family, otherwise
	// true. A decided swap that was skipped journals the family of the
	// committed settings it kept. For native agy the key reports whether
	// the selected reviewer route differs from the pane family.
	RunSpawnedCrossFamilyKey = "cross_family"
	// RunSpawnedAgyFallbackKey is the bool run.spawned/run.revived key marking
	// a google-ai-ultra Build pane launched under the agy fallback (Claude
	// orchestrator, agy subagents). Written only when true; absent folds as
	// false, so journals written before the key existed are unchanged.
	RunSpawnedAgyFallbackKey = "agy_fallback"
	// RunSpawnedTierKey is the string run.spawned data key naming the spawned
	// persona's resolved tier (tiers.Persona.Tier), written by the scheduler
	// beside RunSpawnedProviderKey. Omitted when the persona has no tier (legacy
	// binding); a record without it folds and exports exactly as before the key
	// existed. run.revived never carries it.
	RunSpawnedTierKey = "tier"

	// Native worker provenance on run.spawned and run.revived.
	WorkerHarnessKey      = "worker_harness"
	WorkerExecutableKey   = "worker_executable"
	WorkerReviewFamilyKey = "worker_review_family"
	WorkerVersionKey      = "worker_version"
	// RunSpawnedShacharVersionKey is the optional string run.spawned and
	// run.revived data key naming the build version of the scheduler binary
	// that spawned the worker. Absent on journals written before the key
	// existed; a record without it folds and exports exactly as before.
	RunSpawnedShacharVersionKey = "shachar_version"
	// RunSpawnedAssetHashesKey is the optional run.spawned and run.revived
	// data key holding an object from a payload-relative path (for example
	// ".beads/formulas/lotan-build.formula.toml" or
	// ".lotan/personas/architect.md") to its 64 lowercase hex sha256. Absent
	// on journals written before the key existed. journalotel never exports it
	// as a value (it is not on the journal data allowlist, so it exports as a
	// size).
	RunSpawnedAssetHashesKey = "asset_hashes"
	// The optional run.pr_state data keys below sit beside number, url, state,
	// ci, head_sha, review_decision and is_draft. All are absent on journals
	// written before they existed. The state wire values stay open, merged and
	// closed (lower case); these keys add no state value.
	//
	// RunPRStateFirstHeadSHAKey is the string head SHA the first poll proved
	// to be the first pushed head.
	RunPRStateFirstHeadSHAKey = "first_head_sha"
	// RunPRStateFirstPushCIKey is the string CI state of the first pushed head,
	// the same value set as the ci key; present only when proven.
	RunPRStateFirstPushCIKey = "first_push_ci"
	// RunPRStateForeignCommitsKey is the int >= 0 count of commits on the pull
	// request from authors other than the run.
	RunPRStateForeignCommitsKey = "foreign_commits"
	// RunPRStateChangesRequestedKey is the int >= 0 count of requested-changes
	// reviews; an integer count, never a boolean.
	RunPRStateChangesRequestedKey = "changes_requested"
	// RunPRStateMergeSHAKey is the string merge commit SHA, present only once
	// the pull request is merged.
	RunPRStateMergeSHAKey = "merge_sha"
	// LedgerProviderKey is the optional string key on every throttle ledger
	// record the throttle lane's throttle.Ledger writes (handoff
	// requested/forced/dropped/resumed/resume-dropped and account records).
	// Absent means auth_keys[0].
	LedgerProviderKey = "provider"
	// ProviderAnthropic is the default provider family; Research panes and
	// interactive sessions always run on it.
	ProviderAnthropic = "anthropic"
	// ProviderGoogleAIUltra is the native Pi provider whose throttle quota is
	// the agy Gemini pool (gemini-5h and gemini-weekly).
	ProviderGoogleAIUltra = "google-ai-ultra"
	// ProviderAgyGemini and ProviderAgyClaude are the providers of the agy
	// harness's two model families: the gemini and claude (3p) quota pools
	// of agy-tiers.toml. They run only on the agy harness.
	ProviderAgyGemini = "agy-gemini"
	ProviderAgyClaude = "agy-claude"
	// ProviderAntigravityGemini is the retired synthetic Build pane provider
	// whose panes ran their Pi orchestrator on ProviderAnthropic's settings and
	// delegated personas to Antigravity Gemini.
	//
	// DEPRECATED (retired; not a Go "Deprecated:" marker, so lint does not
	// fail the packages still being migrated off it): use
	// ProviderGoogleAIUltra. Kept so config migration can refuse the old
	// auth_keys label.
	ProviderAntigravityGemini = "antigravity-gemini"
	// WorkflowBuild is the RunClaimedWorkflowKey value of an ordinary Build run.
	WorkflowBuild = "build"
	// WorkflowResearch is the RunClaimedWorkflowKey value of a run dispatched
	// from a research request.
	WorkflowResearch = "research"
	// WorkflowAcceptance is the RunClaimedWorkflowKey value of a read-only epic
	// acceptance run dispatched against an epic integration branch tip.
	WorkflowAcceptance = "acceptance"
	// WorkflowDeploy is the RunClaimedWorkflowKey value of a deploy or
	// post-merge run.
	WorkflowDeploy = "deploy"

	// BeadClosedReasonKey is the additive run.bead_closed data key saying why
	// the scheduler recorded the close. Informational: the fold reads none of it.
	BeadClosedReasonKey = "reason"

	// RunPRFeedbackCursorKey, RunPRFeedbackRoundKey, RunPRFeedbackFileKey,
	// RunPRFeedbackCountKey, RunPRFeedbackModeKey and
	// RunPRFeedbackQuestionKey are the data keys of run.pr_feedback_seen and
	// run.pr_feedback_dispatched. The fold reads cursor and question_id.
	RunPRFeedbackCursorKey   = "cursor"
	RunPRFeedbackRoundKey    = "round"
	RunPRFeedbackFileKey     = "file"
	RunPRFeedbackCountKey    = "count"
	RunPRFeedbackModeKey     = "mode"
	RunPRFeedbackQuestionKey = "question_id"

	// BudgetCapKey, BudgetUsedKey, BudgetLimitKey, BudgetUnitKey and
	// BudgetScopeKey are the data keys of budget.warn and budget.exceeded:
	// the cap that tripped ("max_usd_per_run", ...), what was used, the cap's
	// value, its unit ("usd" | "tokens") and its scope ("run" | "day").
	BudgetCapKey   = "cap"
	BudgetUsedKey  = "used"
	BudgetLimitKey = "limit"
	BudgetUnitKey  = "unit"
	BudgetScopeKey = "scope"

	// RunBlockedOffWorkflowKey is the optional run.blocked data key the
	// scheduler sets when it parks a Build run that left its workflow
	// ("Off-workflow detection reads the whole run", contract
	// off-workflow-park). Only the strict boolean true marks the park; absent,
	// false or any other value does not. run.unblocked never clears it, so the
	// park fires at most once per run.
	RunBlockedOffWorkflowKey = "off_workflow"
)

// --- the scheduler's own process --------------------------------------------
const (
	// SchedulerStarted: a loop is about to start reconciling, with the pid
	// now doing it. Recorded by every loop, launched or re-execed, and it
	// is the other half of SchedulerReloaded: a reloaded followed by a
	// started is a handover that worked, and a reloaded with nothing after
	// it is one that did not. Nothing else can say so — the exec has
	// already replaced the process that would have reported the failure.
	//
	// It also CLOSES an open SchedulerTickFailed episode. The recovery
	// event is written by the process that was failing, so a loop killed
	// mid-episode can never write its own — and without a second closer the
	// board would report a healthy fleet as failing forever. A new loop
	// coming up is the proof that the old one's episode is over, whatever
	// became of it.
	SchedulerStarted = "scheduler.started"

	// SchedulerReloaded: a loop noticed its own code (or configuration)
	// changed and re-execed into it. Recorded before the exec, so the
	// journal shows the handover even though the process on the other side
	// is a different one. A SchedulerReloadRefused immediately after one of
	// these means the exec itself failed and the old process is still the
	// one running.
	SchedulerReloaded = "scheduler.reloaded"

	// SchedulerReloadRefused: a change was seen but refused because it
	// would not have started.
	SchedulerReloadRefused = "scheduler.reload_refused"

	// SchedulerTickFailed: a tick threw — nothing was reconciled this
	// iteration, but the loop is still running and the next tick will
	// retry. Written ONCE per failure EPISODE, not once per failing tick.
	// Paired with SchedulerTickRecovered for the same reason
	// SchedulerReloaded is paired with SchedulerStarted: the pair is what
	// makes the journal readable cold. A tick_failed followed by a
	// tick_recovered means it healed; a tick_failed with nothing after it
	// means the episode is still open — the loop is failing outright,
	// flapping, or died mid-episode. SchedulerStarted closes an episode
	// too, since a loop that died can never write its own recovery.
	SchedulerTickFailed = "scheduler.tick_failed"

	// SchedulerTickRecovered: the tick that CLOSES a failure episode. TWO
	// emitters write it — the loop's own recovery record, and a hand-run
	// tick closing a stale episode — so read the PAYLOAD, not the event
	// name. A `ticks` key means the loop wrote it and `failures` out of
	// `ticks` is real; no `ticks` key means a hand-run one did, and its
	// `failures: 0` means "counted nothing", not "never failed".
	SchedulerTickRecovered = "scheduler.tick_recovered"

	// SchedulerCompacted: the loop reset the HOME pane — its own
	// supervisor's terminal — and briefed whatever came up in its place.
	// Recorded against the scheduler's own run, because it is a fact about
	// the fleet's supervision rather than about any one run: the beads it
	// names have already been archived by the time it is written. Carries
	// the trigger reason, the measured context size (0 when nothing
	// measured one), the marker typed into the brief — which is what a
	// token probe matches to tell the new session from any other — the
	// beads reported as finished, and whether the pane had settled before
	// the brief went in. The `ts` doubles as the cooldown clock, so a loop
	// that re-execs mid-cooldown does not reset the pane a second time.
	SchedulerCompacted = "scheduler.compacted"

	// SchedulerPromptsSeen: the fingerprint of the SUPERVISOR's
	// instructions that this fleet has acted on. Written on the
	// scheduler's own run, twice over a fleet's life: once when a loop
	// first takes a reading (a baseline to compare against, never a change
	// to act on — nothing can have changed from no record at all) and
	// again each time a change has been dealt with by resetting the pane.
	// It is what makes "the runbook changed" survive a re-exec: the
	// comparison is against a journalled value rather than one held by a
	// process that may be replaced between the edit and the tick that
	// notices it.
	//
	// There is no worker-side equivalent on purpose. What a PANE was told
	// is a fact about that pane, so it rides on its own spawn event and is
	// compared per pane; a fleet-wide record would say nothing about the
	// pane that was spawned before the change.
	SchedulerPromptsSeen = "scheduler.prompts_seen"
)

// --- the fleet the conductor serves ------------------------------------
const (
	// FleetLimits: what the conductor managed to impose on the FLEET-WIDE
	// cgroup slice every worker scope is nested under — and, the point of
	// the event exactly as for WorkerLimits one level down, what it asked
	// for and did NOT get. `systemctl --user set-property` exits 0 against
	// a slice that ends up with no `memory.high` file at all when the
	// controllers were never delegated to the user session, so a fleet
	// ceiling that was silently ignored is indistinguishable from one that
	// took unless the cgroup is read back and reported. Carries the
	// slice's unit name and the name it was configured under, plus
	// applied/dropped/unknown verbatim from the same trichotomy
	// WorkerLimits uses, where "dropped" means "observed missing" and
	// "unknown" means "failed to observe", and the two are never folded
	// together.
	//
	// Recorded against the scheduler's own run, like every other fact
	// about the supervising process rather than about any one run, and
	// written once per conduct-start rather than once per rotation: the
	// slice is imposed when a conductor takes over and nothing under it
	// changes between rotations.
	FleetLimits = "fleet.limits"

	// WorktreesFetched: the loop fetched the remote so it could tell which
	// live checkouts had fallen behind. Recorded against the scheduler's
	// own run, and its `ts` IS the interval clock — journalled rather than
	// held in memory for the reason every clock here is: the process that
	// fetched may be re-execed by reload before the next one is due, and a
	// fleet that forgot would fetch on every restart. Written whether the
	// fetch worked or not, carrying the error when it did not: a remote
	// that is down must not be retried every 30 seconds.
	//
	// Carries the FLEET that fetched, because the clock is kept per fleet
	// rather than per repository.
	WorktreesFetched = "worktrees.fetched"

	// MainSyncStarted: the scheduler spawned the short-lived LLM `main-sync`
	// pane to merge the base ref into the primary checkout, because the
	// deterministic refresh (ref-only fast-forward, --ff-only, clean merge)
	// could not. Recorded against the scheduler's own run with ActorScheduler.
	// Data {pane_id, head_sha, base_sha, base_ref, reason}. At most one is
	// active at a time; folded into Board.MainSync.
	MainSyncStarted = "main_sync.started"

	// MainSyncCompleted: the `main-sync` pane finished — the base SHA is an
	// ancestor of the primary checkout's HEAD with no merge in progress — and
	// the scheduler closed it. Data {pane_id, head_sha, base_sha,
	// new_head_sha}. Clears the active pane and any backoff pair.
	MainSyncCompleted = "main_sync.completed"

	// MainSyncFailed: the `main-sync` pane exited before merging, or ran past
	// `[refresh] main_sync_timeout_seconds`; its pane is left open for a human.
	// Data {pane_id, head_sha, base_sha, reason, outcome}, outcome "failed" or
	// "timeout". Records the (head_sha, base_sha) pair the scheduler backs off
	// on until either SHA moves.
	MainSyncFailed = "main_sync.failed"
)

// --- the hub worker's lease outbox -------------------------------------
const (
	// LeaseReportQueued: a hub-worker loop ([server] mode = "worker") ended
	// an accepted lotan-server lease and queued its LeaseReport. Recorded on
	// the scheduler's own run, because a run's journal is archived with the
	// run while the report may still be waiting for the hub to become
	// reachable: a restarted worker re-queues every report journalled here
	// that has no LeaseReportDelivered, so a parked or failed outcome is
	// never lost to a restart. Re-sending is safe — the hub ignores a report
	// for a lease that is no longer live. Carries the LeaseReport* keys.
	LeaseReportQueued = "lease.report_queued"

	// LeaseReportDelivered: the hub client sent the LeaseReport the
	// lease.report_queued with the same lease_id and fencing_token
	// journalled, so a restart no longer re-sends it.
	LeaseReportDelivered = "lease.report_delivered"

	// The lease.report_queued / lease.report_delivered data keys: the hub's
	// lease id and fencing token (both events), and the run, outcome,
	// reason, pull request URL and branch the report carries (queued only).
	LeaseReportLeaseIDKey      = "lease_id"
	LeaseReportFencingTokenKey = "fencing_token"
	LeaseReportRunKey          = "run"
	LeaseReportOutcomeKey      = "outcome"
	LeaseReportReasonKey       = "reason"
	LeaseReportPRURLKey        = "pr_url"
	LeaseReportBranchKey       = "branch"
)

// --- human-in-the-loop --------------------------------------------------
const (
	InputRequested = "input.requested"
	InputAnswered  = "input.answered"
)

// input.answered optional data keys naming who answered through the hub. A
// line without them (a local `lotan question answer`, or a line written
// before they existed) reads as an admin answer.
const (
	// InputAnsweredByKey is the input.answered data key carrying the hub
	// actor name of who answered, for example "oidc:ada".
	InputAnsweredByKey = "answered_by"
	// InputAnsweredRoleKey is the input.answered data key carrying the hub
	// role of who answered: admin, supervisor, operator or viewer.
	InputAnsweredRoleKey = "role"
)

// InputRequestedAdminOnlyKey is the optional input.requested data key that
// marks a question only an admin may answer (`lotan ask --admin-only`, the
// deploy approval gate). Absent or not true reads as false.
const InputRequestedAdminOnlyKey = "admin_only"

// RoleAdmin is the hub role whose answers may approve a deploy or answer an
// admin-only question.
const RoleAdmin = "admin"

// RoleSupervisor is the hub role carried by managed supervisor tokens and
// local supervisor-runtime answers: allowed on routine questions without a
// tracker read, refused on admin-only questions, and never approving a deploy.
const RoleSupervisor = "supervisor"

// AdminAnswerRole reports whether an answerer's hub role (the
// InputAnsweredRoleKey value) counts as admin. An empty role (a local answer,
// or an older hub) is admin; otherwise the role must be RoleAdmin, ignoring
// case and surrounding space.
func AdminAnswerRole(role string) bool {
	role = strings.TrimSpace(role)
	return role == "" || strings.EqualFold(role, RoleAdmin)
}

// SupervisorAnswerRole reports whether an answerer's hub role (the
// InputAnsweredRoleKey value) is RoleSupervisor, ignoring case and surrounding
// space.
func SupervisorAnswerRole(role string) bool {
	return strings.EqualFold(strings.TrimSpace(role), RoleSupervisor)
}

// Note is a free-text journal entry; the scheduler's created-workspace note
// also carries binding keys (see internal/scheduler/workertabs.go).
const Note = "note"

// knownEvents holds every event name above, for validation and for --help
// output.
//
// Unexported map behind exported lookups (Go has no frozenset) so a caller
// cannot mutate the vocabulary's own membership set.
const (
	RunRetired           = "run.retired"
	MoleculeRetired      = "molecule.retired"
	GenerationKey        = "generation"
	NextGenerationKey    = "next_generation"
	RetiredRootKey       = "root"
	RetiredBeadKey       = "bead"
	RetiredReasonKey     = "reason"
	RetiredPolicyBaseKey = "policy_base"
	RetiredPinKey        = "pin"
	RetiredWorktreeKey   = "worktree"
	RetiredBranchKey     = "branch"
	RetiredArchivedToKey = "archived_to"
)

// DeployAuthGranted and DeployAuthRevoked record repo-level blanket deploy
// authorization grants and revocations in the _scheduler journal.
const (
	DeployAuthGranted = "deploy_auth.granted"
	DeployAuthRevoked = "deploy_auth.revoked"

	DeployAuthGrantIDKey   = "grant_id"
	DeployAuthGrantedByKey = "granted_by"
	DeployAuthExpiresAtKey = "expires_at"
	DeployAuthNoExpiryKey  = "no_expiry"
	DeployAuthNoteKey      = "note"
	DeployAuthRevokedByKey = "revoked_by"
	DeployAuthReasonKey    = "reason"
)

var knownEvents = map[string]struct{}{
	DeployAuthGranted:      {},
	DeployAuthRevoked:      {},
	RunRetired:             {},
	MoleculeRetired:        {},
	RunClaimed:             {},
	RunWorktreeReady:       {},
	RunSpawned:             {},
	RunAdopted:             {},
	RunAttributed:          {},
	RunLost:                {},
	RunRevived:             {},
	RunPRState:             {},
	RunBeadClosed:          {},
	RunReaped:              {},
	RunArchived:            {},
	RunReleased:            {},
	RunBlocked:             {},
	RunUnblocked:           {},
	RunExhausted:           {},
	RunResumed:             {},
	RunStalled:             {},
	RunRespawned:           {},
	RunSummary:             {},
	RunRecord:              {},
	RunReviewFindings:      {},
	RunMemoryWedged:        {},
	RunMemoryRecovered:     {},
	RunHandoffStuck:        {},
	RunHandoffUnstuck:      {},
	RunParked:              {},
	RunUnparked:            {},
	RunParkLabeled:         {},
	RunHumanAlerted:        {},
	RunBlockerCommented:    {},
	RunUnstalled:           {},
	RunBriefed:             {},
	RunRebased:             {},
	RunRebaseConflicted:    {},
	RunSynced:              {},
	RunRefreshHeld:         {},
	RunRefreshHoldReleased: {},
	WorkerStarted:          {},
	WorkerPhase:            {},
	WorkerPR:               {},
	WorkerCompleted:        {},
	WorkerFinished:         {},
	WorkerFailed:           {},
	WorkerLimits:           {},
	WorkerSandbox:          {},
	MoleculePoured:         {},
	MoleculeForgotten:      {},
	FocusSet:               {},
	FocusBeadAllowed:       {},
	FocusCleared:           {},
	EpicClosed:             {},
	EpicCloseoutUpdated:    {},
	EpicCloseoutCleared:    {},
	EpicCloseoutAlerted:    {},
	EpicAcceptanceWaived:   {},
	PauseSet:               {},
	PauseCleared:           {},
	ResearchRequested:      {},
	ResearchDispatched:     {},
	ResearchWithdrawn:      {},
	BeadAttemptFailed:      {},
	BeadAttemptsCleared:    {},
	SchedulerStarted:       {},
	SchedulerReloaded:      {},
	SchedulerReloadRefused: {},
	SchedulerTickFailed:    {},
	SchedulerTickRecovered: {},
	SchedulerCompacted:     {},
	SchedulerPromptsSeen:   {},
	FleetLimits:            {},
	WorktreesFetched:       {},
	MainSyncStarted:        {},
	MainSyncCompleted:      {},
	MainSyncFailed:         {},
	LeaseReportQueued:      {},
	LeaseReportDelivered:   {},
	InputRequested:         {},
	InputAnswered:          {},
	Note:                   {},

	RunPRFeedbackSeen:       {},
	RunPRFeedbackDispatched: {},

	BudgetWarn:      {},
	BudgetExceeded:  {},
	UsageAPIBackoff: {},

	UsageAgyFallbackActivated: {},
	UsageAgyFallbackCleared:   {},

	DiskHoldEntered: {},
	DiskHoldCleared: {},
}

// IsKnownEvent reports whether name is one of the vocabulary's declared
// event names.
func IsKnownEvent(name string) bool {
	_, ok := knownEvents[name]
	return ok
}

// KnownEvents returns a sorted COPY of every known event name, for --help
// output. A copy, so a caller mutating the returned slice cannot corrupt
// the vocabulary's own membership set.
func KnownEvents() []string {
	names := make([]string, 0, len(knownEvents))
	for name := range knownEvents {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
