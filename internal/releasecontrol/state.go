package releasecontrol

import (
	"fmt"
	"slices"

	"github.com/tehomio/lotan/internal/releaseplan"
)

// RunState is the state of a release run (hub_release_runs.state).
type RunState string

// Run states. RunStateNone is the pseudo-state of a run not yet stored.
const (
	RunStateNone           RunState = ""
	StatePreparing         RunState = "preparing"
	StateMerging           RunState = "merging"
	StateQualifying        RunState = "qualifying"
	StateAwaitingPromotion RunState = "awaiting_promotion"
	StateReleasing         RunState = "releasing"
	StateRollingOut        RunState = "rolling_out"
	StateSoaking           RunState = "soaking"
	StateUpdatingFleet     RunState = "updating_fleet"
	StateReleased          RunState = "released"
	StateRollingBack       RunState = "rolling_back"
	// StateFixing is stored by the v13 schema but entered by no transition
	// today; a run found in it can still be cancelled.
	StateFixing     RunState = "fixing"
	StateRetrying   RunState = "retrying"
	StateNeedsHuman RunState = "needs_human"
	StateCancelled  RunState = "cancelled"
)

// RunStates lists every stored run state.
var RunStates = []RunState{
	StatePreparing, StateMerging, StateQualifying, StateAwaitingPromotion, StateReleasing, StateRollingOut,
	StateSoaking, StateUpdatingFleet, StateReleased, StateRollingBack, StateFixing, StateRetrying, StateNeedsHuman, StateCancelled,
}

// stepStates are the states of a run walking its step table.
var stepStates = []RunState{
	StatePreparing, StateMerging, StateQualifying, StateAwaitingPromotion, StateReleasing, StateRollingOut,
	StateSoaking, StateUpdatingFleet,
}

// Terminal reports whether no transition leaves s.
func (s RunState) Terminal() bool { return s == StateReleased || s == StateCancelled }

// StepStatus is the status of one release step (hub_release_steps.status).
type StepStatus string

// Step statuses.
const (
	// StepPending: no intent saved; nothing outside was touched.
	StepPending StepStatus = "pending"
	// StepStarted: the intent is saved and the step may have acted.
	StepStarted StepStatus = "started"
	// StepDispatched: an operator workflow was dispatched, not yet claimed.
	StepDispatched StepStatus = "dispatched"
	// StepRunning: the outside work is known and running (external_ref set).
	StepRunning StepStatus = "running"
	// StepAwaitingConfirmation: paused for a person (no configured workflow).
	StepAwaitingConfirmation StepStatus = "awaiting_confirmation"
	StepSucceeded            StepStatus = "succeeded"
	StepFailed               StepStatus = "failed"
	StepSkipped              StepStatus = "skipped"
)

// StepStatuses lists every stored step status.
var StepStatuses = []StepStatus{
	StepPending, StepStarted, StepDispatched, StepRunning, StepAwaitingConfirmation, StepSucceeded, StepFailed, StepSkipped,
}

// InFlight reports whether a step saved its intent but has no result yet.
func (s StepStatus) InFlight() bool {
	return s == StepStarted || s == StepDispatched || s == StepRunning
}

// Done reports whether a step finished without failing.
func (s StepStatus) Done() bool { return s == StepSucceeded || s == StepSkipped }

// RunEvent names what moves a run.
type RunEvent string

// Run events.
const (
	// EventStart stores a run for an approved plan.
	EventStart RunEvent = "start"
	// EventAdvance moves to the state of the next step of the table.
	EventAdvance RunEvent = "advance"
	// EventComplete records that every step passed.
	EventComplete RunEvent = "complete"
	// EventFail records a failed attempt, a stop rule or an escalation; the
	// target state comes from OnFailure or AfterRollback.
	EventFail RunEvent = "fail"
	// EventRollbackVerified records a verified rollback.
	EventRollbackVerified RunEvent = "rollback_verified"
	// EventRetry starts the next attempt after its fixes merged.
	EventRetry RunEvent = "retry"
	// EventResume is a person resuming a run that needs a human.
	EventResume RunEvent = "resume"
	// EventCancel is a person cancelling a run.
	EventCancel RunEvent = "cancel"
)

// RunTransition is one allowed run state change.
type RunTransition struct {
	From, To RunState
	Event    RunEvent
	Actors   []releaseplan.Actor
	// OwnerGated transitions start new work or are a person's action on the
	// run (resume, cancel): while an admin other than the actor owns the
	// release, the hub may not cause them, and a non-owner admin is warned.
	OwnerGated bool
}

var (
	hubOnly              = []releaseplan.Actor{releaseplan.ActorHub}
	adminOnly            = []releaseplan.Actor{releaseplan.ActorAdmin}
	adminOrSupervisor    = []releaseplan.Actor{releaseplan.ActorAdmin, releaseplan.ActorSupervisor}
	hubSupervisorOrAdmin = []releaseplan.Actor{releaseplan.ActorHub, releaseplan.ActorSupervisor, releaseplan.ActorAdmin}
	// rollbackStates may have merged the rollout; a failure there rolls back.
	rollbackStates = []RunState{StateRollingOut, StateSoaking}
	// retryStates fail into a fix and retry when nothing was rolled out. A
	// failed fleet update only escalates.
	retryStates = []RunState{
		StatePreparing, StateMerging, StateQualifying, StateAwaitingPromotion, StateReleasing, StateRollingOut, StateSoaking,
	}
)

func runMany(froms []RunState, ev RunEvent, to RunState, t RunTransition) []RunTransition {
	out := make([]RunTransition, 0, len(froms))
	for _, f := range froms {
		if f == to && ev == EventAdvance {
			continue
		}
		t.From, t.Event, t.To = f, ev, to
		out = append(out, t)
	}
	return out
}

// RunTransitions is the one table of allowed run state changes, after the
// design's failure diagram: an attempt either releases, rolls back (failure
// after the rollout), or goes to retrying (failure before it); a verified
// rollback goes to retrying; retrying starts the next attempt or needs a
// human. Only a person resumes or cancels.
var RunTransitions = func() []RunTransition {
	var out []RunTransition
	out = append(out, RunTransition{From: RunStateNone, Event: EventStart, To: StatePreparing, Actors: hubOnly, OwnerGated: true})
	for _, to := range stepStates {
		out = append(out, runMany(stepStates, EventAdvance, to, RunTransition{Actors: hubOnly, OwnerGated: true})...)
	}
	out = append(out, runMany([]RunState{StateSoaking, StateUpdatingFleet}, EventComplete, StateReleased,
		RunTransition{Actors: hubOnly, OwnerGated: true})...)
	out = append(out, runMany(retryStates, EventFail, StateRetrying, RunTransition{Actors: hubOnly})...)
	out = append(out, runMany(rollbackStates, EventFail, StateRollingBack, RunTransition{Actors: hubOnly})...)
	out = append(out, runMany(append(slices.Clone(stepStates), StateRollingBack, StateRetrying), EventFail, StateNeedsHuman,
		RunTransition{Actors: hubOnly})...)
	out = append(out,
		RunTransition{From: StateRollingBack, Event: EventRollbackVerified, To: StateRetrying, Actors: hubOnly},
		RunTransition{From: StateRetrying, Event: EventRetry, To: StatePreparing, Actors: hubOnly, OwnerGated: true},
	)
	// A person resumes a run that needs a human at its stored step, into its
	// failed rollback, or into retrying to start the next attempt. A supervisor
	// may also resume into merging, qualifying, or releasing once the failed
	// gate is green.
	for _, to := range append(slices.Clone(stepStates), StateRollingBack, StateRetrying) {
		actors := adminOnly
		if to == StateMerging || to == StateQualifying || to == StateReleasing {
			actors = adminOrSupervisor
		}
		out = append(out, RunTransition{From: StateNeedsHuman, Event: EventResume, To: to, Actors: actors, OwnerGated: true})
	}
	// While retrying after a failed main_ci, qualification, or release gate,
	// the hub (for main_ci and release), a supervisor, or an admin may resume
	// into that gate once it is green.
	out = append(out,
		RunTransition{From: StateRetrying, Event: EventResume, To: StateMerging, Actors: hubSupervisorOrAdmin, OwnerGated: true},
		RunTransition{From: StateRetrying, Event: EventResume, To: StateQualifying, Actors: adminOrSupervisor, OwnerGated: true},
		RunTransition{From: StateRetrying, Event: EventResume, To: StateReleasing, Actors: hubSupervisorOrAdmin, OwnerGated: true},
	)
	out = append(out, runMany(append(slices.Clone(stepStates), StateRollingBack, StateFixing, StateRetrying, StateNeedsHuman), EventCancel, StateCancelled,
		RunTransition{Actors: adminOnly, OwnerGated: true})...)
	return out
}()

// RunRequest asks whether one run transition may happen.
type RunRequest struct {
	From, To RunState
	Event    RunEvent
	Actor    releaseplan.Actor
	// Owned is set while an admin owns the release; IsOwner when the actor is
	// that admin.
	Owned, IsOwner bool
}

// CodeInvalidRunState refuses a run transition the table does not list. An
// actor or owner refusal uses releaseplan.CodeActorNotAllowed or
// releaseplan.CodeOwnedByOther.
const CodeInvalidRunState = "invalid-release-run-state"

// RunTransitionError is a refused run transition.
type RunTransitionError struct {
	Code string
	Req  RunRequest
	msg  string
}

func (e *RunTransitionError) Error() string { return e.msg }

// RunDecision is an allowed run transition.
type RunDecision struct {
	Transition RunTransition
	// WarnOwner is set when an admin who is not the owner moves an owned run.
	WarnOwner bool
}

// CheckRun decides a run transition against RunTransitions. While an admin
// owns the release, the hub may record results and failures but may not
// start new work; another admin may, with a warning.
func CheckRun(req RunRequest) (RunDecision, error) {
	refuse := func(code, format string, args ...any) (RunDecision, error) {
		return RunDecision{}, &RunTransitionError{Code: code, Req: req, msg: fmt.Sprintf(format, args...)}
	}
	i := slices.IndexFunc(RunTransitions, func(t RunTransition) bool {
		return t.From == req.From && t.Event == req.Event && t.To == req.To
	})
	if i < 0 {
		return refuse(CodeInvalidRunState, "release run cannot go from %s to %s on %s", orNone(string(req.From)), orNone(string(req.To)), req.Event)
	}
	t := RunTransitions[i]
	if !slices.Contains(t.Actors, req.Actor) {
		return refuse(releaseplan.CodeActorNotAllowed, "%s may not cause %s on a %s release run", req.Actor, req.Event, orNone(string(req.From)))
	}
	d := RunDecision{Transition: t}
	if t.OwnerGated && req.Owned && !req.IsOwner {
		if req.Actor != releaseplan.ActorAdmin {
			return refuse(releaseplan.CodeOwnedByOther, "release is owned by an admin; %s may not cause %s", req.Actor, req.Event)
		}
		d.WarnOwner = true
	}
	return d, nil
}

// Step is one stored step of the current attempt.
type Step struct {
	Spec   StepSpec
	Status StepStatus
}

// View is what Next needs to know about a run.
type View struct {
	// Steps are the current attempt's steps in Seq order.
	Steps []Step
	// OwnedByOther is set while an admin other than the controller owns the
	// release.
	OwnedByOther bool
	// Relookup is set after a restart or when the release was returned: the
	// outside state may have moved without the controller.
	Relookup bool
}

// ActionKind is what the controller does next.
type ActionKind string

// Action kinds.
const (
	// ActionStart saves the step's intent and acts.
	ActionStart ActionKind = "start"
	// ActionLookup looks up the step's outside result (Lookups) and adopts
	// it before acting; the step is never repeated without it.
	ActionLookup ActionKind = "lookup"
	// ActionAwait waits for the in-flight step or a person's confirmation.
	ActionAwait ActionKind = "await"
	// ActionHold starts nothing: another admin owns the release, or the run
	// has no steps to act on.
	ActionHold ActionKind = "hold"
	// ActionHandleFailure hands the failed step to OnFailure.
	ActionHandleFailure ActionKind = "handle_failure"
	// ActionComplete: every step passed.
	ActionComplete ActionKind = "complete"
)

// Action is the controller's next action on one step.
type Action struct {
	Kind ActionKind
	// Step is the step it concerns; zero for ActionComplete.
	Step    StepSpec
	Lookups []Lookup
}

// Next decides the controller's next action on a run (design §3 restart and
// ownership rules):
//
//   - the first step that is not done is the current one;
//   - an in-flight step after a restart or a return is looked up, never
//     repeated; otherwise the controller awaits its result, also while
//     another admin owns the release, so the step finishes and is recorded;
//   - a pending step starts, unless another admin owns the release (hold) or
//     the outside state must be reread first (lookup);
//   - a failed step goes to OnFailure;
//   - a status this version does not know counts as in flight;
//   - a run whose steps are all done completes, unless another admin owns
//     the release (hold); a run with no steps holds and never completes.
func Next(v View) Action {
	if len(v.Steps) == 0 {
		return Action{Kind: ActionHold}
	}
	i := slices.IndexFunc(v.Steps, func(s Step) bool { return !s.Status.Done() })
	if i < 0 {
		if v.OwnedByOther {
			return Action{Kind: ActionHold}
		}
		return Action{Kind: ActionComplete}
	}
	s := v.Steps[i]
	lookup := Action{Kind: ActionLookup, Step: s.Spec, Lookups: Lookups(s.Spec.Kind)}
	switch s.Status {
	case StepFailed:
		return Action{Kind: ActionHandleFailure, Step: s.Spec}
	case StepAwaitingConfirmation:
		return Action{Kind: ActionAwait, Step: s.Spec}
	case StepPending:
		switch {
		case v.OwnedByOther:
			return Action{Kind: ActionHold, Step: s.Spec}
		case v.Relookup:
			return lookup
		}
		return Action{Kind: ActionStart, Step: s.Spec}
	}
	// In flight, or a status this version does not know: it may have acted.
	if v.Relookup {
		return lookup
	}
	return Action{Kind: ActionAwait, Step: s.Spec}
}
