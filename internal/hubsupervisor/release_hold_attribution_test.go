package hubsupervisor_test

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
)

// Whose hold it is (lotan-cxpa7.25 N4): the hub never mistakes a person's
// hold for its own, nor its run's hold for a person's.

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#The hub stores a run's hold in one write and keeps a person's hold theirs
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#A release run never takes over a person's hold or leaves a freeze behind
func TestRunHoldIsNeverStoredWithoutItsRun(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModeAcceptingCapabilities,
		LastMajorTag: "v1.3.0", UpdatedBy: "aaron", UpdatedAt: rpStart}); err != nil {
		t.Fatal(err)
	}
	if _, err := hubsupervisor.SetRunHold(ctx, runNamingFails{st}, repoID, "run-1", "soak failed", "", rpStart); err == nil {
		t.Fatal("SetRunHold succeeded though naming the run failed")
	}
	rt, err := st.GetReleaseTrain(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if rt.ReleaseHold {
		t.Fatalf("release train = %+v, want no hold stored without its run (it would read as a person's)", rt)
	}
	if id, err := st.GetReleaseTrainHoldRunID(ctx, repoID); err != nil || id != "" {
		t.Fatalf("hold_run_id = %q, %v; want none", id, err)
	}
}

// personsHold is the release hold Aaron sets by hand during a soak.
func personsHold(t *testing.T, st hubstore.Store) hubstore.ReleaseTrain {
	t.Helper()
	rt := hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModeAcceptingCapabilities, LastMajorTag: "v1.3.0",
		ReleaseHold: true, HoldReason: "incident in progress", UpdatedBy: "aaron", UpdatedAt: rpStart}
	if err := st.UpsertReleaseTrain(context.Background(), rt); err != nil {
		t.Fatal(err)
	}
	return rt
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#The hub stores a run's hold in one write and keeps a person's hold theirs
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#A release run never takes over a person's hold or leaves a freeze behind
func TestReleaseWatcherKeepsAPersonsHoldTheirs(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	personsHold(t, st)
	w := &hubsupervisor.ReleaseTrainWatcher{Store: st, Tags: fakeTags{repoID: "v1.4.0"}, Now: func() time.Time { return rpStart.Add(time.Minute) }}
	if _, err := w.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	rt, err := st.GetReleaseTrain(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if !rt.ReleaseHold || rt.HoldReason != "incident in progress" || rt.UpdatedBy != "aaron" || rt.LastMajorTag != "v1.4.0" || rt.Mode != hubstore.ModePatchOnly {
		t.Fatalf("release train = %+v, want patch-only at v1.4.0 with Aaron's hold unchanged", rt)
	}
	if held, err := hubsupervisor.SetRunHold(ctx, st, repoID, "run-1", "soak failed", "", rpStart.Add(2*time.Minute)); err != nil || held {
		t.Fatalf("SetRunHold after the watcher = %v, %v; want Aaron's hold left alone", held, err)
	}
	if id, err := st.GetReleaseTrainHoldRunID(ctx, repoID); err != nil || id != "" {
		t.Fatalf("hold_run_id = %q, %v; want none", id, err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#The hub stores a run's hold in one write and keeps a person's hold theirs
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#A release run never takes over a person's hold or leaves a freeze behind
func TestReleaseWatcherNeverErasesAHoldSetUnderTheReleaseStateLock(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModeAcceptingCapabilities,
		LastMajorTag: "v1.3.0", UpdatedBy: "aaron", UpdatedAt: rpStart}); err != nil {
		t.Fatal(err)
	}
	// Aaron holds the release-state lock while he sets deploy_hold; the
	// watcher gets the lock once his write is done.
	locked := 0
	w := &hubsupervisor.ReleaseTrainWatcher{Store: st, Tags: fakeTags{repoID: "v1.4.0"},
		Lock: func(hubRepoID string) func() {
			locked++
			rt, err := st.GetReleaseTrain(ctx, hubRepoID)
			if err != nil {
				t.Fatal(err)
			}
			rt.DeployHold, rt.HoldReason, rt.UpdatedBy = true, "cluster upgrade", "aaron"
			if err := st.UpsertReleaseTrain(ctx, rt); err != nil {
				t.Fatal(err)
			}
			return func() {}
		}}
	if _, err := w.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	rt, err := st.GetReleaseTrain(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if locked != 1 || !rt.DeployHold || rt.HoldReason != "cluster upgrade" || rt.UpdatedBy != "aaron" || rt.LastMajorTag != "v1.4.0" {
		t.Fatalf("release train = %+v (lock taken %d times), want Aaron's deploy_hold kept beside the new .0", rt, locked)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#The hub stores a run's hold in one write and keeps a person's hold theirs
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#A release run never takes over a person's hold or leaves a freeze behind
func TestADeployHoldDuringARollbackLeavesTheRunsHoldItsOwn(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	g.f.revertChecks = "PENDING"
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)
	g.ticks(t, 2)
	if g.f.count("revert "+rcTevel) != 1 || g.f.count("merge "+rcTevel+"#4001") != 0 {
		t.Fatalf("calls = %v, want the rollback PR opened and waiting for its checks", g.f.calls)
	}
	before, _ := train(t, g)
	runsHold := func(when string) {
		t.Helper()
		rt, holdRun := train(t, g)
		if !rt.ReleaseHold || holdRun != run.RunID || rt.UpdatedBy != hubstore.DefaultHubActor || rt.HoldReason != before.HoldReason {
			t.Fatalf("release train %s = %+v (hold_run_id %q), want the run's own hold", when, rt, holdRun)
		}
	}
	runsHold("before the deploy hold")

	// Aaron sets only deploy_hold through the holds route, then lifts it.
	base := g.hub(t)
	holds := base + "/api/v1/repos/" + repoID + "/release-train/holds"
	if code, body := rcCall(t, http.MethodPost, holds, rcAdminToken, `{"deployHold":true,"reason":"cluster upgrade"}`); code != http.StatusOK {
		t.Fatalf("deploy hold = %d %v", code, body)
	}
	if rt, _ := train(t, g); !rt.DeployHold {
		t.Fatalf("release train = %+v, want deploy_hold set", rt)
	}
	runsHold("with Aaron's deploy hold")
	g.ticks(t, 2)
	if code, body := rcCall(t, http.MethodPost, holds, rcAdminToken, `{"deployHold":false}`); code != http.StatusOK {
		t.Fatalf("deploy hold lift = %d %v", code, body)
	}
	runsHold("after Aaron lifted his deploy hold")
	audit, err := g.st.ListAudit(ctx, hubstore.AuditFilter{Action: "release_train.hold"})
	if err != nil || len(audit) != 2 || audit[0].ActorName == hubstore.DefaultHubActor || audit[1].ActorName == hubstore.DefaultHubActor {
		t.Fatalf("holds audit = %+v, %v; want both of Aaron's calls audited as his", audit, err)
	}

	// The rollback merges without anyone lifting release_hold.
	g.f.setPR(rcTevel, 4001, func(p *fakeRCPR) { p.pr.ChecksState = "SUCCESS" })
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	if n := g.f.count("merge " + rcTevel + "#4001"); n != 1 {
		t.Fatalf("calls = %v, want the rollback merged once", g.f.calls)
	}
	runsHold("after the rollback")
}

// fakePostDeployer is a minimal hubserver.PostDeployer whose rollback succeeds.
type fakePostDeployer struct{}

func (fakePostDeployer) ExecuteVerify(context.Context, hubdeploy.Request) (hubdeploy.Result, error) {
	return hubdeploy.Result{ExitCode: 0}, nil
}

func (fakePostDeployer) ExecuteRollback(context.Context, hubdeploy.Request) (hubdeploy.RollbackResult, error) {
	return hubdeploy.RollbackResult{RolledBack: true}, nil
}

func (fakePostDeployer) AdapterConfig(string) (hubdeploy.DeployAdapterConfig, bool) {
	return hubdeploy.DeployAdapterConfig{}, true
}

// P2-3(a): When Aaron already holds release_hold, PostDeploy.Rollback's
// setHolds keeps UpdatedBy == "aaron" so SetRunHold refuses to take it over.
func TestPostDeployRollbackKeepsPersonsHoldTheirs(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	personsHold(t, st)
	soak := hubstore.DeploySoak{
		SoakID: "soak-1", HubRepoID: repoID, Adapter: "prod",
		DeploySHA: shaB, PreviousSHA: shaA, Status: "soaking",
		StartedAt: rpStart, SoakEndsAt: rpStart.Add(time.Hour),
	}
	if err := st.UpsertDeploySoak(ctx, soak); err != nil {
		t.Fatal(err)
	}
	pd := hubserver.PostDeploy{
		Exec:  fakePostDeployer{},
		Store: st,
		Now:   func() time.Time { return rpStart.Add(time.Minute) },
	}
	if _, _, err := pd.Rollback(ctx, soak, "soak breached"); err != nil {
		t.Fatalf("PostDeploy.Rollback: %v", err)
	}
	rt, err := st.GetReleaseTrain(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if !rt.DeployHold || !rt.ReleaseHold || rt.UpdatedBy != "aaron" {
		t.Fatalf("release train after PostDeploy.Rollback = %+v, want both holds set with UpdatedBy == aaron", rt)
	}
	if held, err := hubsupervisor.SetRunHold(ctx, st, repoID, "run-1", "run soak failed", "", rpStart.Add(2*time.Minute)); err != nil || held {
		t.Fatalf("SetRunHold after PostDeploy.Rollback = %v, %v; want Aaron's hold left alone", held, err)
	}
	if id, err := st.GetReleaseTrainHoldRunID(ctx, repoID); err != nil || id != "" {
		t.Fatalf("hold_run_id = %q, %v; want empty", id, err)
	}
}

// P2-3(b): While a release run holds the train during rollback, Aaron calling
// POST /release-train/open and POST /release-train/holds {"patchOnly":true}
// leaves hold_run_id and hub UpdatedBy intact and does not stop the rollback.
func TestOpenWindowAndPatchOnlyDuringRollbackLeaveRunsHoldItsOwn(t *testing.T) {
	g := newRCRig(t, lotanControl)
	g.f.revertChecks = "PENDING"
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)
	g.ticks(t, 2)
	before, _ := train(t, g)
	runsHold := func(when string) {
		t.Helper()
		rt, holdRun := train(t, g)
		if !rt.ReleaseHold || holdRun != run.RunID || rt.UpdatedBy != hubstore.DefaultHubActor || rt.HoldReason != before.HoldReason {
			t.Fatalf("release train %s = %+v (hold_run_id %q), want the run's own hold", when, rt, holdRun)
		}
	}
	runsHold("before open/patchOnly")

	base := g.hub(t)
	if code, body := rcCall(t, http.MethodPost, base+"/api/v1/repos/"+repoID+"/release-train/open", rcAdminToken, `{"note":"open window"}`); code != http.StatusOK {
		t.Fatalf("open window = %d %v", code, body)
	}
	runsHold("after release-train/open")

	if code, body := rcCall(t, http.MethodPost, base+"/api/v1/repos/"+repoID+"/release-train/holds", rcAdminToken, `{"patchOnly":true,"reason":"manual patch only"}`); code != http.StatusOK {
		t.Fatalf("patchOnly = %d %v", code, body)
	}
	runsHold("after patchOnly:true")

	g.f.setPR(rcTevel, 4001, func(p *fakeRCPR) { p.pr.ChecksState = "SUCCESS" })
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	if n := g.f.count("merge " + rcTevel + "#4001"); n != 1 {
		t.Fatalf("calls = %v, want rollback merged once", g.f.calls)
	}
}

// P2-4(a): Without an in-process mutex, a concurrent Aaron hold written between
// hub B's read and conditional write in SetRunHold triggers retry; hub B sees
// Aaron's hold and returns held=false with Aaron's hold and empty hold_run_id.
func TestSetRunHoldCrossProcessConflictPreservesPersonsHold(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
		HubRepoID: repoID, Mode: hubstore.ModeAcceptingCapabilities,
		UpdatedBy: "aaron", UpdatedAt: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
	fs := &faultyStore{Store: st}
	fs.set(func(s *faultyStore) {
		s.beforeTrainWrite = func() {
			// Hub A writes Aaron's hold between Hub B's read and write.
			if err := st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{
				HubRepoID: repoID, Mode: hubstore.ModePatchOnly,
				ReleaseHold: true, HoldReason: "aaron incident",
				UpdatedBy: "aaron", UpdatedAt: rpStart.Add(time.Second),
			}); err != nil {
				t.Errorf("concurrent Aaron hold write: %v", err)
			}
		}
	})
	held, err := hubsupervisor.SetRunHold(ctx, fs, repoID, "run-1", "soak failed", "", rpStart.Add(2*time.Second))
	if err != nil {
		t.Fatalf("SetRunHold: %v", err)
	}
	if held {
		t.Fatal("SetRunHold = true, want false after concurrent Aaron hold")
	}
	rt, err := st.GetReleaseTrain(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	if !rt.ReleaseHold || rt.UpdatedBy != "aaron" || rt.HoldReason != "aaron incident" {
		t.Fatalf("release train = %+v, want Aaron's hold preserved", rt)
	}
	if id, err := st.GetReleaseTrainHoldRunID(ctx, repoID); err != nil || id != "" {
		t.Fatalf("hold_run_id = %q, %v; want empty", id, err)
	}
}
