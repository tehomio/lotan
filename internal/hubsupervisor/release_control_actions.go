package hubsupervisor

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/hubserver"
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
	// ErrReleaseContentsApproved is returned by AttachControl for a run
	// whose contents a person's approval is bound to.
	ErrReleaseContentsApproved = errors.New("the release run's contents are approved; cancel it and attach again to change them")
	// ErrReleasePlanState is returned by AttachControl for a plan that is
	// released, cancelled or frozen.
	ErrReleasePlanState = errors.New("the release plan is not in a state a control document applies to")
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
// planID as the contents of its release run, before or after the plan's
// approval (design §2, §10). The first document creates the plan's run in
// preparing, at most one live run per plan (Created is set); the same
// normalized document again changes nothing (Unchanged). A changed document replaces
// the contents of a run no person has approved yet and withdraws the run's
// pending release-control-approve cards for other contents, so an approval
// of older contents binds nothing. Once an approval is bound to the run's
// contents (its control digest is set) the document is refused with
// ErrReleaseContentsApproved: changing approved contents takes an admin
// cancel and a new attach. A risk class that rises or a new migration
// still voids the bound approval through the digest (bindApproval).
//
// The document is validated against the trusted configuration; an
// undeclared coupling is stored but blocks approval. A plan of another
// repository is ErrNotFound, like an unknown one; a released, cancelled
// or frozen plan is ErrReleasePlanState. A plan whose run is fixing (a
// state no transition enters) gets no second run: ErrReleaseRunState until
// an admin cancels it.
func (c *ReleaseController) AttachControl(ctx context.Context, hubRepoID, planID string, raw []byte, a ReleaseActor) (hubserver.ReleaseRunAttachment, error) {
	var out hubserver.ReleaseRunAttachment
	repo, err := resolveRepo(ctx, c.o.Store, hubRepoID)
	if err != nil {
		return out, err
	}
	pol := c.policy(repo)
	if !pol.Enabled {
		return out, ErrReleaseControlOff
	}
	if _, err := c.ownerCheck(ctx, repo.HubRepoID, a); err != nil {
		return out, err
	}
	plan, err := c.o.Store.GetReleasePlan(ctx, planID)
	if err != nil {
		return out, err
	}
	if plan.HubRepoID != repo.HubRepoID {
		return out, hubstore.ErrNotFound
	}
	switch plan.State {
	case hubstore.ReleasePlanReleased, hubstore.ReleasePlanCancelled, hubstore.ReleasePlanFrozen:
		return out, fmt.Errorf("%w: plan %s is %s", ErrReleasePlanState, planID, plan.State)
	}
	control, err := releasecontrol.Parse(raw)
	if err != nil {
		return out, err
	}
	r := &rcRun{rcRepo: c.newRepoRun(ctx, repo, pol), plan: plan, control: control}
	if err := releasecontrol.Validate(control, r.controlOptions()); err != nil {
		return out, err
	}
	norm, err := releasecontrol.Marshal(control)
	if err != nil {
		return out, err
	}
	runs, err := c.o.Store.ListReleaseRuns(ctx, hubstore.ReleaseRunFilter{HubRepoID: repo.HubRepoID, PlanID: planID, States: openRunStates})
	if err != nil {
		return out, err
	}
	now := c.o.Now()
	if len(runs) == 0 {
		run, err := c.o.Store.CreateReleaseRunForPlan(ctx, hubstore.ReleaseRun{
			PlanID: planID, HubRepoID: repo.HubRepoID, Attempt: 1, State: hubstore.ReleaseRunPreparing,
			ControlJSON: string(norm), CreatedAt: now, UpdatedAt: now,
		}, openRunStates)
		if errors.Is(err, hubstore.ErrReleaseRunExists) {
			return out, fmt.Errorf("%w: plan %s got a release run meanwhile", hubstore.ErrReleaseRunConflict, planID)
		}
		if err != nil {
			return out, err
		}
		c.attached(repo.HubRepoID, run.RunID)
		return hubserver.ReleaseRunAttachment{Run: run, Created: true}, nil
	}
	run := runs[0]
	out.Run = run
	if run.State == hubstore.ReleaseRunFixing {
		return out, fmt.Errorf("%w: release run %s is fixing, which the hub does not drive; an admin cancels it first", ErrReleaseRunState, run.RunID)
	}
	if run.ControlDigest != "" {
		return out, fmt.Errorf("%w: run %s", ErrReleaseContentsApproved, run.RunID)
	}
	if run.ControlJSON == string(norm) {
		out.Unchanged = true
		return out, nil
	}
	if err := c.o.Store.ReplaceReleaseRunControl(ctx, run.RunID, run.State, string(norm), now); err != nil {
		return out, err
	}
	run.ControlJSON, run.UpdatedAt = string(norm), now
	out.Run = run
	if err := c.withdrawControlCards(ctx, repo.HubRepoID, run.RunID, norm, now); err != nil {
		return out, err
	}
	c.attached(repo.HubRepoID, run.RunID)
	return out, nil
}

// withdrawControlCards withdraws run's pending release-control-approve
// cards that show contents other than norm.
func (c *ReleaseController) withdrawControlCards(ctx context.Context, hubRepoID, runID string, norm []byte, now time.Time) error {
	pending, err := c.o.Store.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: hubRepoID, Kind: ReleaseControlApproveKind, Status: hubstore.ApprovalPending})
	if err != nil {
		return err
	}
	for _, card := range pending {
		if card.TargetRef != runID || string(parseControlCard(card.DetailsJSON).Control) == string(norm) {
			continue
		}
		if err := c.o.Store.WithdrawApproval(ctx, card.ApprovalID, c.actor(), "the release contents were replaced", now); err != nil &&
			!errors.Is(err, hubstore.ErrApprovalNotPending) {
			return err
		}
	}
	return nil
}

// attached lets the host run the controller before its next interval
// after a document was stored.
func (c *ReleaseController) attached(hubRepoID, runID string) {
	if c.o.OnStepReported != nil {
		c.o.OnStepReported(hubRepoID, runID)
	}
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
	read := run.UpdatedAt
	run.SoakJSON, run.UpdatedAt = raw, laterThan(c.o.Now(), read)
	if err := c.o.Store.UpdateReleaseRunIfState(ctx, run, hubstore.ReleaseRunSoaking, read); err != nil {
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
// (the failed step starts again after a lookup), into its rollback when that
// failed (the rollback starts again), or into retrying to start the next
// attempt. warn is set when an admin who is not the owner acts.
func (c *ReleaseController) Resume(ctx context.Context, runID string, retry bool, a ReleaseActor) (warn bool, err error) {
	run, repo, err := c.runOf(ctx, runID)
	if err != nil {
		return false, err
	}
	if run.State != hubstore.ReleaseRunNeedsHuman {
		return false, ErrReleaseRunState
	}
	to := hubstore.ReleaseRunRetrying
	var target *rcStep
	if !retry {
		r := &rcRun{rcRepo: c.newRepoRun(ctx, repo, c.policy(repo)), run: run}
		steps, err := r.steps(run.Attempt)
		if err != nil {
			return false, err
		}
		to = ""
		if rb := findStep(steps, releasecontrol.StepRollback); rb != nil && rb.row.Status == hubstore.ReleaseStepFailed {
			// The failed version may still run: the rollback starts again,
			// never the forward step that failed before it.
			to, target = hubstore.ReleaseRunRollingBack, rb
		} else {
			for i := range steps {
				s := &steps[i]
				if isForward(s.row.Kind) && !rcStatus(s.row.Status).Done() {
					to, target = stepStateOf(steps, *s), s
					break
				}
			}
		}
		if to == "" {
			return false, ErrReleaseRunState
		}
	}
	// Validate actor/owner/state transition BEFORE recording any resume marker on the step.
	if _, err = c.checkPersonMove(ctx, run, repo, to, releasecontrol.EventResume, a); err != nil {
		return false, err
	}
	if !retry && target != nil && target.row.Status == hubstore.ReleaseStepFailed {
		now := c.o.Now()
		d := target.detail
		d.keepRouteKeys(target.row.DetailJSON)
		d.ResumedAt = new(now)
		raw, merr := json.Marshal(d)
		if merr != nil {
			return false, merr
		}
		if err := c.o.Store.TransitionReleaseStepStatus(ctx, target.row.StepID,
			hubstore.ReleaseStepFailed, hubstore.ReleaseStepFailed, target.row.ExternalRef, string(raw), now); err != nil {
			return false, err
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

func (c *ReleaseController) checkPersonMove(ctx context.Context, run hubstore.ReleaseRun, repo hubstore.Repo, to string, ev releasecontrol.RunEvent, a ReleaseActor) (bool, error) {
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
		return false, fmt.Errorf("%w: %w", ErrReleaseRunState, err)
	}
	return d.WarnOwner, nil
}

func (c *ReleaseController) personMove(ctx context.Context, run hubstore.ReleaseRun, repo hubstore.Repo, to string, ev releasecontrol.RunEvent, a ReleaseActor) (bool, error) {
	warn, err := c.checkPersonMove(ctx, run, repo, to, ev, a)
	if err != nil {
		return false, err
	}
	prev, read := run.State, run.UpdatedAt
	run.State, run.UpdatedAt = to, laterThan(c.o.Now(), read)
	if err := c.o.Store.UpdateReleaseRunIfState(ctx, run, prev, read); err != nil {
		return false, err
	}
	if shouldEmitStateWake(prev, to) {
		rolloutRepo := ""
		if to == hubstore.ReleaseRunRollingOut {
			rolloutRepo = cmp.Or(c.policy(repo).RolloutRepo, repo.HubRepoID)
		}
		c.enqueueStateWake(repo.HubRepoID, run, rolloutRepo)
		c.attached(repo.HubRepoID, run.RunID)
	}
	return warn, nil
}

// Unfreeze is a person undoing the freeze of a cancelled (or released) run:
// the plans its failed soaks froze return to the states they had, and the
// release hold it set is lifted while the hub still owns it (a hold a person
// changed since stays). A live run keeps its freeze for its retry and is
// refused. warn is set when an admin who is not the owner acts.
func (c *ReleaseController) Unfreeze(ctx context.Context, runID string, a ReleaseActor) (warn bool, err error) {
	if a.Role != releaseplan.ActorAdmin {
		return false, fmt.Errorf("%w: only a person unfreezes a run", ErrReleaseRunState)
	}
	run, repo, err := c.runOf(ctx, runID)
	if err != nil {
		return false, err
	}
	if run.State != hubstore.ReleaseRunCancelled && run.State != hubstore.ReleaseRunReleased {
		return false, fmt.Errorf("%w: release run %s is %s; only a cancelled or released run's freeze is undone by hand", ErrReleaseRunState, runID, run.State)
	}
	if warn, err = c.ownerCheck(ctx, repo.HubRepoID, a); err != nil {
		return false, err
	}
	r := &rcRun{rcRepo: c.newRepoRun(ctx, repo, c.policy(repo)), run: run}
	ok := r.undoFreeze()
	if !ok {
		return warn, errors.Join(r.errs...)
	}
	r.audit(AuditActionReleaseRunHold, run.RunID, hubstore.AuditOK, "the run's freeze was undone by "+a.Name, map[string]any{"state": run.State})
	if c.o.OnChange != nil {
		c.o.OnChange(repo.HubRepoID)
	}
	return warn, errors.Join(r.errs...)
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

// laterThan is now, or just after prev when the clock has not moved past
// it: every write of a run moves its updated_at, so a writer that read the
// run before it never overwrites it (UpdateReleaseRunIfState).
func laterThan(now, prev time.Time) time.Time {
	if !now.After(prev) {
		return prev.Add(time.Microsecond)
	}
	return now
}
