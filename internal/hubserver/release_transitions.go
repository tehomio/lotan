package hubserver

import (
	"context"
	"errors"
	"net/http"
	"strings"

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

// isCurrentRing1 reports whether promo is the newest Ring 1 promotion of its
// repository and component (of its plan too when samePlan is set).
func isCurrentRing1(ctx context.Context, st hubstore.Store, promo hubstore.ReleasePromotion, samePlan bool) (bool, error) {
	if samePlan && promo.PlanID == "" {
		return true, nil // a promotion of no plan has no newer sibling of its plan
	}
	rows, err := st.ListReleasePromotions(ctx, hubstore.ReleasePromotionFilter{
		HubRepoID: promo.HubRepoID,
		Ring:      hubstore.ReleaseRing1ProdSoak,
	})
	if err != nil {
		return false, err
	}
	var newest *hubstore.ReleasePromotion
	for i := range rows {
		p := &rows[i]
		if p.Component != promo.Component || (samePlan && p.PlanID != promo.PlanID) {
			continue
		}
		if newest == nil || p.StartedAt.After(newest.StartedAt) ||
			(p.StartedAt.Equal(newest.StartedAt) && (p.UpdatedAt.After(newest.UpdatedAt) ||
				(p.UpdatedAt.Equal(newest.UpdatedAt) && p.PromoID > newest.PromoID))) {
			newest = p
		}
	}
	return newest != nil && newest.PromoID == promo.PromoID, nil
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
