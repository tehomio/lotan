package hubsupervisor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releaseplan"
)

// An admin's way out of any plan freeze (lotan-cxpa7.25 N5): a frozen plan
// otherwise leaves its freeze only through the hub's thaw once the run that
// froze it ends, so a plan a supervisor froze, or a run's own plan frozen
// under its rollback, would hold the run until someone cancelled it.

// UnfreezePlan is an admin moving plan planID of repository hubRepoID out of
// its freeze (releaseplan.EventAdminUnfreeze). The plan goes to the pre-freeze
// state recorded on freeze (falling back to the state recorded by the release
// run whose failed soak froze it); otherwise to awaiting_plan_approval when it
// has a migration collision or was never approved (a person may then reject
// it); otherwise to needs_human. It returns the state the plan went to. The
// route warns an admin who is not the release owner itself (hubserver
// checkReleaseOwner), so no warning is returned here. Without release control
// it is ErrReleaseControlOff; a plan of another repository is
// hubstore.ErrNotFound; a plan that is not frozen, or an actor other than an
// admin, is a *releaseplan.TransitionError.
func (c *ReleaseController) UnfreezePlan(ctx context.Context, hubRepoID, planID string, a ReleaseActor) (to string, err error) {
	repo, err := resolveRepo(ctx, c.o.Store, hubRepoID)
	if err != nil {
		return "", err
	}
	if !c.Controls(repo) {
		return "", ErrReleaseControlOff
	}
	plan, err := c.o.Store.GetReleasePlan(ctx, planID)
	if err != nil {
		return "", err
	}
	if plan.HubRepoID != repo.HubRepoID {
		return "", hubstore.ErrNotFound
	}
	rec, err := c.o.Store.GetReleaseOwner(ctx, repo.HubRepoID)
	if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
		return "", err
	}
	owned := err == nil && rec.OwnerRole == hubserver.RoleAdmin
	req := releaseplan.Request{
		From: plan.State, Event: releaseplan.EventAdminUnfreeze, Actor: a.Role,
		Owned: owned, IsOwner: owned && rec.OwnerName == a.Name,
	}
	targets, err := c.unfreezeTargets(ctx, repo, plan)
	if err != nil {
		return "", err
	}
	for _, cand := range targets {
		req.To = cand
		if _, err = releaseplan.CheckPlan(req); err == nil {
			to = cand
			break
		}
	}
	if err != nil {
		return "", err
	}
	from := plan.State
	plan.State, plan.FreezeReason, plan.WaitingReason, plan.UpdatedAt = to, "", "", c.o.Now()
	if err := c.o.Store.UpdateReleasePlanIfState(ctx, plan, from); err != nil {
		return "", err
	}
	if c.o.OnChange != nil {
		c.o.OnChange(repo.HubRepoID)
	}
	return to, nil
}

// unfreezeTargets are the states an admin's unfreeze tries, in order: the
// pre-freeze state recorded in hub_flow_state, the state the freezing release
// run recorded (fallback for pre-fix frozen plans), plan approval for a
// colliding or never-approved plan, and needs_human.
func (c *ReleaseController) unfreezeTargets(ctx context.Context, repo hubstore.Repo, plan hubstore.ReleasePlan) ([]string, error) {
	var out []string
	from, err := c.o.Store.GetReleasePlanFreezeState(ctx, plan.PlanID)
	if err != nil {
		return nil, err
	}
	if from != "" && from != hubstore.ReleasePlanFrozen {
		out = append(out, from)
	}
	if from := c.recordedFreezeState(ctx, repo, plan); from != "" && from != hubstore.ReleasePlanFrozen {
		out = append(out, from)
	}
	if strings.TrimSpace(plan.CollisionError) != "" || c.planNeverApproved(ctx, plan) {
		out = append(out, hubstore.ReleasePlanAwaitingPlanApproval)
	}
	return append(out, hubstore.ReleasePlanNeedsHuman), nil
}

// planNeverApproved reports whether plan requires plan approval, has no
// promotion evidence, and its plan-approval card is missing or not approved.
func (c *ReleaseController) planNeverApproved(ctx context.Context, plan hubstore.ReleasePlan) bool {
	if !plan.RequiresPlanApproval || strings.TrimSpace(plan.PromoteApprovalID) != "" {
		return false
	}
	if strings.TrimSpace(plan.PlanApprovalID) == "" {
		return true
	}
	card, err := c.o.Store.GetApproval(ctx, plan.PlanApprovalID)
	if err != nil {
		return true
	}
	return card.Status != hubstore.ApprovalApproved
}

// recordedFreezeState is the state the release run named in plan's freeze
// reason (runFreezeReason) recorded for it when its failed soak froze it,
// "" when no run of repo recorded one or it cannot be read.
func (c *ReleaseController) recordedFreezeState(ctx context.Context, repo hubstore.Repo, plan hubstore.ReleasePlan) string {
	pre, post, _ := strings.Cut(runFreezeReason("\x00"), "\x00")
	rest, ok := strings.CutPrefix(plan.FreezeReason, pre)
	if !ok {
		return ""
	}
	runID, _, ok := strings.Cut(rest, post)
	if !ok || runID == "" || !strings.HasPrefix(plan.FreezeReason, runFreezeReason(runID)) {
		return ""
	}
	run, err := c.o.Store.GetReleaseRun(ctx, runID)
	if err != nil || run.HubRepoID != repo.HubRepoID {
		return ""
	}
	r := &rcRun{rcRepo: c.newRepoRun(ctx, repo, c.policy(repo)), run: run}
	for attempt := run.Attempt; attempt >= 1; attempt-- {
		steps, err := r.steps(attempt)
		if err != nil {
			return ""
		}
		f := fixStep(steps)
		if f == nil {
			continue
		}
		for _, fp := range f.detail.FrozenPlans {
			if fp.PlanID == plan.PlanID {
				return fp.From
			}
		}
	}
	return ""
}

// UnfreezePlan implements hubserver.ReleaseRunController.
func (a *ReleaseRunAPI) UnfreezePlan(ctx context.Context, plan hubstore.ReleasePlan, by hubserver.ReleaseRunActor, _ string) error {
	_, err := a.Controller.UnfreezePlan(ctx, plan.HubRepoID, plan.PlanID, releaseActorOf(by))
	var transition *releaseplan.TransitionError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &transition):
		status := http.StatusConflict
		if transition.Code == releaseplan.CodeActorNotAllowed {
			status = http.StatusForbidden
		}
		return &hubserver.ReleaseRunRefusal{Status: status, Code: transition.Code, Message: transition.Error()}
	case errors.Is(err, hubstore.ErrNotFound):
		return &hubserver.ReleaseRunRefusal{Status: http.StatusNotFound, Code: CodeReleasePlanNotFound, Message: "no such release plan: " + plan.PlanID}
	case errors.Is(err, hubstore.ErrReleasePlanConflict):
		return &hubserver.ReleaseRunRefusal{Code: releaseplan.CodeInvalidState, Message: fmt.Sprintf("release plan %s changed state concurrently", plan.PlanID)}
	}
	return routeRefusal(err)
}
