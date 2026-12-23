package hubserver

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releaseplan"
)

// routeActor is the releaseplan actor of a route's caller: an admin person or
// a supervisor token.
func routeActor(r *http.Request) releaseplan.Actor {
	if isAdmin(r) {
		return releaseplan.ActorAdmin
	}
	return releaseplan.ActorSupervisor
}

// withOwner fills the owner facts of req from a route's owner check.
func withOwner(req releaseplan.Request, own ownerCheckResult) releaseplan.Request {
	req.Owned = own.isOwner || own.conflict
	req.IsOwner = own.isOwner
	return req
}

// checkPlanRoute decides a route's plan transition; on refusal it answers 409
// with the table's code and reports false.
func (s *Server) checkPlanRoute(w http.ResponseWriter, r *http.Request, ev AuditEvent, req releaseplan.Request) bool {
	if _, err := releaseplan.CheckPlan(req); err != nil {
		s.denyTransition(w, r, ev, err)
		return false
	}
	return true
}

// checkPromoRoute decides a route's promotion transition like checkPlanRoute.
func (s *Server) checkPromoRoute(w http.ResponseWriter, r *http.Request, ev AuditEvent, req releaseplan.Request) bool {
	if _, err := releaseplan.CheckPromo(req); err != nil {
		s.denyTransition(w, r, ev, err)
		return false
	}
	return true
}

func (s *Server) denyTransition(w http.ResponseWriter, r *http.Request, ev AuditEvent, err error) {
	code := releaseplan.CodeInvalidState
	var te *releaseplan.TransitionError
	if errors.As(err, &te) {
		code = te.Code
	}
	s.deny(w, r, ev, http.StatusConflict, code, err.Error())
}

// planHeadChanged reports whether next moves the plan's head.
func planHeadChanged(from, next hubstore.ReleasePlan) bool {
	return !strings.EqualFold(strings.TrimSpace(from.RCHeadSHA), strings.TrimSpace(next.RCHeadSHA))
}

// Ring1Reader is the store subset IsCurrentRing1 reads.
type Ring1Reader interface {
	ListReleasePromotions(ctx context.Context, f hubstore.ReleasePromotionFilter) ([]hubstore.ReleasePromotion, error)
	GetReleasePlan(ctx context.Context, planID string) (hubstore.ReleasePlan, error)
}

// IsCurrentRing1 reports whether promo is the current Ring 1 promotion of its
// repository and component: no other Ring 1 promotion of the same repository
// and component started strictly later, ignoring a promotion whose linked
// release plan has not reached promotion (it cannot have rolled out). It is
// the single definition both the healthy and the rollback paths use, in the
// hub routes and in the release-pipeline manager. A promotion's plan does not
// matter: a superseded promotion of any plan, or of no plan, is not current.
func IsCurrentRing1(ctx context.Context, st Ring1Reader, promo hubstore.ReleasePromotion) (bool, error) {
	rows, err := st.ListReleasePromotions(ctx, hubstore.ReleasePromotionFilter{
		HubRepoID: promo.HubRepoID,
		Ring:      hubstore.ReleaseRing1ProdSoak,
	})
	if err != nil {
		return false, err
	}
	for _, p := range rows {
		if p.PromoID == promo.PromoID || p.Component != promo.Component || !p.StartedAt.After(promo.StartedAt) {
			continue
		}
		if p.PlanID != "" {
			plan, perr := st.GetReleasePlan(ctx, p.PlanID)
			switch {
			case errors.Is(perr, hubstore.ErrNotFound):
			case perr != nil:
				return false, perr
			case plan.HubRepoID == promo.HubRepoID && !planReachedPromotion(plan.State):
				continue
			case plan.HubRepoID == promo.HubRepoID && plan.State == hubstore.ReleasePlanFrozen && p.Status == hubstore.ReleasePromoPending:
				// Frozen (by a failed soak's bulk freeze) before its Ring 1
				// promotion ever left pending: it never rolled out.
				continue
			}
		}
		return false, nil
	}
	return true, nil
}

// PlanFreezer is the store subset FreezeQueuedPlans writes through.
type PlanFreezer interface {
	ListReleasePlans(ctx context.Context, f hubstore.ReleasePlanFilter) ([]hubstore.ReleasePlan, error)
	UpdateReleasePlanIfState(ctx context.Context, p hubstore.ReleasePlan, expectedState string) error
}

// FreezeQueuedPlans freezes a repository's queued plans after a failed soak,
// deciding each plan's move against the table (soak_failed) and writing it
// only if the plan is still in the state the decision read. It returns how
// many plans it froze. A plan that moved concurrently is skipped.
func FreezeQueuedPlans(ctx context.Context, st PlanFreezer, hubRepoID, reason string, actor releaseplan.Actor, now time.Time) (int, error) {
	plans, err := st.ListReleasePlans(ctx, hubstore.ReleasePlanFilter{
		HubRepoID: hubRepoID, States: releaseplan.FreezeOnSoakFailureStates(),
	})
	if err != nil {
		return 0, err
	}
	frozen := 0
	for _, p := range plans {
		if p.HubRepoID != hubRepoID {
			continue
		}
		if _, cerr := releaseplan.CheckPlan(releaseplan.Request{
			From: p.State, Event: releaseplan.EventSoakFailed, To: hubstore.ReleasePlanFrozen, Actor: actor,
		}); cerr != nil {
			continue
		}
		expected := p.State
		p.State, p.FreezeReason, p.WaitingReason, p.UpdatedAt = hubstore.ReleasePlanFrozen, reason, "", now
		switch uerr := st.UpdateReleasePlanIfState(ctx, p, expected); {
		case uerr == nil:
			frozen++
		case errors.Is(uerr, hubstore.ErrReleasePlanConflict):
		default:
			return frozen, uerr
		}
	}
	return frozen, nil
}

// planReachedPromotion reports whether a plan in state may have rolled a
// Ring 1 promotion out.
func planReachedPromotion(state string) bool {
	switch state {
	case hubstore.ReleasePlanDraft, hubstore.ReleasePlanAwaitingPlanApproval, hubstore.ReleasePlanActive,
		hubstore.ReleasePlanQualifying, hubstore.ReleasePlanAwaitingPromotionApproval:
		return false
	}
	return true
}

func releasePlanTransitionAllowed(req releaseplan.Request) bool {
	_, err := releaseplan.CheckPlan(req)
	return err == nil
}

// failInternal answers 500 without the underlying (database) error text,
// which is logged instead.
func (s *Server) failInternal(w http.ResponseWriter, r *http.Request, ev AuditEvent, err error) {
	s.log.Error("release pipeline request failed", "action", ev.Action, "target", ev.Target, "err", err)
	s.fail(w, r, ev, http.StatusInternalServerError, "internal", "internal error")
}

// writeInternal answers 500 on a read route without the underlying error text.
func (s *Server) writeInternal(w http.ResponseWriter, err error) {
	s.log.Error("release pipeline read failed", "err", err)
	writeError(w, http.StatusInternalServerError, "internal", "internal error")
}
