// The fold itself: one branch per event the vocabulary
// declares.
//
// WHERE BAD NUMBERS ARE ABSORBED. journal.IterEvents' line filter inspects
// only `seq`, because a line whose `seq` is unreadable cannot be ordered
// against its neighbours at all. Every other malformed value rides a perfectly
// well-formed Event into this file, and HERE is where it is absorbed — integerField
// reads only an int64 JSON integer literal (events.IntValue, the same rule as
// `seq`) and takes the field's previous value for anything else rather than
// propagating a number nothing can use. The two filters are one pairing with two halves: if you widen the
// journal's line filter, widen this fold's tolerance too, and vice versa.
// The self-sustaining shape this exists to stop is a `data` field of `1e999`
// (a valid literal that overflows): journal's next-seq scan looks only at
// `seq`, so appends keep succeeding while every board load throws forever.
//
// The blank line below keeps this header out of package-doc position:
// model.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package model

import (
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/adherence"
	"github.com/tehomio/lotan/internal/events"
)

// foldFunc is one event's branch. It takes the state BY VALUE and returns a new
// one, so a
// branch copies, sets what its event changed, and returns the copy, so no later
// event can retroactively alter a state an earlier one produced.
//
// `data` is passed alongside `record` because every branch that reads a payload
// reads it the same way; deriving it per branch would be four words of noise
// forty times over.
type foldFunc func(state RunState, record events.Event, data map[string]any, fold *foldState) RunState

// foldHandlers is the dispatch table: event name -> the branch that folds it.
//
// WHY A TABLE RATHER THAN A switch. EVERY name in the vocabulary have either a fold
// case or an explicit, commented no-op, proven by a test that enumerates
// events.KnownEvents() and fails when a later PR adds an event and handles
// neither way. With a switch, the test would have to be told which names are
// handled — a second, hand-written list that can drift from the switch it
// claims to describe, and whose drift is invisible in exactly the direction
// that matters (a name declared handled with no case). With a table, THE SET OF
// FOLDED NAMES IS THE TABLE: the test reads the same map the dispatch reads, so
// "declared folded" and "actually dispatched" cannot disagree. deliberateNoOps
// below is the other half, and coverage_test.go asserts the two partition the
// vocabulary exactly — no name in neither, none in both.
//
// Branch ORDER is not observable: at most one branch can ever match a record.
// The families below are grouped for readability.
var foldHandlers = map[string]foldFunc{
	events.DeployAuthGranted: foldDeployAuthGranted,
	events.DeployAuthRevoked: foldDeployAuthRevoked,
	events.RunRetired:        foldRunRetired,
	events.MoleculeRetired:   foldMoleculeRetired,
	events.RunClaimed:        foldRunClaimed,
	events.RunWorktreeReady:  foldRunWorktreeReady,

	// One branch for three names: a `fresh_process` flag computed FROM THE
	// NAME decides every field that describes the wrapper PROCESS — reset on a
	// spawn or a revive, INHERITED on an adoption — while the pane's own facts
	// are written unconditionally. (SpawnToken is assigned either way; the flag
	// picks between minting one and reading the pane's back.) See
	// foldRunAttached.
	events.RunSpawned: foldRunAttached,
	events.RunAdopted: foldRunAttached,
	events.RunRevived: foldRunAttached,

	events.RunAttributed: foldRunAttributed,
	events.RunLost:       foldRunLost,

	events.RunBlocked:          foldRunBlocked,
	events.RunUnblocked:        foldRunUnblocked,
	events.RunExhausted:        foldRunExhausted,
	events.RunResumed:          foldRunResumed,
	events.RunStalled:          foldRunStalled,
	events.RunUnstalled:        foldRunUnstalled,
	events.RunMemoryWedged:     foldRunMemoryWedged,
	events.RunMemoryRecovered:  foldRunMemoryRecovered,
	events.RunHandoffStuck:     foldRunHandoffStuck,
	events.RunHandoffUnstuck:   foldRunHandoffUnstuck,
	events.RunParked:           foldRunParked,
	events.RunHumanAlerted:     foldRunHumanAlerted,
	events.RunBlockerCommented: foldRunBlockerCommented,
	events.RunParkLabeled:      foldRunParkLabeled,
	events.RunUnparked:         foldRunUnparked,

	events.RunBriefed:             foldRunBriefed,
	events.RunRebaseConflicted:    foldRunRebaseConflicted,
	events.RunRefreshHeld:         foldRunRefreshHeld,
	events.RunRefreshHoldReleased: foldRunRefreshHoldReleased,
	events.RunPRState:             foldRunPRState,
	events.RunBeadClosed:          foldRunBeadClosed,
	events.RunReaped:              foldRunReaped,
	events.RunArchived:            foldRunArchived,
	events.RunReleased:            foldRunReleased,
	events.SchedulerTickFailed:    foldSchedulerTickFailed,
	events.SchedulerCompacted:     foldSchedulerCompacted,
	events.SchedulerPromptsSeen:   foldSchedulerPromptsSeen,
	events.WorktreesFetched:       foldWorktreesFetched,
	events.MainSyncStarted:        foldMainSyncStarted,
	events.MainSyncCompleted:      foldMainSyncCompleted,
	events.MainSyncFailed:         foldMainSyncFailed,

	// One branch for two names, and the pairing IS the subtlety — see
	// foldEpisodeClosed.
	events.SchedulerTickRecovered: foldEpisodeClosed,
	events.SchedulerStarted:       foldEpisodeClosed,

	events.WorkerStarted:   foldWorkerStarted,
	events.WorkerPhase:     foldWorkerPhase,
	events.WorkerPR:        foldWorkerPR,
	events.WorkerCompleted: foldWorkerCompleted,
	events.WorkerFinished:  foldWorkerFinished,
	events.WorkerFailed:    foldWorkerFailed,

	events.MoleculePoured:    foldMoleculePoured,
	events.MoleculeForgotten: foldMoleculeForgotten,

	events.FocusSet:         foldFocusSet,
	events.FocusBeadAllowed: foldFocusBeadAllowed,
	events.FocusCleared:     foldFocusCleared,

	events.EpicCloseoutUpdated: foldEpicCloseoutUpdated,
	events.EpicCloseoutCleared: foldEpicCloseoutCleared,
	events.EpicCloseoutAlerted: foldEpicCloseoutAlerted,

	events.PauseSet:     foldPauseSet,
	events.PauseCleared: foldPauseCleared,

	events.ResearchRequested:  foldResearchRequested,
	events.ResearchDispatched: foldResearchSettled,
	events.ResearchWithdrawn:  foldResearchSettled,

	events.BeadAttemptFailed:   foldBeadAttemptFailed,
	events.BeadAttemptsCleared: foldBeadAttemptsCleared,

	events.InputRequested: foldInputRequested,
	events.InputAnswered:  foldInputAnswered,

	events.RunPRFeedbackSeen:       foldRunPRFeedbackSeen,
	events.RunPRFeedbackDispatched: foldRunPRFeedbackDispatched,

	events.BudgetWarn: foldBudgetWarn,
}

// deliberateNoOps names every vocabulary event the fold folds NOTHING out of,
// each with the sentence saying why — the form worker.limits' own branch takes.
//
// A declaration rather than a comment because it is CHECKED: coverage_test.go
// asserts that these and foldHandlers partition the vocabulary, that every
// reason is non-empty, and — the part that keeps this honest — that each name
// here really does leave the state alone, by differencing two replays. Adding a
// name here to quiet the coverage test therefore fails the test that proves the
// no-op, unless the event genuinely folds nothing.
var deliberateNoOps = map[string]string{
	events.LeaseReportQueued: "A hub worker's durable outbox entry: internal/scheduler reads it raw from " +
		"the scheduler journal once per process to re-send an undelivered LeaseReport after a " +
		"restart. The run's own end is already folded from its run events; nothing a tick " +
		"decides on lives here.",

	events.LeaseReportDelivered: "Settles a lease.report_queued for the same raw outbox read; " +
		"it describes delivery to lotan-server, not any run's state.",

	events.BudgetExceeded: "A budget breach is HISTORY for the journal reader: the park it causes is " +
		"already folded from the run.exhausted (api-budget-exceeded) the scheduler writes beside it, " +
		"and the cap, usage and limit are not facts any tick decides on.",

	events.UsageAPIBackoff: "An API rate-limit backoff is a RECORD for the journal reader; the window " +
		"that holds spawns lives in <stateDir>/budget/api-backoff.json, outside every run's " +
		"journal, so RunState deliberately carries no field for it.",

	events.UsageAgyFallbackActivated: "The fallback activation is a RECORD for the journal reader; the latch " +
		"lives in the user-wide ~/.lotan/agy-fallback.json, outside every run's journal, so " +
		"RunState deliberately carries no field for it.",

	events.DiskHoldEntered: "A disk hold is a RECORD for the journal reader; the hold that blocks spawns " +
		"and leases lives in <stateDir>/disk-state.json and the scheduler's own disk phase, outside " +
		"every run's journal, so RunState deliberately carries no field for it.",

	events.DiskHoldCleared: "The disk hold lifting is a RECORD for the journal reader; like " +
		"disk.hold_entered, the hold lives in <stateDir>/disk-state.json, not in any run's state.",

	events.UsageAgyFallbackCleared: "The fallback clearing is a RECORD for the journal reader; the latch " +
		"lives in the user-wide ~/.lotan/agy-fallback.json, outside every run's journal, so " +
		"RunState deliberately carries no field for it.",

	events.RunRespawned: "A respawn is HISTORY: the persona was re-spawned once after its budget " +
		"expired, and the spawn it replaces is already in the journal. The budget, elapsed " +
		"and by-whom fields are a record for a person reading the journal, not a fact any " +
		"tick decides on, so RunState deliberately carries no field for them.",

	events.RunSummary: "The terminal summary is a RECORD written once a Build run has ended, for " +
		"telemetry and a person reading the journal. The run's outcome is already folded " +
		"from the events that ended it, and the lane, packages, step durations and counts " +
		"are not facts the scheduler decides on, so they are deliberately not folded into state.",

	events.RunRecord: "The run record header is a RECORD written once a run has ended, " +
		"pointing at record.json for telemetry and a person reading the journal; its " +
		"wall-time numbers and fingerprint are not facts the scheduler decides on, so " +
		"they are deliberately not folded into state.",

	events.RunReviewFindings: "A count-only sample of review findings is a RECORD for " +
		"telemetry and a person reading the journal; no tick decides on the counts, so " +
		"RunState deliberately carries no field for them.",

	events.WorkerSandbox: "Which OS sandbox the wrapper put around the agent is a record for a " +
		"person reading the journal, not a fact any tick decides on, so RunState " +
		"deliberately carries no field for it. It carries ActorWorker, so it is a sign " +
		"of life that advances LastWorkerEventTS and proves WorkerStarted like " +
		"worker.limits, and it is a wrapper-only event: the wrapper writes it before " +
		"the agent starts, so it never clears AwaitingFirstReport.",

	events.WorkerLimits: "What the wrapper managed to impose on itself is a record for a " +
		"person reading the journal, not a fact any tick decides on, so RunState " +
		"deliberately carries no field for it — an applied/dropped list would be " +
		"state nothing reads. What the event DOES move it already moved in the " +
		"preamble: it carries ActorWorker, so it is a sign of life like every other " +
		"pane-side report and advances LastWorkerEventTS. Being a worker event also " +
		"makes it prove WorkerStarted, which is right — the wrapper writes it before " +
		"the agent runs, so it is often the first proof the pane got as far as " +
		"running at all.",

	events.RunRebased: "A successful rebase is HISTORY, not state: the branch moving does " +
		"not change what the run IS, and the base ref, the commit count and the new " +
		"head are in the event for whoever reads the journal. Contrast its sibling " +
		"run.rebase_conflicted, which IS folded, because that one has to stop the " +
		"same doomed rebase being attempted over a working agent's tree every " +
		"interval.",

	events.RunSynced: "A targeted skill sync is HISTORY, not state, like run.rebased: the " +
		"branch gaining a sync commit does not change what the run IS, and the base " +
		"ref, SHAs and updated/skipped paths are in the event for whoever reads the " +
		"journal. Unlike a conflicted rebase there is nothing to stop repeating: the " +
		"next sync is computed from the branch's own HEAD, so it finds nothing new.",

	events.SchedulerReloaded: "A loop re-execing into new code is a fact about the " +
		"PROCESS, not about any run, and its consequence is already folded from the " +
		"other side: the replacement process writes scheduler.started, which is what " +
		"closes an open tick-failure episode. A reloaded with nothing after it is a " +
		"handover that failed, and that is read off the journal directly rather than " +
		"off any field here.",

	events.SchedulerReloadRefused: "A change that was seen and refused left the running " +
		"process exactly as it was, so there is nothing to fold: the old loop is " +
		"still the one running and every field about it is already correct.",

	events.FleetLimits: "The fleet-wide cgroup slice's applied/dropped/unknown lists are " +
		"the same kind of record as worker.limits one level down, and folded for the " +
		"same reason: nothing any tick decides on. Unlike worker.limits it does not " +
		"even move a clock — it is scheduler-actored, so the preamble's " +
		"LastWorkerEventTS is not its business either.",

	events.EpicClosed: "The scheduler records closing a finished epic for the journal " +
		"reader and the tick report; it carries no run state to fold. The close itself " +
		"lives in the tracker, and ending a drain is still focus.cleared's job alone.",

	events.EpicAcceptanceWaived: "A human operator's local acceptance waiver is an audit RECORD " +
		"for the journal reader; the active waiver state lives in the epic bead's " +
		"acceptance_json metadata, outside every run's journal, so RunState deliberately " +
		"carries no field for it.",

	events.Note: "A free-text journal entry. Folding anything out of prose would be " +
		"inventing state, so the fold reads none of it; the scheduler's " +
		"created-workspace note carries workspace binding keys, which " +
		"internal/scheduler reads raw (never folded) to prove a herdr " +
		"workspace is the fleet's own.",
}

// workerUsageEvent is telemetry.WorkerUsageEvent, spelled here so internal/model
// does not import telemetry; fold_first_report_test.go pins the two equal.
const workerUsageEvent = "worker.usage"

// wrapperOnlyEvents are the actor=worker events the wrapper (internal/worker Run)
// writes ITSELF, before the agent starts or after it exits. None of them is the
// agent speaking, so none ends AwaitingFirstReport. An EXCLUSION list on
// purpose: a wrapper event missing from it ends the wait early (a later marker,
// the old behaviour); an agent event missing from an inclusion list would mark
// a working pane stalled.
var wrapperOnlyEvents = map[string]struct{}{
	events.WorkerStarted: {}, events.WorkerLimits: {}, events.WorkerSandbox: {}, workerUsageEvent: {},
	events.WorkerFinished: {}, events.WorkerFailed: {},
}

// apply folds one record: the preamble, then at most one branch, then the
// state unchanged for a name no branch claims.
//
// THE PREAMBLE RUNS BEFORE ANY BRANCH, in this order, and its second half is
// the one that is easy to get wrong. `worker_started` folds from the event NAME
// (the seven names only a process inside the pane can write), but LastWorkerEventTS folds from
// the ACTOR: the worker wrapper stamps ActorWorker on phases, PRs, done, blocked,
// exhausted, molecule reports and `ask` alike, and every one of them is a sign
// of life. Actor, not name, is what proves the pane wrote it — a
// scheduler-authored run.pr_state never carries it.
//
// STRICT EQUALITY on the actor, matching workerExit a file over: an unstamped
// actor is NOT read as a worker's, because the direction that errs safely
// leaves the run alone. And `record.TS != ""` because a worker record with no
// timestamp must not clobber the clock back to empty. The preamble also ends
// AwaitingFirstReport on any worker-actored event that is not a wrapper-only one.
func apply(state RunState, record events.Event, fold *foldState) RunState {
	if events.IsWorkerEvent(record.Event) {
		state.WorkerStarted = true
	}
	if record.Actor == events.ActorWorker && record.TS != "" {
		state.LastWorkerEventTS = record.TS
	}
	if record.Actor == events.ActorWorker {
		if _, wrapper := wrapperOnlyEvents[record.Event]; !wrapper {
			state.AwaitingFirstReport = false
		}
	}
	if handler, ok := foldHandlers[record.Event]; ok {
		return handler(state, record, record.NormalizedData(), fold)
	}
	// A name with no branch: the deliberate no-ops above, and every event from
	// a future scheduler this one has never heard of. Falling through unchanged
	// is the tolerance the whole design rests on — a scheduler that skipped
	// what it could not read is why an old binary can replay a new journal.
	return state
}

// --- the claim and the worktree ---------------------------------------------

func foldRunClaimed(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	state.Lifecycle = LifecycleClaimed
	state.BeadID = stringField(data, "bead", state.BeadID)
	state.Title = stringField(data, "title", state.Title)
	state.Domain = stringField(data, "domain", state.Domain)
	// Absent or empty is Build: a claim written before the key existed, and
	// every Build claim since, carries no workflow.
	state.Workflow = stringField(data, events.RunClaimedWorkflowKey, "")
	if state.Workflow == "" {
		state.Workflow = events.WorkflowBuild
	}
	state.TerminalGate = stringField(data, events.RunClaimedTerminalGateKey, "")
	state.ExternalRef = stringField(data, events.RunClaimedExternalRefKey, "")
	return state
}

func positiveGeneration(data map[string]any) (int, bool) {
	n := integerField(data, events.GenerationKey, nil)
	if n == nil || *n < 1 {
		return 0, false
	}
	return int(*n), true
}

func foldRunRetired(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	state.Retired = true
	state.RetiredRoot = stringField(data, events.RetiredRootKey, state.RetiredRoot)
	if gen, ok := positiveGeneration(data); ok {
		state.Generation = gen
	}
	state.ArchivePath = stringField(data, events.RetiredArchivedToKey, state.ArchivePath)
	state.Lifecycle = LifecycleArchived
	state.PaneID = nil
	return state
}

func foldMoleculeRetired(state RunState, record events.Event, data map[string]any, _ *foldState) RunState {
	root := stringField(data, events.RetiredRootKey, "")
	if root == "" || slices.ContainsFunc(state.RetiredMolecules, func(m RetiredMolecule) bool { return m.Root == root }) {
		return state
	}
	gen := 1
	if g, ok := positiveGeneration(data); ok {
		gen = g
	}
	state.RetiredMolecules = append(slices.Clone(state.RetiredMolecules), RetiredMolecule{
		Root: root, Bead: stringField(data, events.RetiredBeadKey, ""), Generation: gen,
		Reason: stringField(data, events.RetiredReasonKey, ""), PolicyBase: stringField(data, events.RetiredPolicyBaseKey, ""),
		Pin: stringField(data, events.RetiredPinKey, ""), Worktree: stringField(data, events.RetiredWorktreeKey, ""),
		Branch: stringField(data, events.RetiredBranchKey, ""), RetiredAt: record.TS,
	})
	return state
}

func foldRunWorktreeReady(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	if gen, ok := positiveGeneration(data); ok {
		state.Generation = gen
	}
	state.Worktree = stringField(data, "path", state.Worktree)
	state.Branch = stringField(data, "branch", state.Branch)
	state.BaseRef = stringField(data, events.RunWorktreeReadyBaseRefKey, state.BaseRef)
	state.TargetBranch = stringField(data, events.RunWorktreeReadyTargetBranchKey, state.TargetBranch)
	return state
}

// --- attaching to a pane: spawned, adopted, revived -------------------------

// foldRunAttached folds run.spawned, run.adopted and run.revived, which share a
// branch and differ by one flag.
//
// A spawn or revive starts a NEW wrapper process, which owes us a
// worker.started of its own. An adoption does not: that pane's wrapper has been
// running since before this scheduler looked at it, may already have said
// everything it was going to say, and — when the pane is adopted with no
// journal at all — never spoke to us in the first place. So an adoption leaves
// StartedAt and WorkerStarted alone rather than starting a clock nothing is
// ever going to stop. WorkerPID follows the wrapper rather than the event
// name: an adoption keeps it only for the wrapper the run already had, and
// drops it when the adopted pane wears a different one.
func foldRunAttached(state RunState, record events.Event, data map[string]any, fold *foldState) RunState {
	if record.Event == events.RunSpawned {
		if gen, ok := positiveGeneration(data); ok {
			state.Generation = gen
		}
	}
	freshProcess := record.Event == events.RunSpawned || record.Event == events.RunRevived

	previousPane := ""
	if state.PaneID != nil {
		previousPane = *state.PaneID
	}
	// An empty result is
	// no pane at all, not a pane named "".
	paneID := stringField(data, "pane_id", previousPane)

	prevToken, prevEnv := state.SpawnToken, state.SpawnEnv
	var minted string
	var spawnEnv bool
	if freshProcess {
		// Remember whose wrapper went into this pane. A pane the run loses can
		// come back — dragged out and dragged in again — and then this is the
		// only record of what is actually running inside it.
		minted = stringField(data, "spawn", "")
		// Strict bool true: absent, false, "true" or 1 all mean a legacy
		// wrapper. The token is readable by same-user code; the guard it
		// feeds is a guardrail, NOT authentication.
		spawnEnv = minted != "" && data["spawn_env"] == true
		if paneID != "" && minted != "" {
			fold.wrappers[paneID] = minted
		}
	} else {
		// An adoption inherits a wrapper this scheduler did not launch just
		// now, so it cannot assume one: keeping the token of the wrapper it was
		// replaced BY would suppress the adopted wrapper's real exit forever.
		// Two cases, and the difference is whether this journal has ever seen
		// the pane:
		//   - a pane we launched into before — the token we minted for it IS
		//     the identity of what is running there, so learn it back;
		//   - a pane we have never launched into — genuinely unknown, which is
		//     the empty token. Empty is not a wildcard here either: see
		//     fromCurrentWrapper for what an unnamed run accepts.
		minted = fold.wrappers[paneID]
		// Only the same wrapper keeps the marker; a different pane, or an
		// unnamed one, is unknown and so unmarked.
		spawnEnv = minted != "" && minted == prevToken && prevEnv
		// The pid is that wrapper's too: it survives only an adoption of the
		// wrapper the run already had (same token, or none known on either
		// side). Adopting a pane that wears a different token — or one this
		// journal never launched into, after a run that had a token — is a
		// different process, and the lost predecessor's pid would be a dead
		// one that a liveness probe reads as this pane's crash.
		if minted != prevToken {
			state.WorkerPID = nil
		}
		// an adoption inherits a pane whose history this journal may not hold;
		// it is judged on the normal grace.
		state.AwaitingFirstReport = false
	}

	state.Lifecycle = LifecycleRunning
	state.PaneID = nil
	if paneID != "" {
		pane := paneID
		state.PaneID = &pane
	}
	state.TabID = integerField(data, "tab_id", state.TabID)
	state.Lost = false
	state.LostReason = ""

	if freshProcess {
		if record.TS != "" {
			state.StartedAt = record.TS
		}
		state.WorkerStarted = false
		// A fresh wrapper has said nothing of its agent's yet.
		state.AwaitingFirstReport = true
		// A fresh wrapper has not exited, exactly as it has not yet said
		// worker.started; an ADOPTION genuinely inherits a wrapper that may
		// already have exited, so it must keep both ExitCode and Failure.
		// Without this, a run that was SIGHUP'd (exit 129), marked lost and
		// revived carries the dead wrapper's exit code forever, and any
		// consumer of WorkerExited reads a healthy pane as dead.
		state.ExitCode = nil
		state.Failure = ""
		// Same rule as ExitCode, same reason: a fresh process has not reported
		// a pid yet. An ADOPTION of the wrapper the run already had keeps the
		// pid that wrapper reported (or none, if it never has); an adoption of
		// a different wrapper has already dropped it in the adoption branch
		// above, since that pid belonged to the wrapper being replaced.
		state.WorkerPID = nil
		// An adoption inherits nothing here either: the pane was started by a
		// scheduler whose source this one cannot know, which is precisely the
		// "unknown, so treat as stale" case NeedsBriefing reads an empty value
		// as.
		state.SpawnFingerprint = stringField(data, "source_fingerprint", "")
		// Same rule, same reason, for the instructions the pane was handed: an
		// adoption inherits a prompt this scheduler never issued, which is
		// unknown rather than current.
		state.SpawnPromptFingerprint = stringField(data, "prompt_fingerprint", "")
		// The provider the fresh pane runs on; an adoption inherits both.
		state.Provider = stringField(data, events.RunSpawnedProviderKey, "")
		state.WorkerHarness = stringField(data, events.WorkerHarnessKey, "")
		state.WorkerExecutable = stringField(data, events.WorkerExecutableKey, "")
		state.WorkerVersion = stringField(data, events.WorkerVersionKey, "")
		crossFamily, _ := data[events.RunSpawnedCrossFamilyKey].(bool)
		state.CrossFamily = crossFamily
		agyFallback, _ := data[events.RunSpawnedAgyFallbackKey].(bool)
		state.AgyFallback = agyFallback
		// The tier is spawn-only: run.revived relaunches the same agent and
		// never changes it. A run.spawned without a string tier (older journal,
		// untiered persona) reads "", also clearing a tier a released run
		// carried into a re-spawn under the same run id.
		if record.Event == events.RunSpawned {
			tier, _ := data[events.RunSpawnedTierKey].(string)
			state.Tier = tier
		}
	}

	// Minted by the scheduler for the wrapper it is launching right now on a
	// spawn or a revive; on an adoption, read back out of the wrapper table
	// above — the pane's own wrapper, or empty for a pane this journal never
	// launched into.
	state.SpawnToken = minted
	state.SpawnEnv = spawnEnv

	// UNGATED, unlike everything around it: this is the moment we started
	// watching THIS pane, and an adoption starts watching a pane it has never
	// seen before. Without it the stall check judges a second-old pane on the
	// previous agent's clock.
	if record.TS != "" {
		state.PaneAttachedAt = record.TS
	}

	// A new pane cannot inherit the old pane's stall — whatever the scheduler
	// observed about the previous screen no longer applies.
	state.Stalled = false
	state.StalledReason = ""
	state.StalledAt = ""
	// Nor its wedge: that described the previous spawn's scope, and this spawn
	// has its own.
	state.MemoryWedged = false
	state.MemoryWedgedDetail = ""
	state.MemoryWedgedAt = ""
	// The handoff-stuck fact described the old pane too.
	state.HandoffStuck = false
	state.HandoffStuckKind = ""
	state.HandoffStuckReason = ""
	state.HandoffStuckAt = ""
	return state
}

func foldRunAttributed(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	state.Domain = stringField(data, "domain", state.Domain)
	return state
}

// foldRunLost marks the pane gone while the run stays live.
//
// LostReason defaults to "" rather than to the previous value — unlike
// BlockedReason and the other marker reasons — so a second loss with no reason
// does not inherit the first one's.
func foldRunLost(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	state.Lost = true
	state.LostReason = stringField(data, "reason", "")
	state.PaneID = nil
	// The pane the stall observation described is gone; the fact about it goes
	// with it, and so does the wedge, which described that pane's scope.
	state.Stalled = false
	state.StalledReason = ""
	state.StalledAt = ""
	state.MemoryWedged = false
	state.MemoryWedgedDetail = ""
	state.MemoryWedgedAt = ""
	// The handoff-stuck fact described the old pane too.
	state.HandoffStuck = false
	state.HandoffStuckKind = ""
	state.HandoffStuckReason = ""
	state.HandoffStuckAt = ""
	return state
}

// --- the three marker/retraction pairs --------------------------------------
//
// Each pair is a fact somebody REPORTED plus the event that retracts it, and
// the retraction clears EVERY field of the marker rather than just its flag: a
// stale reason on a run that is no longer blocked is a lie with a timestamp on
// it. The three are independent — unblocking must not clear an exhaustion, and
// nothing but run.unstalled clears a stall.

// foldRunBlocked records that the run has nothing it may legally do next.
//
// NOTE THE ASYMMETRY BETWEEN BlockedReason AND BlockedBy, a payload WITHOUT `reason` keeps the previous reason,
// while a payload without `blocked_by` RESETS the id list to empty. The list is
// the reporter's own knowledge of the blockers at the moment it reported; a
// second report that does not name any is not a claim that the old ones still
// hold.
//
// The is-a-list guard is what stops a bare string shattering into
// one blocker per character.
//
// A RunBlockedOffWorkflowKey of exactly the boolean true also sets OffWorkflowParked
// ("Off-workflow detection reads the whole run", contract off-workflow-park);
// absent, false or any other value leaves it as it was. foldRunUnblocked
// deliberately does not clear it, so the park rule fires at most once per run.
func foldRunBlocked(state RunState, record events.Event, data map[string]any, _ *foldState) RunState {
	state.Blocked = true
	if data[events.RunBlockedOffWorkflowKey] == true {
		state.OffWorkflowParked = true
	}
	state.BlockedReason = stringField(data, "reason", state.BlockedReason)
	state.BlockedBy = elemStringList(data["blocked_by"])
	if record.Actor != "" {
		state.BlockedSource = record.Actor
	}
	if record.TS != "" {
		state.BlockedAt = record.TS
	}
	return state
}

// foldRunUnblocked retracts the block and every field of it — but NOT
// OffWorkflowParked, which outlives the block it came with (see
// foldRunBlocked).
func foldRunUnblocked(state RunState, _ events.Event, _ map[string]any, _ *foldState) RunState {
	state.Blocked = false
	state.BlockedReason = ""
	state.BlockedBy = nil
	state.BlockedSource = ""
	state.BlockedAt = ""
	return state
}

func foldRunExhausted(state RunState, record events.Event, data map[string]any, _ *foldState) RunState {
	state.Exhausted = true
	state.ExhaustedReason = stringField(data, "reason", state.ExhaustedReason)
	state.ExhaustedNode = stringField(data, "node", state.ExhaustedNode)
	if record.Actor != "" {
		state.ExhaustedSource = record.Actor
	}
	if record.TS != "" {
		state.ExhaustedAt = record.TS
	}
	return state
}

func foldRunResumed(state RunState, _ events.Event, _ map[string]any, _ *foldState) RunState {
	state.Exhausted = false
	state.ExhaustedReason = ""
	state.ExhaustedNode = ""
	state.ExhaustedSource = ""
	state.ExhaustedAt = ""
	return state
}

// foldRunStalled records the scheduler's own inference that the pane has
// stopped.
//
// THERE IS DELIBERATELY NO StalledSource to fold, unlike a block or an
// exhaustion: only the scheduler can ever write this one — the agent it
// describes has by definition stopped running and so cannot report anything —
// so a source field would carry the same value forever.
func foldRunStalled(state RunState, record events.Event, data map[string]any, _ *foldState) RunState {
	state.Stalled = true
	state.StalledReason = stringField(data, "reason", state.StalledReason)
	if record.TS != "" {
		state.StalledAt = record.TS
	}
	return state
}

// foldRunMemoryWedged records the scheduler's MEASUREMENT that this pane's
// scope can no longer satisfy its own ceiling. See events.RunMemoryWedged.
func foldRunMemoryWedged(state RunState, record events.Event, data map[string]any, _ *foldState) RunState {
	state.MemoryWedged = true
	state.MemoryWedgedDetail = stringField(data, "detail", state.MemoryWedgedDetail)
	if record.TS != "" {
		state.MemoryWedgedAt = record.TS
	}
	return state
}

// foldRunHandoffStuck records the scheduler's assertion that a pending forced
// handoff is stuck on a pane it never closes. See events.RunHandoffStuck.
// (pane_id/tab are not folded: the pane is PaneID, and the tab can go stale.)
func foldRunHandoffStuck(state RunState, record events.Event, data map[string]any, _ *foldState) RunState {
	state.HandoffStuck = true
	state.HandoffStuckKind = stringField(data, "kind", state.HandoffStuckKind)
	state.HandoffStuckReason = stringField(data, "reason", state.HandoffStuckReason)
	if record.TS != "" {
		state.HandoffStuckAt = record.TS
	}
	return state
}

// foldRunHandoffUnstuck retracts the latch. See events.RunHandoffUnstuck.
func foldRunHandoffUnstuck(state RunState, _ events.Event, _ map[string]any, _ *foldState) RunState {
	state.HandoffStuck = false
	state.HandoffStuckKind = ""
	state.HandoffStuckReason = ""
	state.HandoffStuckAt = ""
	return state
}

func foldRunMemoryRecovered(state RunState, _ events.Event, _ map[string]any, _ *foldState) RunState {
	state.MemoryWedged = false
	state.MemoryWedgedDetail = ""
	state.MemoryWedgedAt = ""
	return state
}

func foldRunUnstalled(state RunState, _ events.Event, _ map[string]any, _ *foldState) RunState {
	state.Stalled = false
	state.StalledReason = ""
	state.StalledAt = ""
	return state
}

// --- the one marker that is deliberately unpaired ---------------------------

// foldRunRebaseConflicted folds THE FLAG AND NOTHING ELSE, and there is NO
// retraction event in the vocabulary for it. Both halves of that are deliberate
// and neither is an omission to be tidied away:
//
//   - Only the flag, because why it conflicted is in this event's payload for
//     whoever reads the journal, and in the tick that recorded it. A copy on
//     the board would be state nothing queries.
//   - No retraction, unlike the blocked/exhausted/stalled facts, because the
//     same rebase would conflict the same way next interval and retrying it
//     means checking the base ref out over a working agent's tree once per
//     interval for the rest of the run. The escape hatch is that THE RUN ITSELF
//     IS TRANSIENT: a human who wants the branch moved can rebase it in the
//     worktree by hand, and the fact dies with the run.
//
// So do not "complete the pattern" by inventing a run.rebase_resolved: the
// asymmetry is the design. Its unfolded sibling run.rebased is in
// deliberateNoOps for the mirror-image reason — a rebase that SUCCEEDED changes
// nothing about what the run is.
func foldRunRebaseConflicted(state RunState, _ events.Event, _ map[string]any, _ *foldState) RunState {
	state.RebaseConflicted = true
	return state
}

func foldRunRefreshHeld(state RunState, _ events.Event, _ map[string]any, _ *foldState) RunState {
	state.RefreshHeld = true
	return state
}

func foldRunRefreshHoldReleased(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	if reason, ok := data["reason"].(string); ok && strings.TrimSpace(reason) != "" {
		state.RefreshHeld = false
	}
	return state
}

// --- briefing ---------------------------------------------------------------

// foldRunBriefed records which fingerprints the last briefing was sent for.
//
// A HAND-PUSHED BRIEF CARRIES NO FINGERPRINT AND MUST NOT SATISFY THE AUTOMATIC
// NOTICE: telling a pane one specific thing is not the same as telling it its
// supervisor changed underneath it. Hence `sent_for or previous` on each of the
// two, kept separate so a source notice cannot silence a prompt notice.
func foldRunBriefed(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	if sentFor := stringField(data, "fingerprint", ""); sentFor != "" {
		state.BriefedFingerprint = sentFor
	}
	if promptSentFor := stringField(data, "prompt_fingerprint", ""); promptSentFor != "" {
		state.BriefedPromptFingerprint = promptSentFor
	}
	return state
}

// --- the scheduler's own health, per domain and in the scalars --------------

// foldSchedulerTickFailed FOLDS TWICE OVER, and the pair is the compatibility
// guarantee.
//
// The two scalars fold unconditionally, exactly as they did before the
// per-domain episodes existed — domain plays no part in them — which is what
// keeps a journal written by today's code, carrying no `domain` key at all,
// replaying to BYTE-IDENTICAL scalars. The per-domain entry alongside is the
// new, additive read: see Health for why one shared pair of scalars stops being
// enough once a conductor serves several domains from one loop.
//
// The per-domain value takes the EXISTING episode's `failing_since` when the
// record carries no timestamp, so an episode already open is not restamped.
func foldSchedulerTickFailed(state RunState, record events.Event, data map[string]any, fold *foldState) RunState {
	domain := stringField(data, "domain", "")
	var existing Health
	if i := slices.IndexFunc(fold.healths, func(h Health) bool { return h.Domain == domain }); i >= 0 {
		existing = fold.healths[i]
	}
	since := existing.FailingSince
	if record.TS != "" {
		since = record.TS
	}
	fold.healths = upsertBy(fold.healths, domain, func(h Health) string { return h.Domain },
		Health{Domain: domain, FailingSince: since, Error: stringField(data, "error", existing.Error)})

	if record.TS != "" {
		state.TickFailedAt = record.TS
	}
	state.TickFailure = stringField(data, "error", state.TickFailure)
	return state
}

// foldEpisodeClosed folds scheduler.tick_recovered AND scheduler.started, which
// share a branch.
//
// scheduler.started closes an open failure episode as surely as a recovery
// does, AND IT IS THE ONLY OTHER THING THAT CAN: the tick-health counter is
// per-process, so a recovery is only ever written by the process that was
// failing — and a loop that dies mid-episode (a fatal unhealed start, a Ctrl-C,
// a SIGKILL, a reboot) never writes one. A fresh supervising process taking
// over IS the evidence the old episode is finished; if the cause is still there
// its own first failing tick re-opens one within a single interval. Without
// this second closer the board reports a healthy fleet as failing forever.
//
// PER-DOMAIN HALF, and the two names differ here: scheduler.started clears
// EVERY domain — a fresh supervisor supersedes every episode, the same
// reasoning as the scalar clear, widened to all of them at once — while a
// recovery clears ONLY the domain it names, with a missing `domain` meaning ""
// exactly as worktrees.fetched reads a missing one.
//
// POPPED, NOT ZEROED. A Health is present in the output slice only while its
// episode is OPEN, which is what lets Board.HealthFor read "missing" as
// "healthy" with no second flag to check.
func foldEpisodeClosed(state RunState, record events.Event, data map[string]any, fold *foldState) RunState {
	if record.Event == events.SchedulerStarted {
		fold.healths = []Health{}
	} else {
		d := stringField(data, "domain", "")
		fold.healths = slices.DeleteFunc(fold.healths, func(h Health) bool { return h.Domain == d })
	}
	state.TickFailedAt = ""
	state.TickFailure = ""
	return state
}

// foldSchedulerCompacted records the last home-pane reset, scalars and
// per-domain alike.
//
// NO PAIRED RETRACTION, unlike the failure episode above, and the difference is
// what the fact IS: this records that a reset HAPPENED, not that a condition
// holds. The next one overwrites it, and its own timestamp is what the cooldown
// reads.
func foldSchedulerCompacted(state RunState, record events.Event, data map[string]any, fold *foldState) RunState {
	domain := stringField(data, "domain", "")
	var previous Compaction
	if i := slices.IndexFunc(fold.compactions, func(c Compaction) bool { return c.Domain == domain }); i >= 0 {
		previous = fold.compactions[i]
	}
	at := previous.At
	if record.TS != "" {
		at = record.TS
	}
	fold.compactions = upsertBy(fold.compactions, domain, func(c Compaction) string { return c.Domain },
		Compaction{Domain: domain, At: at, Nonce: stringField(data, "nonce", previous.Nonce)})

	if record.TS != "" {
		state.CompactedAt = record.TS
	}
	state.CompactNonce = stringField(data, "nonce", state.CompactNonce)
	return state
}

// foldSchedulerPromptsSeen records the supervisor-prompt fingerprint this fleet
// has acted on, scalar and per-domain alike.
//
// No retraction, like the reset above: this records a READING THAT WAS ACTED
// ON, and the next reading replaces it.
func foldSchedulerPromptsSeen(state RunState, _ events.Event, data map[string]any, fold *foldState) RunState {
	domain := stringField(data, "domain", "")
	previous := ""
	if i := slices.IndexFunc(fold.promptsSeen, func(p PromptsSeen) bool { return p.Domain == domain }); i >= 0 {
		previous = fold.promptsSeen[i].Supervisor
	}
	fold.promptsSeen = upsertBy(fold.promptsSeen, domain, func(p PromptsSeen) string { return p.Domain },
		PromptsSeen{Domain: domain, Supervisor: stringField(data, "supervisor", previous)})
	state.PromptsSupervisor = stringField(data, "supervisor", state.PromptsSupervisor)
	return state
}

// foldWorktreesFetched stamps one fleet's fetch clock, and ONLY when the record
// carries a timestamp — the clock is the timestamp, so a record without one has
// nothing to say.
//
// STAMPED EVEN WHEN THE FETCH FAILED: the clock records that we WENT, not that
// we came back with anything, and a remote that is down must cost one fetch per
// interval rather than one per tick. Keyed by fleet, because one shared clock
// lets whichever fleet ticks first win every interval and the other's worktrees
// are never refreshed at all.
func foldWorktreesFetched(state RunState, record events.Event, data map[string]any, fold *foldState) RunState {
	if record.TS != "" {
		domain := stringField(data, "domain", "")
		fold.fetches = upsertBy(fold.fetches, domain, func(f Fetch) string { return f.Domain },
			Fetch{Domain: domain, At: record.TS})
	}
	return state
}

// maxMainSyncRecentSpawns bounds the sliding-window spawn timestamp history
// retained in MainSyncState.
const maxMainSyncRecentSpawns = 16

// foldMainSyncStarted marks the `main-sync` pane active and records what it was
// spawned for. It leaves the backoff pair alone: a pane started for a NEW SHA
// pair is not a retry of the failed one, and the scheduler's own comparison
// against the pair decides whether to spawn at all. Copy-on-write, so no earlier
// state's pointer sees the change.
func foldMainSyncStarted(state RunState, record events.Event, data map[string]any, _ *foldState) RunState {
	next := mainSyncCopy(state)
	next.Active = true
	next.PaneID = stringField(data, "pane_id", "")
	next.StartedAt = record.TS
	next.HeadSHA = stringField(data, "head_sha", "")
	next.BaseSHA = stringField(data, "base_sha", "")
	next.BaseRef = stringField(data, "base_ref", "")
	next.Reason = stringField(data, "reason", "")
	if record.TS != "" {
		spawns := append(slices.Clone(next.RecentSpawns), record.TS)
		if len(spawns) > maxMainSyncRecentSpawns {
			spawns = spawns[len(spawns)-maxMainSyncRecentSpawns:]
		}
		next.RecentSpawns = spawns
	}
	state.MainSync = &next
	return state
}

// foldMainSyncCompleted clears the active pane, the backoff pair, and the
// consecutive-failure counter: the primary checkout now contains the base, so
// there is nothing left to back off from.
func foldMainSyncCompleted(state RunState, _ events.Event, _ map[string]any, _ *foldState) RunState {
	next := mainSyncCopy(state)
	next.Active = false
	next.PaneID = ""
	next.BackedOffHead = ""
	next.BackedOffBase = ""
	next.ConsecutiveFailures = 0
	next.LastOutcome = "completed"
	state.MainSync = &next
	return state
}

// foldMainSyncFailed clears the active pane, increments consecutive failures
// for the same HEAD (resetting to 1 when HEAD changed), and records the
// (head, base) pair as backed off, so the scheduler does not respawn a pane
// for the same pair after a restart. outcome is "failed" or "timeout"; a
// record carrying neither is read as "failed", since a failure with no stated
// kind is still a failure.
func foldMainSyncFailed(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	next := mainSyncCopy(state)
	next.Active = false
	next.PaneID = ""
	headSHA := stringField(data, "head_sha", "")
	if next.BackedOffHead != headSHA {
		next.ConsecutiveFailures = 1
	} else {
		next.ConsecutiveFailures++
	}
	next.BackedOffHead = headSHA
	next.BackedOffBase = stringField(data, "base_sha", "")
	next.LastOutcome = stringField(data, "outcome", "failed")
	next.LastReason = stringField(data, "reason", "")
	state.MainSync = &next
	return state
}

// mainSyncCopy returns a copy of state's MainSync (the zero value when none).
func mainSyncCopy(state RunState) MainSyncState {
	if state.MainSync == nil {
		return MainSyncState{}
	}
	return *state.MainSync
}

// --- the pull request and the lifecycle end -------------------------------

func foldRunPRState(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	pr := pullRequestFrom(data, state.PR)
	state.PR = &pr
	return state
}

// foldRunBeadClosed records `bd` confirming the bead is closed — the run's
// agreed completion signal, and what makes it reapable. The pane's own
// worker.completed is not this.
func foldRunBeadClosed(state RunState, _ events.Event, _ map[string]any, _ *foldState) RunState {
	state.BeadClosed = true
	return state
}

func foldRunReaped(state RunState, _ events.Event, _ map[string]any, _ *foldState) RunState {
	state.Lifecycle = LifecycleReaped
	state.PaneID = nil
	return state
}

func foldRunArchived(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	state.Lifecycle = LifecycleArchived
	state.ArchivePath = stringField(data, "path", "")
	state.PaneID = nil
	return state
}

func foldRunReleased(state RunState, _ events.Event, _ map[string]any, _ *foldState) RunState {
	state.Lifecycle = LifecycleReleased
	state.PaneID = nil
	return state
}

// --- what the wrapper inside the pane reports ------------------------------

// foldWorkerStarted records the wrapper coming up, and its pid — but the pid
// ONLY when it is THIS run's own wrapper reporting it.
//
// That is the same identity gate an exit is held to, and for the same reason: a
// pid from a wrapper this run has since been replaced by, or no longer has, is
// not this run's pid to hand a terminate call. A pid absent from the payload
// (pre-pid journals) or from a stale wrapper leaves the field where it was.
func foldWorkerStarted(state RunState, _ events.Event, data map[string]any, fold *foldState) RunState {
	pid := integerField(data, "pid", nil)
	if pid != nil && fromCurrentWrapper(data, state, fold.wrappers) {
		state.WorkerPID = pid
	}
	state.Lifecycle = LifecycleRunning
	state.Phase = stringField(data, "phase", "starting")
	return state
}

// foldWorkerPhase records what the agent says it is doing, and the first
// off-workflow sign: a phase adherence.IsBuildPosition accepts sets
// BuildPositionReported ("Off-workflow detection reads the whole run",
// contracts off-workflow-park and scheduler-package-split).
//
// The phase is read as the JSON string it must be, the way the adherence
// package reads a worker.phase record, rather than through stringField: no rendered
// number or bool can start with a lane prefix, so the two agree, and this one
// cannot drift from the shared definition. Nothing ever clears the flag.
func foldWorkerPhase(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	state.Phase = stringField(data, "phase", state.Phase)
	if phase, ok := data["phase"].(string); ok {
		if adherence.IsBuildPosition(phase) {
			state.BuildPositionReported = true
		}
		if phase == researchEndPhase {
			state.ResearchEnd = researchEndFrom(stringField(data, "detail", ""))
		}
	}
	return state
}

// researchEndPhase is the worker.phase value a Research pane reports when it
// ends, carrying its outcome as key=value detail tokens.
const researchEndPhase = "research.end"

// researchEndFrom parses the whitespace-separated key=value tokens of a
// research.end detail. Tokens without "=" and unknown keys are ignored, so a
// malformed or abandoned report (no epic, no drain) yields a signal with the
// fields it did carry and Drain false. The last occurrence of a key wins.
func researchEndFrom(detail string) *ResearchEndSignal {
	signal := &ResearchEndSignal{}
	for _, token := range strings.Fields(detail) {
		key, value, ok := strings.Cut(token, "=")
		if !ok {
			continue
		}
		switch key {
		case "outcome":
			signal.Outcome = value
		case "epic":
			signal.Epic = value
		case "change":
			signal.Change = value
		case "drain":
			signal.Drain = strings.EqualFold(value, "yes") || strings.EqualFold(value, "true")
		}
	}
	return signal
}

// foldWorkerPR is the pane announcing its own pull request, kept until GitHub
// confirms it.
//
// NOTE THAT 0 IS ACCEPTED HERE, unlike in pullRequestFrom: a reported
// number of 0 really does land. An unreadable or absent number is the only
// thing that drops the event.
func foldWorkerPR(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	number := integerField(data, "number", nil)
	if number == nil {
		return state
	}
	base := NewPullRequest(*number)
	if state.PR != nil {
		base = *state.PR
	}
	base.Number = *number
	base.URL = stringField(data, "url", base.URL)
	state.PR = &base
	return state
}

// foldWorkerCompleted is the pane's own word that it has landed its PR and
// closed its bead. `bd` is still the authority for BeadClosed, but a pane that
// says it is done should read as done immediately.
func foldWorkerCompleted(state RunState, _ events.Event, _ map[string]any, _ *foldState) RunState {
	state.Completed = true
	state.Phase = "done"
	return state
}

// foldWorkerFinished records the wrapper's exit code, gated by workerExit.
//
// WorkerPID DELIBERATELY SURVIVES THIS EVENT, and that is not an oversight to
// be tidied away: the wrapper journals worker.finished the instant its child
// exits and only THEN lingers, so this is exactly the moment the recorded pid
// is a live wrapper waiting for the SIGTERM that reaps its pane. Clearing it
// here leaves every finished-but-lingering pane with no pid to signal, and the
// close-pane fallback does nothing with zero clients attached — a headless
// fleet would leak one pane per run, forever. The stale-pid hazard that argues
// for clearing it (a pre-upgrade pane whose pid has since been reused) is
// answered by the snapshot gate in the terminate path, not here.
func foldWorkerFinished(state RunState, record events.Event, data map[string]any, fold *foldState) RunState {
	if !workerExit(record, state, fold.wrappers) {
		return state
	}
	state.ExitCode = integerField(data, "exit_code", state.ExitCode)
	state.Phase = "finished"
	return state
}

// foldWorkerFailed records the wrapper reporting its agent died, gated by
// workerExit exactly as the exit code is: it sets the other half of
// WorkerExited, so a stale wrapper's failure would cull a live pane just as
// surely.
func foldWorkerFailed(state RunState, record events.Event, data map[string]any, fold *foldState) RunState {
	if !workerExit(record, state, fold.wrappers) {
		return state
	}
	state.Failure = stringField(data, "error", "worker failed")
	return state
}

// --- molecules ------------------------------------------------------------

// foldMoleculePoured records the beads an agent reported as members of a
// molecule it poured, keyed by root.
//
// THE ROOT IS A MEMBER OF ITSELF, which is what makes the root unclaimable
// alongside its arms. A SECOND REPORT FOR THE SAME ROOT ACCUMULATES rather than
// replacing, because arms are bonded after the pour and the architect reports
// more than once — hence setdefault, not assignment.
//
// Members are kept per root as a moleculeMembers entry whose beads slice is
// appended to through the entry's index, so a second report lands on the
// existing entry rather than a copy of it. The root and each member are found
// by key (foldState.moleculeFor, addMember), not by scanning.
//
// EVERY POUR IS ALSO RECORDED AS A DECLARATION, before the ignore list's own
// root gate and whatever it says: RunState.MoleculeDeclarations keeps the
// root and poured_by per pour ("Off-workflow detection reads the whole run",
// contracts off-workflow-park and scheduler-package-split), and
// Board.MoleculeDeclaredBy applies adherence.DeclaresMolecule's rule to it.
// The ignore list is untouched by this, and foldMoleculeForgotten never
// shrinks the history.
//
// The history is APPENDED IN PLACE rather than copied first, unlike the
// copy-on-write slices such as Pauses, and that is measured, not an oversight:
// the scheduler journal accumulates a pour per Build run (see
// foldState.moleculeIndex), so a copy per pour makes Replay quadratic in the
// journal again. It keeps the fold's guarantee for the way Replay drives it —
// one state threaded forward, never forked — because an append writes only
// past the length an earlier state holds, so no earlier state's view changes.
func foldMoleculePoured(state RunState, _ events.Event, data map[string]any, fold *foldState) RunState {
	declaredRoot, _ := data["root"].(string)
	pouredBy, _ := data["poured_by"].(string)
	generation, _ := positiveGeneration(data)
	state.MoleculeDeclarations = append(state.MoleculeDeclarations,
		MoleculeDeclaration{Root: declaredRoot, PouredBy: pouredBy, Generation: generation})

	root := stringField(data, "root", "")
	if root == "" {
		// A report naming no root is ignored rather than crashing: there is
		// nothing to key it by, and inventing a key would make the beads
		// unclaimable with no way to forget them.
		return state
	}
	i := fold.moleculeFor(root)
	// Only a real list is iterated. A bare string would otherwise shatter into
	// one "bead" per character.
	if named, ok := data["beads"].([]any); ok {
		for _, bead := range named {
			fold.addMember(i, elemString(bead))
		}
	}
	return state
}

// foldMoleculeForgotten releases an active molecule's beads, but a retired
// root keeps its membership so its open children remain ignored.
func foldMoleculeForgotten(state RunState, _ events.Event, data map[string]any, fold *foldState) RunState {
	root := stringField(data, "root", "")
	for _, retired := range state.RetiredMolecules {
		if retired.Root == root {
			return state
		}
	}
	fold.forgetMolecule(root)
	return state
}

// --- focus: a set of drains, and the allowances given under each ---------

// setFocuses installs focuses as the drain set; an empty set is stored as nil.
func setFocuses(state RunState, focuses []Focus) RunState {
	if len(focuses) == 0 {
		state.Focuses = nil
		return state
	}
	state.Focuses = focuses
	return state
}

// cloneFocuses copies a drain set for a fold that will return a new state: a
// fresh slice, and a freshly allocated int behind every non-nil MaxPriority,
// so no two fold states ever share a ceiling pointer (design D1: every copy of
// a Focus clones the pointer). Allowed is shared on purpose — a fold that
// changes one drain's Allowed copies that slice itself before appending.
// A nil set clones to nil; setFocuses stores an empty set as nil.
func cloneFocuses(fs []Focus) []Focus {
	out := slices.Clone(fs)
	for i := range out {
		if p := out[i].MaxPriority; p != nil {
			v := *p
			out[i].MaxPriority = &v
		}
	}
	return out
}

// focusCeiling reads focus.set's max_priority with integerField's strict integer
// coercion: a JSON integer 0..4 is the ceiling; absent, null, out of
// range, a fraction (2.5), an exponent literal, a float64, a bool or a
// string ("2") is no ceiling. It returns a freshly allocated int, so no
// two fold states ever share one.
func focusCeiling(data map[string]any) *int {
	n := integerField(data, events.FocusSetMaxPriorityKey, nil)
	if n == nil || *n < 0 || *n > 4 {
		return nil
	}
	v := int(*n)
	return &v
}

// foldFocusSet adds one epic drain to the set, or REPLACES the set with it.
//
// A set carrying mode "add" appends the drain; the same epic already being a
// drain leaves the state unchanged, allowances included. Any other or absent
// mode is the legacy replace: the new drain becomes the whole set. A mode-add
// set also carries an optional ceiling (max_priority, read by focusCeiling);
// the legacy replace never reads max_priority.
//
// A mode-add set with update=true (a real bool) instead replaces only an
// active drain's ceiling (absent or invalid removes it) on a set copied
// through cloneFocuses, keeping position, SetAt, SetBy, Note and Allowed — an
// update never changes the note — and is a no-op for an epic that is not a
// drain. Rollback: a binary from before the update key folds the same record
// as a plain add, so it ignores the update only while the epic is still a
// drain; replaying an update that landed after the drain retired (a clear
// racing the writer's board read) it revives a ceiling-less drain, which this
// fold never does. The "SetAt is record.TS UNCONDITIONALLY" paragraph below applies to
// new drains only, not to the update.
//
// A REPLACEMENT EMPTIES THE ALLOWANCES, and that is the point rather than a
// side effect: an allowance is a human clearing one `no-auto` bead BY NAME for
// unattended work, given for a drain, not for a bead forever. A fresh Focus
// value is what makes that automatic — there is no field to forget to clear.
//
// An empty `epic` returns the state unchanged: there is no such thing as being
// focused on nothing, and the event that ends a drain is focus.cleared.
//
// SetAt is record.TS UNCONDITIONALLY (no `or previous`), because this is a
// brand-new Focus and there is no previous value to keep.
func foldFocusSet(state RunState, record events.Event, data map[string]any, _ *foldState) RunState {
	epic := stringField(data, "epic", "")
	if epic == "" {
		return state
	}
	next := Focus{
		Epic:  epic,
		SetAt: record.TS,
		SetBy: stringField(data, "set_by", record.Actor),
		Note:  stringField(data, "note", ""),
	}
	if stringField(data, events.FocusSetModeKey, "") == events.FocusSetModeAdd {
		i := slices.IndexFunc(state.Focuses, func(f Focus) bool { return f.Epic == epic })
		if journalBool(data[events.FocusSetUpdateKey]) {
			if i < 0 || state.Focuses[i].Bead {
				return state
			}
			focuses := cloneFocuses(state.Focuses)
			focuses[i].MaxPriority = focusCeiling(data)
			return setFocuses(state, focuses)
		}
		if i >= 0 {
			return state
		}
		next.Bead = stringField(data, events.FocusSetDrainKindKey, "") == events.FocusSetDrainKindBead
		if !next.Bead {
			next.MaxPriority = focusCeiling(data)
		}
		return setFocuses(state, append(cloneFocuses(state.Focuses), next))
	}
	return setFocuses(state, []Focus{next})
}

// foldFocusBeadAllowed appends one bead a human cleared by name to one drain.
//
// The allowance attaches to the drain named by the event's epic key; without
// one it attaches only when exactly one drain is active, since with several
// there is no telling which was meant. Returned unchanged: an empty bead, no
// such drain — an allowance for a bead nobody is draining has nothing to
// attach to, and inventing a drain to hold it would be worse than dropping it
// — and a bead already allowed, which keeps the list a set.
//
// The drain slice and its Allowed are copied rather than mutated, so an
// earlier state cannot change under it: appending to the original's backing
// array would be a write into a value some earlier fold step still holds —
// the slice through cloneFocuses, so every drain's ceiling pointer is fresh too.
func foldFocusBeadAllowed(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	bead := stringField(data, "bead", "")
	if bead == "" {
		return state
	}
	epic := stringField(data, events.FocusAllowedEpicKey, "")
	i := -1
	if epic != "" {
		i = slices.IndexFunc(state.Focuses, func(f Focus) bool { return f.Epic == epic })
	} else if len(state.Focuses) == 1 {
		i = 0
	}
	if i < 0 || slices.Contains(state.Focuses[i].Allowed, bead) {
		return state
	}
	focuses := cloneFocuses(state.Focuses)
	focuses[i].Allowed = append(append([]string{}, focuses[i].Allowed...), bead)
	return setFocuses(state, focuses)
}

// foldFocusCleared ends drains — but A CLEAR THAT NAMES AN EPIC ENDS ONLY THAT
// DRAIN.
//
// Without that check, a focus.cleared written for the epic that was just
// replaced — the auto-clear noticing the old one closed, arriving a tick after
// somebody re-focused — would silently cancel the NEW drain, and the fleet
// would drift back to the backlog with nothing in any report saying why. A
// named epic that is not a drain changes nothing. A clear naming nothing (or
// an empty epic) ends every drain, which is the by-hand case. The surviving
// drains are copied through cloneFocuses, so the new state shares no ceiling
// pointer with the old.
func foldFocusCleared(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	ended := stringField(data, "epic", "")
	if ended == "" {
		return setFocuses(state, nil)
	}
	i := slices.IndexFunc(state.Focuses, func(f Focus) bool { return f.Epic == ended })
	if i < 0 {
		return state
	}
	return setFocuses(state, slices.Delete(cloneFocuses(state.Focuses), i, i+1))
}

// --- pause: an operator stopping admission, globally or per fleet ---------

// normalizeDomain is the fold's own spelling of a fleet domain key: trimmed and
// lower-cased. Model-local on purpose — the model does not import the fleets
// package — so a pause written as "Infra" and one read for "infra" meet.
func normalizeDomain(domain string) string {
	return strings.ToLower(strings.TrimSpace(domain))
}

// setPauses installs pauses as the pause set; an empty set is stored as nil.
func setPauses(state RunState, pauses []Pause) RunState {
	if len(pauses) == 0 {
		state.Pauses = nil
		return state
	}
	state.Pauses = pauses
	return state
}

// foldPauseSet adds one pause, keyed by its normalized domain (empty is every
// fleet).
//
// IDEMPOTENT PER SCOPE: a pause for a scope that is already paused leaves the
// state unchanged, so the first set's SetAt, SetBy and Note stand and two racing
// `pause` commands produce two records and one effect. The slice is cloned
// before the append, so no earlier state changes under it.
func foldPauseSet(state RunState, record events.Event, data map[string]any, _ *foldState) RunState {
	key := normalizeDomain(stringField(data, events.PauseDomainKey, ""))
	if slices.ContainsFunc(state.Pauses, func(p Pause) bool { return p.Domain == key }) {
		return state
	}
	next := Pause{
		Domain: key,
		SetAt:  record.TS,
		SetBy:  stringField(data, "set_by", record.Actor),
		Note:   stringField(data, "note", ""),
	}
	return setPauses(state, append(slices.Clone(state.Pauses), next))
}

// foldPauseCleared lifts pauses — but A CLEAR THAT NAMES A DOMAIN LIFTS ONLY
// THAT FLEET'S OWN PAUSE.
//
// A clear with no domain (or an empty one) lifts every pause, the global one
// and every fleet's own. A named clear removes the entry for that domain and
// never the global entry: lifting one fleet's pause must not resume a fleet the
// operator paused everywhere. A named domain with no pause of its own changes
// nothing.
func foldPauseCleared(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	key := normalizeDomain(stringField(data, events.PauseDomainKey, ""))
	if key == "" {
		return setPauses(state, nil)
	}
	i := slices.IndexFunc(state.Pauses, func(p Pause) bool { return p.Domain == key })
	if i < 0 {
		return state
	}
	return setPauses(state, slices.Delete(slices.Clone(state.Pauses), i, i+1))
}

// --- epic closeouts: one entry per epic mid-merge-or-release ---------------

// closeoutStages is the closed set of stages foldEpicCloseoutUpdated accepts.
var closeoutStages = map[string]CloseoutStage{
	string(CloseoutPROpen):                CloseoutPROpen,
	string(CloseoutAcceptanceQueued):      CloseoutAcceptanceQueued,
	string(CloseoutAcceptanceRunning):     CloseoutAcceptanceRunning,
	string(CloseoutAcceptanceRemediating): CloseoutAcceptanceRemediating,
	string(CloseoutAcceptanceEscalated):   CloseoutAcceptanceEscalated,
	string(CloseoutAwaitingReleasePR):     CloseoutAwaitingReleasePR,
	string(CloseoutAwaitingRelease):       CloseoutAwaitingRelease,
	string(CloseoutReleaseFailed):         CloseoutReleaseFailed,
	string(CloseoutPostMerge):             CloseoutPostMerge,
}

// foldEpicCloseoutUpdated upserts the epic's closeout from the record's full
// snapshot. See events.EpicCloseoutUpdated.
//
// StartedAt is the record's ts for a new entry or a new stage and is otherwise
// carried, so timeout_minutes stays accurate across restarts. UpdatedAt is
// always the record's ts. AlertedAt is per episode: a new episode (a new stage,
// a failure with a new detail or run, or a new release PR) clears it, so it
// alerts once; any other update carries an alert already given forward to the
// new UpdatedAt, so a mere CI change does not alert again.
func foldEpicCloseoutUpdated(state RunState, record events.Event, data map[string]any, fold *foldState) RunState {
	epic := stringField(data, "epic", "")
	stage, ok := closeoutStages[stringField(data, "stage", "")]
	if epic == "" || !ok {
		return state
	}
	intOf := func(key string) int {
		if n := integerField(data, key, nil); n != nil {
			return int(*n)
		}
		return 0
	}
	next := EpicCloseout{
		Epic:              epic,
		Stage:             stage,
		PRNumber:          intOf("pr_number"),
		PRURL:             stringField(data, "pr_url", ""),
		PRCI:              stringField(data, "pr_ci", ""),
		MergeSHA:          stringField(data, "merge_sha", ""),
		ReleaseMode:       stringField(data, "release_mode", ""),
		ReleasePRMerge:    stringField(data, "release_pr_merge", ""),
		ReleasePRNumber:   intOf("release_pr_number"),
		ReleasePRURL:      stringField(data, "release_pr_url", ""),
		ReleasePRMergeSHA: stringField(data, "release_pr_merge_sha", ""),
		ReleaseRunID:      stringField(data, "release_run_id", ""),
		ReleaseRunURL:     stringField(data, "release_run_url", ""),
		ReleaseTag:        stringField(data, "release_tag", ""),
		AcceptanceStatus:  stringField(data, "acceptance_status", ""),
		AcceptanceHeadSHA: stringField(data, "acceptance_head_sha", ""),
		AcceptanceRound:   intOf("acceptance_round"),
		Detail:            stringField(data, "detail", ""),
		StartedAt:         record.TS,
		UpdatedAt:         record.TS,
	}
	i := slices.IndexFunc(fold.epicCloseouts, func(c EpicCloseout) bool { return c.Epic == epic })
	if i >= 0 {
		prev := fold.epicCloseouts[i]
		if prev.Stage == stage {
			next.StartedAt = prev.StartedAt
		}
		newEpisode := prev.Stage != stage || next.ReleasePRNumber != prev.ReleasePRNumber ||
			(stage == CloseoutReleaseFailed && (next.Detail != prev.Detail || next.ReleaseRunID != prev.ReleaseRunID)) ||
			(stage == CloseoutAcceptanceEscalated && (next.Detail != prev.Detail || next.AcceptanceHeadSHA != prev.AcceptanceHeadSHA))
		switch {
		case newEpisode:
			// A new episode intentionally leaves AlertedAt empty (alert pending).
		case prev.AlertedAt != "" && prev.AlertedAt == prev.UpdatedAt:
			next.AlertedAt = next.UpdatedAt
		default:
			next.AlertedAt = prev.AlertedAt
		}
		fold.epicCloseouts[i] = next
		return state
	}
	fold.epicCloseouts = append(fold.epicCloseouts, next)
	return state
}

// foldEpicCloseoutCleared removes the epic's closeout. See
// events.EpicCloseoutCleared.
func foldEpicCloseoutCleared(state RunState, _ events.Event, data map[string]any, fold *foldState) RunState {
	epic := stringField(data, "epic", "")
	fold.epicCloseouts = slices.DeleteFunc(fold.epicCloseouts, func(c EpicCloseout) bool { return c.Epic == epic })
	return state
}

// foldEpicCloseoutAlerted marks the epic's current episode alerted. A record
// naming another episode (updated_at not the entry's UpdatedAt) folds nothing.
// See events.EpicCloseoutAlerted.
func foldEpicCloseoutAlerted(state RunState, _ events.Event, data map[string]any, fold *foldState) RunState {
	epic := stringField(data, "epic", "")
	at := stringField(data, "updated_at", "")
	i := slices.IndexFunc(fold.epicCloseouts, func(c EpicCloseout) bool { return c.Epic == epic })
	if i >= 0 && at != "" && at == fold.epicCloseouts[i].UpdatedAt {
		fold.epicCloseouts[i].AlertedAt = at
	}
	return state
}

// --- research requests: a queue of pending intent ------------------------

// setResearchRequests installs requests as the pending set; an empty set is
// stored as nil.
func setResearchRequests(state RunState, requests []ResearchRequest) RunState {
	if len(requests) == 0 {
		state.ResearchRequests = nil
		return state
	}
	state.ResearchRequests = requests
	return state
}

// foldResearchRequested appends one pending research request, in journal
// order. Returned unchanged: an empty bead — there is no such thing as a
// request for nothing — and a bead already pending, which keeps the queue one
// request per bead (the first request's time, actor and title stand).
//
// RequestedAt is record.TS unconditionally: this is a brand-new request. The
// slice is copied rather than appended to in place, so an earlier state
// cannot change under it (the copy-on-write foldFocusSet uses).
func foldResearchRequested(state RunState, record events.Event, data map[string]any, _ *foldState) RunState {
	bead := stringField(data, events.ResearchBeadKey, "")
	if bead == "" {
		return state
	}
	if slices.ContainsFunc(state.ResearchRequests, func(r ResearchRequest) bool { return r.Bead == bead }) {
		return state
	}
	next := ResearchRequest{
		Bead:        bead,
		Title:       stringField(data, events.ResearchTitleKey, ""),
		Domain:      stringField(data, events.ResearchDomainKey, ""),
		RequestedBy: stringField(data, events.ResearchRequestedByKey, record.Actor),
		RequestedAt: record.TS,
	}
	return setResearchRequests(state, append(slices.Clone(state.ResearchRequests), next))
}

// foldResearchSettled folds research.dispatched and research.withdrawn, which
// end a request the same way: the request for their bead leaves the pending
// set. A bead not pending (or an empty one) returns the state unchanged — a
// settlement for a request nobody is waiting on has nothing to remove. What
// the run became, or why the request was refused, is in the event for whoever
// reads the journal; the dispatched run's own claim carries its workflow.
func foldResearchSettled(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	bead := stringField(data, events.ResearchBeadKey, "")
	i := slices.IndexFunc(state.ResearchRequests, func(r ResearchRequest) bool { return r.Bead == bead })
	if bead == "" || i < 0 {
		return state
	}
	return setResearchRequests(state, slices.Delete(slices.Clone(state.ResearchRequests), i, i+1))
}

// --- per-bead death tallies ----------------------------------------------

// foldBeadAttemptFailed counts one dead run of a bead.
//
// IT COUNTS EVENTS rather than trusting the payload's `attempt` number: that
// key exists so a human reading the journal cold does not have to count, and
// trusting it would let one mis-stamped line reset or inflate the tally the
// circuit breaker reads. A report with no bead is ignored rather than crashing.
//
// The archive path is APPENDED ONLY WHEN IT IS NON-EMPTY, so the list holds
// journals a human can actually go and read, oldest first.
func foldBeadAttemptFailed(state RunState, record events.Event, data map[string]any, fold *foldState) RunState {
	bead := stringField(data, "bead", "")
	if bead == "" {
		return state
	}
	previous := BeadAttempts{Bead: bead}
	if i := slices.IndexFunc(fold.attempts, func(a BeadAttempts) bool { return a.Bead == bead }); i >= 0 {
		previous = fold.attempts[i]
	}
	updated := previous
	updated.Count = previous.Count + 1
	updated.LastReason = stringField(data, "reason", previous.LastReason)
	updated.LastExitCode = integerField(data, "exit_code", previous.LastExitCode)
	if record.TS != "" {
		updated.LastAt = record.TS
	}
	if archive := stringField(data, "archive", ""); archive != "" {
		updated.Archives = append(append([]string{}, previous.Archives...), archive)
	}
	fold.attempts = upsertBy(fold.attempts, bead, func(a BeadAttempts) string { return a.Bead }, updated)
	return state
}

// foldBeadAttemptsCleared voids the tally — written when the bead completes
// normally, and when the breaker fires, so a bead reopened afterwards starts
// from zero rather than being blocked again on its first death.
func foldBeadAttemptsCleared(state RunState, _ events.Event, data map[string]any, fold *foldState) RunState {
	bead := stringField(data, "bead", "")
	fold.attempts = slices.DeleteFunc(fold.attempts, func(a BeadAttempts) bool { return a.Bead == bead })
	return state
}

// --- pull-request review loop ------------------------------------------------

// foldRunPRFeedbackSeen advances the review cursor and records the "ask"-mode
// question the feedback waits on (none when the record names none).
func foldRunPRFeedbackSeen(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	state.ReviewFeedbackCursor = stringField(data, events.RunPRFeedbackCursorKey, state.ReviewFeedbackCursor)
	state.ReviewQuestionID = stringField(data, events.RunPRFeedbackQuestionKey, "")
	return state
}

// foldRunPRFeedbackDispatched advances the review cursor, counts one more
// review-loop round and settles any pending review question.
func foldRunPRFeedbackDispatched(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	state.ReviewFeedbackCursor = stringField(data, events.RunPRFeedbackCursorKey, state.ReviewFeedbackCursor)
	state.ReviewLoopRounds++
	state.ReviewQuestionID = ""
	return state
}

// foldBudgetWarn records that the run's API spend warning was delivered.
func foldBudgetWarn(state RunState, _ events.Event, _ map[string]any, _ *foldState) RunState {
	state.BudgetWarned = true
	return state
}

// --- human in the loop ----------------------------------------------------

// foldInputRequested records a question, REPLACING any question of the same id
// (and with it any answer that question had, since a fresh Question's Answer is
// nil). A request with no id is dropped: there would be no way to answer it.
//
// The actor falls back to ActorWorker for an unstamped record, because the
// overwhelming majority of questions come from panes.
func foldInputRequested(state RunState, record events.Event, data map[string]any, fold *foldState) RunState {
	qid := stringField(data, "question_id", "")
	if qid == "" {
		return state
	}
	actor := record.Actor
	if actor == "" {
		actor = events.ActorWorker
	}
	// Options are guarded with an is-a-list check (bead tevel-m9zu6.11), so a
	// string, a map, a number and a bool all yield no options. That guard covers
	// the PAYLOAD's own shape; it says nothing about what is inside a list.
	// A container element renders as ""
	fold.questions = upsertBy(fold.questions, qid, func(q Question) string { return q.ID }, Question{
		ID:      qid,
		Text:    stringField(data, "question", ""),
		Actor:   actor,
		Options: elemStringList(data["options"]),
		AskedAt: record.TS,
		// Only a JSON true marks the question admin-only.
		AdminOnly: data[events.InputRequestedAdminOnlyKey] == true,
	})
	return state
}

// foldInputAnswered attaches an answer to a question that EXISTS. An answer for
// an unknown question is ignored — there is nothing for it to answer, and
// inventing a question out of an answer would put text on the board no
// questioner wrote.
//
// AN EMPTY ANSWER STILL ANSWERS: the answer is stored as read, so Answer becomes
// a pointer TO the empty string, and Question.Pending — a nil check — goes false. That is what the
// pointer is for.
func foldInputAnswered(state RunState, record events.Event, data map[string]any, fold *foldState) RunState {
	qid := stringField(data, "question_id", "")
	i := slices.IndexFunc(fold.questions, func(q Question) bool { return q.ID == qid })
	if i < 0 {
		return state
	}
	existing := fold.questions[i]
	answer := stringField(data, "answer", "")
	existing.Answer = &answer
	existing.AnsweredAt = record.TS
	// A missing or non-string value reads as "" (no hub attribution).
	existing.AnsweredBy, _ = data[events.InputAnsweredByKey].(string)
	existing.AnsweredRole, _ = data[events.InputAnsweredRoleKey].(string)
	fold.questions[i] = existing
	return state
}

// elemStringList is a guarded list read: the stringified elements when value is
// a list, nil otherwise.
//
// The guard is the whole content of the function. Without it a bare string
// payload — `{"blocked_by": "tevel-7brd"}` or `{"options": "ab"}`, which is
// exactly what a hand-written line looks like — shatters into ONE ELEMENT PER
// CHARACTER: the board reports that many open blockers, each with a
// single-letter id, or that many single-letter answers to choose between.
func elemStringList(value any) []string {
	list, ok := value.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		out = append(out, elemString(item))
	}
	return out
}

// foldRunParked records that the scheduler flagged the bead for follow-up. See events.RunParked.
func foldRunParked(state RunState, record events.Event, data map[string]any, _ *foldState) RunState {
	if record.TS != "" && record.TS != state.ParkedAt {
		state.HumanAlertedAt = ""
		state.BlockerCommented = nil
	}
	state.HumanGate = parseHumanGate(data["human_gate"])
	state.ParkFlagged = true
	state.ParkLabel = stringField(data, "label", "")
	pending, _ := data["label_pending"].(bool)
	state.ParkLabelPending = pending && state.ParkLabel != ""
	if record.TS != "" {
		state.ParkedAt = record.TS
	}
	return state
}

// foldRunParkLabeled confirms the pending label is on the bead. See events.RunParkLabeled. A record
// outside a parking episode folds nothing.
func foldRunParkLabeled(state RunState, _ events.Event, _ map[string]any, _ *foldState) RunState {
	if state.ParkFlagged {
		state.ParkLabelPending = false
	}
	return state
}

// foldRunUnparked retracts the flag. See events.RunUnparked.
func foldRunUnparked(state RunState, _ events.Event, _ map[string]any, _ *foldState) RunState {
	state.ParkFlagged = false
	state.ParkLabel = ""
	state.ParkLabelPending = false
	state.ParkedAt = ""
	state.HumanGate = nil
	state.HumanAlertedAt = ""
	state.BlockerCommented = nil
	return state
}

// humanGateKinds are the human_gate kinds a run.parked record may carry.
var humanGateKinds = map[string]struct{}{
	"needs-spec": {}, "excluded-label": {}, "outside-focus": {},
	"exhausted": {}, "unnamed-block": {}, "strand": {},
}

// parseHumanGate reads a run.parked human_gate value: nil unless it is an object; an unknown kind
// folds to "", a non-string action to "", and non-string or empty blockers are dropped.
func parseHumanGate(value any) *HumanGate {
	m, ok := value.(map[string]any)
	if !ok {
		return nil
	}
	gate := &HumanGate{}
	if kind, ok := m["kind"].(string); ok {
		if _, known := humanGateKinds[kind]; known {
			gate.Kind = kind
		}
	}
	gate.Action, _ = m["action"].(string)
	if list, ok := m["blockers"].([]any); ok {
		for _, item := range list {
			if id, ok := item.(string); ok && id != "" {
				gate.Blockers = append(gate.Blockers, id)
			}
		}
	}
	return gate
}

// foldRunHumanAlerted records the episode as alerted. See events.RunHumanAlerted. A record outside the
// current episode folds nothing.
func foldRunHumanAlerted(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	at := stringField(data, "parked_at", "")
	if state.ParkFlagged && at != "" && at == state.ParkedAt {
		state.HumanAlertedAt = at
	}
	return state
}

// foldRunBlockerCommented records a blocker as commented, copy-on-write. See events.RunBlockerCommented.
// A record outside the current episode folds nothing.
func foldRunBlockerCommented(state RunState, _ events.Event, data map[string]any, _ *foldState) RunState {
	at := stringField(data, "parked_at", "")
	id := stringField(data, "blocker_id", "")
	if !state.ParkFlagged || at == "" || at != state.ParkedAt || id == "" {
		return state
	}
	m := make(map[string]bool, len(state.BlockerCommented)+1)
	for k, v := range state.BlockerCommented {
		m[k] = v
	}
	m[id] = true
	state.BlockerCommented = m
	return state
}

func foldDeployAuthGranted(state RunState, record events.Event, data map[string]any, _ *foldState) RunState {
	grantID := stringField(data, events.DeployAuthGrantIDKey, "")
	if grantID == "" {
		return state
	}
	noExpiry, _ := data[events.DeployAuthNoExpiryKey].(bool)
	expiresAt := stringField(data, events.DeployAuthExpiresAtKey, "")
	if noExpiry {
		expiresAt = ""
	} else {
		if expiresAt == "" {
			return state
		}
		if _, err := time.Parse(time.RFC3339, expiresAt); err != nil {
			return state
		}
	}
	state.DeployAuth = &DeployAuth{
		GrantID:   grantID,
		GrantedBy: stringField(data, events.DeployAuthGrantedByKey, ""),
		GrantedAt: record.TS,
		ExpiresAt: expiresAt,
		NoExpiry:  noExpiry,
		Note:      stringField(data, events.DeployAuthNoteKey, ""),
	}
	return state
}

func foldDeployAuthRevoked(state RunState, record events.Event, data map[string]any, _ *foldState) RunState {
	if state.DeployAuth == nil || state.DeployAuth.RevokedAt != "" {
		return state
	}
	grantID := stringField(data, events.DeployAuthGrantIDKey, "")
	if grantID != "" && grantID != state.DeployAuth.GrantID {
		return state
	}
	revoked := *state.DeployAuth
	revoked.RevokedAt = record.TS
	revoked.RevokedBy = stringField(data, events.DeployAuthRevokedByKey, "")
	revoked.RevokeNote = stringField(data, events.DeployAuthReasonKey, "")
	state.DeployAuth = &revoked
	return state
}
