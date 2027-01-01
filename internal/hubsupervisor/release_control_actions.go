package hubsupervisor

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/github"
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
	// ErrReleaseRunRerunExhausted is returned when the attempt's single
	// bounded failed-jobs rerun has already been used.
	ErrReleaseRunRerunExhausted = errors.New("a failed-jobs rerun was already used for this attempt")
	// ErrReleaseRunWorkflowMismatch is returned when a requested workflow run
	// does not belong to the attempt's commits in the release repository, or
	// is not a completed failed run.
	ErrReleaseRunWorkflowMismatch = errors.New("workflow run does not match a completed failed run of this attempt")
	// ErrReleaseRunSupervisorDenied is returned when a supervisor attempts a
	// release-run action outside its permitted scope (such as retry=true, a
	// non-gate step, wrong state, or after rollout).
	ErrReleaseRunSupervisorDenied = errors.New("supervisor may not perform this release run action")
	// ErrReleaseRunGateNotGreen is returned when a supervisor attempts to
	// resume a release run whose failed gate is not green at the exact failed
	// commit.
	ErrReleaseRunGateNotGreen = errors.New("the failed release gate is not green at the failed commit")
	// ErrReleaseRunHumanHold is returned when a person's release hold or a
	// held plan blocks the action.
	ErrReleaseRunHumanHold = errors.New("a human release hold or held plan blocks this action")
)

// ciRerunStepSeq is the fixed seq for the per-attempt ci_rerun bookkeeping
// step; forward steps use 1..N and fix/rollback use maxSeq+1 >= 1, so -1 never
// collides with the runner's steps.
const ciRerunStepSeq = -1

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
	dec, err := c.soakAction(ctx, runID, a, func(s releasesoak.State, now time.Time) (releasesoak.State, releasesoak.Decision, error) {
		return releasesoak.ApplyFail(s, reason, a.Name, now)
	})
	if err == nil {
		if run, rerr := c.o.Store.GetReleaseRun(ctx, runID); rerr == nil {
			c.revokeRunSingleGate(ctx, run.HubRepoID, run.RunID, run.PlanID, "soak failed: "+reason)
		}
	}
	return dec, err
}

// RerunFailedJobs reruns the failed jobs of workflowRunID once per attempt for
// a live release run in merging, qualifying, releasing, retrying, or
// needs_human, before any rollout has occurred, with no human hold or held
// plan. The workflow run must belong to one of the attempt's commits in the
// release repository and have completed with a failed conclusion. The single
// slot per attempt is claimed atomically in hub_release_steps
// ("<run>:a<attempt>:ci-rerun") before calling the forge. warn is set when an
// admin who is not the owner acts.
func (c *ReleaseController) RerunFailedJobs(ctx context.Context, runID string, workflowRunID int64, reason string, a ReleaseActor) (warn bool, err error) {
	if workflowRunID <= 0 {
		return false, fmt.Errorf("%w: workflow run id %d is not positive", ErrReleaseRunWorkflowMismatch, workflowRunID)
	}
	run, repo, err := c.runOf(ctx, runID)
	if err != nil {
		return false, err
	}
	switch run.State {
	case hubstore.ReleaseRunMerging, hubstore.ReleaseRunQualifying, hubstore.ReleaseRunReleasing, hubstore.ReleaseRunRetrying, hubstore.ReleaseRunNeedsHuman:
	default:
		return false, fmt.Errorf("%w: release run %s is in state %s (must be merging, qualifying, releasing, retrying, or needs_human)", ErrReleaseRunState, run.RunID, run.State)
	}
	if warn, err = c.ownerCheck(ctx, repo.HubRepoID, a); err != nil {
		return false, err
	}
	plan, err := c.o.Store.GetReleasePlan(ctx, run.PlanID)
	if err != nil {
		return false, err
	}
	r := &rcRun{rcRepo: c.newRepoRun(ctx, repo, c.policy(repo)), run: run, plan: plan}
	if held, err := r.humanHoldErr(); err != nil {
		return false, err
	} else if held {
		return false, fmt.Errorf("%w: a person's release_hold is active for %s", ErrReleaseRunHumanHold, repo.HubRepoID)
	}
	if why, err := r.planHeld(false); err != nil {
		return false, err
	} else if why != "" {
		return false, fmt.Errorf("%w: %s", ErrReleaseRunHumanHold, why)
	}
	steps, err := r.steps(run.Attempt)
	if err != nil {
		return false, err
	}
	if rolloutMerged(steps) || findStep(steps, releasecontrol.StepRollback) != nil || operatorRan(steps) {
		return false, fmt.Errorf("%w: release run %s attempt %d has already rolled out or run an operator step", ErrReleaseRunState, run.RunID, run.Attempt)
	}
	commits := r.attemptCommits(steps)
	var matched *github.WorkflowRun
	for _, sha := range commits {
		runs, err := c.o.Forge.WorkflowRunsForSHA(ctx, repo, sha)
		if err != nil {
			return false, fmt.Errorf("reading workflow runs for %s: %w", shortSHA(sha), err)
		}
		for i := range runs {
			w := &runs[i]
			if w.DatabaseID == workflowRunID && strings.EqualFold(strings.TrimSpace(w.HeadSHA), sha) {
				matched = w
				break
			}
		}
		if matched != nil {
			break
		}
	}
	if matched == nil {
		return false, fmt.Errorf("%w: workflow run %d does not belong to any commit of release run %s attempt %d", ErrReleaseRunWorkflowMismatch, workflowRunID, run.RunID, run.Attempt)
	}
	if !strings.EqualFold(strings.TrimSpace(matched.Status), "completed") {
		return false, fmt.Errorf("%w: workflow run %d has status %q (must be completed)", ErrReleaseRunWorkflowMismatch, workflowRunID, matched.Status)
	}
	concl := strings.ToLower(strings.TrimSpace(matched.Conclusion))
	if concl == "" || concl == "success" || concl == "skipped" || concl == "neutral" || concl == "action_required" {
		return false, fmt.Errorf("%w: workflow run %d completed with conclusion %q (must be a failed conclusion)", ErrReleaseRunWorkflowMismatch, workflowRunID, matched.Conclusion)
	}

	stepID := fmt.Sprintf("%s:a%d:ci-rerun", run.RunID, run.Attempt)
	ref := strconv.FormatInt(workflowRunID, 10)
	now := c.o.Now()
	d := rcDetail{
		StartedAt:  new(now),
		HeadSHA:    matched.HeadSHA,
		RerunRunID: workflowRunID,
		Note:       strings.TrimSpace(reason),
	}
	detailRaw, err := json.Marshal(d)
	if err != nil {
		return false, err
	}
	if _, err := c.o.Store.CreateReleaseStep(ctx, hubstore.ReleaseStep{
		StepID:      stepID,
		RunID:       run.RunID,
		Attempt:     run.Attempt,
		Seq:         ciRerunStepSeq,
		Kind:        string(releasecontrol.StepCIRerun),
		TargetRepo:  repo.HubRepoID,
		Status:      hubstore.ReleaseStepRunning,
		ExternalRef: ref,
		DetailJSON:  string(detailRaw),
		CreatedAt:   now,
		UpdatedAt:   now,
	}); err != nil {
		if errors.Is(err, hubstore.ErrReleaseStepExists) {
			if prior, gerr := c.o.Store.GetReleaseStep(ctx, stepID); gerr == nil && prior.ExternalRef != "" {
				return false, fmt.Errorf("%w: release run %s attempt %d already reran workflow run %s", ErrReleaseRunRerunExhausted, run.RunID, run.Attempt, prior.ExternalRef)
			}
			return false, fmt.Errorf("%w: release run %s attempt %d already used its failed-jobs rerun", ErrReleaseRunRerunExhausted, run.RunID, run.Attempt)
		}
		return false, err
	}

	if err := c.o.Forge.RerunFailedJobs(ctx, repo, workflowRunID); err != nil {
		d.Failure = scrubError(err)
		failRaw, _ := json.Marshal(d)
		_ = c.o.Store.TransitionReleaseStepStatus(ctx, stepID, hubstore.ReleaseStepRunning, hubstore.ReleaseStepFailed, ref, string(failRaw), c.o.Now())
		return warn, fmt.Errorf("rerunning failed jobs of workflow run %d: %w", workflowRunID, err)
	}
	if err := c.o.Store.TransitionReleaseStepStatus(ctx, stepID, hubstore.ReleaseStepRunning, hubstore.ReleaseStepSucceeded, ref, string(detailRaw), c.o.Now()); err != nil {
		return warn, err
	}
	return warn, nil
}

// attemptCommits lists the distinct commit SHAs belonging to the current
// attempt in r.repo.
func (r *rcRun) attemptCommits(steps []rcStep) []string {
	var shas []string
	add := func(sha string) {
		sha = strings.TrimSpace(sha)
		if sha == "" || sha == "adopted" || sha == "merged" {
			return
		}
		if !slices.ContainsFunc(shas, func(x string) bool { return strings.EqualFold(x, sha) }) {
			shas = append(shas, sha)
		}
	}
	if mc := findStep(steps, releasecontrol.StepMainCI); mc != nil {
		add(mc.detail.HeadSHA)
	}
	if q := findStep(steps, releasecontrol.StepQualification); q != nil {
		add(q.detail.HeadSHA)
	}
	if rel := findStep(steps, releasecontrol.StepRelease); rel != nil {
		add(rel.detail.HeadSHA)
		if row, ok, err := r.findTrackedReleasePR(rel); err == nil && ok {
			add(row.MergeSHA)
		}
	}
	if m := findStep(steps, releasecontrol.StepMerge); m != nil {
		add(m.detail.LastMerge)
		prefix := r.repo.HubRepoID + "#"
		for k, v := range m.detail.Merged {
			if strings.HasPrefix(k, prefix) {
				add(v)
			}
		}
	}
	if f := fixStep(steps); f != nil {
		add(f.detail.BaseSHA)
	}
	add(r.plan.RCHeadSHA)
	return shas
}

// Resume resumes a release run from needs_human or retrying.
//
// An admin keeps full needs_human behaviour (at its stored step, into its
// failed rollback, or with retry=true into retrying) and may also resume from
// retrying into merging, qualifying, or releasing.
//
// A supervisor may resume only with retry=false, from retrying or needs_human,
// when no admin owns the release, no human release_hold or held plan stands, no
// rollout/rollback/operator step has occurred, the failed step is main_ci,
// qualification, or release, and that gate is green now at the exact failed
// commit (never on a waiver). Every refusal names the missing condition via
// typed errors. warn is set when an admin who is not the owner acts.
func (c *ReleaseController) Resume(ctx context.Context, runID string, retry bool, a ReleaseActor) (warn bool, err error) {
	run, repo, err := c.runOf(ctx, runID)
	if err != nil {
		return false, err
	}
	if a.Role == releaseplan.ActorSupervisor {
		return c.resumeAsSupervisor(ctx, run, repo, retry, a)
	}
	if run.State != hubstore.ReleaseRunNeedsHuman && run.State != hubstore.ReleaseRunRetrying {
		return false, ErrReleaseRunState
	}
	to := hubstore.ReleaseRunRetrying
	var (
		target *rcStep
		steps  []rcStep
	)
	if !retry {
		r := &rcRun{rcRepo: c.newRepoRun(ctx, repo, c.policy(repo)), run: run}
		steps, err = r.steps(run.Attempt)
		if err != nil {
			return false, err
		}
		to = ""
		if rb := findStep(steps, releasecontrol.StepRollback); run.State == hubstore.ReleaseRunNeedsHuman && rb != nil && rb.row.Status == hubstore.ReleaseStepFailed {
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
	if run.State == hubstore.ReleaseRunRetrying {
		if err := c.markFixSucceeded(ctx, steps); err != nil {
			return false, err
		}
	}
	if !retry && target != nil && target.row.Status == hubstore.ReleaseStepFailed {
		if err := c.stampResumedAt(ctx, target); err != nil {
			return false, err
		}
	}
	return c.personMove(ctx, run, repo, to, releasecontrol.EventResume, a)
}

func (c *ReleaseController) resumeAsSupervisor(ctx context.Context, run hubstore.ReleaseRun, repo hubstore.Repo, retry bool, a ReleaseActor) (bool, error) {
	if retry {
		return false, fmt.Errorf("%w: supervisor may not resume with retry=true", ErrReleaseRunSupervisorDenied)
	}
	if run.State != hubstore.ReleaseRunRetrying && run.State != hubstore.ReleaseRunNeedsHuman {
		return false, fmt.Errorf("%w: release run %s is in state %s (supervisor may resume only from retrying or needs_human)", ErrReleaseRunSupervisorDenied, run.RunID, run.State)
	}
	if _, err := c.ownerCheck(ctx, repo.HubRepoID, a); err != nil {
		return false, err
	}
	plan, err := c.o.Store.GetReleasePlan(ctx, run.PlanID)
	if err != nil {
		return false, err
	}
	r := &rcRun{rcRepo: c.newRepoRun(ctx, repo, c.policy(repo)), run: run, plan: plan}
	if held, err := r.humanHoldErr(); err != nil {
		return false, err
	} else if held {
		return false, fmt.Errorf("%w: a person's release_hold is active for %s", ErrReleaseRunHumanHold, repo.HubRepoID)
	}
	if why, err := r.planHeld(false); err != nil {
		return false, err
	} else if why != "" {
		return false, fmt.Errorf("%w: %s", ErrReleaseRunHumanHold, why)
	}
	steps, err := r.steps(run.Attempt)
	if err != nil {
		return false, err
	}
	if rolloutMerged(steps) {
		return false, fmt.Errorf("%w: rollout already merged in attempt %d", ErrReleaseRunSupervisorDenied, run.Attempt)
	}
	if findStep(steps, releasecontrol.StepRollback) != nil {
		return false, fmt.Errorf("%w: rollback already started in attempt %d", ErrReleaseRunSupervisorDenied, run.Attempt)
	}
	if operatorRan(steps) {
		return false, fmt.Errorf("%w: an operator step already ran in attempt %d", ErrReleaseRunSupervisorDenied, run.Attempt)
	}
	var target *rcStep
	for i := range steps {
		s := &steps[i]
		if isForward(s.row.Kind) && !rcStatus(s.row.Status).Done() {
			target = s
			break
		}
	}
	if target == nil || target.row.Status != hubstore.ReleaseStepFailed {
		return false, fmt.Errorf("%w: no failed main_ci, qualification, or release step in attempt %d", ErrReleaseRunSupervisorDenied, run.Attempt)
	}
	if target.kind() != releasecontrol.StepMainCI && target.kind() != releasecontrol.StepQualification && target.kind() != releasecontrol.StepRelease {
		return false, fmt.Errorf("%w: failed step is %s (supervisor may resume only main_ci, qualification, or release)", ErrReleaseRunSupervisorDenied, target.row.Kind)
	}
	switch target.kind() {
	case releasecontrol.StepMainCI:
		failedSHA := strings.TrimSpace(target.detail.HeadSHA)
		if failedSHA == "" {
			return false, fmt.Errorf("%w: failed %s step has no recorded commit SHA", ErrReleaseRunGateNotGreen, target.row.Kind)
		}
		runs, err := c.o.Forge.WorkflowRunsForSHA(ctx, repo, failedSHA)
		if err != nil {
			return false, fmt.Errorf("reading main_ci workflow runs for %s: %w", shortSHA(failedSHA), err)
		}
		if !allRunsGreenAtSHA(runs, failedSHA) {
			return false, fmt.Errorf("%w: main_ci is not green at failed commit %s", ErrReleaseRunGateNotGreen, shortSHA(failedSHA))
		}
	case releasecontrol.StepQualification:
		failedSHA := strings.TrimSpace(target.detail.HeadSHA)
		if failedSHA == "" {
			return false, fmt.Errorf("%w: failed %s step has no recorded commit SHA", ErrReleaseRunGateNotGreen, target.row.Kind)
		}
		if c.o.Pipeline != nil {
			pol := c.o.Pipeline.policy(repo)
			wf := pol.RCQualifyWorkflow
			if r.archetype() == releasecontrol.ArchetypeVersionedArtifact {
				wf = cmp.Or(wf, DefaultRCQualifyWorkflow)
			}
			if wf != "" {
				if _, err := c.o.Pipeline.SyncMainQualification(ctx, c.o.Forge, repo, plan, wf, failedSHA); err != nil {
					return false, fmt.Errorf("syncing RC qualification for %s: %w", shortSHA(failedSHA), err)
				}
			}
		}
		q, ok, err := r.latestQual()
		if err != nil {
			return false, fmt.Errorf("reading qualifications for plan %s: %w", plan.PlanID, err)
		}
		switch {
		case !ok:
			return false, fmt.Errorf("%w: no active qualification found for plan %s", ErrReleaseRunGateNotGreen, plan.PlanID)
		case !strings.EqualFold(strings.TrimSpace(q.HeadSHA), failedSHA):
			return false, fmt.Errorf("%w: latest qualification is at %s, not failed commit %s", ErrReleaseRunGateNotGreen, shortSHA(q.HeadSHA), shortSHA(failedSHA))
		case q.Status == hubstore.ReleaseQualWaived:
			return false, fmt.Errorf("%w: qualification at %s was waived, not passed (supervisor may not resume on a waiver)", ErrReleaseRunGateNotGreen, shortSHA(failedSHA))
		case q.Status != hubstore.ReleaseQualPassed:
			return false, fmt.Errorf("%w: qualification at %s has status %s (must be passed)", ErrReleaseRunGateNotGreen, shortSHA(failedSHA), q.Status)
		case !stagingSatisfied(plan, q):
			return false, fmt.Errorf("%w: qualification at %s has not satisfied staging", ErrReleaseRunGateNotGreen, shortSHA(failedSHA))
		}
	case releasecontrol.StepRelease:
		row, ok, err := r.findTrackedReleasePR(target)
		if err != nil {
			return false, fmt.Errorf("reading release PRs for plan %s: %w", plan.PlanID, err)
		}
		if !ok || row.MergedAt == nil {
			return false, fmt.Errorf("%w: release PR for plan %s is not merged", ErrReleaseRunGateNotGreen, plan.PlanID)
		}
		mergeSHA := cmp.Or(strings.TrimSpace(target.detail.HeadSHA), strings.TrimSpace(row.MergeSHA))
		if mergeSHA == "" {
			return false, fmt.Errorf("%w: merged release PR #%d has no recorded merge commit SHA", ErrReleaseRunGateNotGreen, row.PRNumber)
		}
		runs, err := c.o.Forge.WorkflowRunsForSHA(ctx, repo, mergeSHA)
		if err != nil {
			return false, fmt.Errorf("reading release workflow runs for %s: %w", shortSHA(mergeSHA), err)
		}
		wfRun, found := newestRun(runs, r.pol.releaseWorkflow())
		if !found || !strings.EqualFold(wfRun.Status, "completed") || !strings.EqualFold(wfRun.Conclusion, "success") {
			return false, fmt.Errorf("%w: release workflow %s is not green at merge commit %s", ErrReleaseRunGateNotGreen, r.pol.releaseWorkflow(), shortSHA(mergeSHA))
		}
	}
	to := stepStateOf(steps, *target)
	if _, err := c.checkPersonMove(ctx, run, repo, to, releasecontrol.EventResume, a); err != nil {
		return false, err
	}
	if run.State == hubstore.ReleaseRunRetrying {
		if err := c.markFixSucceeded(ctx, steps); err != nil {
			return false, err
		}
	}
	if err := c.stampResumedAt(ctx, target); err != nil {
		return false, err
	}
	return c.personMove(ctx, run, repo, to, releasecontrol.EventResume, a)
}

func (c *ReleaseController) stampResumedAt(ctx context.Context, target *rcStep) error {
	now := c.o.Now()
	d := target.detail
	d.keepRouteKeys(target.row.DetailJSON)
	d.ResumedAt = new(now)
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	return c.o.Store.TransitionReleaseStepStatus(ctx, target.row.StepID,
		hubstore.ReleaseStepFailed, hubstore.ReleaseStepFailed, target.row.ExternalRef, string(raw), now)
}

func (c *ReleaseController) markFixSucceeded(ctx context.Context, steps []rcStep) error {
	f := fixStep(steps)
	if f == nil || f.row.Status != hubstore.ReleaseStepRunning {
		return nil
	}
	now := c.o.Now()
	d := f.detail
	d.Waiting = ""
	raw, err := json.Marshal(d)
	if err != nil {
		return err
	}
	err = c.o.Store.TransitionReleaseStepStatus(ctx, f.row.StepID,
		hubstore.ReleaseStepRunning, hubstore.ReleaseStepSucceeded, f.row.ExternalRef, string(raw), now)
	if errors.Is(err, hubstore.ErrReleaseStepConflict) {
		return nil
	}
	return err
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
