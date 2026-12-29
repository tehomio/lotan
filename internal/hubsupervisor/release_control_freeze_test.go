package hubsupervisor_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// A person's hold, a freeze a run left behind and a run that stopped
// without a card (lotan-cxpa7.21).

// faultyStore is the controller's store with switchable faults: a person
// who writes the release train just before the controller does, a fix step
// that cannot be stored, and a plan that cannot be read.
type faultyStore struct {
	hubstore.Store
	mu sync.Mutex
	// beforeTrainWrite runs once, before the next write of the train.
	beforeTrainWrite func()
	// failFixStep fails the next store of a fix step.
	failFixStep bool
	// failStepTransition fails the next TransitionReleaseStepStatus call.
	failStepTransition bool
	// failSoakSave fails the next UpdateReleaseRunIfState call with a non-empty SoakJSON.
	failSoakSave bool
	// beforeRunUpdate runs once, before the next UpdateReleaseRunIfState call.
	beforeRunUpdate func()
	// failPlan fails every read of this plan.
	failPlan string
}

func (s *faultyStore) UpsertReleaseTrain(ctx context.Context, rt hubstore.ReleaseTrain) error {
	s.trainWrite()
	return s.Store.UpsertReleaseTrain(ctx, rt)
}

func (s *faultyStore) UpsertReleaseTrainIfUpdatedAt(ctx context.Context, rt hubstore.ReleaseTrain, expectedUpdatedAt time.Time) error {
	s.trainWrite()
	return s.Store.UpsertReleaseTrainIfUpdatedAt(ctx, rt, expectedUpdatedAt)
}

func (s *faultyStore) UpsertReleaseTrainRunHold(ctx context.Context, rt hubstore.ReleaseTrain, runID string) error {
	s.trainWrite()
	return s.Store.UpsertReleaseTrainRunHold(ctx, rt, runID)
}

func (s *faultyStore) UpsertReleaseTrainRunHoldIfUpdatedAt(ctx context.Context, rt hubstore.ReleaseTrain, runID string, expectedUpdatedAt time.Time) error {
	s.trainWrite()
	return s.Store.UpsertReleaseTrainRunHoldIfUpdatedAt(ctx, rt, runID, expectedUpdatedAt)
}

// trainWrite runs beforeTrainWrite once, before a write of the train.
func (s *faultyStore) trainWrite() {
	s.mu.Lock()
	hook := s.beforeTrainWrite
	s.beforeTrainWrite = nil
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func (s *faultyStore) CreateReleaseStep(ctx context.Context, st hubstore.ReleaseStep) (hubstore.ReleaseStep, error) {
	s.mu.Lock()
	fail := s.failFixStep && st.Kind == "fix"
	if fail {
		s.failFixStep = false
	}
	s.mu.Unlock()
	if fail {
		return hubstore.ReleaseStep{}, errors.New("the hub stopped before it stored the fix step")
	}
	return s.Store.CreateReleaseStep(ctx, st)
}

func (s *faultyStore) TransitionReleaseStepStatus(ctx context.Context, stepID, from, to, externalRef, detailJSON string, now time.Time) error {
	s.mu.Lock()
	fail := s.failStepTransition
	if fail {
		s.failStepTransition = false
	}
	s.mu.Unlock()
	if fail {
		return errors.New("transient step transition error")
	}
	return s.Store.TransitionReleaseStepStatus(ctx, stepID, from, to, externalRef, detailJSON, now)
}

func (s *faultyStore) UpdateReleaseRunIfState(ctx context.Context, run hubstore.ReleaseRun, expectedState string, expectedUpdatedAt time.Time) error {
	s.mu.Lock()
	if s.failSoakSave && run.SoakJSON != "" && run.SoakJSON != "{}" {
		s.failSoakSave = false
		s.mu.Unlock()
		return errors.New("transient soak save error")
	}
	hook := s.beforeRunUpdate
	s.beforeRunUpdate = nil
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	return s.Store.UpdateReleaseRunIfState(ctx, run, expectedState, expectedUpdatedAt)
}

func (s *faultyStore) GetReleasePlan(ctx context.Context, planID string) (hubstore.ReleasePlan, error) {
	s.mu.Lock()
	fail := s.failPlan != "" && s.failPlan == planID
	s.mu.Unlock()
	if fail {
		return hubstore.ReleasePlan{}, errors.New("database unavailable")
	}
	return s.Store.GetReleasePlan(ctx, planID)
}

func (s *faultyStore) set(fn func(s *faultyStore)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s)
}

// withFaults gives g's controller a faultyStore and a release-state lock
// like the hub server's.
func withFaults(t *testing.T, g *rcRig) (*faultyStore, *sync.Mutex) {
	t.Helper()
	fs := &faultyStore{Store: g.st}
	mu := &sync.Mutex{}
	g.ctlStore = fs
	g.lock = func(string) func() {
		mu.Lock()
		return mu.Unlock
	}
	g.c = g.controller(t)
	return fs, mu
}

// racePersonDeployHold makes a person set deploy_hold through the hub's
// holds route (which takes the release-state lock) just as the controller
// is about to write the train. When the controller holds the lock, the
// person's write waits for it: apply runs it after the controller's.
func racePersonDeployHold(t *testing.T, g *rcRig, fs *faultyStore, mu *sync.Mutex) (apply func()) {
	t.Helper()
	write := func() {
		ctx := context.Background()
		rt, err := g.st.GetReleaseTrain(ctx, repoID)
		if errors.Is(err, hubstore.ErrNotFound) {
			rt, err = hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModePatchOnly}, nil
		}
		if err != nil {
			t.Error(err)
			return
		}
		rt.DeployHold, rt.UpdatedBy, rt.UpdatedAt = true, "aaron", g.clk.now()
		if err := g.st.UpsertReleaseTrain(ctx, rt); err != nil {
			t.Error(err)
		}
	}
	waiting := false
	fs.set(func(fs *faultyStore) {
		fs.beforeTrainWrite = func() {
			if !mu.TryLock() {
				waiting = true // the controller holds the lock
				return
			}
			write()
			mu.Unlock()
		}
	})
	return func() {
		if waiting {
			mu.Lock()
			write()
			mu.Unlock()
		}
	}
}

// tickAnyway runs one controller pass a minute later, keeping its wakes and
// returning its error.
func tickAnyway(g *rcRig) error {
	g.clk.t = g.clk.t.Add(time.Minute)
	wakes, err := g.c.Tick(context.Background())
	g.wakes = append(g.wakes, wakes...)
	return err
}

// fixAndRetry lands the run's fix PR and drives the second attempt to its
// soak.
func fixAndRetry(t *testing.T, g *rcRig, runID string) {
	t.Helper()
	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 11, Title: "fix(hub): finish acceptance runs", HeadRef: "fix/acceptance", BaseRef: "main",
		HeadSHA: rcItemSHA, Labels: []string{hubsupervisor.ReleaseFixLabelPrefix + runID}, ChecksState: "SUCCESS"}, "internal/acceptance/run.go")
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	g.f.setPR(repoID, 11, func(p *fakeRCPR) { p.merged = true })
	g.f.heads[repoID+"/main"] = rcMainSHA2
	g.f.setRuns(rcMainSHA2, github.WorkflowRun{DatabaseID: 901, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA2})
	g.f.releases["v0.16.1"] = &supervisorforge.ReleaseView{TagName: "v0.16.1", Assets: []supervisorforge.ReleaseAsset{{Name: "x"}}}
	g.until(t, runID, hubstore.ReleaseRunPreparing, 5)
	g.qualify(t, rcRelSHA2, "0.16.1")
	g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) {
		p.merged, p.closed = false, false
		p.pr.HeadSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	})
	g.f.onMerge = func(repo string, n int) {
		if repo == rcTevel && n == rcCompanion {
			g.rt.set("0.16.1", "boot-4", g.clk.now())
		}
	}
	g.until(t, runID, hubstore.ReleaseRunSoaking, 60)
}

func train(t *testing.T, g *rcRig) (hubstore.ReleaseTrain, string) {
	t.Helper()
	ctx := context.Background()
	rt, err := g.st.GetReleaseTrain(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	holdRun, err := g.st.GetReleaseTrainHoldRunID(ctx, repoID)
	if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatal(err)
	}
	return rt, holdRun
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A release run never takes over a person's hold or leaves a freeze behind
func TestReleaseControlNeverTakesOverAPersonsHoldWhenItsSoakFails(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)

	// Aaron holds the release during the soak, and then the soak fails.
	if err := g.st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModePatchOnly,
		ReleaseHold: true, HoldReason: "incident in progress", UpdatedBy: "aaron", UpdatedAt: g.clk.now()}); err != nil {
		t.Fatal(err)
	}
	soakFailed(t, g, run.RunID)
	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 5)

	rt, holdRun := train(t, g)
	if !rt.ReleaseHold || rt.UpdatedBy != "aaron" || rt.HoldReason != "incident in progress" || holdRun != "" {
		t.Fatalf("release train = %+v (hold_run_id %q), want Aaron's hold unchanged", rt, holdRun)
	}
	// A resume to retry does not make the hold the run's either.
	if _, err := g.c.Resume(ctx, run.RunID, true, adminActor); err != nil {
		t.Fatal(err)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 5)
	if rt, holdRun := train(t, g); !rt.ReleaseHold || rt.UpdatedBy != "aaron" || holdRun != "" {
		t.Fatalf("release train after the retry = %+v (hold_run_id %q), want Aaron's hold unchanged", rt, holdRun)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A release run never takes over a person's hold or leaves a freeze behind
func TestReleaseControlNeverErasesADeployHoldSetWhileItHoldsTheTrain(t *testing.T) {
	g := newRCRig(t, lotanControl)
	fs, mu := withFaults(t, g)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)

	apply := racePersonDeployHold(t, g, fs, mu)
	soakFailed(t, g, run.RunID)
	apply()
	if rt, holdRun := train(t, g); !rt.DeployHold || !rt.ReleaseHold || holdRun != run.RunID {
		t.Fatalf("release train = %+v (hold_run_id %q), want the person's deploy_hold next to the run's hold", rt, holdRun)
	}
}

// P2-4(b): Without an in-process mutex, a concurrent Aaron hold written between
// hub B's read and conditional write in liftRunHold triggers retry; hub B sees
// Aaron's hold and does not lift it.
func TestLiftRunHoldCrossProcessConflictDoesNotLiftPersonsHold(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	fs := &faultyStore{Store: g.st}
	g.ctlStore = fs
	g.lock = nil // intentionally nil to simulate two hub processes
	g.c = g.controller(t)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	if rt, holdRun := train(t, g); !rt.ReleaseHold || holdRun != run.RunID {
		t.Fatalf("train before cancel = %+v (hold_run_id %q), want run's hold", rt, holdRun)
	}

	// Between hub B's read of the train in liftRunHold and its conditional write,
	// hub A records Aaron's own release_hold (clearing hold_run_id).
	fs.set(func(s *faultyStore) {
		s.beforeTrainWrite = func() {
			if err := g.st.UpsertReleaseTrainRunHold(ctx, hubstore.ReleaseTrain{
				HubRepoID: repoID, Mode: hubstore.ModePatchOnly,
				ReleaseHold: true, HoldReason: "aaron took over hold",
				UpdatedBy: "aaron", UpdatedAt: g.clk.now().Add(time.Second),
			}, ""); err != nil {
				t.Errorf("concurrent Aaron hold write: %v", err)
			}
		}
	})
	if _, err := g.c.Cancel(ctx, run.RunID, adminActor); err != nil {
		t.Fatalf("Cancel: %v", err)
	}
	if _, err := g.c.Unfreeze(ctx, run.RunID, adminActor); err != nil {
		t.Fatalf("Unfreeze: %v", err)
	}
	rt, holdRun := train(t, g)
	if !rt.ReleaseHold || rt.UpdatedBy != "aaron" || rt.HoldReason != "aaron took over hold" || holdRun != "" {
		t.Fatalf("release train after unfreeze = %+v (hold_run_id %q), want Aaron's hold preserved", rt, holdRun)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A release run never takes over a person's hold or leaves a freeze behind
func TestReleaseControlNeverLeavesAFreezeBehind(t *testing.T) {
	g := newRCRig(t, lotanControl)
	fs, _ := withFaults(t, g)
	queueOtherPlan(t, g)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)

	// The hub stops while it handles the failed soak, before its fix step
	// is stored; the next pass handles the failure again.
	fs.set(func(fs *faultyStore) { fs.failFixStep = true })
	if _, err := g.c.FailSoak(context.Background(), run.RunID, "acceptance runs never finish", supActor); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		_ = tickAnyway(g)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	if p := g.plan(t, "plan-2"); p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("other plan = %s, want frozen behind the failed run", p.State)
	}
	fixAndRetry(t, g, run.RunID)

	// The thaw fails when the run finishes: the run is not recorded
	// released, so the next pass thaws it.
	fs.set(func(fs *faultyStore) { fs.failPlan = "plan-2" })
	var thawErr error
	for range 30 {
		if thawErr = tickAnyway(g); thawErr != nil {
			break
		}
	}
	if thawErr == nil || !strings.Contains(thawErr.Error(), "plan-2") {
		t.Fatalf("tick error = %v, want the failed thaw of plan-2", thawErr)
	}
	if got := g.run(t, run.RunID); got.State == hubstore.ReleaseRunReleased {
		t.Fatal("the run was recorded released while its frozen plan stayed frozen")
	}
	fs.set(func(fs *faultyStore) { fs.failPlan = "" })
	g.until(t, run.RunID, hubstore.ReleaseRunReleased, 3)
	if p := g.plan(t, "plan-2"); p.State != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("other plan = %s, want its earlier state back", p.State)
	}
	if rt, _ := train(t, g); rt.ReleaseHold {
		t.Fatal("the run's hold stayed after it released")
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A release run never takes over a person's hold or leaves a freeze behind
func TestReleaseControlUnfreezesACancelledRunOnlyForAPerson(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	fs, mu := withFaults(t, g)
	queueOtherPlan(t, g)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)

	if _, err := g.c.Unfreeze(ctx, run.RunID, adminActor); !errors.Is(err, hubsupervisor.ErrReleaseRunState) {
		t.Fatalf("unfreeze of a retrying run = %v, want ErrReleaseRunState: its freeze stays for the retry", err)
	}
	if _, err := g.c.Cancel(ctx, run.RunID, adminActor); err != nil {
		t.Fatal(err)
	}
	if p := g.plan(t, "plan-2"); p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("other plan after the cancel = %s, want still frozen", p.State)
	}
	if _, err := g.c.Unfreeze(ctx, run.RunID, supActor); !errors.Is(err, hubsupervisor.ErrReleaseRunState) {
		t.Fatalf("supervisor unfreeze = %v, want refused", err)
	}

	apply := racePersonDeployHold(t, g, fs, mu)
	if _, err := g.c.Unfreeze(ctx, run.RunID, adminActor); err != nil {
		t.Fatal(err)
	}
	apply()
	if p := g.plan(t, "plan-2"); p.State != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("other plan after the unfreeze = %s, want its earlier state back", p.State)
	}
	rt, holdRun := train(t, g)
	if rt.ReleaseHold || holdRun != "" || !rt.DeployHold {
		t.Fatalf("release train = %+v (hold_run_id %q), want the run's hold lifted and the person's deploy_hold kept", rt, holdRun)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A stopped release run always has a card
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Persisted release runs that survive restarts
func TestReleaseControlRaisesAStoppedRunsCardAgainAfterARestart(t *testing.T) {
	for _, tc := range []struct {
		name        string
		maxAttempts int
		state       string
		kind        string
	}{
		{"needs a human", 1, hubstore.ReleaseRunNeedsHuman, hubsupervisor.WakeReleaseNeedsHuman},
		{"frozen while it retries", 3, hubstore.ReleaseRunRetrying, hubsupervisor.WakeReleaseStepFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRCRig(t, lotanControl)
			g.pol.MaxAttempts = tc.maxAttempts
			run := g.attach(t)
			g.qualify(t, rcRelSHA, "0.16.0")
			soakFailed(t, g, run.RunID)
			g.until(t, run.RunID, tc.state, 10)
			raised := escalations(g, tc.kind)
			if len(raised) == 0 {
				t.Fatalf("wakes = %+v, want a %s escalation", g.wakes, tc.kind)
			}

			// The hub restarts before any supervisor received the wake.
			g.c, g.wakes = g.controller(t), nil
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			again := escalations(g, tc.kind)
			if len(again) == 0 || again[len(again)-1].DedupKey != raised[len(raised)-1].DedupKey {
				t.Fatalf("wakes after the restart = %+v, want %s raised again", g.wakes, raised[len(raised)-1].DedupKey)
			}
			// Once per start: the next pass does not repeat it.
			g.wakes = nil
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			if n := len(escalations(g, tc.kind)); n != 0 {
				t.Fatalf("wakes on the next pass = %+v, want none raised again", g.wakes)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A stopped release run always has a card
func TestReleaseControlRaisesAMissingReviewAgainAfterARestart(t *testing.T) {
	g := newRCRig(t, lotanControl)
	g.sides = &fakeSides{}
	g.c = g.controller(t)
	g.f.setPR(repoID, 10, func(p *fakeRCPR) { p.pr.ChecksState = "PENDING" })
	run := g.attach(t)
	g.until(t, run.RunID, hubstore.ReleaseRunMerging, 10)
	// A sync moves the head into a combined-change review nobody posts.
	const moved = "abababababababababababababababababababab"
	g.sides.share(moved)
	g.f.setPR(repoID, 10, func(p *fakeRCPR) { p.pr.HeadSHA, p.pr.ChecksState = moved, "SUCCESS" })
	var raised []supervisorflows.WakeException
	for range 60 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if raised = escalations(g, hubsupervisor.WakeReleaseNeedsHuman); len(raised) > 0 {
			break
		}
	}
	if len(raised) == 0 {
		t.Fatalf("wakes = %+v, want the missing review escalated", g.wakes)
	}

	// The hub restarts before any supervisor received the wake.
	g.c, g.wakes = g.controller(t), nil
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	again := escalations(g, hubsupervisor.WakeReleaseNeedsHuman)
	if len(again) != 1 || again[0].DedupKey != raised[len(raised)-1].DedupKey {
		t.Fatalf("wakes after the restart = %+v, want %s raised again once", g.wakes, raised[len(raised)-1].DedupKey)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A stopped release run always has a card
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A release run's escalations close once the run moves on
func TestReleaseControlDoesNotRaiseAResumedRunsCardAgainAfterARestart(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)
	// Aaron holds the release during the soak, and then the soak fails: the
	// run stops for him and stores its needs-human card.
	if err := g.st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModePatchOnly,
		ReleaseHold: true, HoldReason: "incident in progress", UpdatedBy: "aaron", UpdatedAt: g.clk.now()}); err != nil {
		t.Fatal(err)
	}
	soakFailed(t, g, run.RunID)
	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 5)
	if len(escalations(g, hubsupervisor.WakeReleaseNeedsHuman)) == 0 {
		t.Fatalf("wakes = %+v, want a needs-human escalation", g.wakes)
	}
	// Aaron lifts his hold and resumes the run to retry: it no longer needs him.
	if err := g.st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModePatchOnly,
		UpdatedBy: "aaron", UpdatedAt: g.clk.now()}); err != nil {
		t.Fatal(err)
	}
	if _, err := g.c.Resume(ctx, run.RunID, true, adminActor); err != nil {
		t.Fatal(err)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 5)

	// The hub restarts: the resumed run's stored card is not raised again.
	g.c, g.wakes = g.controller(t), nil
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if got := escalations(g, hubsupervisor.WakeReleaseNeedsHuman); len(got) != 0 {
		t.Fatalf("wakes after the restart = %+v, want the resumed run's needs-human card not raised again", got)
	}
}

func escalations(g *rcRig, kind string) []supervisorflows.WakeException {
	var out []supervisorflows.WakeException
	for _, w := range g.woke(kind) {
		if w.Severity == supervisorflows.WakeEscalate {
			out = append(out, w)
		}
	}
	return out
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A stopped release run always has a card
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
func TestReleaseControlStopsForAPersonWhenARolloutOrRollbackPRCannotMerge(t *testing.T) {
	stoppedBy := func(t *testing.T, g *rcRig, want string) {
		t.Helper()
		nh := escalations(g, hubsupervisor.WakeReleaseNeedsHuman)
		if len(nh) == 0 || !strings.Contains(nh[len(nh)-1].Summary, want) {
			t.Fatalf("needs-human wakes = %+v, want one saying %q", nh, want)
		}
	}
	t.Run("red rollout checks", func(t *testing.T) {
		g := newRCRig(t, lotanControl)
		g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.pr.ChecksState = "FAILURE" })
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 40)
		stoppedBy(t, g, "failed")
		if g.f.count("merge "+rcTevel) != 0 {
			t.Fatalf("calls = %v, want no rollout merged", g.f.calls)
		}
	})
	t.Run("rollout checks that never finish", func(t *testing.T) {
		g := newRCRig(t, lotanControl)
		g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.pr.ChecksState = "PENDING" })
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		g.until(t, run.RunID, hubstore.ReleaseRunRollingOut, 40)
		for range int(hubsupervisor.ReleaseMergeWaitTimeout/time.Minute) - 5 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
		}
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingOut {
			t.Fatalf("run = %s before the wait ran out, want still rolling out", got.State)
		}
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)
		stoppedBy(t, g, "did not merge within")
	})
	t.Run("red rollback checks", func(t *testing.T) {
		g := newRCRig(t, lotanControl)
		g.f.revertChecks = "FAILURE"
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		soakFailed(t, g, run.RunID)
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)
		stoppedBy(t, g, "rollback")
		if g.f.count("merge "+rcTevel+"#4001") != 0 {
			t.Fatalf("calls = %v, want the red rollback PR left unmerged", g.f.calls)
		}
	})
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A release run never takes over a person's hold or leaves a freeze behind
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A release run stops at once when a person cancels or resumes it
// P3-1: Cancelling a soaking run concurrently before/between freezeForRun and saveRun
// leaves no new release_hold and no newly frozen queued plans behind.
func TestReleaseControlCancelDuringFailureLeavesNoNewFreezeOrHold(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	fs, _ := withFaults(t, g)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)

	// Queue a second plan behind the soaking run.
	const otherPlan = "plan-queued"
	if _, err := g.st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: otherPlan, HubRepoID: repoID, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindPatch, TargetVersion: "0.17.0",
		State: hubstore.ReleasePlanAwaitingPlanApproval, CreatedAt: g.clk.now(), UpdatedAt: g.clk.now(),
	}); err != nil {
		t.Fatal(err)
	}

	// Trigger a soak failure, and cancel the run right between freezeForRun and saveRun.
	if _, err := g.c.FailSoak(ctx, run.RunID, "errors spiked", adminActor); err != nil {
		t.Fatal(err)
	}
	fs.set(func(s *faultyStore) {
		s.beforeRunUpdate = func() {
			// Cancel the run directly in the underlying store (as a concurrent admin cancel).
			if _, err := g.controller(t).Cancel(ctx, run.RunID, adminActor); err != nil {
				t.Errorf("concurrent cancel: %v", err)
			}
		}
	})
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)

	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunCancelled {
		t.Fatalf("run = %s, want cancelled", got.State)
	}
	if rt, err := g.st.GetReleaseTrain(ctx, repoID); err == nil && rt.ReleaseHold {
		t.Fatalf("release_train = %+v, want no release_hold left by cancelled run", rt)
	}
	if p := g.plan(t, otherPlan); p.State != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("queued plan state = %s, want awaiting_plan_approval (not frozen by cancelled run)", p.State)
	}
}
