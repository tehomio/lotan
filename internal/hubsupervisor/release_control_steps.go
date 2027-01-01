package hubsupervisor

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasesoak"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// ---- walking the step table (design §3) ----

// isForward reports whether kind is a step of the forward table.
func isForward(kind string) bool {
	switch releasecontrol.StepKind(kind) {
	case releasecontrol.StepPrepare, releasecontrol.StepMerge, releasecontrol.StepMainCI, releasecontrol.StepQualification,
		releasecontrol.StepPromote, releasecontrol.StepRelease, releasecontrol.StepRollout, releasecontrol.StepOperator,
		releasecontrol.StepSoak, releasecontrol.StepFleet:
		return true
	}
	return false
}

// stepSpecs is the step table of the run's current attempt.
func (r *rcRun) stepSpecs() ([]releasecontrol.StepSpec, error) {
	a := r.archetype()
	return releasecontrol.Steps(a, releasecontrol.StepOptions{
		PromoteRequired: r.plan.RequiresPromoteApproval,
		Fleet:           r.pol.Fleet && a == releasecontrol.ArchetypeVersionedArtifact,
		OperatorSteps:   r.control.OperatorSteps,
	})
}

// ensureSteps stores the current attempt's step table once, every step
// pending, and returns the attempt's steps.
func (r *rcRun) ensureSteps() ([]rcStep, bool) {
	steps, err := r.steps(r.run.Attempt)
	if err != nil {
		r.fail("run %s: listing steps: %w", r.run.RunID, err)
		return nil, false
	}
	if slices.ContainsFunc(steps, func(s rcStep) bool { return isForward(s.row.Kind) }) {
		return steps, true
	}
	specs, err := r.stepSpecs()
	if err != nil {
		r.fail("run %s: step table: %w", r.run.RunID, err)
		return nil, false
	}
	for _, sp := range specs {
		target := r.repo.HubRepoID
		switch sp.Kind {
		case releasecontrol.StepRollout:
			target = cmp.Or(r.pol.RolloutRepo, target)
		case releasecontrol.StepOperator:
			target = cmp.Or(r.pol.OperatorTargets[sp.Target].Repo, target)
		}
		row := hubstore.ReleaseStep{
			RunID: r.run.RunID, Attempt: r.run.Attempt, Seq: sp.Seq, Kind: string(sp.Kind), TargetRepo: target,
			Status: hubstore.ReleaseStepPending, CreatedAt: r.now,
		}
		if sp.Target != "" {
			row.DetailJSON = fmt.Sprintf(`{"target":%q}`, sp.Target)
		}
		if _, err := r.c.o.Store.CreateReleaseStep(r.ctx, row); err != nil && !errors.Is(err, hubstore.ErrReleaseStepExists) {
			r.fail("run %s: storing step %d: %w", r.run.RunID, sp.Seq, err)
			return nil, false
		}
	}
	r.changed = true
	if steps, err = r.steps(r.run.Attempt); err != nil {
		r.fail("run %s: listing steps: %w", r.run.RunID, err)
		return nil, false
	}
	return steps, true
}

// specOf is the table entry of a stored forward step.
func specOf(s rcStep) releasecontrol.StepSpec {
	k := s.kind()
	sp := releasecontrol.StepSpec{Seq: s.row.Seq, Kind: k, Target: s.detail.Target}
	switch k {
	case releasecontrol.StepPrepare:
		sp.State = releasecontrol.StatePreparing
	case releasecontrol.StepMerge, releasecontrol.StepMainCI:
		sp.State = releasecontrol.StateMerging
	case releasecontrol.StepQualification:
		sp.State = releasecontrol.StateQualifying
	case releasecontrol.StepPromote:
		sp.State = releasecontrol.StateAwaitingPromotion
	case releasecontrol.StepRelease:
		sp.State = releasecontrol.StateReleasing
	case releasecontrol.StepRollout:
		sp.State = releasecontrol.StateRollingOut
	case releasecontrol.StepSoak:
		sp.State = releasecontrol.StateSoaking
	case releasecontrol.StepFleet:
		sp.State = releasecontrol.StateUpdatingFleet
	}
	return sp
}

// stepStateOf is the run state while forward step s is current; an
// operator step takes the state of the step it follows.
func stepStateOf(steps []rcStep, s rcStep) string {
	for i := slices.IndexFunc(steps, func(x rcStep) bool { return x.row.StepID == s.row.StepID }); i >= 0; i-- {
		if st := specOf(steps[i]).State; st != "" {
			return string(st)
		}
	}
	return hubstore.ReleaseRunPreparing
}

// walk drives the current attempt: it starts, awaits or looks up the
// current step (releasecontrol.Next) and chains steps that finish at once.
func (r *rcRun) walk() {
	steps, ok := r.ensureSteps()
	if !ok {
		return
	}
	for range len(steps) + 2 {
		var view releasecontrol.View
		view.OwnedByOther, view.Relookup = r.owner != nil, r.relookup
		var forward []int
		for i, s := range steps {
			if isForward(s.row.Kind) {
				forward = append(forward, i)
				view.Steps = append(view.Steps, releasecontrol.Step{Spec: specOf(s), Status: rcStatus(s.row.Status)})
			}
		}
		act := releasecontrol.Next(view)
		if act.Kind == releasecontrol.ActionHold || (act.Kind == releasecontrol.ActionComplete && len(forward) == 0) {
			return
		}
		if act.Kind == releasecontrol.ActionComplete {
			r.complete()
			return
		}
		i := forward[slices.IndexFunc(view.Steps, func(x releasecontrol.Step) bool { return x.Spec.Seq == act.Step.Seq })]
		s := &steps[i]
		if act.Kind == releasecontrol.ActionHandleFailure {
			if !r.handleFailure(steps, s) {
				return
			}
			continue // a person resumed this step: it starts again
		}
		if state := stepStateOf(steps, *s); state != r.run.State {
			next := r.run
			next.State = state
			if !r.saveRun(next, releasecontrol.EventAdvance, "step "+s.row.Kind+" is current") {
				return
			}
		}
		if !r.lockStep(*s) {
			return
		}
		// A pending step looked up after a restart or a returned release
		// starts like any other: every executor looks its outside result up
		// before it acts, and a step that may act is never left pending.
		if act.Kind == releasecontrol.ActionStart || (act.Kind == releasecontrol.ActionLookup && s.row.Status == hubstore.ReleaseStepPending) {
			s.row.Status, s.detail.StartedAt = hubstore.ReleaseStepRunning, new(r.now)
			if s.kind() == releasecontrol.StepOperator {
				s.row.Status = hubstore.ReleaseStepPending // the operator step saves its own intent
			}
			if !r.putStep(s) {
				r.unlockStep(*s)
				return
			}
			r.audit(AuditActionReleaseRunStep, r.run.RunID, hubstore.AuditOK, "step "+s.row.Kind+" started",
				map[string]any{"step_id": s.row.StepID, "attempt": r.run.Attempt, "seq": s.row.Seq, "target": s.detail.Target})
		}
		r.exec(steps, s)
		r.unlockStep(*s)
		r.relookup = false
		if !rcStatus(s.row.Status).Done() && s.row.Status != hubstore.ReleaseStepFailed {
			return
		}
	}
}

// exec runs (or keeps watching) one step. Every executor looks the step's
// outside result up before it acts, so a step after a restart adopts what
// it had already done instead of repeating it.
func (r *rcRun) exec(steps []rcStep, s *rcStep) {
	switch s.kind() {
	case releasecontrol.StepPrepare:
		r.execPrepare(s)
	case releasecontrol.StepMerge:
		r.execMerge(s)
	case releasecontrol.StepMainCI:
		r.execMainCI(steps, s)
	case releasecontrol.StepQualification:
		r.execQualification(steps, s)
	case releasecontrol.StepPromote:
		r.execPromote(s)
	case releasecontrol.StepRelease:
		r.execRelease(s)
	case releasecontrol.StepRollout:
		r.execRollout(steps, s)
	case releasecontrol.StepOperator:
		r.execOperator(s)
	case releasecontrol.StepSoak:
		r.execSoak(steps, s)
	case releasecontrol.StepFleet:
		r.execFleet(steps, s)
	}
}

func (r *rcRun) succeed(s *rcStep) {
	s.row.Status, s.detail.Waiting = hubstore.ReleaseStepSucceeded, ""
	if r.putStep(s) {
		r.audit(AuditActionReleaseRunStep, r.run.RunID, hubstore.AuditOK, "step "+s.row.Kind+" succeeded",
			map[string]any{"step_id": s.row.StepID, "attempt": r.run.Attempt, "seq": s.row.Seq})
	}
}

// wait records why s is still in flight, writing only a changed reason.
func (r *rcRun) wait(s *rcStep, why string) {
	why = supervisorflows.Scrub(why, 400)
	if s.detail.Waiting == why {
		return
	}
	s.detail.Waiting = why
	r.putStep(s)
}

// heldWait records why s waits while a person holds it: a deploy_hold, a
// release_hold, a frozen plan or an admin's ownership. Held time does not
// count towards a merge or Flux wait (mergeStuck, rolloutPRNumber): both
// start again once the hold is lifted.
func (r *rcRun) heldWait(s *rcStep, why string) {
	if s.detail.MergeSince != nil || s.detail.MergeHead != "" || s.detail.FluxWaitSince != nil || s.detail.PinWaitSince != nil {
		s.detail.MergeSince, s.detail.MergeHead, s.detail.FluxWaitSince, s.detail.PinWaitSince = nil, "", nil, nil
		s.detail.Waiting = supervisorflows.Scrub(why, 400)
		r.putStep(s)
		return
	}
	r.wait(s, why)
}

// failStep records a failed step. needsHuman sends the failure straight to a
// person with stops; otherwise the failure rules decide (OnFailure).
func (r *rcRun) failStep(s *rcStep, why string, needsHuman bool, stops ...releasecontrol.Stop) {
	why = supervisorflows.Scrub(why, 512)
	s.row.Status, s.detail.Failure, s.detail.Waiting = hubstore.ReleaseStepFailed, why, ""
	s.detail.NeedsHuman, s.detail.Stops = needsHuman, stops
	s.detail.HandledAt, s.detail.ResumedAt = nil, nil
	if r.putStep(s) {
		r.audit(AuditActionReleaseRunStep, r.run.RunID, hubstore.AuditFailed, "step "+s.row.Kind+" failed: "+why,
			map[string]any{"step_id": s.row.StepID, "attempt": r.run.Attempt, "seq": s.row.Seq})
	}
}

// repoFor is the repository named owner/name: the hub's own row when it is
// registered, else one the forge resolves by name.
func (r *rcRun) repoFor(name string) hubstore.Repo {
	name = strings.TrimSpace(name)
	if name == "" || strings.EqualFold(name, r.repo.HubRepoID) || strings.EqualFold(name, r.repo.RepoName) {
		return r.repo
	}
	if repo, err := resolveRepo(r.ctx, r.c.o.Store, name); err == nil {
		return repo
	}
	return hubstore.Repo{HubRepoID: name, RepoName: name, GitRemoteURL: "https://github.com/" + name + ".git", DefaultBranch: "main"}
}

func (r *rcRun) defaultBranch() string {
	return cmp.Or(strings.TrimSpace(r.repo.DefaultBranch), "main")
}

// authorization is the run's plan authorization for merges it makes itself
// in repo; extra are pull requests of another repository the run covers
// (a companion, the rollout or its revert).
func (r *rcRun) authorization(extra ...int) (*releasetrain.PlanAuthorization, error) {
	return r.authorizationOf(false, extra...)
}

// authorizationOf is authorization; rollback is set for the run's own
// revert, which no migration collision stops (planHeld).
func (r *rcRun) authorizationOf(rollback bool, extra ...int) (*releasetrain.PlanAuthorization, error) {
	// Built from this run itself, never from whichever live run the
	// repository's other managers follow.
	a, err := r.planAuthorizationOf(rollback)
	if err != nil {
		return nil, err
	}
	if len(extra) > 0 {
		b := *a
		b.PRs, b.Epics, b.FixPRs, b.FixPRHeads, b.Reviews, b.ReleaseStep = slices.Clone(extra), nil, nil, nil, nil, false
		return &b, nil
	}
	return a, nil
}

// hold is repo's release hold with its run-scoped exception.
func (r *rcRun) hold(repo hubstore.Repo) (hubstore.ReleaseTrain, releasetrain.Hold, error) {
	rt, err := releaseTrain(r.ctx, r.c.o.Store, repo.HubRepoID)
	if err != nil {
		return rt, releasetrain.Hold{}, err
	}
	h, err := trainHold(r.ctx, r.c.o.Store, rt, r.c.o.Actor)
	return rt, h, err
}

// deployHeld reports, and records as s's wait reason, a deploy_hold on any of
// repos; a release train that cannot be read counts as held (fail closed).
func (r *rcRun) deployHeld(s *rcStep, repos ...hubstore.Repo) bool {
	seen := map[string]bool{}
	for _, repo := range repos {
		if repo.HubRepoID == "" || seen[repo.HubRepoID] {
			continue
		}
		seen[repo.HubRepoID] = true
		rt, err := releaseTrain(r.ctx, r.c.o.Store, repo.HubRepoID)
		if err != nil {
			r.heldWait(s, "reading "+repo.HubRepoID+"'s deploy hold: "+scrubError(err))
			return true
		}
		if rt.DeployHold {
			why := "deploy_hold is set for " + repo.HubRepoID
			if rt.HoldReason != "" {
				why += ": " + rt.HoldReason
			}
			r.heldWait(s, why)
			return true
		}
	}
	return false
}

// otherHold reports whether rt's release hold blocks this run's own merges
// of a rollout or its revert: a hold the hub set for this run does not, any
// other (a person's) does.
func (r *rcRun) otherHold(rt hubstore.ReleaseTrain, hold releasetrain.Hold) bool {
	return rt.ReleaseHold && (hold.RunID != r.run.RunID || !hold.SetByHub)
}

// personSaysNo re-reads, directly before the run merges, reverts, dispatches
// or publishes anything, what a person may have decided since this pass
// began: the run itself (a cancel or resume), an admin's ownership of the
// release, a release hold a person set on the released repository or on
// repos, and a frozen, cancelled or colliding plan. It records the reason as
// s's wait and reports true when the run must not act; anything it cannot
// read counts as a no. A run a person moved is left untouched: nothing is
// written to it.
func (r *rcRun) personSaysNo(s *rcStep, repos ...hubstore.Repo) bool {
	why, err := r.personNo(false, repos...)
	switch {
	case errors.Is(err, errRunMoved):
		return true
	case err != nil:
		why = "reading the release's owner, holds and plan: " + scrubError(err)
	}
	if why == "" {
		return false
	}
	r.heldWait(s, why)
	return true
}

// errRunMoved is personNo's answer when the stored run is no longer in the
// state and attempt this pass acts for: a person cancelled or resumed it.
var errRunMoved = errors.New("the release run moved")

// personNo is why a person's decision stops the run now ("" when none); it
// refreshes r.plan. A run whose stored state or attempt moved since this
// pass read it returns errRunMoved. rollback is set for the rollback's own
// actions, which no migration collision stops (planHeld).
func (r *rcRun) personNo(rollback bool, repos ...hubstore.Repo) (string, error) {
	live, err := r.c.o.Store.GetReleaseRun(r.ctx, r.run.RunID)
	if err != nil {
		return "", fmt.Errorf("re-reading the run: %w", err)
	}
	if live.State != r.run.State || live.Attempt != r.run.Attempt {
		return "", fmt.Errorf("%w: release run %s is now %s (attempt %d)", errRunMoved, r.run.RunID, live.State, live.Attempt)
	}
	switch rec, err := r.c.o.Store.GetReleaseOwner(r.ctx, r.repo.HubRepoID); {
	case errors.Is(err, hubstore.ErrNotFound):
	case err != nil:
		return "", err
	case rec.OwnerRole == hubserver.RoleAdmin:
		return "the release is owned by " + rec.OwnerName, nil
	}
	seen := map[string]bool{}
	for _, repo := range append([]hubstore.Repo{r.repo}, repos...) {
		if repo.HubRepoID == "" || seen[repo.HubRepoID] {
			continue
		}
		seen[repo.HubRepoID] = true
		rt, hold, err := r.hold(repo)
		if err != nil {
			return "", err
		}
		if r.otherHold(rt, hold) {
			return strings.TrimSuffix("release_hold is set for "+repo.HubRepoID+": "+rt.HoldReason, ": "), nil
		}
	}
	plan, err := r.c.o.Store.GetReleasePlan(r.ctx, r.plan.PlanID)
	if err != nil {
		return "", err
	}
	r.plan = plan
	return r.planHeld(rollback)
}

// planHeld is why r's plan authorizes nothing now ("" when it does): a
// person froze or cancelled it, or it or another open plan of the
// repository has an unresolved migration collision. Another plan that is
// frozen holds nothing: it ships nothing until it thaws, and it may be
// frozen by this very run's failed soak. The rollback (rollback set) only
// reverts what the run shipped, so no collision stops it.
func (r *rcRun) planHeld(rollback bool) (string, error) {
	switch r.plan.State {
	case hubstore.ReleasePlanFrozen, hubstore.ReleasePlanCancelled:
		return "release plan " + r.plan.PlanID + " is " + r.plan.State, nil
	}
	if rollback {
		return "", nil
	}
	plans, err := r.c.o.Store.ListReleasePlans(r.ctx, hubstore.ReleasePlanFilter{HubRepoID: r.repo.HubRepoID})
	if err != nil {
		return "", fmt.Errorf("listing release plans: %w", err)
	}
	for _, p := range append([]hubstore.ReleasePlan{r.plan}, plans...) {
		switch {
		case strings.TrimSpace(p.CollisionError) == "",
			p.State == hubstore.ReleasePlanReleased, p.State == hubstore.ReleasePlanCancelled,
			p.State == hubstore.ReleasePlanFrozen && p.PlanID != r.plan.PlanID:
			continue
		}
		return "release plan " + p.PlanID + " has an unresolved migration collision: " + p.CollisionError, nil
	}
	return "", nil
}

// humanHold reports a release hold a person set (no exception for this run).
func (r *rcRun) humanHold() bool {
	held, err := r.humanHoldErr()
	if err != nil {
		r.fail("run %s: reading the release hold: %w", r.run.RunID, err)
		return true
	}
	return held
}

func (r *rcRun) humanHoldErr() (bool, error) {
	_, h, err := r.hold(r.repo)
	if err != nil {
		return false, err
	}
	ok, _ := releasetrain.CheckHold(h, r.run.RunID)
	return !ok, nil
}

// ---- pull request state ----

// prState reads pull request n of repo: its open (hydrated) summary, or
// whether it merged and its merge commit. Not open and not merged is closed.
func (r *rcRun) prState(repo hubstore.Repo, n int) (pr supervisorforge.PRSummary, open, merged bool, mergeSHA string, err error) {
	if r.open == nil {
		r.open = map[string][]supervisorforge.PRSummary{}
	}
	list, ok := r.open[repo.HubRepoID]
	if !ok {
		if list, err = r.c.o.Forge.ListOpenPRs(r.ctx, repo, nil, nil); err != nil {
			return pr, false, false, "", err
		}
		r.open[repo.HubRepoID] = list
	}
	if i := slices.IndexFunc(list, func(p supervisorforge.PRSummary) bool { return p.Number == n }); i >= 0 {
		return list[i], true, false, "", nil
	}
	pr, mergeSHA, merged, err = r.c.o.Forge.GetPR(r.ctx, repo, n)
	return pr, false, merged, mergeSHA, err
}

func (r *rcRun) forgetOpen(repo hubstore.Repo) { delete(r.open, repo.HubRepoID) }

// ---- 1. prepare (design §4) ----

// itemPR resolves a planned item to its pull request: its number, or the
// open pull request of its epic branch.
func (r *rcRun) itemPR(s *rcStep, it releasecontrol.Item) (int, error) {
	if it.PR > 0 {
		return it.PR, nil
	}
	if n := s.detail.ItemPRs[it.Name()]; n > 0 {
		return n, nil
	}
	open, err := r.c.o.Forge.ListOpenPRs(r.ctx, r.repo, nil, nil)
	if err != nil {
		return 0, err
	}
	for _, pr := range open {
		if strings.EqualFold(pr.HeadRef, "epic/"+it.Epic) {
			if s.detail.ItemPRs == nil {
				s.detail.ItemPRs = map[string]int{}
			}
			s.detail.ItemPRs[it.Name()] = pr.Number
			return pr.Number, nil
		}
	}
	return 0, nil
}

func (r *rcRun) execPrepare(s *rcStep) {
	auth, err := r.authorization()
	if err != nil {
		r.fail("run %s: %w", r.run.RunID, err)
		return
	}
	var waiting []string
	for _, it := range r.control.Items {
		n, err := r.itemPR(s, it)
		if err != nil {
			r.fail("run %s: finding %s: %w", r.run.RunID, it.Name(), err)
			return
		}
		if n == 0 {
			waiting = append(waiting, it.Name()+" has no open pull request yet")
			continue
		}
		pr, open, merged, _, err := r.prState(r.repo, n)
		if err != nil {
			r.fail("run %s: reading #%d: %w", r.run.RunID, n, err)
			return
		}
		r.checkSingleGateItemHead(n, pr.HeadSHA)
		if merged {
			continue
		}
		if !open {
			r.failStep(s, fmt.Sprintf("planned pull request #%d was closed without merging", n), true,
				releasecontrol.Stop{Code: stopPlanClosed, Detail: fmt.Sprintf("#%d is closed", n)})
			return
		}
		if why, stop := r.prepareConflict(s, auth, pr); stop {
			return
		} else if why != "" {
			waiting = append(waiting, why)
			continue
		}
		if !r.ensureReview(s, auth, pr) {
			waiting = append(waiting, fmt.Sprintf("#%d awaits its combined-change review at %s", n, shortSHA(pr.HeadSHA)))
		}
	}
	for _, cp := range r.control.Companions {
		if cp.Kind != releasecontrol.CompanionChange {
			continue
		}
		_, open, merged, _, err := r.prState(r.repoFor(cp.Repo), cp.PR)
		if err != nil {
			r.fail("run %s: reading companion %s#%d: %w", r.run.RunID, cp.Repo, cp.PR, err)
			return
		}
		if !merged && !open {
			r.failStep(s, fmt.Sprintf("companion pull request %s#%d was closed without merging", cp.Repo, cp.PR), true,
				releasecontrol.Stop{Code: stopPlanClosed, Detail: fmt.Sprintf("%s#%d is closed", cp.Repo, cp.PR)})
			return
		}
	}
	if len(waiting) > 0 {
		r.wait(s, strings.Join(waiting, "; "))
		return
	}
	r.succeed(s)
}

// prepareConflict handles a planned pull request that conflicts with its
// base: one drained fix bead per try, escalating after two (design §4.2).
// It returns why the step waits, or stop when the step failed.
func (r *rcRun) prepareConflict(s *rcStep, auth *releasetrain.PlanAuthorization, pr supervisorforge.PRSummary) (string, bool) {
	key := prKey(pr.Number)
	if !prConflicting(pr) {
		if s.detail.Conflicts[key] > 0 && r.c.o.FixBeads != nil {
			if err := r.c.o.FixBeads.ConflictResolved(r.ctx, r.repo.HubRepoID, r.plan.PlanID, pr.Number); err != nil {
				r.fail("run %s: #%d: %w", r.run.RunID, pr.Number, err)
				return "", false
			}
			delete(s.detail.Conflicts, key)
			r.putStep(s)
		}
		return "", false
	}
	if r.c.o.FixBeads == nil {
		return fmt.Sprintf("#%d conflicts with %s and no fix bead filer is configured", pr.Number, pr.BaseRef), false
	}
	out, err := r.c.o.FixBeads.Conflict(r.ctx, r.repo, auth, pr, pr.BaseSHA)
	if err != nil {
		r.fail("run %s: #%d: %w", r.run.RunID, pr.Number, err)
		return fmt.Sprintf("#%d conflicts with %s", pr.Number, pr.BaseRef), false
	}
	if out.Escalate {
		r.failStep(s, fmt.Sprintf("planned pull request #%d still conflicts with %s after %d fix beads", pr.Number, pr.BaseRef, out.Try), true,
			releasecontrol.Stop{Code: stopConflictEscalated, Detail: fmt.Sprintf("#%d conflicts after %d tries", pr.Number, out.Try)})
		return "", true
	}
	if s.detail.Conflicts == nil {
		s.detail.Conflicts = map[string]int{}
	}
	s.detail.Conflicts[key] = out.Try
	return fmt.Sprintf("#%d conflicts with %s: fix bead %s (try %d of %d)", pr.Number, pr.BaseRef, out.BeadID, out.Try, MaxReleaseConflictTries), false
}

// prConflicting reports a pull request GitHub cannot merge into its base.
func prConflicting(pr supervisorforge.PRSummary) bool {
	return strings.EqualFold(strings.TrimSpace(pr.Mergeable), "CONFLICTING") || strings.EqualFold(strings.TrimSpace(pr.MergeStateStatus), "DIRTY")
}

// ensureReview decides once per head whether pr needs a combined-change
// review and asks the supervisor for one (design §4.3). A failing verdict
// files a fix bead; a review nobody posts within ReleaseSupervisorWait
// escalates. It reports whether the head's review is settled (not
// required, or passed).
func (r *rcRun) ensureReview(s *rcStep, auth *releasetrain.PlanAuthorization, pr supervisorforge.PRSummary) bool {
	prep := s
	if s.kind() != releasecontrol.StepPrepare {
		steps, err := r.steps(r.run.Attempt)
		if err != nil {
			r.fail("run %s: %w", r.run.RunID, err)
			return false
		}
		i := slices.IndexFunc(steps, func(x rcStep) bool { return x.kind() == releasecontrol.StepPrepare })
		if i < 0 {
			return true
		}
		prep = &steps[i]
	}
	key := prKey(pr.Number)
	req, ok := prep.detail.Requests[key]
	if !ok || !strings.EqualFold(req.HeadSHA, pr.HeadSHA) {
		required, why, err := r.reviewRequired(pr)
		if err != nil {
			r.fail("run %s: #%d: %w", r.run.RunID, pr.Number, err)
			return false
		}
		req = rcReviewReq{HeadSHA: pr.HeadSHA, Required: required, Why: why, RequestedAt: r.now}
		if prep.detail.Requests == nil {
			prep.detail.Requests = map[string]rcReviewReq{}
		}
		prep.detail.Requests[key] = req
		if !r.putStep(prep) {
			return false
		}
		if required {
			r.wake(WakeReleaseReviewNeeded, supervisorflows.WakeActionable, fmt.Sprintf("#%d", pr.Number),
				fmt.Sprintf("Release run %s needs a combined-change review of #%d at %s: %s", r.run.RunID, pr.Number, shortSHA(pr.HeadSHA), strings.Join(why, "; ")),
				strings.ToLower(pr.HeadSHA), map[string]any{"run_id": r.run.RunID, "plan_id": r.plan.PlanID, "pr": pr.Number,
					"head_sha": pr.HeadSHA, "base_ref": pr.BaseRef, "head_ref": pr.HeadRef, "why": why})
		}
	}
	if !req.Required {
		return true
	}
	for _, v := range prep.detail.Reviews {
		if v.PR != pr.Number || !strings.EqualFold(v.HeadSHA, pr.HeadSHA) {
			continue
		}
		if v.Verdict == releasetrain.ReviewPass {
			return true
		}
		if v.Verdict == releasetrain.ReviewFail && r.c.o.FixBeads != nil {
			if _, err := r.c.o.FixBeads.ReviewFailed(r.ctx, r.repo, auth, pr, pr.HeadSHA, v.Finding); err != nil {
				r.fail("run %s: #%d: %w", r.run.RunID, pr.Number, err)
			}
			return false
		}
	}
	if r.now.Sub(req.RequestedAt) >= ReleaseSupervisorWait && !req.Escalated {
		req.Escalated = true
		prep.detail.Requests[key] = req
		if r.putStep(prep) {
			// Stored on the waiting step s, not on prepare: prepare may have
			// succeeded, and reraise skips a finished step's escalations.
			r.raise(s, WakeReleaseNeedsHuman, fmt.Sprintf("#%d", pr.Number),
				fmt.Sprintf("Release run %s: no combined-change review of #%d at %s arrived within %s", r.run.RunID, pr.Number, shortSHA(pr.HeadSHA), ReleaseSupervisorWait),
				"review:"+strings.ToLower(pr.HeadSHA), releaseBlocked(map[string]any{"run_id": r.run.RunID, "pr": pr.Number, "head_sha": pr.HeadSHA},
					fmt.Sprintf("release run %s cannot merge #%d until its combined-change review arrives", r.run.RunID, pr.Number), 0))
		}
	}
	return false
}

// reviewRequired applies the combined-change review rule to pr at its head.
func (r *rcRun) reviewRequired(pr supervisorforge.PRSummary) (bool, []string, error) {
	cc := releasetrain.CombinedChange{IsRiskPath: func(f string) bool { return releaseplan.IsRiskPath(r.pol.RiskPaths, f) }}
	if r.c.o.FixBeads != nil {
		n, err := r.c.o.FixBeads.ConflictTries(r.ctx, r.repo.HubRepoID, r.plan.PlanID, pr.Number)
		if err != nil {
			return false, nil, err
		}
		cc.SyncConflicted = n > 0
	}
	if r.c.o.Sides != nil {
		sides, err := r.c.o.Sides.ChangedSides(r.ctx, r.repo, "origin/"+cmp.Or(pr.BaseRef, r.defaultBranch()), pr.HeadSHA)
		if err != nil {
			return false, nil, fmt.Errorf("listing both sides: %w", err)
		}
		cc.BranchFiles, cc.BaseFiles = sides.BranchFiles, sides.BaseFiles
	}
	required, why := releasetrain.CombinedReviewRequired(cc)
	return required, why, nil
}

// ---- 2. merge ----

func (r *rcRun) execMerge(s *rcStep) {
	auth, err := r.authorization()
	if err != nil {
		r.fail("run %s: %w", r.run.RunID, err)
		return
	}
	prep := rcStep{}
	if steps, err := r.steps(r.run.Attempt); err == nil {
		if i := slices.IndexFunc(steps, func(x rcStep) bool { return x.kind() == releasecontrol.StepPrepare }); i >= 0 {
			prep = steps[i]
		}
	}
	for _, it := range r.control.Items {
		n := it.PR
		if n == 0 {
			n = prep.detail.ItemPRs[it.Name()]
		}
		if n == 0 {
			r.wait(s, it.Name()+" has no pull request")
			return
		}
		if done, ok := r.mergeOne(s, r.repo, auth, n, true); !ok || !done {
			return
		}
	}
	for _, cp := range r.control.Companions {
		if cp.Kind != releasecontrol.CompanionChange {
			continue
		}
		repo := r.repoFor(cp.Repo)
		cauth, err := r.authorization(cp.PR)
		if err != nil {
			r.fail("run %s: %w", r.run.RunID, err)
			return
		}
		if done, ok := r.mergeOne(s, repo, cauth, cp.PR, false); !ok || !done {
			return
		}
	}
	if r.pol.SingleGate() && r.run.Attempt == 1 && strings.TrimSpace(s.detail.LastMerge) != "" {
		last := strings.ToLower(strings.TrimSpace(s.detail.LastMerge))
		if _, err := r.updateSingleGateGrant(func(g *rcSingleGateGrant) bool {
			changed := false
			if g.ApprovedHeadSHA == "" {
				g.ApprovedHeadSHA = last
				changed = true
			}
			if g.ApprovedMainSHA == "" {
				g.ApprovedMainSHA = last
				changed = true
			}
			return changed
		}); err != nil {
			r.fail("run %s: latching single-gate merge SHA: %w", r.run.RunID, err)
			return
		}
	}
	r.succeed(s)
}

func (r *rcRun) checkSingleGateItemHead(n int, actualSHA string) {
	if !r.pol.SingleGate() || r.run.Attempt != 1 || strings.TrimSpace(actualSHA) == "" {
		return
	}
	grantStep, ok, err := r.getSingleGateGrant()
	if err != nil {
		r.c.o.Log.Warn("single-gate item head check unavailable; skipping revocation",
			"repo", r.repo.HubRepoID, "run_id", r.run.RunID, "plan_id", r.plan.PlanID, "pr", n, "err", err)
		return
	}
	if !ok || grantStep.row.Status != hubstore.ReleaseStepSucceeded || grantStep.detail.Grant == nil {
		return
	}
	pinned := strings.TrimSpace(grantStep.detail.Grant.ItemHeads[prKey(n)])
	if pinned != "" && !strings.EqualFold(strings.TrimSpace(actualSHA), pinned) {
		r.revokeSingleGate(fmt.Sprintf("new commit on planned PR #%d invalidated approved head SHA", n))
	}
}

func (r *rcRun) checkSingleGateItemLabels(n int, labels []string) {
	if !r.pol.SingleGate() || r.run.Attempt != 1 || !hasGuardedLabel(labels) {
		return
	}
	grantStep, ok, err := r.getSingleGateGrant()
	if err != nil {
		r.c.o.Log.Warn("single-gate item label check unavailable; skipping revocation",
			"repo", r.repo.HubRepoID, "run_id", r.run.RunID, "plan_id", r.plan.PlanID, "pr", n, "err", err)
		return
	}
	if !ok || grantStep.row.Status != hubstore.ReleaseStepSucceeded || grantStep.detail.Grant == nil {
		return
	}
	r.revokeSingleGate(fmt.Sprintf("planned PR #%d gained a guarded label after grant bind", n))
}

func (r *rcRun) checkSingleGateMainTip(actualSHA string) {
	if !r.pol.SingleGate() || r.run.Attempt != 1 || strings.TrimSpace(actualSHA) == "" {
		return
	}
	grantStep, ok, err := r.getSingleGateGrant()
	if err != nil {
		r.c.o.Log.Warn("single-gate main tip check unavailable; skipping revocation",
			"repo", r.repo.HubRepoID, "run_id", r.run.RunID, "plan_id", r.plan.PlanID, "err", err)
		return
	}
	if !ok || grantStep.row.Status != hubstore.ReleaseStepSucceeded || grantStep.detail.Grant == nil {
		return
	}
	if pinned := strings.TrimSpace(grantStep.detail.Grant.ApprovedMainSHA); pinned != "" && !strings.EqualFold(strings.TrimSpace(actualSHA), pinned) {
		r.revokeSingleGate(fmt.Sprintf("new commit %s on %s invalidated approved head SHA %s", shortSHA(actualSHA), r.defaultBranch(), shortSHA(pinned)))
	}
}

func (r *rcRun) checkSingleGateLiveMainTip() error {
	if !r.pol.SingleGate() || r.run.Attempt != 1 {
		return nil
	}
	grantStep, ok, err := r.getSingleGateGrant()
	if err != nil {
		r.c.o.Log.Warn("single-gate main tip check unavailable; skipping revocation",
			"repo", r.repo.HubRepoID, "run_id", r.run.RunID, "plan_id", r.plan.PlanID, "err", err)
		return nil
	}
	if !ok || grantStep.row.Status != hubstore.ReleaseStepSucceeded || grantStep.detail.Grant == nil {
		return nil
	}
	pinned := strings.TrimSpace(grantStep.detail.Grant.ApprovedMainSHA)
	if pinned == "" {
		return nil
	}
	tip, err := r.c.o.Forge.BranchHeadSHA(r.ctx, r.repo, r.defaultBranch())
	if err != nil {
		r.c.o.Log.Warn("single-gate main tip check unavailable; skipping revocation",
			"repo", r.repo.HubRepoID, "run_id", r.run.RunID, "plan_id", r.plan.PlanID, "err", err)
		return err
	}
	if !strings.EqualFold(strings.TrimSpace(tip), pinned) {
		r.revokeSingleGate(fmt.Sprintf("new commit %s on %s invalidated approved head SHA %s", shortSHA(tip), r.defaultBranch(), shortSHA(pinned)))
	}
	return nil
}

// mergeOne merges pull request n of repo on the plan's authority at its
// green head, recording the intent before the merge and the merge commit
// after. A merged pull request is adopted, never merged again. It reports
// whether n is merged; ok is false when the step stopped. What a person
// decided (owner, holds, plan) is read again directly before the merge.
func (r *rcRun) mergeOne(s *rcStep, repo hubstore.Repo, auth *releasetrain.PlanAuthorization, n int, item bool) (merged bool, ok bool) {
	key := repo.HubRepoID + "#" + prKey(n)
	if s.detail.Merged[key] != "" {
		return true, true
	}
	pr, open, isMerged, mergeSHA, err := r.prState(repo, n)
	if err != nil {
		r.fail("run %s: reading %s: %w", r.run.RunID, key, err)
		return false, false
	}
	var mainTipErr error
	if item {
		r.checkSingleGateItemHead(n, pr.HeadSHA)
		r.checkSingleGateItemLabels(n, pr.Labels)
		mainTipErr = r.checkSingleGateLiveMainTip()
	}
	if isMerged {
		r.recordMerge(s, key, n, pr.HeadSHA, mergeSHA, "adopted", item)
		return true, true
	}
	if !open {
		r.failStep(s, fmt.Sprintf("planned pull request %s was closed without merging", key), true,
			releasecontrol.Stop{Code: stopPlanClosed, Detail: key + " is closed"})
		return false, false
	}
	if item {
		if why, stop := r.prepareConflict(s, auth, pr); stop {
			return false, false
		} else if why != "" {
			r.wait(s, why)
			return false, false
		}
		// The review gate fails closed: an unsettled review (a moved head
		// that needs one, or a rule that could not be read) holds the merge,
		// and the merge is checked against the review state just recorded.
		if !r.ensureReview(s, auth, pr) {
			r.wait(s, fmt.Sprintf("%s awaits its combined-change review at %s", key, shortSHA(pr.HeadSHA)))
			return false, false
		}
	}
	switch strings.ToUpper(strings.TrimSpace(pr.ChecksState)) {
	case "SUCCESS":
	case "FAILURE", "ERROR":
		if !pr.ChecksHeld {
			r.wake(WakeReleaseStepFailed, supervisorflows.WakeActionable, key,
				fmt.Sprintf("Release run %s: the checks of planned pull request %s failed at %s; diagnose and file fix beads", r.run.RunID, key, shortSHA(pr.HeadSHA)),
				strings.ToLower(pr.HeadSHA), map[string]any{"run_id": r.run.RunID, "attempt": r.run.Attempt, "step": s.row.Kind, "pr": n, "head_sha": pr.HeadSHA})
			r.failStep(s, fmt.Sprintf("the checks of planned pull request %s failed at %s", key, shortSHA(pr.HeadSHA)), false)
			return false, false
		}
		r.wait(s, key+": checks are held for approval")
		return false, false
	default:
		r.wait(s, key+": waiting for green checks at "+shortSHA(pr.HeadSHA))
		return false, false
	}
	if r.personSaysNo(s, repo) {
		return false, false
	}
	// The authorization (with the review state just recorded) and the hold
	// are read again after the person's decisions.
	var extra []int
	if !item {
		extra = []int{n}
	}
	if auth, err = r.authorization(extra...); err != nil {
		r.fail("run %s: %w", r.run.RunID, err)
		return false, false
	}
	rt, hold, err := r.hold(repo)
	if err != nil {
		r.fail("run %s: reading %s's release train: %w", r.run.RunID, repo.HubRepoID, err)
		return false, false
	}
	req := hubcloseout.MergeRequest{
		Number: n, HeadSHA: pr.HeadSHA, Method: supervisorforge.MergeSquash, Title: pr.Title, PRLabels: pr.Labels, HeadRef: pr.HeadRef,
		Mode: releasetrain.Mode(rt.Mode), ReleaseHold: rt.ReleaseHold, HoldRunID: hold.RunID, HoldSetByHub: hold.SetByHub,
		Plan: auth, ChecksState: pr.ChecksState,
	}
	if item && r.c.o.Acceptance != nil {
		if req.AcceptanceRequired, req.Acceptance, err = r.c.o.Acceptance.MergeAcceptance(r.ctx, repo, pr); err != nil {
			r.fail("run %s: %s acceptance: %w", r.run.RunID, key, err)
			return false, false
		}
	}
	if err := hubcloseout.CheckMerge(req); err != nil {
		r.wait(s, fmt.Sprintf("%s is held: %s", key, scrubError(err)))
		return false, false
	}
	if mainTipErr != nil {
		r.wait(s, fmt.Sprintf("reading %s for single-gate check: %s", r.defaultBranch(), scrubError(mainTipErr)))
		return false, false
	}
	s.detail.Merging = &rcMergeIntent{PR: n, HeadSHA: pr.HeadSHA}
	if !r.putStep(s) {
		return false, false
	}
	if err := r.c.o.Forge.MergePR(r.ctx, repo, req); err != nil {
		r.wait(s, fmt.Sprintf("%s did not merge: %s", key, scrubError(err)))
		return false, false
	}
	r.forgetOpen(repo)
	_, mergeSHA, _, err = r.c.o.Forge.GetPR(r.ctx, repo, n)
	if err != nil {
		r.fail("run %s: re-reading %s: %w", r.run.RunID, key, err)
	}
	r.recordMerge(s, key, n, pr.HeadSHA, mergeSHA, "merged", item)
	if item && r.pol.SingleGate() && r.run.Attempt == 1 && strings.TrimSpace(mergeSHA) != "" {
		merged := strings.ToLower(strings.TrimSpace(mergeSHA))
		if _, err := r.updateSingleGateGrant(func(g *rcSingleGateGrant) bool {
			if strings.EqualFold(strings.TrimSpace(g.ApprovedMainSHA), merged) {
				return false
			}
			g.ApprovedMainSHA = merged
			return true
		}); err != nil {
			r.fail("run %s: advancing single-gate main SHA: %w", r.run.RunID, err)
			return false, false
		}
	}
	r.audit(AuditActionReleaseRunMerge, key, hubstore.AuditOK, "merged on release plan "+r.plan.PlanID,
		map[string]any{"run_id": r.run.RunID, "plan_id": r.plan.PlanID, "authority": "release-plan", "head_sha": pr.HeadSHA, "merge_sha": mergeSHA})
	return true, true
}

// recordMerge records pull request key as merged; LastMerge is only ever a
// merge into the plan's own repository (item), never a companion's.
func (r *rcRun) recordMerge(s *rcStep, key string, n int, headSHA, mergeSHA, how string, item bool) {
	if s.detail.Merged == nil {
		s.detail.Merged = map[string]string{}
	}
	s.detail.Merged[key] = cmp.Or(mergeSHA, how)
	if r.pol.SingleGate() && strings.TrimSpace(headSHA) != "" {
		if s.detail.MergedHeads == nil {
			s.detail.MergedHeads = map[string]string{}
		}
		s.detail.MergedHeads[key] = strings.ToLower(strings.TrimSpace(headSHA))
	}
	if mergeSHA != "" && item {
		s.detail.LastMerge = mergeSHA
	}
	s.detail.Merging = nil
	r.putStep(s)
}

// ---- 3. main CI ----

// allRunsGreenAtSHA reports whether runs is non-empty, every workflow run is
// at exactly sha, and every run completed with a green conclusion.
func allRunsGreenAtSHA(runs []github.WorkflowRun, sha string) bool {
	sha = strings.TrimSpace(sha)
	if sha == "" || len(runs) == 0 {
		return false
	}
	for _, w := range runs {
		if !strings.EqualFold(strings.TrimSpace(w.HeadSHA), sha) {
			return false
		}
	}
	outcome, _ := ciOutcome(runs)
	return outcome == releasecontrol.CISuccess
}

// ciOutcome folds the workflow runs of one commit.
func ciOutcome(runs []github.WorkflowRun) (releasecontrol.CIOutcome, int64) {
	outcome, id := releasecontrol.CISuccess, int64(0)
	for _, w := range runs {
		status, concl := strings.ToLower(w.Status), strings.ToLower(w.Conclusion)
		switch {
		case status != "" && status != "completed":
			return releasecontrol.CIPending, w.DatabaseID
		case concl == "action_required":
			outcome, id = releasecontrol.CIActionRequired, w.DatabaseID
		case concl == "success" || concl == "skipped" || concl == "neutral":
		default:
			return releasecontrol.CIFailure, w.DatabaseID
		}
	}
	return outcome, id
}

func (r *rcRun) execMainCI(steps []rcStep, s *rcStep) {
	if s.detail.HeadSHA == "" {
		sha, err := r.c.o.Forge.BranchHeadSHA(r.ctx, r.repo, r.defaultBranch())
		if err != nil {
			r.fail("run %s: reading %s: %w", r.run.RunID, r.defaultBranch(), err)
			return
		}
		r.checkSingleGateMainTip(sha)
		s.detail.HeadSHA = sha
		if !r.putStep(s) {
			return
		}
	} else {
		r.checkSingleGateMainTip(s.detail.HeadSHA)
		_ = r.checkSingleGateLiveMainTip()
	}
	runs, err := r.c.o.Forge.WorkflowRunsForSHA(r.ctx, r.repo, s.detail.HeadSHA)
	if err != nil {
		r.wait(s, "reading main CI: "+scrubError(err))
		return
	}
	outcome, runID := ciOutcome(runs)
	if len(runs) == 0 {
		outcome = releasecontrol.CIPending
		if s.detail.StartedAt != nil && r.now.Sub(*s.detail.StartedAt) >= ReleaseCINoJobsGrace {
			outcome = releasecontrol.CINoJobs
		}
	}
	switch releasecontrol.DecideCI(outcome, s.detail.Reruns) {
	case releasecontrol.CIActionWait:
		r.wait(s, "main CI is running at "+shortSHA(s.detail.HeadSHA))
	case releasecontrol.CIActionPass:
		r.succeed(s)
	case releasecontrol.CIActionRerun:
		if runID == 0 {
			r.diagnose(s, fmt.Sprintf("main CI at %s started no workflow run", shortSHA(s.detail.HeadSHA)))
			return
		}
		// The one rerun is recorded before it is asked for, so a restart
		// never reruns twice.
		s.detail.Reruns, s.detail.RerunRunID = s.detail.Reruns+1, runID
		if !r.putStep(s) {
			return
		}
		if err := r.c.o.Forge.RerunWorkflowRun(r.ctx, r.repo, runID); err != nil {
			r.fail("run %s: rerunning main CI run %d: %w", r.run.RunID, runID, err)
		}
		r.wait(s, fmt.Sprintf("main CI run %d (%s) was rerun once", runID, outcome))
	default:
		r.diagnose(s, fmt.Sprintf("main CI failed at %s (%s)", shortSHA(s.detail.HeadSHA), outcome))
	}
}

// diagnose fails s and wakes the supervisor to diagnose the failure.
func (r *rcRun) diagnose(s *rcStep, why string) {
	r.wake(WakeReleaseStepFailed, supervisorflows.WakeActionable, r.run.RunID,
		fmt.Sprintf("Release run %s attempt %d: %s; diagnose it and file fix beads caused-by the plan's epic", r.run.RunID, r.run.Attempt, why),
		fmt.Sprintf("%d:%d", r.run.Attempt, s.row.Seq), map[string]any{"run_id": r.run.RunID, "plan_id": r.plan.PlanID,
			"attempt": r.run.Attempt, "step": s.row.Kind, "reason": why, "fix_label": ReleaseFixLabelPrefix + r.run.RunID})
	r.failStep(s, why, false)
}

// ---- 4. qualification and 5. promote (lotan-xc5p6 records) ----

// latestQual is the plan's newest qualification that is not superseded.
func (r *rcRun) latestQual() (hubstore.ReleaseQualification, bool, error) {
	quals, err := r.c.o.Store.ListReleaseQualifications(r.ctx, hubstore.ReleaseQualificationFilter{HubRepoID: r.repo.HubRepoID, PlanID: r.plan.PlanID})
	if err != nil {
		return hubstore.ReleaseQualification{}, false, err
	}
	var best hubstore.ReleaseQualification
	found := false
	for _, q := range quals {
		if q.Status != hubstore.ReleaseQualSuperseded && (!found || newerQual(q, best)) {
			best, found = q, true
		}
	}
	return best, found, nil
}

func planPastQualification(state string) bool {
	switch state {
	case hubstore.ReleasePlanAwaitingPromotionApproval, hubstore.ReleasePlanPromoting, hubstore.ReleasePlanSoaking, hubstore.ReleasePlanReleased:
		return true
	}
	return false
}

// earlierSteps are the steps of kind that the run's earlier attempts stored.
func (r *rcRun) earlierSteps(kind releasecontrol.StepKind) ([]rcStep, error) {
	var out []rcStep
	for attempt := 1; attempt < r.run.Attempt; attempt++ {
		steps, err := r.steps(attempt)
		if err != nil {
			return nil, err
		}
		for _, s := range steps {
			if s.kind() == kind {
				out = append(out, s)
			}
		}
	}
	return out, nil
}

func (r *rcRun) execQualification(steps []rcStep, s *rcStep) {
	earlier, err := r.earlierSteps(releasecontrol.StepQualification)
	if err != nil {
		r.fail("run %s: listing earlier attempts: %w", r.run.RunID, err)
		return
	}
	qualSynced := false
	if r.c.o.Pipeline != nil {
		mainTip := ""
		if mainCI := findStep(steps, releasecontrol.StepMainCI); mainCI != nil {
			mainTip = strings.TrimSpace(mainCI.detail.HeadSHA)
		}
		pol := r.c.o.Pipeline.policy(r.repo)
		wf := pol.RCQualifyWorkflow
		if r.archetype() == releasecontrol.ArchetypeVersionedArtifact {
			wf = cmp.Or(wf, DefaultRCQualifyWorkflow)
		}
		usedInEarlier := mainTip != "" && slices.ContainsFunc(earlier, func(e rcStep) bool {
			return e.detail.HeadSHA != "" && strings.EqualFold(e.detail.HeadSHA, mainTip)
		})
		if wf != "" && mainTip != "" && !usedInEarlier {
			changed, syncErr := r.c.o.Pipeline.SyncMainQualification(r.ctx, r.c.o.Forge, r.repo, r.plan, wf, mainTip)
			if syncErr != nil {
				r.wait(s, fmt.Sprintf("syncing RC qualification for %s: %s", shortSHA(mainTip), scrubError(syncErr)))
				return
			}
			qualSynced = changed
		}
	}
	if qualSynced && r.c.o.ReconcileQualification != nil {
		if rerr := r.c.o.ReconcileQualification(r.ctx, r.repo, r.plan.PlanID); rerr != nil {
			r.wait(s, fmt.Sprintf("reconciling release plan %s: %s", r.plan.PlanID, scrubError(rerr)))
			return
		}
		if refreshed, gerr := r.c.o.Store.GetReleasePlan(r.ctx, r.plan.PlanID); gerr == nil {
			r.plan = refreshed
		}
	}
	q, ok, err := r.latestQual()
	if err != nil {
		r.fail("run %s: reading qualifications: %w", r.run.RunID, err)
		return
	}
	if ok {
		// A retry qualifies again: an earlier attempt's head (its failed
		// version) never qualifies this attempt.
		if slices.ContainsFunc(earlier, func(e rcStep) bool { return e.detail.HeadSHA != "" && strings.EqualFold(e.detail.HeadSHA, q.HeadSHA) }) {
			r.wait(s, fmt.Sprintf("awaiting a new RC qualification: %s qualified an earlier attempt", shortSHA(q.HeadSHA)))
			return
		}
	}
	switch {
	case !ok:
		r.wait(s, "awaiting RC qualification")
	case q.Status == hubstore.ReleaseQualFailed && (s.detail.StartedAt == nil || q.CompletedAt == nil || !q.CompletedAt.Before(*s.detail.StartedAt)):
		// A failed qualification is a failed attempt: the run's attempts
		// replace the RC cycle cap.
		s.detail.QualID, s.detail.HeadSHA = q.QualID, q.HeadSHA
		r.revokeSingleGate(fmt.Sprintf("RC qualification failed at %s (cycle %d)", shortSHA(q.HeadSHA), q.Cycle))
		r.diagnose(s, fmt.Sprintf("RC qualification failed at %s (cycle %d)", shortSHA(q.HeadSHA), q.Cycle))
	case planPastQualification(r.plan.State) && (q.Status == hubstore.ReleaseQualPassed || q.Status == hubstore.ReleaseQualWaived):
		s.detail.QualID, s.detail.HeadSHA = q.QualID, q.HeadSHA
		if r.pol.SingleGate() && r.run.Attempt == 1 && r.archetype() == releasecontrol.ArchetypeContinuousGitOps && strings.TrimSpace(q.HeadSHA) != "" {
			qHead := strings.ToLower(strings.TrimSpace(q.HeadSHA))
			if _, gerr := r.updateSingleGateGrant(func(g *rcSingleGateGrant) bool {
				if g.ApprovedHeadSHA != "" {
					return false
				}
				for _, sha := range g.ItemHeads {
					if strings.EqualFold(strings.TrimSpace(sha), qHead) {
						g.ApprovedHeadSHA = qHead
						return true
					}
				}
				return false
			}); gerr != nil {
				r.c.o.Log.Warn("updating single-gate grant approved head failed",
					"repo", r.repo.HubRepoID, "run_id", r.run.RunID, "plan_id", r.plan.PlanID, "head_sha", qHead, "err", gerr)
			}
		}
		r.succeed(s)
	case r.plan.State == hubstore.ReleasePlanCancelled || r.plan.State == hubstore.ReleasePlanFrozen:
		r.failStep(s, "release plan "+r.plan.PlanID+" is "+r.plan.State, true,
			releasecontrol.Stop{Code: releasecontrol.StopHumanHold, Detail: "the plan is " + r.plan.State})
	default:
		r.wait(s, fmt.Sprintf("RC qualification at %s is %s", shortSHA(q.HeadSHA), q.Status))
	}
}

func (r *rcRun) execPromote(s *rcStep) {
	switch r.plan.State {
	case hubstore.ReleasePlanPromoting, hubstore.ReleasePlanSoaking, hubstore.ReleasePlanReleased:
		by := "carried over from an earlier attempt"
		if card, err := r.c.o.Store.GetApproval(r.ctx, r.plan.PromoteApprovalID); err == nil && r.c.personDecided(card) {
			by = card.DecidedBy
		} else if r.run.Attempt <= 1 {
			if r.pol.SingleGate() {
				if grantStep, ok, gerr := r.getSingleGateGrant(); gerr == nil && ok && grantStep.row.Status == hubstore.ReleaseStepSucceeded && grantStep.detail.Grant != nil {
					by = grantStep.detail.Grant.ApprovedBy + " (single_gate)"
					s.detail.AutoApproved = true
				} else {
					by = "admin promotion"
				}
			} else {
				by = "admin promotion"
			}
		}
		s.detail.ApprovedBy = by
		r.succeed(s)
	case hubstore.ReleasePlanNeedsHuman, hubstore.ReleasePlanCancelled, hubstore.ReleasePlanFrozen:
		r.failStep(s, "the promotion of release plan "+r.plan.PlanID+" was refused ("+r.plan.State+")", true,
			releasecontrol.Stop{Code: stopPromoteRejected, Detail: "plan is " + r.plan.State})
	default:
		r.wait(s, "awaiting the release-promote approval")
	}
}

// ---- 6. release PR, tag, assets and image ----

// findTrackedReleasePR returns the hub_release_prs row tracked for this run's
// release step, matching by recorded PR number, RC head SHA, or verified base
// commit.
func (r *rcRun) findTrackedReleasePR(s *rcStep) (hubstore.ReleasePR, bool, error) {
	rows, err := r.c.o.Store.ListReleasePRs(r.ctx, hubstore.ReleasePRFilter{HubRepoID: r.repo.HubRepoID})
	if err != nil {
		return hubstore.ReleasePR{}, false, err
	}
	if s != nil && s.detail.ReleasePR > 0 {
		if i := slices.IndexFunc(rows, func(row hubstore.ReleasePR) bool { return row.PRNumber == s.detail.ReleasePR }); i >= 0 {
			return rows[i], true, nil
		}
	}
	head := r.plan.RCHeadSHA
	if i := slices.IndexFunc(rows, func(row hubstore.ReleasePR) bool {
		return head != "" && strings.EqualFold(row.HeadSHA, head) && (r.plan.Component == "" || row.Component == r.plan.Component)
	}); i >= 0 {
		return rows[i], true, nil
	}
	if head != "" {
		for _, row := range rows {
			if !strings.EqualFold(row.BaseSHA, head) || (r.plan.Component != "" && row.Component != r.plan.Component) {
				continue
			}
			ok, _, verr := hubserver.VerifyReleasePRBaseCommit(r.ctx, r.c.o.Forge, r.repo, row.PRNumber, cmp.Or(r.plan.Component, row.Component), row.BaseRef, row.BaseSHA, false)
			if verr != nil {
				return row, false, fmt.Errorf("verifying release PR #%d base commit: %w", row.PRNumber, verr)
			}
			if ok {
				return row, true, nil
			}
		}
	}
	return hubstore.ReleasePR{}, false, nil
}

// reverifyMergedReleasePR re-checks the post-merge release workflow (or, when
// no matching workflow run exists, the published release and assets) for a
// merged ReleasePRFailed row. It returns outcome "released" after persisting
// ReleasePRReleased and auditing AuditActionReleasePRReleased, "running" when a
// rerun is in progress, or "failed" when the release is still failed.
func (r *rcRun) reverifyMergedReleasePR(row hubstore.ReleasePR) (hubstore.ReleasePR, string, error) {
	if row.MergeSHA == "" {
		_, sha, merged, err := r.c.o.Forge.GetPR(r.ctx, r.repo, row.PRNumber)
		if err != nil {
			return row, "", err
		}
		if merged && sha != "" {
			row.MergeSHA = sha
		}
	}
	if row.MergeSHA != "" {
		runs, err := r.c.o.Forge.WorkflowRunsForSHA(r.ctx, r.repo, row.MergeSHA)
		if err != nil {
			return row, "", err
		}
		if wfRun, ok := newestRun(runs, r.pol.releaseWorkflow()); ok {
			if !strings.EqualFold(wfRun.Status, "completed") {
				return row, "running", nil
			}
			if strings.EqualFold(wfRun.Conclusion, "success") {
				row.State = hubstore.ReleasePRReleased
				row.LastError = ""
				row.ReleaseRunID = strconv.FormatInt(wfRun.DatabaseID, 10)
				row.ReleaseRunURL = wfRun.URL
				row.UpdatedAt = r.now
				if err := r.c.o.Store.UpsertReleasePR(r.ctx, row); err != nil {
					return row, "", err
				}
				r.audit(AuditActionReleasePRReleased, "#"+strconv.Itoa(row.PRNumber), hubstore.AuditOK, "release workflow succeeded",
					map[string]any{"number": row.PRNumber, "run_url": wfRun.URL, "merge_sha": row.MergeSHA})
				return row, "released", nil
			}
			return row, "failed", nil
		}
	}
	version := strings.TrimPrefix(cmp.Or(row.Version, r.plan.TargetVersion), "v")
	if version != "" {
		tag := "v" + version
		if row.Component != "" {
			tag = row.Component + "-v" + version
		}
		if rel, err := r.c.o.Forge.ViewRelease(r.ctx, r.repo, tag); err == nil && rel != nil && !rel.Draft && len(rel.Assets) > 0 {
			row.State = hubstore.ReleasePRReleased
			row.LastError = ""
			row.UpdatedAt = r.now
			if err := r.c.o.Store.UpsertReleasePR(r.ctx, row); err != nil {
				return row, "", err
			}
			r.audit(AuditActionReleasePRReleased, "#"+strconv.Itoa(row.PRNumber), hubstore.AuditOK, "published release and assets verified",
				map[string]any{"number": row.PRNumber, "tag": tag, "merge_sha": row.MergeSHA})
			return row, "released", nil
		}
	}
	return row, "failed", nil
}

func (r *rcRun) execRelease(s *rcStep) {
	rows, err := r.c.o.Store.ListReleasePRs(r.ctx, hubstore.ReleasePRFilter{HubRepoID: r.repo.HubRepoID})
	if err != nil {
		r.fail("run %s: reading release PRs: %w", r.run.RunID, err)
		return
	}
	head := r.plan.RCHeadSHA
	i := slices.IndexFunc(rows, func(row hubstore.ReleasePR) bool {
		return head != "" && strings.EqualFold(row.HeadSHA, head) && (r.plan.Component == "" || row.Component == r.plan.Component)
	})
	if i < 0 && s.detail.ReleasePR > 0 {
		i = slices.IndexFunc(rows, func(row hubstore.ReleasePR) bool { return row.PRNumber == s.detail.ReleasePR })
	}
	if i < 0 && head != "" {
		for idx, row := range rows {
			if !strings.EqualFold(row.BaseSHA, head) || (r.plan.Component != "" && row.Component != r.plan.Component) {
				continue
			}
			ok, _, verr := hubserver.VerifyReleasePRBaseCommit(r.ctx, r.c.o.Forge, r.repo, row.PRNumber, cmp.Or(r.plan.Component, row.Component), row.BaseRef, row.BaseSHA, false)
			if verr != nil {
				r.wait(s, fmt.Sprintf("verifying release PR #%d base commit: %s", row.PRNumber, scrubError(verr)))
				return
			}
			if ok {
				i = idx
				break
			}
		}
	}
	if i < 0 {
		r.wait(s, "awaiting the release PR of "+shortSHA(head))
		return
	}
	row := rows[i]
	if row.PRNumber > 0 {
		s.detail.ReleasePR = row.PRNumber
	}
	if row.MergeSHA != "" {
		s.detail.HeadSHA = row.MergeSHA
	}
	switch row.State {
	case hubstore.ReleasePRReleased:
	case hubstore.ReleasePRFailed:
		if row.MergedAt != nil {
			updated, outcome, verr := r.reverifyMergedReleasePR(row)
			if verr != nil {
				r.wait(s, fmt.Sprintf("re-verifying release PR #%d workflow: %s", row.PRNumber, scrubError(verr)))
				return
			}
			row = updated
			if row.MergeSHA != "" {
				s.detail.HeadSHA = row.MergeSHA
			}
			switch outcome {
			case "released":
			case "running":
				r.wait(s, fmt.Sprintf("release PR #%d workflow rerun is in progress", row.PRNumber))
				return
			default:
				r.diagnose(s, fmt.Sprintf("release PR #%d failed: %s", row.PRNumber, row.LastError))
				return
			}
		} else {
			r.diagnose(s, fmt.Sprintf("release PR #%d failed: %s", row.PRNumber, row.LastError))
			return
		}
	default:
		r.wait(s, fmt.Sprintf("release PR #%d is %s", row.PRNumber, row.State))
		return
	}
	version := strings.TrimPrefix(cmp.Or(row.Version, r.plan.TargetVersion), "v")
	tag := "v" + version
	if row.Component != "" {
		tag = row.Component + "-v" + version
	}
	rel, err := r.c.o.Forge.ViewRelease(r.ctx, r.repo, tag)
	if err != nil {
		r.wait(s, "awaiting the published release "+tag+": "+scrubError(err))
		return
	}
	if rel == nil || rel.Draft || len(rel.Assets) == 0 {
		r.wait(s, "awaiting the assets of release "+tag)
		return
	}
	if r.c.o.Images != nil {
		ok, err := r.c.o.Images.ImagePublished(r.ctx, r.repo, version)
		if err != nil || !ok {
			r.wait(s, "awaiting the image of "+tag)
			return
		}
	}
	s.detail.Version, s.detail.Tag, s.detail.ReleasePR = version, tag, row.PRNumber
	r.succeed(s)
}

// ---- 7. rollout (design §5) ----

func findStep(steps []rcStep, kind releasecontrol.StepKind) *rcStep {
	for i := range steps {
		if steps[i].kind() == kind {
			return &steps[i]
		}
	}
	return nil
}

// releasedVersion is the version the attempt's release step published.
func releasedVersion(steps []rcStep) (version, tag string) {
	if s := findStep(steps, releasecontrol.StepRelease); s != nil {
		return s.detail.Version, s.detail.Tag
	}
	return "", ""
}

func (r *rcRun) execRollout(steps []rcStep, s *rcStep) {
	// A rollout is a deploy: it never starts under a deploy_hold of the
	// released repository or of the repository it rolls out through. One
	// already merged is still verified. A rollback ignores the deploy_hold,
	// as hubdeploy.ExecuteRollback does, but waits on a person's
	// release_hold, a frozen plan or an admin's ownership like every other
	// release action. Nor does a rollout start while a person's release
	// hold, a frozen plan or an admin's ownership stops the release.
	if rolloutRepo := r.repoFor(cmp.Or(r.pol.RolloutRepo, r.repo.HubRepoID)); s.detail.RolloutMergeSHA == "" &&
		(r.deployHeld(s, r.repo, rolloutRepo) || r.personSaysNo(s, rolloutRepo)) {
		return
	}
	if strings.TrimSpace(r.run.BaselineJSON) == "" || strings.TrimSpace(r.run.BaselineJSON) == "{}" {
		// The baseline is the 60 minutes before the rollout acts.
		b, _ := releasesoak.CaptureBaseline(r.ctx, r.pol.Soak, r.now, releasesoak.DefaultBaselineWindow)
		raw, err := releasesoak.MarshalBaseline(b)
		if err != nil {
			r.fail("run %s: encoding the baseline: %w", r.run.RunID, err)
			return
		}
		next := r.run
		next.BaselineJSON = raw
		if !r.saveRun(next, "", "") {
			return
		}
	}
	switch r.archetype() {
	case releasecontrol.ArchetypeVersionedArtifact:
		r.rolloutVersioned(steps, s)
	case releasecontrol.ArchetypeStagedMonorepo:
		r.rolloutInstancePin(steps, s)
	case releasecontrol.ArchetypeContinuousGitOps:
		r.rolloutGitOps(steps, s)
	}
}

// rolloutVersioned rolls a versioned-artifact release out through one pull
// request in the GitOps repository that carries the image tag and every
// declared setting, and verifies the hub runs the new version.
func (r *rcRun) rolloutVersioned(steps []rcStep, s *rcStep) {
	version, tag := releasedVersion(steps)
	if version == "" {
		r.failStep(s, "the release step recorded no version", true, releasecontrol.Stop{Code: releasecontrol.StopUnplanned, Detail: "no released version"})
		return
	}
	if r.pol.RolloutRepo == "" || r.pol.RolloutFile == "" || r.pol.RolloutMarker == "" {
		r.failStep(s, "no rollout_repo, rollout_file and rollout_marker are configured", true,
			releasecontrol.Stop{Code: releasecontrol.StopUnplanned, Detail: "rollout is not configured"})
		return
	}
	if r.c.o.Runtime == nil {
		r.failStep(s, "no runtime reader is configured to verify the rollout", true,
			releasecontrol.Stop{Code: releasecontrol.StopUnplanned, Detail: "rollout cannot be verified"})
		return
	}
	repo := r.repoFor(r.pol.RolloutRepo)
	s.detail.RolloutRepo = repo.HubRepoID
	if s.detail.PreviousVersion == "" {
		rt, err := r.c.o.Runtime.ReadRuntime(r.ctx)
		if err != nil {
			r.wait(s, "reading the running version: "+scrubError(err))
			return
		}
		s.detail.PreviousVersion = rt.Version
		if !r.putStep(s) {
			return
		}
	}
	if s.detail.RolloutMergeSHA == "" {
		if !r.mergeRolloutPR(repo, tag, s) {
			return
		}
	}
	r.verifyRuntime(s, version)
}

// rolloutPRNumber is the rollout pull request: the plan's rollout companion,
// or Flux's tag-only pull request when it changes only the marker line.
func (r *rcRun) rolloutPRNumber(repo hubstore.Repo, tag string, s *rcStep) (int, bool) {
	if s.detail.RolloutPR > 0 {
		return s.detail.RolloutPR, true
	}
	for _, cp := range r.control.Companions {
		if cp.Kind == releasecontrol.CompanionRollout {
			return cp.PR, true
		}
	}
	open, err := r.c.o.Forge.ListOpenPRs(r.ctx, repo, nil, nil)
	if err != nil {
		r.wait(s, "listing rollout pull requests: "+scrubError(err))
		return 0, false
	}
	for _, pr := range open {
		if ok, err := r.tagOnlyPR(repo, pr, tag); err != nil {
			r.wait(s, fmt.Sprintf("reading %s#%d: %s", repo.HubRepoID, pr.Number, scrubError(err)))
			return 0, false
		} else if ok {
			return pr.Number, true
		}
	}
	// The wait is bounded: Flux that never opens the pull request stops
	// the run for a person. Time a person held the run does not count
	// (heldWait).
	if s.detail.FluxWaitSince == nil {
		s.detail.FluxWaitSince = new(r.now)
		r.putStep(s)
	} else if r.now.Sub(*s.detail.FluxWaitSince) >= ReleaseMergeWaitTimeout {
		why := fmt.Sprintf("no Flux pull request of %s within %s", tag, ReleaseMergeWaitTimeout)
		r.failStep(s, why, true, releasecontrol.Stop{Code: stopMergeStuck, Detail: why})
		return 0, false
	}
	r.wait(s, "awaiting Flux's pull request of "+tag)
	return 0, false
}

// tagOnlyPR reports whether pr changes only the marker line of the rollout
// file, to tag.
func (r *rcRun) tagOnlyPR(repo hubstore.Repo, pr supervisorforge.PRSummary, tag string) (bool, error) {
	files, err := r.c.o.Forge.PRFiles(r.ctx, repo, pr.Number)
	if err != nil || len(files) != 1 || files[0] != r.pol.RolloutFile {
		return false, err
	}
	head, err := r.c.o.Forge.GetFile(r.ctx, repo, pr.HeadSHA, r.pol.RolloutFile)
	if err != nil {
		return false, err
	}
	base, err := r.c.o.Forge.GetFile(r.ctx, repo, cmp.Or(pr.BaseSHA, pr.BaseRef), r.pol.RolloutFile)
	if err != nil {
		return false, err
	}
	hl, bl := splitLines(head.Content), splitLines(base.Content)
	if len(hl) != len(bl) {
		return false, nil
	}
	changed := 0
	for i := range hl {
		if hl[i] == bl[i] {
			continue
		}
		changed++
		if !strings.Contains(hl[i], r.pol.RolloutMarker) || !lineHasTag(hl[i], tag) {
			return false, nil
		}
	}
	return changed == 1, nil
}

func splitLines(b []byte) []string { return strings.Split(string(b), "\n") }

// lineHasTag reports whether a marker line carries tag as its value.
func lineHasTag(line, tag string) bool {
	return strings.Contains(line, tag) || strings.Contains(line, strings.TrimPrefix(tag, "v"))
}

// setMarkerTag replaces the tag value of the one line carrying marker with
// tag, keeping the line's key, quoting and marker comment.
func setMarkerTag(content []byte, marker, tag string) ([]byte, bool, error) {
	lines := splitLines(content)
	idx := -1
	for i, l := range lines {
		if strings.Contains(l, marker) {
			if idx >= 0 {
				return nil, false, fmt.Errorf("more than one line carries the marker %q", marker)
			}
			idx = i
		}
	}
	if idx < 0 {
		return nil, false, fmt.Errorf("no line carries the marker %q", marker)
	}
	line := lines[idx]
	hash := strings.Index(line, "#")
	colon := strings.Index(line, ":")
	if hash < 0 || colon < 0 || colon > hash {
		return nil, false, fmt.Errorf("the marker line %q is not `key: value # marker`", strings.TrimSpace(line))
	}
	value := strings.TrimSpace(line[colon+1 : hash])
	quote := ""
	if len(value) >= 2 && (value[0] == '"' || value[0] == '\'') && value[len(value)-1] == value[0] {
		quote = value[:1]
	}
	want := quote + tag + quote
	if value == want {
		return content, false, nil
	}
	lines[idx] = line[:colon+1] + " " + want + " " + strings.TrimLeft(line[hash:], " ")
	return []byte(strings.Join(lines, "\n")), true, nil
}

// mergeRolloutPR puts tag on the rollout pull request (a companion keeps its
// settings; the tag replaces only the marker line), closes Flux's tag-only
// pull requests when a companion carries the settings, and merges it at its
// green head. It reports whether the merge is recorded.
func (r *rcRun) mergeRolloutPR(repo hubstore.Repo, tag string, s *rcStep) bool {
	n, ok := r.rolloutPRNumber(repo, tag, s)
	if !ok {
		return false
	}
	if s.detail.RolloutPR != n {
		s.detail.RolloutPR = n
		if !r.putStep(s) {
			return false
		}
	}
	pr, open, merged, mergeSHA, err := r.prState(repo, n)
	if err != nil {
		r.wait(s, fmt.Sprintf("reading rollout %s#%d: %s", repo.HubRepoID, n, scrubError(err)))
		return false
	}
	if merged {
		// The hub merged it before a restart (possibly its own rollout):
		// adopt the merge, never open or merge a second one. A merge an
		// earlier attempt rolled out (and reverted) is not this attempt's.
		if !r.adoptableRollout(s, repo, n, mergeSHA) {
			return false
		}
		return r.recordRolloutMerge(s, repo, n, mergeSHA, "adopted", pr.MergedAt)
	}
	if !open {
		r.failStep(s, fmt.Sprintf("rollout pull request %s#%d was closed", repo.HubRepoID, n), true,
			releasecontrol.Stop{Code: stopPlanClosed, Detail: "rollout pull request closed"})
		return false
	}
	companion := slices.ContainsFunc(r.control.Companions, func(cp releasecontrol.Companion) bool {
		return cp.Kind == releasecontrol.CompanionRollout && cp.PR == n
	})
	if companion {
		file, err := r.c.o.Forge.GetFile(r.ctx, repo, pr.HeadRef, r.pol.RolloutFile)
		if err != nil {
			r.wait(s, "reading the rollout file: "+scrubError(err))
			return false
		}
		content, changed, err := setMarkerTag(file.Content, r.pol.RolloutMarker, tag)
		if err != nil {
			r.failStep(s, "the rollout file cannot take the tag: "+err.Error(), true, releasecontrol.Stop{Code: releasecontrol.StopUnplanned, Detail: err.Error()})
			return false
		}
		if changed {
			if _, err := r.c.o.Forge.CommitFile(r.ctx, repo, pr.HeadRef, r.pol.RolloutFile,
				fmt.Sprintf("chore(release): roll out %s (release run %s)", tag, r.run.RunID), content, file.BlobSHA); err != nil {
				r.wait(s, "adding the tag to the rollout pull request: "+scrubError(err))
				return false
			}
			r.wait(s, fmt.Sprintf("added %s to rollout %s#%d; waiting for its checks", tag, repo.HubRepoID, n))
			return false
		}
		r.closeFluxPRs(repo, s, tag, n, fmt.Sprintf("Closed by release run %s: %s ships with its settings in #%d.", r.run.RunID, tag, n))
	} else if okTag, err := r.tagOnlyPR(repo, pr, tag); err != nil || !okTag {
		r.failStep(s, fmt.Sprintf("Flux's pull request %s#%d changes more than the image tag line", repo.HubRepoID, n), true,
			releasecontrol.Stop{Code: releasecontrol.StopUnplanned, Detail: "the rollout pull request changes more than the tag"})
		return false
	}
	if !mergeReady(pr) {
		if why := r.mergeStuck(s, repo, pr, "rollout"); why != "" {
			r.failStep(s, why, true, releasecontrol.Stop{Code: stopMergeStuck, Detail: why})
			return false
		}
		if !companion && !pr.Draft && !prConflicting(pr) &&
			strings.TrimSpace(pr.ChecksState) == "" && !pr.ChecksHeld &&
			s.detail.FluxChecksTriggeredPR != n &&
			s.detail.MergeSince != nil && strings.EqualFold(s.detail.MergeHead, pr.HeadSHA) &&
			r.now.Sub(*s.detail.MergeSince) >= ReleaseFluxChecksGrace {
			if !pr.HeadInBaseRepo() {
				r.wait(s, fmt.Sprintf("rollout %s#%d head branch is from a fork or unknown repository; skipping empty commit trigger and waiting for green checks at %s", repo.HubRepoID, n, shortSHA(pr.HeadSHA)))
				return false
			}
			if r.personSaysNo(s, repo) {
				return false
			}
			s.detail.FluxChecksTriggeredPR = n
			s.detail.FluxChecksTriggeredSHA = pr.HeadSHA
			if !r.putStep(s) {
				return false
			}
			msg := fmt.Sprintf("chore(release): trigger checks for %s (release run %s)", tag, r.run.RunID)
			newSHA, err := r.c.o.Forge.CreateEmptyCommit(r.ctx, repo, pr.HeadRef, pr.HeadSHA, msg)
			if err != nil {
				if errors.Is(err, hubforge.ErrCommitConflict) {
					r.wait(s, fmt.Sprintf("rollout %s#%d moved while triggering checks; waiting for checks", repo.HubRepoID, n))
					return false
				}
				r.wait(s, fmt.Sprintf("triggering checks on rollout %s#%d: %s", repo.HubRepoID, n, scrubError(err)))
				return false
			}
			r.audit(AuditActionReleaseRunStep, fmt.Sprintf("%s#%d", repo.HubRepoID, n), hubstore.AuditOK, "triggered Flux PR checks",
				map[string]any{"run_id": r.run.RunID, "plan_id": r.plan.PlanID, "pr": n, "head_sha": pr.HeadSHA, "trigger_sha": newSHA})
			r.forgetOpen(repo)
			r.wait(s, fmt.Sprintf("triggered checks on rollout %s#%d at %s; waiting for green checks", repo.HubRepoID, n, shortSHA(newSHA)))
			return false
		}
		r.wait(s, fmt.Sprintf("rollout %s#%d waits for green checks at %s", repo.HubRepoID, n, shortSHA(pr.HeadSHA)))
		return false
	}
	auth, err := r.authorization(n)
	if err != nil {
		r.fail("run %s: %w", r.run.RunID, err)
		return false
	}
	rt, hold, err := r.hold(repo)
	if err != nil {
		r.fail("run %s: reading %s's release train: %w", r.run.RunID, repo.HubRepoID, err)
		return false
	}
	// The rollout ships inside the run's own hold (a retry after a failed
	// soak); a hold a person set blocks it.
	req := hubcloseout.MergeRequest{
		Number: n, HeadSHA: pr.HeadSHA, Method: supervisorforge.MergeSquash, Title: pr.Title, PRLabels: pr.Labels, HeadRef: pr.HeadRef,
		Mode: releasetrain.Mode(rt.Mode), ReleaseHold: r.otherHold(rt, hold),
		Plan: auth, ChecksState: pr.ChecksState,
	}
	s.detail.RolloutHead = pr.HeadSHA
	if !r.putStep(s) || r.personSaysNo(s, repo) {
		return false
	}
	if err := r.c.o.Forge.MergePR(r.ctx, repo, req); err != nil {
		if why := r.mergeStuck(s, repo, pr, "rollout"); why != "" {
			r.failStep(s, why+": "+scrubError(err), true, releasecontrol.Stop{Code: stopMergeStuck, Detail: why})
			return false
		}
		r.wait(s, fmt.Sprintf("rollout %s#%d did not merge: %s", repo.HubRepoID, n, scrubError(err)))
		return false
	}
	_, mergeSHA, _, err = r.c.o.Forge.GetPR(r.ctx, repo, n)
	if err != nil {
		r.fail("run %s: re-reading the rollout: %w", r.run.RunID, err)
	}
	return r.recordRolloutMerge(s, repo, n, mergeSHA, "merged", time.Time{})
}

// mergeReady reports whether a rollout or rollback pull request can merge
// now: green checks, not a draft, no conflict.
func mergeReady(pr supervisorforge.PRSummary) bool {
	return strings.EqualFold(strings.TrimSpace(pr.ChecksState), "SUCCESS") && !pr.Draft && !prConflicting(pr)
}

// mergeStuck decides a rollout or rollback pull request that the run waits
// to merge: it returns why the run stops for a person, or "" to keep
// waiting. Red checks stop at once (checks the forge holds for approval
// are not red); any other wait stops once the run has waited on the same
// head for ReleaseMergeWaitTimeout. A new head starts the wait again. what
// names the pull request ("rollout" or "rollback").
func (r *rcRun) mergeStuck(s *rcStep, repo hubstore.Repo, pr supervisorforge.PRSummary, what string) string {
	ref := fmt.Sprintf("%s %s#%d", what, repo.HubRepoID, pr.Number)
	switch strings.ToUpper(strings.TrimSpace(pr.ChecksState)) {
	case "FAILURE", "ERROR":
		if !pr.ChecksHeld {
			return fmt.Sprintf("the checks of %s failed at %s", ref, shortSHA(pr.HeadSHA))
		}
	}
	if s.detail.MergeSince == nil || !strings.EqualFold(s.detail.MergeHead, pr.HeadSHA) {
		s.detail.MergeHead, s.detail.MergeSince = pr.HeadSHA, new(r.now)
		r.putStep(s)
		return ""
	}
	if r.now.Sub(*s.detail.MergeSince) >= ReleaseMergeWaitTimeout {
		return fmt.Sprintf("%s did not merge within %s at %s", ref, ReleaseMergeWaitTimeout, shortSHA(pr.HeadSHA))
	}
	return ""
}

// adoptableRollout reports whether rollout pull request n of repo, found
// merged at mergeSHA, may be adopted as this attempt's rollout. A merge an
// earlier attempt recorded was reverted by its rollback: the step fails to a
// person, who plans a fresh rollout pull request.
func (r *rcRun) adoptableRollout(s *rcStep, repo hubstore.Repo, n int, mergeSHA string) bool {
	earlier, err := r.earlierSteps(releasecontrol.StepRollout)
	if err != nil {
		r.fail("run %s: listing earlier attempts: %w", r.run.RunID, err)
		return false
	}
	used := slices.ContainsFunc(earlier, func(e rcStep) bool {
		return strings.EqualFold(e.detail.RolloutRepo, repo.HubRepoID) &&
			(e.detail.RolloutPR == n || (mergeSHA != "" && strings.EqualFold(e.detail.RolloutMergeSHA, mergeSHA)))
	})
	if !used {
		return true
	}
	r.failStep(s, fmt.Sprintf("rollout pull request %s#%d merged in an earlier attempt and was rolled back", repo.HubRepoID, n), true,
		releasecontrol.Stop{Code: releasecontrol.StopUnplanned, Detail: fmt.Sprintf("%s#%d needs a fresh rollout pull request", repo.HubRepoID, n)})
	return false
}

func (r *rcRun) recordRolloutMerge(s *rcStep, repo hubstore.Repo, n int, mergeSHA, how string, prMergedAt time.Time) bool {
	mergedAt := r.now
	if how == "adopted" {
		if !prMergedAt.IsZero() {
			mergedAt = prMergedAt.UTC()
		} else {
			// Fallback when the forge omitted merged_at on an adopted merge:
			// apply a 1-minute slack so post-merge probes aren't filtered out.
			mergedAt = mergedAt.Add(-time.Minute)
		}
	}
	s.detail.RolloutMergeSHA, s.detail.MergedAt = cmp.Or(mergeSHA, how), new(mergedAt)
	if how == "merged" {
		s.detail.RolloutMergeMethod = string(supervisorforge.MergeSquash)
	}
	if !r.putStep(s) {
		return false
	}
	r.emitStateWake(cmp.Or(s.detail.RolloutRepo, repo.HubRepoID), s.detail.RolloutMergeSHA, s.detail.RolloutMergeMethod, n)
	r.audit(AuditActionReleaseRunMerge, fmt.Sprintf("%s#%d", repo.HubRepoID, n), hubstore.AuditOK, "rollout "+how,
		map[string]any{"run_id": r.run.RunID, "plan_id": r.plan.PlanID, "authority": "release-plan", "merge_sha": mergeSHA})
	return true
}

// closeFluxPRs closes the open tag-only pull requests that carry tag, except
// keep, with comment.
func (r *rcRun) closeFluxPRs(repo hubstore.Repo, s *rcStep, tag string, keep int, comment string) {
	open, err := r.c.o.Forge.ListOpenPRs(r.ctx, repo, nil, nil)
	if err != nil {
		r.fail("run %s: listing %s pull requests: %w", r.run.RunID, repo.HubRepoID, err)
		return
	}
	for _, pr := range open {
		if pr.Number == keep || slices.Contains(s.detail.FluxClosed, pr.Number) {
			continue
		}
		if ok, err := r.tagOnlyPR(repo, pr, tag); err != nil || !ok {
			continue
		}
		if err := r.c.o.Forge.ClosePR(r.ctx, repo, pr.Number, comment); err != nil {
			r.fail("run %s: closing %s#%d: %w", r.run.RunID, repo.HubRepoID, pr.Number, err)
			continue
		}
		s.detail.FluxClosed = append(s.detail.FluxClosed, pr.Number)
		r.putStep(s)
	}
}

// verifyRuntime verifies a hub rollout from inside the hub: it runs version,
// /healthz is good and it has not restarted since; not within
// ReleaseRolloutVerifyTimeout of when verification began (s.detail.VerifySince)
// is a failed attempt.
func (r *rcRun) verifyRuntime(s *rcStep, version string) {
	if s.detail.VerifySince == nil {
		s.detail.VerifySince = new(r.now)
		if !r.putStep(s) {
			return
		}
	}
	rt, err := r.c.o.Runtime.ReadRuntime(r.ctx)
	if err == nil && strings.TrimPrefix(rt.Version, "v") == version && rt.Healthy {
		if s.detail.VerifiedBoot == "" {
			s.detail.VerifiedBoot, s.detail.VerifiedStart = rt.BootID, new(rt.StartedAt)
		}
		if s.detail.VerifiedBoot == rt.BootID {
			r.succeed(s)
			return
		}
	}
	if s.detail.VerifySince != nil && r.now.Sub(*s.detail.VerifySince) >= ReleaseRolloutVerifyTimeout {
		r.diagnose(s, fmt.Sprintf("the hub does not run %s healthy %s after verification began", version, ReleaseRolloutVerifyTimeout))
		return
	}
	why := "waiting for the hub to run " + version
	if err != nil {
		why += ": " + scrubError(err)
	}
	r.wait(s, why)
}

// rolloutInstancePin merges a staged-monorepo's generated instance pin pull
// request; its deploy workflow applies it.
func (r *rcRun) rolloutInstancePin(steps []rcStep, s *rcStep) {
	version, _ := releasedVersion(steps)
	repo := r.repoFor(cmp.Or(r.pol.RolloutRepo, r.repo.HubRepoID))
	s.detail.RolloutRepo = repo.HubRepoID
	if s.detail.RolloutMergeSHA == "" {
		n := s.detail.RolloutPR
		if n == 0 {
			open, err := r.c.o.Forge.ListOpenPRs(r.ctx, repo, nil, nil)
			if err != nil {
				r.wait(s, "listing pin pull requests: "+scrubError(err))
				return
			}
			prefix := cmp.Or(r.pol.InstancePinPrefix, "release-pin/")
			for _, pr := range open {
				if isPinPR(pr, prefix, version) {
					n = pr.Number
					break
				}
			}
			if n == 0 {
				if s.detail.PinWaitSince == nil {
					s.detail.PinWaitSince = new(r.now)
					r.putStep(s)
				} else if r.now.Sub(*s.detail.PinWaitSince) >= ReleaseMergeWaitTimeout {
					why := fmt.Sprintf("no instance pin pull request of %s within %s", version, ReleaseMergeWaitTimeout)
					r.failStep(s, why, true, releasecontrol.Stop{Code: stopMergeStuck, Detail: why})
					return
				}
				r.wait(s, "awaiting the instance pin pull request of "+version)
				return
			}
			s.detail.RolloutPR = n
			if !r.putStep(s) {
				return
			}
		}
		if !r.mergeRolloutByNumber(repo, n, s) {
			return
		}
	}
	r.verifyWorkflows(repo, s, s.detail.RolloutMergeSHA, *s.detail.MergedAt)
}

func isPinPR(pr supervisorforge.PRSummary, prefix, version string) bool {
	return strings.HasPrefix(pr.HeadRef, prefix) && version != "" &&
		(strings.Contains(pr.Title, version) || strings.Contains(pr.HeadRef, version))
}

// newerOpenPinPR looks for an open staged-monorepo instance pin pull request
// of the same version with a higher PR number than s.detail.RolloutPR.
func (r *rcRun) newerOpenPinPR(steps []rcStep, s *rcStep) (int, hubstore.Repo, bool) {
	version, _ := releasedVersion(steps)
	repo := r.repoFor(cmp.Or(s.detail.RolloutRepo, r.pol.RolloutRepo, r.repo.HubRepoID))
	open, err := r.c.o.Forge.ListOpenPRs(r.ctx, repo, nil, nil)
	if err != nil {
		r.fail("run %s: listing pin pull requests on resume: %w", r.run.RunID, err)
		return 0, repo, false
	}
	prefix := cmp.Or(r.pol.InstancePinPrefix, "release-pin/")
	newest := 0
	for _, pr := range open {
		if pr.Number > s.detail.RolloutPR && pr.Number > newest && isPinPR(pr, prefix, version) {
			newest = pr.Number
		}
	}
	return newest, repo, true
}

// rolloutGitOps follows a continuous-gitops repository's own apply: the
// planned merge into the default branch is the rollout.
func (r *rcRun) rolloutGitOps(steps []rcStep, s *rcStep) {
	if s.detail.RolloutMergeSHA == "" {
		merge := findStep(steps, releasecontrol.StepMerge)
		if merge == nil {
			r.failStep(s, "the merge step recorded no merge commit", true, releasecontrol.Stop{Code: releasecontrol.StopUnplanned, Detail: "no merge to roll out"})
			return
		}
		// The first attempt rolls out its planned merge. A retry adopts that
		// merge again, so its rollout is the default branch head main CI
		// passed, which carries the run's fixes, with probe cut-off at the
		// start of the retry's main CI step (never an earlier probe run on
		// pre-fix code).
		head, since := merge.detail.LastMerge, cmp.Or(merge.row.UpdatedAt, r.now)
		if r.run.Attempt > 1 {
			rollbacks, err := r.earlierSteps(releasecontrol.StepRollback)
			if err != nil {
				r.fail("run %s: listing earlier attempts: %w", r.run.RunID, err)
				return
			}
			if slices.ContainsFunc(rollbacks, func(rb rcStep) bool { return rb.detail.RolloutMergeSHA != "" }) {
				r.failStep(s, "an earlier attempt's rollback reverted the planned merge; it must land again", true,
					releasecontrol.Stop{Code: releasecontrol.StopUnplanned, Detail: "the planned merge was reverted by an earlier rollback"})
				return
			}
			head = ""
			if ci := findStep(steps, releasecontrol.StepMainCI); ci != nil {
				head = ci.detail.HeadSHA
				if ci.detail.StartedAt != nil && !ci.detail.StartedAt.IsZero() {
					since = *ci.detail.StartedAt
				} else {
					since = r.now
				}
			}
		}
		if head == "" {
			r.failStep(s, "the merge step recorded no merge commit", true, releasecontrol.Stop{Code: releasecontrol.StopUnplanned, Detail: "no merge to roll out"})
			return
		}
		s.detail.RolloutRepo, s.detail.RolloutMergeSHA = r.repo.HubRepoID, head
		s.detail.MergedAt = new(since)
		if len(merge.detail.Merged) > 1 {
			s.detail.Extra = []byte(`{"merges":` + fmt.Sprint(len(merge.detail.Merged)) + `}`)
		}
		if !r.putStep(s) {
			return
		}
		r.emitStateWake(s.detail.RolloutRepo, s.detail.RolloutMergeSHA, s.detail.RolloutMergeMethod, s.detail.RolloutPR)
	}
	r.verifyWorkflows(r.repo, s, s.detail.RolloutMergeSHA, *s.detail.MergedAt)
}

func (r *rcRun) mergeRolloutByNumber(repo hubstore.Repo, n int, s *rcStep) bool {
	pr, open, merged, mergeSHA, err := r.prState(repo, n)
	if err != nil {
		r.wait(s, scrubError(err))
		return false
	}
	if merged {
		if !r.adoptableRollout(s, repo, n, mergeSHA) {
			return false
		}
		return r.recordRolloutMerge(s, repo, n, mergeSHA, "adopted", pr.MergedAt)
	}
	if !open {
		r.failStep(s, fmt.Sprintf("rollout pull request %s#%d was closed", repo.HubRepoID, n), true,
			releasecontrol.Stop{Code: stopPlanClosed, Detail: "rollout pull request closed"})
		return false
	}
	if !mergeReady(pr) {
		if why := r.mergeStuck(s, repo, pr, "rollout"); why != "" {
			r.failStep(s, why, true, releasecontrol.Stop{Code: stopMergeStuck, Detail: why})
			return false
		}
		r.wait(s, fmt.Sprintf("%s#%d waits for green checks", repo.HubRepoID, n))
		return false
	}
	auth, err := r.authorization(n)
	if err != nil {
		r.fail("run %s: %w", r.run.RunID, err)
		return false
	}
	rt, hold, err := r.hold(repo)
	if err != nil {
		r.fail("run %s: %w", r.run.RunID, err)
		return false
	}
	s.detail.RolloutHead = pr.HeadSHA
	if !r.putStep(s) || r.personSaysNo(s, repo) {
		return false
	}
	if err := r.c.o.Forge.MergePR(r.ctx, repo, hubcloseout.MergeRequest{
		Number: n, HeadSHA: pr.HeadSHA, Method: supervisorforge.MergeSquash, Title: pr.Title, PRLabels: pr.Labels, HeadRef: pr.HeadRef,
		Mode: releasetrain.Mode(rt.Mode), ReleaseHold: r.otherHold(rt, hold),
		Plan: auth, ChecksState: pr.ChecksState,
	}); err != nil {
		if why := r.mergeStuck(s, repo, pr, "rollout"); why != "" {
			r.failStep(s, why+": "+scrubError(err), true, releasecontrol.Stop{Code: stopMergeStuck, Detail: why})
			return false
		}
		r.wait(s, fmt.Sprintf("%s#%d did not merge: %s", repo.HubRepoID, n, scrubError(err)))
		return false
	}
	_, mergeSHA, _, _ = r.c.o.Forge.GetPR(r.ctx, repo, n)
	return r.recordRolloutMerge(s, repo, n, mergeSHA, "merged", time.Time{})
}

// verifyWorkflows verifies a rollout by its apply workflows on the merge
// commit and the configured probes. Deploy workflows are matched by head SHA
// alone so a merge or revert discovered late still finds its run. All deploy
// workflows and probes are read before deciding so a hanging or missing item
// never hides a definite workflow or probe failure. When deploy workflows are
// configured and all succeed, the latest matched deploy workflow's completion
// time (UpdatedAt, falling back to CreatedAt) is used as the probe cut-off for
// rollout verification and persisted in s.detail.ProbeSince for the soak;
// otherwise since (the merge or retry main-CI timestamp) is used. Within
// ReleaseRolloutVerifyTimeout of when verification began (s.detail.VerifySince):
// a definite workflow failure diagnoses immediately, a definite probe failure
// past the limit fails the step for diagnosis/rollback, while timing out on
// missing data alone (no definite failure) stops for a person (needs_human)
// without rolling back, naming all missing items.
func (r *rcRun) verifyWorkflows(repo hubstore.Repo, s *rcStep, sha string, since time.Time) {
	if s.detail.VerifySince == nil {
		s.detail.VerifySince = new(r.now)
		if !r.putStep(s) {
			return
		}
	}
	verifySince := *s.detail.VerifySince
	waitOrTimeout := func(why string, definiteFailure bool) {
		if !verifySince.IsZero() && r.now.Sub(verifySince) >= ReleaseRolloutVerifyTimeout {
			if definiteFailure {
				r.diagnose(s, fmt.Sprintf("rollout verification did not pass within %s (%s)", ReleaseRolloutVerifyTimeout, why))
				return
			}
			r.failStep(s, fmt.Sprintf("rollout verification timed out after %s on missing data (%s)", ReleaseRolloutVerifyTimeout, why), true,
				releasecontrol.Stop{Code: releasecontrol.StopUnplanned, Detail: why})
			return
		}
		r.wait(s, why)
	}
	workflows := r.pol.rolloutWorkflows(r.archetype())
	var wfFailures, probeFailures, missing []string
	var deployDoneAt time.Time
	allWorkflowsOK := true
	for _, wf := range workflows {
		runs, err := r.c.o.Forge.ListWorkflowFileRuns(r.ctx, repo, wf, hubforge.WorkflowRunQuery{HeadSHA: sha})
		if err != nil {
			allWorkflowsOK = false
			missing = append(missing, wf+": "+scrubError(err))
			continue
		}
		var mine []github.WorkflowRun
		for _, w := range runs {
			if strings.EqualFold(w.HeadSHA, sha) {
				mine = append(mine, w)
			}
		}
		if len(mine) == 0 {
			allWorkflowsOK = false
			missing = append(missing, "waiting for "+wf+" on "+shortSHA(sha))
			continue
		}
		switch outcome, _ := ciOutcome(mine[:1]); outcome {
		case releasecontrol.CISuccess:
			doneAt := mine[0].UpdatedAt
			if doneAt.IsZero() {
				doneAt = mine[0].CreatedAt
			}
			if !doneAt.IsZero() && doneAt.After(deployDoneAt) {
				deployDoneAt = doneAt
			}
		case releasecontrol.CIPending:
			allWorkflowsOK = false
			missing = append(missing, wf+" is running on "+shortSHA(sha))
		default:
			allWorkflowsOK = false
			wfFailures = append(wfFailures, fmt.Sprintf("%s failed on %s (%s)", wf, shortSHA(sha), outcome))
		}
	}
	probeSince := since
	if len(workflows) > 0 && allWorkflowsOK && deployDoneAt.After(probeSince) {
		probeSince = deployDoneAt
	}
	needProbes := r.pol.ProbesRequired(r.archetype()) || len(r.pol.Probes) > 0
	if p := r.pol.Soak.Probes; p != nil {
		probeCtx := releasesoak.WithProbeMinCreatedAt(r.ctx, probeSince)
		res, err := p.RunProbes(probeCtx)
		for _, pr := range res {
			if !pr.OK {
				probeFailures = append(probeFailures, "probe "+pr.Name+" is not good yet: "+pr.Detail)
			}
		}
		if err != nil {
			missing = append(missing, "probes: "+scrubError(err))
		} else if len(res) == 0 {
			missing = append(missing, "probes: probe reader returned no probe readings")
		}
	} else if needProbes {
		missing = append(missing, "probes: no probe reader is configured")
	}
	switch {
	case len(wfFailures) > 0:
		r.diagnose(s, strings.Join(wfFailures, "; "))
		return
	case len(probeFailures) > 0:
		waitOrTimeout(strings.Join(append(probeFailures, missing...), "; "), true)
		return
	case len(missing) > 0:
		waitOrTimeout(strings.Join(missing, "; "), false)
		return
	}
	s.detail.ProbeSince = new(probeSince)
	r.succeed(s)
}

// ---- 8. operator steps (design §6) ----

func (r *rcRun) execOperator(s *rcStep) {
	cfg, ok := r.pol.OperatorTargets[s.detail.Target]
	if !ok || !r.control.CoversOperatorTarget(s.detail.Target) {
		r.failStep(s, "operator target "+s.detail.Target+" is not configured or not in the approved plan", true,
			releasecontrol.Stop{Code: releasecontrol.StopUnplanned, Detail: "operator target " + s.detail.Target})
		return
	}
	switch s.row.Status {
	case hubstore.ReleaseStepPending:
		// An operator job applies infrastructure: it is never dispatched,
		// nor handed to a person, under deploy_hold.
		// Nor while a person's release hold, a frozen plan or an admin's
		// ownership stops the release.
		if target := r.repoFor(cmp.Or(cfg.Repo, r.repo.HubRepoID)); r.deployHeld(s, r.repo, target) || r.personSaysNo(s, target) {
			return
		}
		if strings.TrimSpace(cfg.Workflow) == "" {
			// No locked job yet: a person runs the step and confirms it.
			s.row.Status, s.detail.Waiting = hubstore.ReleaseStepWaiting, "run operator step "+s.detail.Target+" by hand, then confirm it"
			if r.putStep(s) {
				r.raise(s, WakeReleaseNeedsHuman, s.row.StepID,
					fmt.Sprintf("Release run %s: operator step %s has no configured workflow; run it by hand and confirm step %s", r.run.RunID, s.detail.Target, s.row.StepID),
					"confirm", releaseBlocked(map[string]any{
						"run_id": r.run.RunID, "step_id": s.row.StepID, "target": s.detail.Target,
						supervisorflows.FactSuggestedAction: supervisorflows.OwnerDecisionAction,
						supervisorflows.FactRecommendation:  fmt.Sprintf("Run operator step %s by hand and confirm step %s.", s.detail.Target, s.row.StepID),
					},
						"release run "+r.run.RunID+" waits for a person to run operator step "+s.detail.Target, 0))
			}
			return
		}
		r.dispatchOperator(s, cfg)
	case hubstore.ReleaseStepDispatched:
		r.awaitClaim(s, cfg)
	case hubstore.ReleaseStepRunning:
		r.watchOperatorJob(s, cfg)
	case hubstore.ReleaseStepWaiting:
		// Paused for a person's confirmation.
	}
}

// dispatchOperator saves the step as dispatched with the hash of a fresh
// nonce, then dispatches the target's workflow once with the step id and
// the nonce. The nonce itself is never stored.
func (r *rcRun) dispatchOperator(s *rcStep, cfg ReleaseOperatorTarget) {
	// The hub's claim route checks the nonce against this hash
	// (hubserver.ReleaseStepDetail is the shared contract).
	nonce, hash, err := hubserver.NewReleaseStepNonce()
	if err != nil {
		r.fail("run %s: drawing a nonce: %w", r.run.RunID, err)
		return
	}
	repo := r.repoFor(cmp.Or(cfg.Repo, r.repo.HubRepoID))
	s.row.Status = hubstore.ReleaseStepDispatched
	s.detail.Workflow, s.detail.WorkflowRepo, s.detail.NonceHash = cfg.Workflow, repo.HubRepoID, hash
	s.detail.DispatchedAt, s.detail.Waiting = new(r.now), "awaiting the job's claim"
	if !r.putStep(s) {
		return
	}
	if err := r.c.o.Forge.DispatchWorkflow(r.ctx, repo, cfg.Workflow, cmp.Or(cfg.Ref, "main"),
		map[string]string{"step_id": s.row.StepID, "nonce": nonce}); err != nil {
		// Never dispatched twice: the claim timeout fails the step.
		r.fail("run %s: dispatching %s: %w", r.run.RunID, cfg.Workflow, err)
	}
	r.audit(AuditActionReleaseRunStep, s.row.StepID, hubstore.AuditOK, "dispatched operator step "+s.detail.Target,
		map[string]any{"run_id": r.run.RunID, "workflow": cfg.Workflow, "repo": repo.HubRepoID})
}

// awaitClaim fails a step no job claimed within ReleaseOperatorClaimTimeout
// when none of the workflow's dispatch runs since the dispatch is still
// waiting or running, voiding its nonce so a late job cannot claim it.
func (r *rcRun) awaitClaim(s *rcStep, cfg ReleaseOperatorTarget) {
	target := r.repoFor(cmp.Or(s.detail.WorkflowRepo, cfg.Repo, r.repo.HubRepoID))
	heldWhy := s.detail.ClaimHeld
	if heldWhy == "" {
		why, err := r.personNo(false, target)
		switch {
		case errors.Is(err, errRunMoved):
			return
		case err != nil:
			heldWhy = "reading the release's owner, holds and plan: " + scrubError(err)
		case why != "":
			heldWhy = why
		default:
			if r.deployHeld(s, r.repo, target) {
				heldWhy = cmp.Or(s.detail.Waiting, "deploy_hold is set")
			}
		}
	}
	if heldWhy != "" {
		if s.detail.DispatchedAt != nil {
			repo := r.repoFor(s.detail.WorkflowRepo)
			runs, err := r.c.o.Forge.ListWorkflowFileRuns(r.ctx, repo, cfg.Workflow, hubforge.WorkflowRunQuery{Event: "workflow_dispatch", Since: *s.detail.DispatchedAt})
			if err != nil {
				r.wait(s, "looking up the dispatched job: "+scrubError(err))
				return
			}
			for _, w := range runs {
				if st := strings.ToLower(w.Status); st != "" && st != "completed" {
					r.wait(s, fmt.Sprintf("job %d is %s; waiting for it to finish before re-dispatching", w.DatabaseID, st))
					return
				}
			}
		}
		d := s.detail
		d.NonceHash, d.DispatchedAt, d.ClaimHeld = "", nil, ""
		d.Waiting = supervisorflows.Scrub(heldWhy, 400)
		raw, _ := jsonMarshal(d)
		if err := r.c.o.Store.TransitionReleaseStepStatus(r.ctx, s.row.StepID, hubstore.ReleaseStepDispatched, hubstore.ReleaseStepPending, s.row.ExternalRef, raw, r.now); err != nil {
			if !errors.Is(err, hubstore.ErrReleaseStepConflict) {
				r.fail("run %s: resetting held step %s: %w", r.run.RunID, s.row.StepID, err)
			}
			return // a claim won the race; the next tick watches the job
		}
		s.row.Status, s.detail, s.stored = hubstore.ReleaseStepPending, d, hubstore.ReleaseStepPending
		r.changed = true
		r.audit(AuditActionReleaseRunStep, s.row.StepID, hubstore.AuditOK, "operator step "+s.detail.Target+" returned to pending after hold", map[string]any{"run_id": r.run.RunID})
		return
	}
	if s.detail.DispatchedAt == nil || r.now.Sub(*s.detail.DispatchedAt) < ReleaseOperatorClaimTimeout {
		return
	}
	repo := r.repoFor(s.detail.WorkflowRepo)
	runs, err := r.c.o.Forge.ListWorkflowFileRuns(r.ctx, repo, cfg.Workflow, hubforge.WorkflowRunQuery{Event: "workflow_dispatch", Since: *s.detail.DispatchedAt})
	if err != nil {
		r.wait(s, "looking up the dispatched job: "+scrubError(err))
		return
	}
	for _, w := range runs {
		if st := strings.ToLower(w.Status); st != "" && st != "completed" {
			r.wait(s, fmt.Sprintf("job %d is %s and has not claimed the step yet", w.DatabaseID, st))
			return
		}
	}
	d := s.detail
	d.NonceHash, d.NonceVoided, d.Failure, d.Waiting = "", true, "no job claimed operator step "+s.detail.Target+" within "+ReleaseOperatorClaimTimeout.String(), ""
	raw, _ := jsonMarshal(d)
	if err := r.c.o.Store.TransitionReleaseStepStatus(r.ctx, s.row.StepID, hubstore.ReleaseStepDispatched, hubstore.ReleaseStepFailed, s.row.ExternalRef, raw, r.now); err != nil {
		if !errors.Is(err, hubstore.ErrReleaseStepConflict) {
			r.fail("run %s: failing step %s: %w", r.run.RunID, s.row.StepID, err)
		}
		return // a claim won the race; the next tick watches the job
	}
	s.row.Status, s.detail, s.stored = hubstore.ReleaseStepFailed, d, hubstore.ReleaseStepFailed
	r.changed = true
	r.audit(AuditActionReleaseRunStep, s.row.StepID, hubstore.AuditFailed, d.Failure, map[string]any{"run_id": r.run.RunID})
}

// watchOperatorJob reads the claimed job's workflow run: a job that ends
// without reporting its result is a failed step.
func (r *rcRun) watchOperatorJob(s *rcStep, cfg ReleaseOperatorTarget) {
	if s.row.ExternalRef == "" || s.detail.DispatchedAt == nil {
		return
	}
	repo := r.repoFor(s.detail.WorkflowRepo)
	runs, err := r.c.o.Forge.ListWorkflowFileRuns(r.ctx, repo, cfg.Workflow, hubforge.WorkflowRunQuery{Event: "workflow_dispatch", Since: *s.detail.DispatchedAt})
	if err != nil {
		return
	}
	for _, w := range runs {
		if fmt.Sprint(w.DatabaseID) != s.row.ExternalRef || strings.ToLower(w.Status) != "completed" {
			continue
		}
		// Every write here is guarded on running (putStep): a result the
		// job reported meanwhile is adopted, never overwritten.
		if s.detail.JobDoneAt == nil {
			s.detail.JobDoneAt = new(r.now)
			if !r.putStep(s) {
				return
			}
		}
		if !strings.EqualFold(w.Conclusion, "success") || r.now.Sub(*s.detail.JobDoneAt) >= ReleaseOperatorResultGrace {
			r.failStep(s, fmt.Sprintf("operator job %s ended %s without reporting a result", s.row.ExternalRef, cmp.Or(w.Conclusion, "unknown")), false)
		}
	}
}

func jsonMarshal(v any) (string, error) {
	raw, err := json.Marshal(v)
	return string(raw), err
}

// ---- 9. soak (design §8) ----

func (r *rcRun) execSoak(steps []rcStep, s *rcStep) {
	state, err := releasesoak.UnmarshalState(r.run.SoakJSON)
	if err != nil {
		r.fail("run %s: decoding the soak: %w", r.run.RunID, err)
		return
	}
	if state.StartedAt.IsZero() {
		var verified releasesoak.ProcessReading
		reverified := false
		if ro := findStep(steps, releasecontrol.StepRollout); ro != nil && ro.detail.VerifiedStart != nil {
			if s.detail.ReverifyRuntime && r.c.o.Runtime != nil {
				version, _ := releasedVersion(steps)
				rt, err := r.c.o.Runtime.ReadRuntime(r.ctx)
				if err != nil {
					if s.detail.ReverifySince == nil {
						s.detail.ReverifySince = new(r.now)
						r.putStep(s)
					} else if r.now.Sub(*s.detail.ReverifySince) >= ReleaseRolloutVerifyTimeout {
						r.failStep(s, fmt.Sprintf("cannot resume soak: reading the running version failed for %s: %s", ReleaseRolloutVerifyTimeout, scrubError(err)), true,
							releasecontrol.Stop{Code: releasecontrol.StopUnplanned, Detail: "runtime unreadable on soak resume"})
						return
					}
					r.wait(s, "reading the running version after resume: "+scrubError(err))
					return
				}
				if strings.TrimPrefix(rt.Version, "v") != version {
					r.failStep(s, fmt.Sprintf("cannot resume soak: the hub runs %s instead of %s", cmp.Or(rt.Version, "unknown"), version), true,
						releasecontrol.Stop{Code: releasecontrol.StopUnplanned, Detail: "hub version does not match released version"})
					return
				}
				if !rt.Healthy {
					r.failStep(s, "cannot resume soak: the hub is not healthy", true,
						releasecontrol.Stop{Code: releasecontrol.StopUnplanned, Detail: "hub is not healthy on soak resume"})
					return
				}
				verified = releasesoak.ProcessReading{BootID: rt.BootID, StartedAt: rt.StartedAt}
				reverified = true
			} else {
				verified = releasesoak.ProcessReading{BootID: ro.detail.VerifiedBoot, StartedAt: *ro.detail.VerifiedStart}
			}
		}
		minutes := releasecontrol.EffectiveSoakMinutes(r.control, r.pol.SoakMinutes, r.pol.SoakMinutesHighRisk, r.plan.TrainKind == hubstore.ReleaseTrainKindSolo)
		state = releasesoak.NewState(r.now, minutes, verified)
		if !r.saveSoak(state) {
			return
		}
		if reverified {
			s.detail.ReverifyRuntime = false
			s.detail.ReverifySince = nil
			if !r.putStep(s) {
				return
			}
		}
	}
	// Retried every tick until published (it returns at once after).
	r.publishEarly(steps, s)
	// Re-read the plan before sampling so a frozen or cancelled plan keeps the
	// soak non-terminal (continuing to sample and allowing supervisor actions)
	// rather than locking OutcomeHealthy while waiting.
	p, err := r.c.o.Store.GetReleasePlan(r.ctx, r.plan.PlanID)
	if err != nil {
		r.fail("run %s: reading plan %s: %w", r.run.RunID, r.plan.PlanID, err)
		return
	}
	r.plan = p
	planHeld := r.plan.State == hubstore.ReleasePlanFrozen || r.plan.State == hubstore.ReleasePlanCancelled
	if state.Outcome == releasesoak.OutcomeHealthy && planHeld {
		state.Outcome = releasesoak.OutcomeSoaking
	}
	interval := cmp.Or(r.pol.SoakConfig.SampleInterval, releasesoak.DefaultSampleInterval)
	unfrozenAfterWait := !planHeld && s.detail.FrozenWaitSince != nil
	if !state.Outcome.Terminal() && (state.LastSampleAt == nil || r.now.Sub(*state.LastSampleAt) >= interval || unfrozenAfterWait) {
		soakCfg := r.pol.SoakConfig
		if (r.pol.ProbesRequired(r.archetype()) || len(r.pol.Probes) > 0) && r.pol.Soak.Probes == nil {
			// Probes are required or configured without a reader: enable
			// SignalProbes explicitly so releasesoak records missing data and
			// never silently passes.
			if len(soakCfg.EnabledSignals) == 0 {
				soakCfg.EnabledSignals = append(slices.Clone(releasesoak.CoreSignals), releasesoak.SignalProbes)
			} else if !slices.Contains(soakCfg.EnabledSignals, releasesoak.SignalProbes) {
				soakCfg.EnabledSignals = append(slices.Clone(soakCfg.EnabledSignals), releasesoak.SignalProbes)
			}
		}
		ev := &releasesoak.Evaluator{Config: soakCfg, Now: func() time.Time { return r.now }}
		soakCtx := r.ctx
		if ro := findStep(steps, releasecontrol.StepRollout); ro != nil {
			if ro.detail.ProbeSince != nil && !ro.detail.ProbeSince.IsZero() {
				soakCtx = releasesoak.WithProbeMinCreatedAt(soakCtx, *ro.detail.ProbeSince)
			} else if ro.detail.MergedAt != nil {
				soakCtx = releasesoak.WithProbeMinCreatedAt(soakCtx, *ro.detail.MergedAt)
			}
		}
		next, dec := ev.Evaluate(soakCtx, state, r.baseline(), r.pol.Soak)
		waitingOnHeldPlan := next.Outcome == releasesoak.OutcomeHealthy && planHeld
		if waitingOnHeldPlan {
			// Keep the soak non-terminal while waiting on a frozen or cancelled
			// plan so later ticks still sample (catching restarts) and a
			// supervisor can still fail the soak.
			next.Outcome = releasesoak.OutcomeSoaking
			next.Reason = "soak is healthy; waiting while release plan " + r.plan.PlanID + " is " + r.plan.State
			// The end wake tells the supervisor the soak is over (it stops
			// watching the run for a hub outage), so hold it until the soak
			// really finishes after the plan is released from its hold.
			next.EndWakeSent = false
			dec.Wakes = slices.DeleteFunc(dec.Wakes, func(w releasesoak.Wake) bool { return w.Trigger == releasesoak.WakeEnd })
		}
		if !r.saveSoak(next) {
			return
		}
		state = next
		ro := findStep(steps, releasecontrol.StepRollout)
		for _, w := range dec.Wakes {
			facts := map[string]any{
				"run_id":     r.run.RunID,
				"attempt":    r.run.Attempt,
				"trigger":    w.Trigger,
				"signals":    w.Signals,
				"end_at":     state.EndAt,
				"max_end_at": state.MaxEndAt,
			}
			if ro != nil {
				if ro.detail.RolloutRepo != "" {
					facts["rollout_repo"] = ro.detail.RolloutRepo
				}
				if hubcloseout.IsValidCommitSHA(ro.detail.RolloutMergeSHA) {
					facts["rollout_merge_sha"] = ro.detail.RolloutMergeSHA
				}
				if ro.detail.RolloutMergeMethod != "" {
					facts["rollout_merge_method"] = ro.detail.RolloutMergeMethod
				}
				if ro.detail.RolloutPR > 0 {
					facts["rollout_pr"] = ro.detail.RolloutPR
				}
			}
			r.wake(WakeReleaseSoakCheck, supervisorflows.WakeActionable, r.run.RunID,
				fmt.Sprintf("Release run %s soak (%s): %s", r.run.RunID, w.Trigger, w.Message),
				fmt.Sprintf("%d:%s:%s", r.run.Attempt, w.Trigger, strings.Join(soakSignalNames(w.Signals), ",")),
				facts)
		}
		if unfrozenAfterWait {
			s.detail.FrozenWaitSince = nil
			if !r.putStep(s) {
				return
			}
		}
		if waitingOnHeldPlan {
			r.waitOnHeldPlan(s)
			return
		}
	}
	if state.Outcome == releasesoak.OutcomeSoaking && planHeld && s.detail.FrozenWaitSince != nil && !state.EndAt.IsZero() && !r.now.Before(state.EndAt) {
		r.waitOnHeldPlan(s)
		return
	}
	switch state.Outcome {
	case releasesoak.OutcomeHealthy:
		// Do not finish the soak while the plan is frozen or cancelled:
		// soakHealthy cannot release a frozen plan, so finishing now would
		// end the run released while leaving the plan open.
		if planHeld {
			r.waitOnHeldPlan(s)
			return
		}
		s.detail.FrozenWaitSince = nil
		// Only the controller records healthy.
		if r.c.o.Pipeline != nil {
			if err := r.c.o.Pipeline.recordControlledSoak(r.ctx, r.repo, r.plan.PlanID, true, ""); err != nil {
				r.fail("run %s: recording the healthy soak: %w", r.run.RunID, err)
				return
			}
		}
		r.succeed(s)
	case releasesoak.OutcomeFailed:
		r.revokeSingleGate("soak failed: " + state.Reason)
		r.recordSoakFailed(state.Reason)
		r.diagnose(s, "the soak failed: "+state.Reason)
	case releasesoak.OutcomeEscalate:
		r.revokeSingleGate("soak escalated: " + state.Reason)
		r.recordSoakFailed(state.Reason)
		r.failStep(s, "the soak escalated: "+state.Reason, true, releasecontrol.Stop{Code: releasecontrol.StopUnplanned, Detail: cmp.Or(state.Reason, "soak reached twice its planned length")})
	default:
		r.wait(s, fmt.Sprintf("soaking until %s", state.EndAt.UTC().Format(time.RFC3339)))
	}
}

// waitOnHeldPlan bounds how long a healthy soak waits while its release plan
// stays frozen or cancelled, escalating to a person after ReleaseFrozenWaitTimeout.
func (r *rcRun) waitOnHeldPlan(s *rcStep) {
	if s.detail.FrozenWaitSince == nil {
		s.detail.FrozenWaitSince = new(r.now)
		r.putStep(s)
	} else if r.now.Sub(*s.detail.FrozenWaitSince) >= ReleaseFrozenWaitTimeout {
		why := fmt.Sprintf("soak is healthy, but release plan %s stayed %s for %s", r.plan.PlanID, r.plan.State, ReleaseFrozenWaitTimeout)
		r.failStep(s, why, true, releasecontrol.Stop{Code: stopPlanFrozen, Detail: fmt.Sprintf("release plan %s stayed %s", r.plan.PlanID, r.plan.State)})
		return
	}
	r.wait(s, "soak is healthy; waiting while release plan "+r.plan.PlanID+" is "+r.plan.State)
}

// recordSoakFailed records the failed soak on the plan's Ring 1 promotion,
// so it does not stay soaking.
func (r *rcRun) recordSoakFailed(reason string) {
	if r.c.o.Pipeline == nil {
		return
	}
	if err := r.c.o.Pipeline.recordControlledSoak(r.ctx, r.repo, r.plan.PlanID, false, cmp.Or(reason, "the soak failed")); err != nil {
		r.fail("run %s: recording the failed soak: %w", r.run.RunID, err)
	}
}

func soakSignalNames(sigs []releasesoak.SignalKind) []string {
	out := make([]string, len(sigs))
	for i, s := range sigs {
		out[i] = string(s)
	}
	return out
}

func (r *rcRun) baseline() releasesoak.Baseline {
	b, _ := releasesoak.UnmarshalBaseline(r.run.BaselineJSON)
	return b
}

// saveSoak stores the soak state unless a supervisor's extend or fail
// changed it since r.run was read.
func (r *rcRun) saveSoak(state releasesoak.State) bool {
	raw, err := releasesoak.MarshalState(state)
	if err != nil {
		r.fail("run %s: encoding the soak: %w", r.run.RunID, err)
		return false
	}
	next := r.run
	next.SoakJSON = raw
	return r.saveRun(next, "", "")
}

// publishEarly gives the plan's early host group the version right after
// the rollout is verified (design §7).
func (r *rcRun) publishEarly(steps []rcStep, s *rcStep) {
	group := strings.TrimSpace(r.control.EarlyHostGroup)
	if group == "" || !r.pol.Fleet || r.c.o.Fleet == nil || s.detail.EarlyGeneration > 0 {
		return
	}
	if why, err := r.personNo(false); err != nil || why != "" {
		return // the soak's own wait reason stays; the next tick asks again
	}
	version, _ := releasedVersion(steps)
	gen, err := r.c.o.Fleet.PublishFleetTarget(r.ctx, r.repo.HubRepoID, ReleaseFleetTarget{
		Version: fleetVersion(version), Group: group, Early: true, Settings: fleetSettings(r.control.HostSettings),
	})
	if err != nil {
		r.fail("run %s: publishing the early fleet target: %w", r.run.RunID, err)
		return
	}
	s.detail.EarlyGeneration = gen
	r.putStep(s)
}

// ---- 10. fleet (design §7) ----

// fleetVersion is v as a fleet target carries it: without a leading "v".
func fleetVersion(v string) string { return strings.TrimPrefix(strings.TrimSpace(v), "v") }

// fleetSettings are the plan's host settings with their MinVersion as a
// fleet target carries it.
func fleetSettings(in []releasecontrol.HostSetting) []releasecontrol.HostSetting {
	out := slices.Clone(in)
	for i := range out {
		out[i].MinVersion = fleetVersion(out[i].MinVersion)
	}
	return out
}

func (r *rcRun) execFleet(steps []rcStep, s *rcStep) {
	if r.c.o.Fleet == nil {
		r.failStep(s, "no fleet target store is configured", true, releasecontrol.Stop{Code: releasecontrol.StopFleetUpdate, Detail: "fleet is not configured"})
		return
	}
	version, _ := releasedVersion(steps)
	cur, gen, ok, err := r.c.o.Fleet.CurrentFleetTarget(r.ctx, r.repo.HubRepoID, "")
	if err != nil {
		r.wait(s, "reading the fleet target: "+scrubError(err))
		return
	}
	switch {
	case s.detail.Generation == 0 && ok && !cur.Rollback && cur.Version == fleetVersion(version) && s.detail.PublishedAt != nil:
		s.detail.Generation = gen // published before a restart: adopt it
		if !r.putStep(s) {
			return
		}
	case s.detail.Generation == 0 || !ok || gen < s.detail.Generation:
		// Not published yet, or a hub restart lost the target: hub targets
		// live in memory. A republish keeps the stored generation and
		// publish time, so hosts that already acted on it skip it and the
		// update timeout still runs from the first publish; a first publish
		// floors its generation above the early group's.
		if r.personSaysNo(s) {
			return
		}
		floor := s.detail.Generation
		if s.detail.Generation == 0 {
			if soak := findStep(steps, releasecontrol.StepSoak); soak != nil && soak.detail.EarlyGeneration > 0 {
				floor = soak.detail.EarlyGeneration + 1
			}
			s.detail.PublishedAt = new(r.now)
			if !r.putStep(s) {
				return
			}
		}
		gen, err := r.c.o.Fleet.PublishFleetTarget(r.ctx, r.repo.HubRepoID, ReleaseFleetTarget{
			Version: fleetVersion(version), Settings: fleetSettings(r.control.HostSettings), MinGeneration: floor,
		})
		if err != nil {
			r.fail("run %s: publishing the fleet target: %w", r.run.RunID, err)
			return
		}
		s.detail.Generation = gen
		if !r.putStep(s) {
			return
		}
	}
	timedOut := s.detail.PublishedAt != nil && r.now.Sub(*s.detail.PublishedAt) >= ReleaseFleetUpdateTimeout
	p, err := r.c.o.Fleet.FleetProgress(r.ctx, r.repo.HubRepoID, s.detail.Generation)
	if err != nil {
		if timedOut {
			r.failStep(s, fmt.Sprintf("fleet progress toward %s is unreadable after %s: %s", version, ReleaseFleetUpdateTimeout, scrubError(err)), true,
				releasecontrol.Stop{Code: releasecontrol.StopFleetUpdate, Detail: "fleet progress is unreadable"})
			return
		}
		r.wait(s, "reading fleet progress: "+scrubError(err))
		return
	}
	var behind []string
	for _, h := range p.Live {
		if !slices.Contains(p.OnTarget, h) {
			behind = append(behind, h)
		}
	}
	s.detail.Offline = p.Offline
	if len(behind) == 0 {
		r.succeed(s)
		return
	}
	if timedOut {
		r.failStep(s, fmt.Sprintf("live hosts %s did not reach %s within %s", strings.Join(behind, ", "), version, ReleaseFleetUpdateTimeout), true,
			releasecontrol.Stop{Code: releasecontrol.StopFleetUpdate, Detail: strings.Join(behind, ", ")})
		return
	}
	r.wait(s, fmt.Sprintf("%d live host(s) are not on %s yet", len(behind), version))
}
