package hubsupervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasesoak"
	"github.com/tehomio/lotan/internal/releasetrain"
)

// Release run actions: the writes the hub's release run routes make
// through the controller, so every change of a run goes through one state
// machine. Each re-reads the run and refuses a stale write.

// Errors of the release run actions.
var (
	// ErrReleaseControlOff is returned for a repository without release control.
	ErrReleaseControlOff = errors.New("release control is not enabled for the repository")
	// ErrReleaseRunState is returned when the run or step is not in a state
	// the action applies to.
	ErrReleaseRunState = errors.New("the release run is not in a state this action applies to")
	// ErrReleaseRunOwned is returned when an admin other than the actor owns
	// the release and the actor is not an admin.
	ErrReleaseRunOwned = errors.New("the release is owned by an admin")
)

// ReleaseActor is who causes a release run action.
type ReleaseActor struct {
	Role releaseplan.Actor
	Name string
}

func (c *ReleaseController) runOf(ctx context.Context, runID string) (hubstore.ReleaseRun, hubstore.Repo, error) {
	run, err := c.o.Store.GetReleaseRun(ctx, runID)
	if err != nil {
		return run, hubstore.Repo{}, err
	}
	repo, err := resolveRepo(ctx, c.o.Store, run.HubRepoID)
	if err != nil {
		return run, repo, err
	}
	if !c.Controls(repo) {
		return run, repo, ErrReleaseControlOff
	}
	return run, repo, nil
}

// ownerCheck applies the release owner to a non-read action: a supervisor
// is refused while an admin owns the release; an admin who is not the owner
// is allowed (the caller warns and audits).
func (c *ReleaseController) ownerCheck(ctx context.Context, hubRepoID string, a ReleaseActor) (warn bool, err error) {
	rec, err := c.o.Store.GetReleaseOwner(ctx, hubRepoID)
	switch {
	case errors.Is(err, hubstore.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	case rec.OwnerRole != "admin":
		return false, nil
	case a.Role == releaseplan.ActorAdmin:
		return rec.OwnerName != a.Name, nil
	}
	return false, ErrReleaseRunOwned
}

// AttachControl stores the lotan.release.control/v1 document of plan
// planID as its release run, before or after the plan's approval. A run
// whose contents change after its approval keeps the old approval digest:
// it starts no new step and merges nothing until a person approves the new
// contents. The document is validated against the trusted configuration;
// undeclared coupling is stored but blocks approval.
func (c *ReleaseController) AttachControl(ctx context.Context, hubRepoID, planID string, raw []byte, a ReleaseActor) (hubstore.ReleaseRun, error) {
	repo, err := resolveRepo(ctx, c.o.Store, hubRepoID)
	if err != nil {
		return hubstore.ReleaseRun{}, err
	}
	pol := c.policy(repo)
	if !pol.Enabled {
		return hubstore.ReleaseRun{}, ErrReleaseControlOff
	}
	if _, err := c.ownerCheck(ctx, repo.HubRepoID, a); err != nil {
		return hubstore.ReleaseRun{}, err
	}
	plan, err := c.o.Store.GetReleasePlan(ctx, planID)
	if err != nil {
		return hubstore.ReleaseRun{}, err
	}
	if plan.HubRepoID != repo.HubRepoID {
		return hubstore.ReleaseRun{}, fmt.Errorf("plan %s is not a plan of %s", planID, repo.HubRepoID)
	}
	control, err := releasecontrol.Parse(raw)
	if err != nil {
		return hubstore.ReleaseRun{}, err
	}
	r := &rcRun{rcRepo: c.newRepoRun(ctx, repo, pol), plan: plan, control: control}
	if err := releasecontrol.Validate(control, r.controlOptions()); err != nil {
		return hubstore.ReleaseRun{}, err
	}
	norm, err := releasecontrol.Marshal(control)
	if err != nil {
		return hubstore.ReleaseRun{}, err
	}
	runs, err := c.o.Store.ListReleaseRuns(ctx, hubstore.ReleaseRunFilter{HubRepoID: repo.HubRepoID, PlanID: planID, States: liveRunStates})
	if err != nil {
		return hubstore.ReleaseRun{}, err
	}
	now := c.o.Now()
	if len(runs) == 0 {
		return c.o.Store.CreateReleaseRun(ctx, hubstore.ReleaseRun{
			PlanID: planID, HubRepoID: repo.HubRepoID, Attempt: 1, State: hubstore.ReleaseRunPreparing,
			ControlJSON: string(norm), CreatedAt: now, UpdatedAt: now,
		})
	}
	run := runs[0]
	prev := run.State
	run.ControlJSON, run.UpdatedAt = string(norm), now
	if err := c.o.Store.UpdateReleaseRunIfState(ctx, run, prev); err != nil {
		return hubstore.ReleaseRun{}, err
	}
	return run, nil
}

// RecordReview records the supervisor's combined-change review verdict of
// planned pull request pr, pinned to headSHA. Only a verdict at a pull
// request's current head counts; a failing one files a fix bead on the
// next tick.
func (c *ReleaseController) RecordReview(ctx context.Context, runID string, pr int, headSHA, verdict, finding string, a ReleaseActor) error {
	verdict = strings.ToLower(strings.TrimSpace(verdict))
	if verdict != releasetrain.ReviewPass && verdict != releasetrain.ReviewFail {
		return fmt.Errorf("review verdict %q, want %q or %q", verdict, releasetrain.ReviewPass, releasetrain.ReviewFail)
	}
	if pr <= 0 || strings.TrimSpace(headSHA) == "" {
		return errors.New("a review names a pull request and the head it reviewed")
	}
	run, repo, err := c.runOf(ctx, runID)
	if err != nil {
		return err
	}
	if !slices.Contains(liveRunStates, run.State) {
		return ErrReleaseRunState
	}
	if _, err := c.ownerCheck(ctx, repo.HubRepoID, a); err != nil {
		return err
	}
	r := &rcRun{rcRepo: c.newRepoRun(ctx, repo, c.policy(repo)), run: run}
	steps, err := r.steps(run.Attempt)
	if err != nil {
		return err
	}
	prep := findStep(steps, releasecontrol.StepPrepare)
	if prep == nil {
		return ErrReleaseRunState
	}
	prep.detail.Reviews = append(prep.detail.Reviews, rcReview{
		PR: pr, HeadSHA: strings.TrimSpace(headSHA), Verdict: verdict, Finding: strings.TrimSpace(finding), By: a.Name, At: c.o.Now(),
	})
	raw, err := json.Marshal(prep.detail)
	if err != nil {
		return err
	}
	return c.o.Store.UpdateReleaseStepResult(ctx, prep.row.StepID, prep.row.Status, prep.row.ExternalRef, string(raw), c.o.Now())
}

// soakAction applies a supervisor's or admin's soak action to the run's
// soak state, refusing a run that is not soaking.
func (c *ReleaseController) soakAction(ctx context.Context, runID string, a ReleaseActor,
	apply func(releasesoak.State, time.Time) (releasesoak.State, releasesoak.Decision, error)) (releasesoak.Decision, error) {
	run, repo, err := c.runOf(ctx, runID)
	if err != nil {
		return releasesoak.Decision{}, err
	}
	if run.State != hubstore.ReleaseRunSoaking {
		return releasesoak.Decision{}, ErrReleaseRunState
	}
	if _, err := c.ownerCheck(ctx, repo.HubRepoID, a); err != nil {
		return releasesoak.Decision{}, err
	}
	state, err := releasesoak.UnmarshalState(run.SoakJSON)
	if err != nil {
		return releasesoak.Decision{}, err
	}
	if state.StartedAt.IsZero() {
		return releasesoak.Decision{}, ErrReleaseRunState
	}
	next, dec, err := apply(state, c.o.Now())
	if err != nil {
		return releasesoak.Decision{}, err
	}
	raw, err := releasesoak.MarshalState(next)
	if err != nil {
		return releasesoak.Decision{}, err
	}
	run.SoakJSON, run.UpdatedAt = raw, c.o.Now()
	if err := c.o.Store.UpdateReleaseRunIfState(ctx, run, hubstore.ReleaseRunSoaking); err != nil {
		return releasesoak.Decision{}, err
	}
	return dec, nil
}

// ExtendSoak extends the run's soak by by, with a reason, up to twice its
// planned length in total. Nobody can shorten or pass a soak.
func (c *ReleaseController) ExtendSoak(ctx context.Context, runID string, by time.Duration, reason string, a ReleaseActor) (releasesoak.Decision, error) {
	return c.soakAction(ctx, runID, a, func(s releasesoak.State, now time.Time) (releasesoak.State, releasesoak.Decision, error) {
		return releasesoak.ApplyExtend(s, by, reason, a.Name, now)
	})
}

// FailSoak fails the run's soak with a reason; the next tick rolls back.
func (c *ReleaseController) FailSoak(ctx context.Context, runID, reason string, a ReleaseActor) (releasesoak.Decision, error) {
	return c.soakAction(ctx, runID, a, func(s releasesoak.State, now time.Time) (releasesoak.State, releasesoak.Decision, error) {
		return releasesoak.ApplyFail(s, reason, a.Name, now)
	})
}

// Resume is a person resuming a run that needs a human: at its stored step
// (the failed step starts again after a lookup), or into retrying to start
// the next attempt. warn is set when an admin who is not the owner acts.
func (c *ReleaseController) Resume(ctx context.Context, runID string, retry bool, a ReleaseActor) (warn bool, err error) {
	run, repo, err := c.runOf(ctx, runID)
	if err != nil {
		return false, err
	}
	if run.State != hubstore.ReleaseRunNeedsHuman {
		return false, ErrReleaseRunState
	}
	to := hubstore.ReleaseRunRetrying
	if !retry {
		r := &rcRun{rcRepo: c.newRepoRun(ctx, repo, c.policy(repo)), run: run}
		steps, err := r.steps(run.Attempt)
		if err != nil {
			return false, err
		}
		to = ""
		for _, s := range steps {
			if isForward(s.row.Kind) && !rcStatus(s.row.Status).Done() {
				to = stepStateOf(steps, s)
				break
			}
		}
		if to == "" {
			return false, ErrReleaseRunState
		}
	}
	return c.personMove(ctx, run, repo, to, releasecontrol.EventResume, a)
}

// Cancel is a person cancelling a run. Its hold stays until a person lifts it.
func (c *ReleaseController) Cancel(ctx context.Context, runID string, a ReleaseActor) (warn bool, err error) {
	run, repo, err := c.runOf(ctx, runID)
	if err != nil {
		return false, err
	}
	return c.personMove(ctx, run, repo, hubstore.ReleaseRunCancelled, releasecontrol.EventCancel, a)
}

func (c *ReleaseController) personMove(ctx context.Context, run hubstore.ReleaseRun, repo hubstore.Repo, to string, ev releasecontrol.RunEvent, a ReleaseActor) (bool, error) {
	rec, err := c.o.Store.GetReleaseOwner(ctx, repo.HubRepoID)
	owned := err == nil && rec.OwnerRole == "admin"
	if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
		return false, err
	}
	d, err := releasecontrol.CheckRun(releasecontrol.RunRequest{
		From: releasecontrol.RunState(run.State), To: releasecontrol.RunState(to), Event: ev, Actor: a.Role,
		Owned: owned, IsOwner: owned && rec.OwnerName == a.Name,
	})
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrReleaseRunState, err)
	}
	prev := run.State
	run.State, run.UpdatedAt = to, c.o.Now()
	if err := c.o.Store.UpdateReleaseRunIfState(ctx, run, prev); err != nil {
		return false, err
	}
	return d.WarnOwner, nil
}

// ConfirmStep is a person confirming an operator step the run paused on
// because no workflow is configured for its target.
func (c *ReleaseController) ConfirmStep(ctx context.Context, stepID string, a ReleaseActor) (warn bool, err error) {
	if a.Role != releaseplan.ActorAdmin {
		return false, fmt.Errorf("%w: only a person confirms an operator step", ErrReleaseRunState)
	}
	st, err := c.o.Store.GetReleaseStep(ctx, stepID)
	if err != nil {
		return false, err
	}
	run, repo, err := c.runOf(ctx, st.RunID)
	if err != nil {
		return false, err
	}
	if st.Status != hubstore.ReleaseStepWaiting || st.Attempt != run.Attempt || !slices.Contains(liveRunStates, run.State) {
		return false, ErrReleaseRunState
	}
	if warn, err = c.ownerCheck(ctx, repo.HubRepoID, a); err != nil {
		return false, err
	}
	var d rcDetail
	_ = json.Unmarshal([]byte(st.DetailJSON), &d)
	d.Waiting, d.ApprovedBy = "", a.Name
	raw, _ := json.Marshal(d)
	return warn, c.o.Store.TransitionReleaseStepStatus(ctx, stepID, hubstore.ReleaseStepWaiting, hubstore.ReleaseStepSucceeded, st.ExternalRef, string(raw), c.o.Now())
}
