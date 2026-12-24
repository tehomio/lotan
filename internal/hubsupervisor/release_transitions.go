package hubsupervisor

import (
	"errors"
	"strings"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releaseplan"
)

// AuditActionReleaseTransitionSkipped records a manager step the transition
// table refused: the step is skipped and the reason kept.
const AuditActionReleaseTransitionSkipped = "release_pipeline.transition_skipped"

// allowPlan decides a manager plan transition against the table; a refusal
// is skipped with its reason recorded. card is the approval card a person
// decided when the hub applies that decision.
func (r *plRun) allowPlan(from, next hubstore.ReleasePlan, event releaseplan.Event, card *hubstore.Approval) bool {
	req := releaseplan.Request{
		From: from.State, To: next.State, Event: event, Actor: releaseplan.ActorHub,
		Owned:                   r.owner != nil,
		HeadChanged:             !strings.EqualFold(strings.TrimSpace(from.RCHeadSHA), strings.TrimSpace(next.RCHeadSHA)),
		PromoteApprovalRequired: from.RequiresPromoteApproval,
	}
	switch event {
	case releaseplan.EventAutoAdmit, releaseplan.EventApprovePlan, releaseplan.EventRejectPlan:
		req.ApprovalRequired = from.RequiresPlanApproval || from.TrainKind != hubstore.ReleaseTrainKindPatch
	default:
		req.ApprovalRequired = from.RequiresPromoteApproval
	}
	if card != nil {
		req.PersonDecided = card.DecidedBy != "" && card.DecidedBy != r.m.actor()
		if d, err := releaseplan.ParsePromoteApprovalDetails(card.DetailsJSON); err == nil {
			req.CardHeadSHA, req.PlanHeadSHA = d.HeadSHA, from.RCHeadSHA
		}
	}
	if _, err := releaseplan.CheckPlan(req); err != nil {
		r.skipped(from.PlanID, err)
		return false
	}
	return true
}

// transitionDecided is transition for an event that applies a person's
// decision on card.
func (r *plRun) transitionDecided(from, next hubstore.ReleasePlan, event releaseplan.Event, card hubstore.Approval, why string) bool {
	if !r.allowPlan(from, next, event, &card) {
		return false
	}
	return r.transition(from, next, "", why)
}

// putPromo records promotion p after deciding its status change against the
// table with the first of events that admits it; a refusal is skipped with
// its reason recorded.
func (r *plRun) putPromo(p hubstore.ReleasePromotion, facts promoFacts, events ...releaseplan.Event) (hubstore.ReleasePromotion, bool) {
	from := releaseplan.PromoNone
	switch stored, err := r.m.Store.GetReleasePromotion(r.ctx, p.PromoID); {
	case err == nil:
		from = stored.Status
	case !errors.Is(err, hubstore.ErrNotFound):
		r.fail("promotion %s: reading: %w", p.PromoID, err)
		return p, false
	}
	var lastErr error
	for _, ev := range events {
		_, err := releaseplan.CheckPromo(releaseplan.Request{
			From: from, To: p.Status, Event: ev, Actor: releaseplan.ActorHub, Owned: r.owner != nil,
			Current: facts.current, RollbackRan: facts.rollbackRan,
		})
		if err == nil {
			return r.writePromo(p)
		}
		lastErr = err
	}
	r.skipped(p.PromoID, lastErr)
	return p, false
}

// promoFacts are the facts a promotion transition may need.
type promoFacts struct {
	current, rollbackRan bool
}

func (r *plRun) skipped(target string, err error) {
	if err == nil {
		return
	}
	r.audit(AuditActionReleaseTransitionSkipped, target, hubstore.AuditDenied, "skipped: "+err.Error(), nil)
}
