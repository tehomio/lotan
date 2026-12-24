package hubsupervisor_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
)

// Whose hold it is (lotan-cxpa7.25 N4): the hub never mistakes a person's
// hold for its own, nor its run's hold for a person's.

// runNamingFails is a store on which every write that names a run in
// hold_run_id fails, as when the hub stops between writes.
type runNamingFails struct {
	hubstore.Store
}

var errNamingRun = errors.New("the hub stopped before it named the run")

func (s runNamingFails) SetReleaseTrainHoldRunID(context.Context, string, string) error {
	return errNamingRun
}

func (s runNamingFails) UpsertReleaseTrainRunHold(ctx context.Context, rt hubstore.ReleaseTrain, runID string) error {
	if runID != "" {
		return errNamingRun
	}
	return s.Store.UpsertReleaseTrainRunHold(ctx, rt, runID)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#A release run never takes over a person's hold or leaves a freeze behind
func TestRunHoldIsNeverStoredWithoutItsRun(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if _, err := hubsupervisor.SetRunHold(ctx, runNamingFails{st}, repoID, "run-1", "soak failed", "", rpStart); err == nil {
		t.Fatal("SetRunHold succeeded though naming the run failed")
	}
	rt, err := st.GetReleaseTrain(ctx, repoID)
	if errors.Is(err, hubstore.ErrNotFound) {
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	if rt.ReleaseHold {
		t.Fatalf("release train = %+v, want no hold stored without its run (it would read as a person's)", rt)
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
	if rt.UpdatedBy != "aaron" || rt.LastMajorTag != "v1.4.0" || rt.Mode != hubstore.ModePatchOnly {
		t.Fatalf("release train = %+v, want patch-only at v1.4.0 with Aaron still the hold's author", rt)
	}
	if held, err := hubsupervisor.SetRunHold(ctx, st, repoID, "run-1", "soak failed", "", rpStart.Add(2*time.Minute)); err != nil || held {
		t.Fatalf("SetRunHold after the watcher = %v, %v; want Aaron's hold left alone", held, err)
	}
	if id, err := st.GetReleaseTrainHoldRunID(ctx, repoID); err != nil || id != "" {
		t.Fatalf("hold_run_id = %q, %v; want none", id, err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#A release run never takes over a person's hold or leaves a freeze behind
func TestReleaseWatcherLeavesAHandSetHoldAsItWas(t *testing.T) {
	for _, tc := range []struct {
		name string
		rt   hubstore.ReleaseTrain
	}{
		{name: "release hold", rt: hubstore.ReleaseTrain{ReleaseHold: true, HoldReason: "incident in progress"}},
		{name: "deploy hold", rt: hubstore.ReleaseTrain{DeployHold: true, HoldReason: "cluster upgrade"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			st := newStore(t)
			want := tc.rt
			want.HubRepoID, want.Mode, want.LastMajorTag, want.UpdatedBy, want.UpdatedAt = repoID, hubstore.ModeAcceptingCapabilities, "v1.3.0", "aaron", rpStart
			if err := st.UpsertReleaseTrain(ctx, want); err != nil {
				t.Fatal(err)
			}
			w := &hubsupervisor.ReleaseTrainWatcher{Store: st, Tags: fakeTags{repoID: "v1.4.0"}, Audit: st}
			if _, err := w.Tick(ctx); err != nil {
				t.Fatal(err)
			}
			rt, err := st.GetReleaseTrain(ctx, repoID)
			if err != nil {
				t.Fatal(err)
			}
			if rt.ReleaseHold != want.ReleaseHold || rt.DeployHold != want.DeployHold || rt.HoldReason != want.HoldReason || rt.UpdatedBy != "aaron" {
				t.Fatalf("release train = %+v, want the hand-set hold of %+v unchanged", rt, want)
			}
			if rt.Mode != hubstore.ModePatchOnly || rt.LastMajorTag != "v1.4.0" {
				t.Fatalf("release train = %+v, want patch-only at v1.4.0", rt)
			}
		})
	}
}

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
	runsHold := func(when string) {
		t.Helper()
		rt, holdRun := train(t, g)
		if !rt.ReleaseHold || holdRun != run.RunID || rt.UpdatedBy != hubstore.DefaultHubActor {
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
	if strings.Contains(g.steps(t, run.RunID, 1)["rollback"].DetailJSON, "release_hold is set") {
		t.Fatalf("rollback detail = %s, want it never stopped by the run's own hold", g.steps(t, run.RunID, 1)["rollback"].DetailJSON)
	}
}
