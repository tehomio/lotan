package hubsupervisor

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubversion"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasesoak"
)

// The seam between the hub's release run routes (internal/hubserver) and
// the ReleaseController: ReleaseRunAPI is the hubserver.ReleaseRunController
// (Options.ReleaseRuns), the controller itself is the
// hubserver.ReleasePlanSource and ReleasePlanApprovalChecker
// (Options.ReleasePlans), and HubFleet is the ReleaseFleet over the hub's
// fleet targets.

var (
	_ hubserver.ReleaseRunController       = (*ReleaseRunAPI)(nil)
	_ hubserver.ReleaseRunRequests         = (*ReleaseRunAPI)(nil)
	_ hubserver.ReleasePlanSource          = (*ReleaseController)(nil)
	_ hubserver.ReleasePlanApprovalChecker = (*ReleaseController)(nil)
	_ ReleaseFleet                         = HubFleet{}
)

// Refusal codes the ReleaseRunAPI answers besides the run state machine's.
const (
	CodeReleaseControlOff   = "release-control-disabled"
	CodeReleaseRunConflict  = "release-run-conflict"
	CodeReleaseSoakCapped   = "release-soak-extension-capped"
	CodeReleaseSoakFinished = "release-soak-finished"
	// CodeReleaseContentsApproved refuses a control document for a run
	// whose contents a person approved.
	CodeReleaseContentsApproved = "release-contents-approved"
	// CodeReleasePlanState refuses a control document for a released,
	// cancelled or frozen plan.
	CodeReleasePlanState = "release-plan-state"
	// CodeReleasePlanNotFound answers an unknown plan and another
	// repository's plan alike.
	CodeReleasePlanNotFound = "release-plan-not-found"
	// CodeReleaseRunRerunExhausted refuses a second failed-jobs rerun in the
	// same attempt.
	CodeReleaseRunRerunExhausted = "release-run-rerun-exhausted"
	// CodeReleaseRunWorkflowMismatch refuses a workflow run that does not
	// belong to the attempt's commits or is not a completed failed run.
	CodeReleaseRunWorkflowMismatch = "release-run-workflow-mismatch"
	// CodeReleaseRunSupervisorDenied refuses a supervisor action outside its
	// permitted scope (403).
	CodeReleaseRunSupervisorDenied = "release-run-supervisor-denied"
	// CodeReleaseRunGateNotGreen refuses a supervisor resume whose failed
	// gate is not green at the exact failed commit (409).
	CodeReleaseRunGateNotGreen = "release-run-gate-not-green"
	// CodeReleaseRunHumanHold refuses a supervisor action while a person's
	// release hold or held plan stands (409).
	CodeReleaseRunHumanHold = "release-run-human-hold"
)

// ReleaseRunAPI maps the hub's release run routes onto a ReleaseController.
type ReleaseRunAPI struct {
	Controller *ReleaseController
}

// NewReleaseRunAPI is the release run routes' controller over c.
func NewReleaseRunAPI(c *ReleaseController) *ReleaseRunAPI { return &ReleaseRunAPI{Controller: c} }

// releaseActorOf is the controller's actor for a route's caller: a person
// (an admin principal) or the supervisor.
func releaseActorOf(by hubserver.ReleaseRunActor) ReleaseActor {
	role := releaseplan.ActorSupervisor
	if by.Human {
		role = releaseplan.ActorAdmin
	}
	return ReleaseActor{Role: role, Name: by.Name}
}

// routeRefusal turns a controller error into what the routes answer: a
// run transition refusal stays a *releasecontrol.RunTransitionError, the
// controller's state and owner refusals become a
// *hubserver.ReleaseRunRefusal (both 409), anything else is returned as is
// (500, answered without its text).
func routeRefusal(err error) error {
	if err == nil {
		return nil
	}
	var transition *releasecontrol.RunTransitionError
	if errors.As(err, &transition) {
		return err
	}
	status := 0
	code := ""
	switch {
	case errors.Is(err, ErrReleaseContentsApproved):
		code = CodeReleaseContentsApproved
	case errors.Is(err, ErrReleasePlanState):
		code = CodeReleasePlanState
	case errors.Is(err, ErrReleaseRunState):
		code = releasecontrol.CodeInvalidRunState
	case errors.Is(err, ErrReleaseRunOwned):
		code = releaseplan.CodeOwnedByOther
	case errors.Is(err, ErrReleaseControlOff):
		code = CodeReleaseControlOff
	case errors.Is(err, hubstore.ErrReleaseRunConflict), errors.Is(err, hubstore.ErrReleaseStepConflict):
		code = CodeReleaseRunConflict
	case errors.Is(err, releasesoak.ErrExtendCapReached):
		code = CodeReleaseSoakCapped
	case errors.Is(err, releasesoak.ErrSoakFinished):
		code = CodeReleaseSoakFinished
	case errors.Is(err, ErrReleaseRunRerunExhausted):
		code = CodeReleaseRunRerunExhausted
	case errors.Is(err, ErrReleaseRunWorkflowMismatch):
		code = CodeReleaseRunWorkflowMismatch
	case errors.Is(err, ErrReleaseRunSupervisorDenied):
		status = http.StatusForbidden
		code = CodeReleaseRunSupervisorDenied
	case errors.Is(err, ErrReleaseRunGateNotGreen):
		code = CodeReleaseRunGateNotGreen
	case errors.Is(err, ErrReleaseRunHumanHold):
		code = CodeReleaseRunHumanHold
	default:
		return err
	}
	return &hubserver.ReleaseRunRefusal{Status: status, Code: code, Message: err.Error()}
}

// Attach implements hubserver.ReleaseRunController.
func (a *ReleaseRunAPI) Attach(ctx context.Context, repo hubstore.Repo, plan hubstore.ReleasePlan, control []byte, by hubserver.ReleaseRunActor) (hubserver.ReleaseRunAttachment, error) {
	out, err := a.Controller.AttachControl(ctx, repo.HubRepoID, plan.PlanID, control, releaseActorOf(by))
	return out, attachRefusal(err)
}

// attachRefusal is routeRefusal for AttachControl: a refused document is a
// 400 with its releasecontrol code, and an unknown plan or a plan of
// another repository is the same 404.
func attachRefusal(err error) error {
	var invalid *releasecontrol.Error
	switch {
	case errors.As(err, &invalid):
		return &hubserver.ReleaseRunRefusal{Status: http.StatusBadRequest, Code: invalid.Code, Message: err.Error()}
	case errors.Is(err, hubstore.ErrNotFound):
		return &hubserver.ReleaseRunRefusal{Status: http.StatusNotFound, Code: CodeReleasePlanNotFound, Message: "no such release plan"}
	}
	return routeRefusal(err)
}

// Review implements hubserver.ReleaseRunController.
func (a *ReleaseRunAPI) Review(ctx context.Context, run hubstore.ReleaseRun, rv hubserver.ReleaseRunReview) error {
	return routeRefusal(a.Controller.RecordReview(ctx, run.RunID, rv.PR, rv.HeadSHA, rv.Verdict, rv.Findings, releaseActorOf(rv.By)))
}

// Soak implements hubserver.ReleaseRunController.
func (a *ReleaseRunAPI) Soak(ctx context.Context, run hubstore.ReleaseRun, act hubserver.ReleaseRunSoakAction) error {
	var err error
	switch act.Action {
	case hubserver.ReleaseSoakExtend:
		_, err = a.Controller.ExtendSoak(ctx, run.RunID, time.Duration(act.Minutes)*time.Minute, act.Reason, releaseActorOf(act.By))
	case hubserver.ReleaseSoakFail:
		_, err = a.Controller.FailSoak(ctx, run.RunID, act.Reason, releaseActorOf(act.By))
	default:
		err = fmt.Errorf("%w: unknown soak action %q", ErrReleaseRunState, act.Action)
	}
	return routeRefusal(err)
}

// Resume implements hubserver.ReleaseRunController.
func (a *ReleaseRunAPI) Resume(ctx context.Context, run hubstore.ReleaseRun, by hubserver.ReleaseRunActor, _ string, retry bool) error {
	_, err := a.Controller.Resume(ctx, run.RunID, retry, releaseActorOf(by))
	return routeRefusal(err)
}

// RerunFailedJobs implements hubserver.ReleaseRunController.
func (a *ReleaseRunAPI) RerunFailedJobs(ctx context.Context, run hubstore.ReleaseRun, workflowRunID int64, reason string, by hubserver.ReleaseRunActor) error {
	_, err := a.Controller.RerunFailedJobs(ctx, run.RunID, workflowRunID, reason, releaseActorOf(by))
	return routeRefusal(err)
}

// Cancel implements hubserver.ReleaseRunController.
func (a *ReleaseRunAPI) Cancel(ctx context.Context, run hubstore.ReleaseRun, by hubserver.ReleaseRunActor, _ string) error {
	_, err := a.Controller.Cancel(ctx, run.RunID, releaseActorOf(by))
	return routeRefusal(err)
}

// Unfreeze implements hubserver.ReleaseRunController.
func (a *ReleaseRunAPI) Unfreeze(ctx context.Context, run hubstore.ReleaseRun, by hubserver.ReleaseRunActor, _ string) error {
	_, err := a.Controller.Unfreeze(ctx, run.RunID, releaseActorOf(by))
	return routeRefusal(err)
}

// ConfirmStep implements hubserver.ReleaseRunController.
func (a *ReleaseRunAPI) ConfirmStep(ctx context.Context, _ hubstore.ReleaseRun, step hubstore.ReleaseStep, by hubserver.ReleaseRunActor, _ string) error {
	_, err := a.Controller.ConfirmStep(ctx, step.StepID, releaseActorOf(by))
	return routeRefusal(err)
}

// StepReported implements hubserver.ReleaseRunController.
func (a *ReleaseRunAPI) StepReported(ctx context.Context, runID, stepID string) {
	a.Controller.StepReported(ctx, runID, stepID)
}

// OpenRequests implements hubserver.ReleaseRunRequests.
func (a *ReleaseRunAPI) OpenRequests(ctx context.Context, run hubstore.ReleaseRun) ([]hubserver.ReleaseRunRequest, error) {
	return a.Controller.OpenRequests(ctx, run)
}

// StepReported is told that an operator job claimed or reported step stepID
// of run runID outside the controller; it calls OnStepReported, so the host
// can run the controller before its next interval. The next tick reads the
// step either way.
func (c *ReleaseController) StepReported(ctx context.Context, runID, stepID string) {
	if c == nil || c.o.OnStepReported == nil {
		return
	}
	run, err := c.o.Store.GetReleaseRun(ctx, runID)
	if err != nil {
		c.o.Log.Warn("release control: reported step of an unreadable run", "run", runID, "step", stepID, "err", err)
		return
	}
	c.o.OnStepReported(run.HubRepoID, runID)
}

// CheckPlanApproval implements hubserver.ReleasePlanApprovalChecker: a plan
// whose release run carries contents that cannot be approved (an undeclared
// coupling, an unknown operator target or host setting) is refused with the
// *releasecontrol.Error naming the item. A plan without a control document
// yet may be approved; its contents are bound by their own card later.
func (c *ReleaseController) CheckPlanApproval(ctx context.Context, repo hubstore.Repo, plan hubstore.ReleasePlan) error {
	if c == nil || !c.Controls(repo) {
		return nil
	}
	runs, err := c.o.Store.ListReleaseRuns(ctx, hubstore.ReleaseRunFilter{HubRepoID: repo.HubRepoID, PlanID: plan.PlanID, States: liveRunStates})
	if err != nil || len(runs) == 0 {
		return err
	}
	control, err := releasecontrol.Parse([]byte(runs[0].ControlJSON))
	if err != nil {
		return err
	}
	r := &rcRun{rcRepo: c.newRepoRun(ctx, repo, c.policy(repo)), run: runs[0], plan: plan, control: control}
	return releasecontrol.CheckApprovable(control, r.controlOptions())
}

// OpenRequests lists what run waits for besides a person's confirmation of
// a waiting operator step (the hub lists those itself): combined-change
// reviews the supervisor has not posted at the current head, the diagnosis
// of a failed attempt with no fix pull request yet, and a person's decision
// on a run that needs a human.
func (c *ReleaseController) OpenRequests(ctx context.Context, run hubstore.ReleaseRun) ([]hubserver.ReleaseRunRequest, error) {
	if c == nil {
		return nil, nil
	}
	repo, err := resolveRepo(ctx, c.o.Store, run.HubRepoID)
	if err != nil {
		return nil, err
	}
	r := &rcRun{rcRepo: c.newRepoRun(ctx, repo, c.policy(repo)), run: run}
	steps, err := r.steps(run.Attempt)
	if err != nil {
		return nil, err
	}
	var out []hubserver.ReleaseRunRequest
	if prep := findStep(steps, releasecontrol.StepPrepare); prep != nil {
		keys := make([]string, 0, len(prep.detail.Requests))
		for k := range prep.detail.Requests {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			req := prep.detail.Requests[k]
			var pr int
			if _, err := fmt.Sscan(k, &pr); err != nil || !req.Required || reviewedAt(prep.detail.Reviews, pr, req.HeadSHA) {
				continue
			}
			out = append(out, hubserver.ReleaseRunRequest{
				Kind: hubserver.ReleaseRequestReview, StepID: prep.row.StepID, PR: pr, HeadSHA: req.HeadSHA,
				Summary: strings.Join(req.Why, "; "), Since: req.RequestedAt.UTC().Format(time.RFC3339),
			})
		}
	}
	fix := fixStep(steps)
	switch run.State {
	case hubstore.ReleaseRunRollingBack, hubstore.ReleaseRunRetrying:
		if fix != nil && fix.detail.Failure != "" && len(fix.detail.FixPRs) == 0 {
			out = append(out, hubserver.ReleaseRunRequest{
				Kind: hubserver.ReleaseRequestDiagnosis, StepID: fix.row.StepID,
				Summary: fix.detail.Failure, Since: formatOptionalTime(fix.detail.FailedAt, fix.row.UpdatedAt),
			})
		}
	case hubstore.ReleaseRunNeedsHuman:
		why := "the release run needs a person to resume, retry or cancel it"
		if fix != nil && fix.detail.Failure != "" {
			why = fix.detail.Failure
		} else if i := slices.IndexFunc(steps, func(s rcStep) bool { return s.row.Status == hubstore.ReleaseStepFailed }); i >= 0 {
			why = cmp.Or(steps[i].detail.Failure, why)
		}
		out = append(out, hubserver.ReleaseRunRequest{
			Kind: hubserver.ReleaseRequestDecision, Summary: why, Since: run.UpdatedAt.UTC().Format(time.RFC3339),
		})
	}
	return out, nil
}

func reviewedAt(reviews []rcReview, pr int, head string) bool {
	return slices.ContainsFunc(reviews, func(v rcReview) bool { return v.PR == pr && strings.EqualFold(v.HeadSHA, head) })
}

func formatOptionalTime(t *time.Time, fallback time.Time) string {
	if t != nil {
		return t.UTC().Format(time.RFC3339)
	}
	return fallback.UTC().Format(time.RFC3339)
}

// HubFleetServer is the hub's fleet target table; *hubserver.Server
// implements it.
type HubFleetServer interface {
	SetFleetTarget(group string, t *hubpb.FleetTarget) error
	SetFleetTargetAll(t *hubpb.FleetTarget) error
	FleetTarget(group string) *hubpb.FleetTarget
	FleetTargetAll() *hubpb.FleetTarget
	FleetGroups() []string
	FleetStatus(group string) hubserver.FleetStatus
}

var _ HubFleetServer = (*hubserver.Server)(nil)

// HubFleet is the ReleaseFleet over the hub's fleet targets. The hub keeps
// one fleet (the lotan release's hosts), so the repository id is not used.
// A target with no Group is published to every group.
type HubFleet struct {
	Server HubFleetServer
}

func fleetTargetOf(t *hubpb.FleetTarget, group string) ReleaseFleetTarget {
	out := ReleaseFleetTarget{
		Version: t.GetVersion(), Rollback: t.GetDirection() == hubpb.FleetTargetDirection_FLEET_TARGET_DIRECTION_ROLLBACK,
		Group: group, Early: t.GetEarly(),
	}
	for _, hs := range t.GetSettings() {
		out.Settings = append(out.Settings, releasecontrol.HostSetting{Repo: hs.GetRepo(), Key: hs.GetKey(), Value: hs.GetValue(), MinVersion: hs.GetMinVersion()})
	}
	return out
}

// CurrentFleetTarget implements ReleaseFleet.
func (f HubFleet) CurrentFleetTarget(_ context.Context, _, group string) (ReleaseFleetTarget, uint32, bool, error) {
	var t *hubpb.FleetTarget
	if strings.TrimSpace(group) == "" {
		t = f.Server.FleetTargetAll()
	} else {
		t = f.Server.FleetTarget(group)
	}
	if t == nil {
		return ReleaseFleetTarget{}, 0, false, nil
	}
	return fleetTargetOf(t, group), t.GetGeneration(), true, nil
}

// PublishFleetTarget implements ReleaseFleet: the new target raises the
// generation of every group it reaches, to at least t.MinGeneration.
func (f HubFleet) PublishFleetTarget(_ context.Context, _ string, t ReleaseFleetTarget) (uint32, error) {
	group := strings.TrimSpace(t.Group)
	var gen uint32
	if group == "" {
		for _, g := range append(f.Server.FleetGroups(), hubserver.DefaultFleetGroup) {
			gen = max(gen, f.Server.FleetTarget(g).GetGeneration())
		}
		gen = max(gen, f.Server.FleetTargetAll().GetGeneration())
	} else {
		gen = f.Server.FleetTarget(group).GetGeneration()
	}
	gen = max(gen+1, t.MinGeneration)
	pt := &hubpb.FleetTarget{
		Version: fleetVersion(t.Version), Direction: hubpb.FleetTargetDirection_FLEET_TARGET_DIRECTION_UP,
		Generation: gen, Early: t.Early,
	}
	if t.Rollback {
		pt.Direction = hubpb.FleetTargetDirection_FLEET_TARGET_DIRECTION_ROLLBACK
	}
	for _, hs := range t.Settings {
		pt.Settings = append(pt.Settings, &hubpb.FleetHostSetting{Repo: hs.Repo, Key: hs.Key, Value: hs.Value, MinVersion: fleetVersion(hs.MinVersion)})
	}
	var err error
	if group == "" {
		err = f.Server.SetFleetTargetAll(pt)
	} else {
		err = f.Server.SetFleetTarget(group, pt)
	}
	if err != nil {
		return 0, err
	}
	return gen, nil
}

// FleetProgress implements ReleaseFleet over the groups whose target is at
// generation, in hubserver.FleetStatus's terms: live hosts on the target,
// live hosts behind it and offline hosts not on it. No group at generation
// (a hub restarted since the publish) is an error, never a finished fleet.
func (f HubFleet) FleetProgress(_ context.Context, _ string, generation uint32) (ReleaseFleetProgress, error) {
	var out ReleaseFleetProgress
	found := false
	for _, g := range f.Server.FleetGroups() {
		st := f.Server.FleetStatus(g)
		if st.Target == nil || st.Target.Generation != generation {
			continue
		}
		found = true
		for _, h := range st.OnTarget {
			out.Live = append(out.Live, h.Host)
			out.OnTarget = append(out.OnTarget, h.Host)
		}
		for _, h := range st.Lagging {
			out.Live = append(out.Live, h.Host)
		}
		for _, h := range st.Offline {
			if len(h.Versions) != 1 || !fleetSameVersion(h.Versions[0], st.Target.Version) {
				out.Offline = append(out.Offline, h.Host)
			}
		}
	}
	if !found {
		return ReleaseFleetProgress{}, fmt.Errorf("no host group carries fleet target generation %d", generation)
	}
	return out, nil
}

// fleetSameVersion reports whether a and b are the same release version,
// as hubserver.FleetStatus compares them.
func fleetSameVersion(a, b string) bool {
	order, ok := hubversion.Compare(a, b)
	return ok && order == 0
}
