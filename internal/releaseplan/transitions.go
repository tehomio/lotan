package releaseplan

import (
	"fmt"
	"slices"
	"strings"
)

// Release plan states (hub_release_plans.state). PlanNone is the pseudo-state
// of a plan that does not exist yet.
const (
	PlanNone                      = ""
	PlanDraft                     = "draft"
	PlanAwaitingPlanApproval      = "awaiting_plan_approval"
	PlanActive                    = "active"
	PlanQualifying                = "qualifying"
	PlanAwaitingPromotionApproval = "awaiting_promotion_approval"
	PlanPromoting                 = "promoting"
	PlanSoaking                   = "soaking"
	PlanReleased                  = "released"
	PlanFrozen                    = "frozen"
	PlanNeedsHuman                = "needs_human"
	PlanCancelled                 = "cancelled"
)

// Release promotion statuses (hub_release_promotions.status). PromoNone is
// the pseudo-status of a promotion that does not exist yet.
const (
	PromoNone           = ""
	PromoPending        = "pending"
	PromoDeploying      = "deploying"
	PromoSoaking        = "soaking"
	PromoHealthy        = "healthy"
	PromoRolledBack     = "rolled_back"
	PromoRollbackFailed = "rollback_failed"
	PromoFrozen         = "frozen"
)

// PlanStates lists every stored release plan state; PromoStatuses every
// stored promotion status.
var (
	PlanStates = []string{
		PlanDraft, PlanAwaitingPlanApproval, PlanActive, PlanQualifying, PlanAwaitingPromotionApproval,
		PlanPromoting, PlanSoaking, PlanReleased, PlanFrozen, PlanNeedsHuman, PlanCancelled,
	}
	PromoStatuses = []string{
		PromoPending, PromoDeploying, PromoSoaking, PromoHealthy, PromoRolledBack, PromoRollbackFailed, PromoFrozen,
	}
)

// Actor is who causes a transition: a RoleSupervisor token, a RoleAdmin person
// (the release owner or another admin), or the hub itself (its routes'
// automatic follow-ups, ReleasePipelineManager and the soak-failure handler).
type Actor string

// Actors.
const (
	ActorSupervisor Actor = "supervisor"
	ActorAdmin      Actor = "admin"
	ActorHub        Actor = "hub"
)

// Actors lists every actor.
var Actors = []Actor{ActorSupervisor, ActorAdmin, ActorHub}

// Event names what causes a transition.
type Event string

// Release plan events.
const (
	// EventCreate stores a new plan (POST /release-plans).
	EventCreate Event = "create"
	// EventRequestPlanApproval opens a plan's release-plan-approve card.
	EventRequestPlanApproval Event = "request_plan_approval"
	// EventAutoAdmit admits a patch plan that requires no plan approval.
	EventAutoAdmit Event = "auto_admit"
	// EventApprovePlan applies a person's approval of a release-plan-approve card.
	EventApprovePlan Event = "approve_plan"
	// EventRejectPlan applies a person's rejection of a release-plan-approve card.
	EventRejectPlan Event = "reject_plan"
	// EventQualificationRunning records queued or running RC evidence.
	EventQualificationRunning Event = "qualification_running"
	// EventQualificationPassed records passed (or waived) RC evidence of a
	// plan that requires promote approval: the release-promote card for that
	// exact head is requested, never granted.
	EventQualificationPassed Event = "qualification_passed"
	// EventAutoPromote starts promoting a qualified plan that requires no
	// promote approval.
	EventAutoPromote Event = "auto_promote"
	// EventQualificationFailed records a failed RC with cycles left.
	EventQualificationFailed Event = "qualification_failed"
	// EventQualificationExhausted records a failed RC on its last cycle.
	EventQualificationExhausted Event = "qualification_exhausted"
	// EventPromote is an admin's direct promotion (POST /release-plans/{id}/promote).
	EventPromote Event = "promote"
	// EventApprovePromote applies a person's approval of a release-promote card.
	EventApprovePromote Event = "approve_promote"
	// EventRejectPromote applies a person's rejection of a release-promote card.
	EventRejectPromote Event = "reject_promote"
	// EventReleased records that the Release Please PR of the plan's head was
	// released: the Ring 1 soak opens.
	EventReleased Event = "released"
	// EventSoakHealthy records a healthy Ring 1 soak: the plan is released.
	EventSoakHealthy Event = "soak_healthy"
	// EventSoakFailed is the automatic freeze of queued plans after a failed soak.
	EventSoakFailed Event = "soak_failed"
	// EventFreeze is a manual freeze (POST /release-plans/{id}/freeze).
	EventFreeze Event = "freeze"
	// EventRecordWaiting records a non-state fact on a live plan (the
	// owner-wait reason, an approval card id) without moving it.
	EventRecordWaiting Event = "record_waiting"
	// EventRetry returns the plan of a release run with release control to
	// active for the run's next attempt: its fixes merged and every gate,
	// qualification and the soak run again.
	EventRetry Event = "retry"
	// EventCarryPromote starts promoting a retried plan whose release run
	// carried a person's promote approval over from an earlier attempt to
	// the new head (release control only).
	EventCarryPromote Event = "carry_promote"
	// EventUnfreeze returns a plan a release run's failed soak froze to the
	// state it had, once that run released.
	EventUnfreeze Event = "unfreeze"
	// EventAdminUnfreeze is an admin's way out of any freeze (POST
	// /release-plans/{id}/unfreeze, release control only): the plan goes to
	// the state a release run's freeze recorded for it, back to plan
	// approval when it has a migration collision, or else to needs_human.
	EventAdminUnfreeze Event = "admin_unfreeze"
)

// Release promotion events.
const (
	// EventPromoOpen opens a promotion row (Ring 0b staging, Ring 1, Ring 2).
	EventPromoOpen Event = "promo_open"
	// EventPromoStaged records a Ring 0b staging deploy outcome or refusal.
	EventPromoStaged Event = "promo_staged"
	// EventPromoHealthy records a healthy Ring 1 soak.
	EventPromoHealthy Event = "promo_healthy"
	// EventPromoFleet opens Ring 2 for the fleet rollout.
	EventPromoFleet Event = "promo_fleet"
	// EventPromoSoakFailed records a failed Ring 1 soak.
	EventPromoSoakFailed Event = "promo_soak_failed"
	// EventPromoRecord records a non-status fact (soak id, fix bead).
	EventPromoRecord Event = "promo_record"
)

// PlanEvents and PromoEvents list every event of each table.
var (
	PlanEvents = []Event{
		EventCreate, EventRequestPlanApproval, EventAutoAdmit, EventApprovePlan, EventRejectPlan,
		EventQualificationRunning, EventQualificationPassed, EventAutoPromote, EventQualificationFailed,
		EventQualificationExhausted, EventPromote, EventApprovePromote, EventRejectPromote, EventReleased,
		EventSoakHealthy, EventSoakFailed, EventFreeze, EventRecordWaiting, EventRetry, EventCarryPromote,
		EventUnfreeze, EventAdminUnfreeze,
	}
	PromoEvents = []Event{
		EventPromoOpen, EventPromoStaged, EventPromoHealthy, EventPromoFleet, EventPromoSoakFailed, EventPromoRecord,
	}
)

// Transition is one allowed state change.
type Transition struct {
	From, To string
	Event    Event
	// Actors may cause it.
	Actors []Actor
	// OwnerGated transitions move a release forward: while an admin owns the
	// release, a supervisor or the hub may not cause them (unless the hub is
	// applying a person's decision); an admin who is not the owner is warned.
	OwnerGated bool
	// PersonPastApproval transitions pass an approval: when the plan requires
	// that approval, only a person may cause it (an admin, or the hub applying
	// a card a person approved).
	PersonPastApproval bool
	// NoApprovalRequired transitions exist only for plans that do not require
	// the approval they would otherwise pass (patch admission, auto promote).
	NoApprovalRequired bool
	// CardHeadPinned transitions need the approved card's head to be the
	// plan's head (a plan with no recorded head takes the card's).
	CardHeadPinned bool
	// CurrentOnly promotion transitions apply only to the current Ring 1
	// promotion.
	CurrentOnly bool
	// RollbackRan promotion transitions record a restored runtime and need a
	// rollback that really ran.
	RollbackRan bool
}

var (
	allActors   = []Actor{ActorSupervisor, ActorAdmin, ActorHub}
	routeActors = []Actor{ActorSupervisor, ActorAdmin}
	personHub   = []Actor{ActorAdmin, ActorHub}
	hubOnly     = []Actor{ActorHub}
	adminOnly   = []Actor{ActorAdmin}

	// qualifiable plans accept RC evidence.
	qualifiable = []string{PlanActive, PlanQualifying, PlanAwaitingPromotionApproval, PlanNeedsHuman}
	// queued plans are frozen by a failed soak.
	queued = []string{
		PlanDraft, PlanAwaitingPlanApproval, PlanActive, PlanQualifying, PlanAwaitingPromotionApproval,
		PlanPromoting, PlanSoaking,
	}
	// live plans are reconciled by the manager.
	live = []string{
		PlanDraft, PlanAwaitingPlanApproval, PlanActive, PlanQualifying, PlanAwaitingPromotionApproval,
		PlanPromoting, PlanSoaking, PlanNeedsHuman,
	}
)

func many(froms []string, ev Event, to string, t Transition) []Transition {
	out := make([]Transition, 0, len(froms))
	for _, f := range froms {
		t.From, t.Event, t.To = f, ev, to
		out = append(out, t)
	}
	return out
}

func selfLoops(froms []string, ev Event, t Transition) []Transition {
	out := make([]Transition, 0, len(froms))
	for _, f := range froms {
		t.From, t.Event, t.To = f, ev, f
		out = append(out, t)
	}
	return out
}

// PlanTransitions is the one table of allowed release plan state changes.
// Every writer of a plan's state goes through CheckPlan; anything not listed
// is refused. Cancelled and released plans have no way out. A frozen plan
// leaves only through EventUnfreeze, which the hub causes for the plans a
// release run's failed soak froze once that run released, or through
// EventAdminUnfreeze, an admin's explicit unfreeze; a freeze keeps it
// frozen.
var PlanTransitions = slices.Concat(
	[]Transition{
		{From: PlanNone, Event: EventCreate, To: PlanActive, Actors: routeActors, OwnerGated: true, NoApprovalRequired: true},
		{From: PlanNone, Event: EventCreate, To: PlanAwaitingPlanApproval, Actors: routeActors, OwnerGated: true},
		{From: PlanDraft, Event: EventRequestPlanApproval, To: PlanAwaitingPlanApproval, Actors: hubOnly},
		{From: PlanAwaitingPlanApproval, Event: EventRequestPlanApproval, To: PlanAwaitingPlanApproval, Actors: hubOnly},
		{From: PlanDraft, Event: EventAutoAdmit, To: PlanActive, Actors: hubOnly, OwnerGated: true, NoApprovalRequired: true},
	},
	many([]string{PlanDraft, PlanAwaitingPlanApproval}, EventApprovePlan, PlanActive,
		Transition{Actors: personHub, OwnerGated: true, PersonPastApproval: true}),
	many([]string{PlanDraft, PlanAwaitingPlanApproval}, EventRejectPlan, PlanCancelled,
		Transition{Actors: personHub, PersonPastApproval: true}),
	// RC evidence: recording facts, never gated by the owner, never passing
	// an approval.
	[]Transition{
		{From: PlanActive, Event: EventQualificationRunning, To: PlanQualifying, Actors: allActors},
		{From: PlanAwaitingPromotionApproval, Event: EventQualificationRunning, To: PlanQualifying, Actors: allActors},
		{From: PlanNeedsHuman, Event: EventQualificationRunning, To: PlanQualifying, Actors: allActors},
	},
	selfLoops(qualifiable, EventQualificationRunning, Transition{Actors: allActors}),
	many([]string{PlanActive, PlanQualifying, PlanNeedsHuman}, EventQualificationPassed, PlanAwaitingPromotionApproval,
		Transition{Actors: allActors}),
	selfLoops(qualifiable, EventQualificationPassed, Transition{Actors: allActors}),
	many([]string{PlanActive, PlanQualifying}, EventAutoPromote, PlanPromoting,
		Transition{Actors: allActors, OwnerGated: true, NoApprovalRequired: true}),
	many([]string{PlanQualifying, PlanAwaitingPromotionApproval, PlanNeedsHuman}, EventQualificationFailed, PlanActive,
		Transition{Actors: allActors}),
	selfLoops(qualifiable, EventQualificationFailed, Transition{Actors: allActors}),
	many(qualifiable, EventQualificationExhausted, PlanNeedsHuman, Transition{Actors: allActors}),
	many(qualifiable, EventPromote, PlanPromoting,
		Transition{Actors: adminOnly, OwnerGated: true, PersonPastApproval: true}),
	[]Transition{
		{From: PlanAwaitingPromotionApproval, Event: EventApprovePromote, To: PlanPromoting, Actors: personHub,
			OwnerGated: true, PersonPastApproval: true, CardHeadPinned: true},
		{From: PlanPromoting, Event: EventReleased, To: PlanSoaking, Actors: hubOnly},
		{From: PlanPromoting, Event: EventSoakHealthy, To: PlanReleased, Actors: allActors, OwnerGated: true},
		{From: PlanSoaking, Event: EventSoakHealthy, To: PlanReleased, Actors: allActors, OwnerGated: true},
		{From: PlanReleased, Event: EventSoakHealthy, To: PlanReleased, Actors: allActors, OwnerGated: true},
	},
	many(qualifiable, EventRejectPromote, PlanNeedsHuman, Transition{Actors: personHub, PersonPastApproval: true}),
	many(queued, EventSoakFailed, PlanFrozen, Transition{Actors: allActors}),
	many(append(slices.Clone(live), PlanFrozen), EventFreeze, PlanFrozen, Transition{Actors: routeActors}),
	selfLoops(live, EventRecordWaiting, Transition{Actors: hubOnly}),
	// Release control: a run's retry, its carried promote approval and the
	// thaw of the plans its failed soak froze.
	many([]string{PlanQualifying, PlanAwaitingPromotionApproval, PlanPromoting, PlanSoaking, PlanNeedsHuman}, EventRetry, PlanActive,
		Transition{Actors: hubOnly, OwnerGated: true}),
	many([]string{PlanActive, PlanQualifying, PlanAwaitingPromotionApproval}, EventCarryPromote, PlanPromoting,
		Transition{Actors: hubOnly, OwnerGated: true}),
	unfreezeTransitions(),
	// An admin's way out of any freeze: it moves the release forward again,
	// so a non-owner admin is warned.
	adminUnfreezeTransitions(),
)

// unfreezeTransitions return a frozen plan to any state a failed soak
// freezes.
func unfreezeTransitions() []Transition {
	out := make([]Transition, 0, len(queued))
	for _, to := range queued {
		out = append(out, Transition{From: PlanFrozen, Event: EventUnfreeze, To: to, Actors: hubOnly})
	}
	return out
}

// adminUnfreezeTransitions let an admin return a frozen plan to any state a
// failed soak freezes, or to needs_human.
func adminUnfreezeTransitions() []Transition {
	out := make([]Transition, 0, len(queued)+1)
	for _, to := range append(slices.Clone(queued), PlanNeedsHuman) {
		out = append(out, Transition{From: PlanFrozen, Event: EventAdminUnfreeze, To: to, Actors: adminOnly, OwnerGated: true})
	}
	return out
}

// PromoTransitions is the one table of allowed release promotion status
// changes.
//
// A failed soak report on the current Ring 1 promotion while it is deploying
// or soaking makes a rollback due. rolled_back records a rollback that ran
// and restored the runtime; rollback_failed records a due rollback that did
// not restore it, whether it ran and failed or could not run at all (no
// linked soak id, an unreadable or foreign soak record, no rollback runner,
// a handler error before a rollback result is known): a bad release may
// still be live. When no rollback is due (a late or repeated report on a
// healthy, superseded or finished promotion) the promotion becomes or stays
// frozen, or keeps its earlier failure state; it never becomes
// rollback_failed.
var PromoTransitions = slices.Concat(
	[]Transition{
		{From: PromoNone, Event: EventPromoOpen, To: PromoDeploying, Actors: hubOnly},
		{From: PromoNone, Event: EventPromoOpen, To: PromoSoaking, Actors: hubOnly},
		{From: PromoNone, Event: EventPromoOpen, To: PromoPending, Actors: allActors},
		{From: PromoDeploying, Event: EventPromoStaged, To: PromoHealthy, Actors: hubOnly},
		{From: PromoDeploying, Event: EventPromoStaged, To: PromoFrozen, Actors: hubOnly},
		{From: PromoDeploying, Event: EventPromoStaged, To: PromoPending, Actors: hubOnly},
		{From: PromoPending, Event: EventPromoStaged, To: PromoDeploying, Actors: hubOnly},
		{From: PromoSoaking, Event: EventPromoHealthy, To: PromoHealthy, Actors: allActors, OwnerGated: true, CurrentOnly: true},
		{From: PromoDeploying, Event: EventPromoHealthy, To: PromoHealthy, Actors: allActors, OwnerGated: true, CurrentOnly: true},
		{From: PromoFrozen, Event: EventPromoHealthy, To: PromoHealthy, Actors: hubOnly, OwnerGated: true, CurrentOnly: true},
		{From: PromoHealthy, Event: EventPromoHealthy, To: PromoHealthy, Actors: allActors, OwnerGated: true},
		{From: PromoPending, Event: EventPromoFleet, To: PromoDeploying, Actors: hubOnly, OwnerGated: true},
		{From: PromoSoaking, Event: EventPromoSoakFailed, To: PromoRolledBack, Actors: allActors, CurrentOnly: true, RollbackRan: true},
		{From: PromoDeploying, Event: EventPromoSoakFailed, To: PromoRolledBack, Actors: allActors, CurrentOnly: true, RollbackRan: true},
		{From: PromoSoaking, Event: EventPromoSoakFailed, To: PromoRollbackFailed, Actors: allActors, CurrentOnly: true},
		{From: PromoDeploying, Event: EventPromoSoakFailed, To: PromoRollbackFailed, Actors: allActors, CurrentOnly: true},
	},
	many([]string{PromoPending, PromoDeploying, PromoSoaking, PromoHealthy, PromoFrozen}, EventPromoSoakFailed, PromoFrozen,
		Transition{Actors: allActors}),
	selfLoops([]string{PromoRolledBack, PromoRollbackFailed}, EventPromoSoakFailed, Transition{Actors: allActors}),
	selfLoops(PromoStatuses, EventPromoRecord, Transition{Actors: hubOnly}),
)

// Request asks whether one transition may happen.
type Request struct {
	From, To string
	Event    Event
	Actor    Actor
	// Owned is set while an admin owns the release; IsOwner when the actor is
	// that admin.
	Owned, IsOwner bool
	// PersonDecided is set when the hub applies a decision a person made on an
	// approval card.
	PersonDecided bool
	// ApprovalRequired is set when the plan requires the approval the event
	// would pass (plan approval for admission, promote approval for promotion).
	ApprovalRequired bool
	// CardHeadSHA and PlanHeadSHA are the approved card's head and the plan's.
	CardHeadSHA, PlanHeadSHA string
	// Current is set when the promotion is the current Ring 1 promotion.
	Current bool
	// RollbackRan is set when a rollback really ran for the promotion and
	// restored the runtime.
	RollbackRan bool
	// HeadChanged is set when the write moves the plan's head_sha;
	// PromoteApprovalRequired when the plan requires promote approval. A
	// promoting or soaking plan whose promote approval pins its head never
	// changes it.
	HeadChanged, PromoteApprovalRequired bool
}

// Refusal codes of a TransitionError.
const (
	CodeInvalidState     = "invalid-plan-state"
	CodeInvalidPromotion = "release-promotion-conflict"
	CodeActorNotAllowed  = "actor-not-allowed"
	CodeOwnedByOther     = "release-owned-by-other"
	CodeApprovalRequired = "approval-required"
	CodeHeadMismatch     = "head-mismatch"
	CodeNotCurrent       = "release-promotion-not-current"
	CodeNoRollback       = "rollback-not-run"
)

// TransitionError is a refused transition.
type TransitionError struct {
	Code string
	Req  Request
	msg  string
}

func (e *TransitionError) Error() string { return e.msg }

// Decision is an allowed transition.
type Decision struct {
	Transition Transition
	// WarnOwner is set when a non-owner admin moves an owned release forward.
	WarnOwner bool
}

// CheckPlan decides a release plan transition against PlanTransitions.
func CheckPlan(req Request) (Decision, error) {
	return check(PlanTransitions, req, CodeInvalidState, "release plan")
}

// CheckPromo decides a release promotion transition against PromoTransitions.
func CheckPromo(req Request) (Decision, error) {
	return check(PromoTransitions, req, CodeInvalidPromotion, "release promotion")
}

func check(table []Transition, req Request, invalid, what string) (Decision, error) {
	refuse := func(code, format string, args ...any) (Decision, error) {
		return Decision{}, &TransitionError{Code: code, Req: req, msg: fmt.Sprintf(format, args...)}
	}
	i := slices.IndexFunc(table, func(t Transition) bool { return t.From == req.From && t.Event == req.Event && t.To == req.To })
	if i < 0 {
		return refuse(invalid, "%s cannot go from %s to %s on %s", what, stateName(req.From), stateName(req.To), req.Event)
	}
	t := table[i]
	person := req.Actor == ActorAdmin || (req.Actor == ActorHub && req.PersonDecided)
	switch {
	case !slices.Contains(t.Actors, req.Actor):
		return refuse(CodeActorNotAllowed, "%s may not cause %s on a %s %s", req.Actor, req.Event, stateName(req.From), what)
	case t.NoApprovalRequired && req.ApprovalRequired:
		return refuse(CodeApprovalRequired, "%s %s requires a person's approval", what, stateName(req.From))
	case t.PersonPastApproval && !person:
		return refuse(CodeApprovalRequired, "only a person may cause %s", req.Event)
	case t.CardHeadPinned && (strings.TrimSpace(req.CardHeadSHA) == "" ||
		(strings.TrimSpace(req.PlanHeadSHA) != "" && !strings.EqualFold(strings.TrimSpace(req.CardHeadSHA), strings.TrimSpace(req.PlanHeadSHA)))):
		return refuse(CodeHeadMismatch, "approved head %s is not the plan's head %s", req.CardHeadSHA, req.PlanHeadSHA)
	case t.CurrentOnly && !req.Current:
		return refuse(CodeNotCurrent, "only the current Ring 1 promotion may cause %s", req.Event)
	case req.HeadChanged && req.PromoteApprovalRequired && (req.From == PlanPromoting || req.From == PlanSoaking):
		return refuse(CodeHeadMismatch, "a %s %s pinned to its approved head never changes head_sha", stateName(req.From), what)
	case t.RollbackRan && !req.RollbackRan:
		return refuse(CodeNoRollback, "%s records a restored runtime but no rollback ran", req.Event)
	}
	d := Decision{Transition: t}
	if t.OwnerGated && req.Owned && !req.IsOwner {
		if !person {
			return refuse(CodeOwnedByOther, "release is owned by an admin; %s may not cause %s", req.Actor, req.Event)
		}
		d.WarnOwner = req.Actor == ActorAdmin
	}
	return d, nil
}

func stateName(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

// FreezeOnSoakFailureStates are the plan states a failed soak freezes (the
// From states of EventSoakFailed).
func FreezeOnSoakFailureStates() []string {
	var out []string
	for _, t := range PlanTransitions {
		if t.Event == EventSoakFailed {
			out = append(out, t.From)
		}
	}
	return out
}
