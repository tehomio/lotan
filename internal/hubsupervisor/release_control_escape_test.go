package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
)

// An admin always has a way out (lotan-cxpa7.25): whatever state a release
// run, its plan, the release train, a colliding plan and the release owner
// are in, an admin leaves it through the hub's own routes alone. The run
// ends released or cancelled, no plan stays frozen, no hold the admin did
// not set stays, and no admin call is refused.

// Dimensions of the escape table.
const (
	escHoldNone          = "no hold"
	escHoldPersonRelease = "person's release_hold"
	escHoldPersonDeploy  = "person's deploy_hold"
	escHoldRun           = "run's own hold"

	escFreezeNone     = "no freeze"
	escFreezeOwnPlan  = "own plan frozen"
	escFreezeOtherRun = "other plan frozen by the run"

	escCollisionNone   = "no collision"
	escCollisionOpen   = "open colliding plan"
	escCollisionFrozen = "frozen colliding plan"

	escOwnerNone  = "supervisor owns"
	escOwnerAdmin = "admin owns"
)

type escapeCell struct {
	state                              releasecontrol.RunState
	hold, freeze, collision, ownership string
}

func (c escapeCell) name() string {
	return fmt.Sprintf("%s/%s/%s/%s/%s", c.state, c.hold, c.freeze, c.collision, c.ownership)
}

const (
	escRun       = "rr-escape"
	escOther     = "plan-3"
	escColliding = "plan-2"
)

// escapeStore is newStore for one cell, copied from a store migrated once:
// a thousand cells each migrating their own database would make the table
// slow, under the race detector above all.
func escapeStore(t *testing.T, template func() (string, error)) hubstore.Store {
	t.Helper()
	src, err := template()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "hub.sqlite")
	if err := os.WriteFile(dst, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := hubstore.Open(context.Background(), hubstore.Config{DSN: dst})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// seedEscapeCell stores the cell: the run (with a fix step recording what
// it froze when it froze anything), its plan, the train, the colliding plan
// with its pending plan card, and the release owner. It returns the
// colliding plan's card, "" when there is none.
func seedEscapeCell(t *testing.T, g *rcRig, c escapeCell) (card string) {
	t.Helper()
	ctx := context.Background()
	now := g.clk.now()
	putPlan := func(p hubstore.ReleasePlan) {
		t.Helper()
		p.HubRepoID, p.Archetype, p.TrainKind = repoID, string(releasecontrol.ArchetypeVersionedArtifact), hubstore.ReleaseTrainKindBatchable
		p.CreatedAt, p.UpdatedAt = now, now
		if _, err := g.st.PutReleasePlan(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	runFroze := "release run " + escRun + " failed after its rollout: soak failed"

	own := g.plan(t, rcPlan)
	switch {
	case c.freeze == escFreezeOwnPlan:
		own.State, own.FreezeReason = hubstore.ReleasePlanFrozen, "supervisor: error budget burning"
	case c.state == releasecontrol.StateReleased:
		own.State = hubstore.ReleasePlanReleased
	}
	own.UpdatedAt = now
	if err := g.st.UpdateReleasePlanIfState(ctx, own, hubstore.ReleasePlanActive); err != nil {
		t.Fatal(err)
	}
	if _, err := g.st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
		RunID: escRun, PlanID: rcPlan, HubRepoID: repoID, Attempt: 1, State: string(c.state),
		ControlJSON: g.control, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	var frozen []map[string]string
	if c.freeze == escFreezeOtherRun {
		putPlan(hubstore.ReleasePlan{PlanID: escOther, State: hubstore.ReleasePlanFrozen, FreezeReason: runFroze})
		frozen = append(frozen, map[string]string{"plan_id": escOther, "from": hubstore.ReleasePlanAwaitingPlanApproval})
	}
	switch c.collision {
	case escCollisionOpen:
		putPlan(hubstore.ReleasePlan{PlanID: escColliding, State: hubstore.ReleasePlanAwaitingPlanApproval, CollisionError: "migration 14 collides with plan-1"})
	case escCollisionFrozen:
		putPlan(hubstore.ReleasePlan{PlanID: escColliding, State: hubstore.ReleasePlanFrozen, FreezeReason: runFroze, CollisionError: "migration 14 collides with plan-1"})
		frozen = append(frozen, map[string]string{"plan_id": escColliding, "from": hubstore.ReleasePlanAwaitingPlanApproval})
	}
	if c.collision != escCollisionNone {
		details, _ := json.Marshal(releaseplan.PlanApprovalDetails{Repo: repoID, PlanID: escColliding, TrainKind: releaseplan.TrainBatchable})
		a, err := g.st.PutApproval(ctx, hubstore.Approval{HubRepoID: repoID, Kind: releaseplan.PlanApproveKind, TargetRef: escColliding,
			Summary: "approve plan-2", DetailsJSON: string(details), CreatedAt: now})
		if err != nil {
			t.Fatal(err)
		}
		card = a.ApprovalID
	}
	if len(frozen) > 0 {
		detail, _ := json.Marshal(map[string]any{"frozen_plans": frozen})
		if _, err := g.st.CreateReleaseStep(ctx, hubstore.ReleaseStep{RunID: escRun, Attempt: 1, Seq: 100, Kind: "fix",
			TargetRepo: repoID, Status: hubstore.ReleaseStepRunning, DetailJSON: string(detail), CreatedAt: now, UpdatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}

	rt := hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModePatchOnly, HoldReason: "incident in progress", UpdatedBy: "carol", UpdatedAt: now}
	holdRun := ""
	switch c.hold {
	case escHoldPersonRelease:
		rt.ReleaseHold = true
	case escHoldPersonDeploy:
		rt.DeployHold = true
	case escHoldRun:
		rt.ReleaseHold, rt.HoldReason, rt.UpdatedBy, holdRun = true, runFroze, hubstore.DefaultHubActor, escRun
	}
	if c.hold != escHoldNone {
		if err := g.st.UpsertReleaseTrainRunHold(ctx, rt, holdRun); err != nil {
			t.Fatal(err)
		}
	}
	if c.ownership == escOwnerAdmin {
		// Another admin owns the release: the acting admin is warned, never
		// refused.
		if _, err := g.st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{HubRepoID: repoID, OwnerRole: "admin", OwnerName: "bob", Now: now}); err != nil {
			t.Fatal(err)
		}
	}
	return card
}

// openRuns are the repository's release runs that have not ended.
func openRuns(t *testing.T, g *rcRig) []hubstore.ReleaseRun {
	t.Helper()
	runs, err := g.st.ListReleaseRuns(context.Background(), hubstore.ReleaseRunFilter{HubRepoID: repoID})
	if err != nil {
		t.Fatal(err)
	}
	return slices.DeleteFunc(runs, func(r hubstore.ReleaseRun) bool { return releasecontrol.RunState(r.State).Terminal() })
}

// escape is what an admin does to leave the cell, through the hub's routes
// only, reading what the hub shows: the run, the train, the plans, the
// owner.
func escape(t *testing.T, g *rcRig, base, card string) {
	t.Helper()
	ctx := context.Background()
	repoURL := base + "/api/v1/repos/" + repoID
	call := func(method, url, body string) {
		t.Helper()
		if code, out := rcCall(t, method, url, rcAdminToken, body); code != http.StatusOK {
			t.Fatalf("%s %s = %d %v, want the admin's call accepted", method, url, code, out)
		}
	}

	// A person's hold is lifted by hand; the run's own hold is the run's
	// to lift (its unfreeze below).
	rt, err := g.st.GetReleaseTrain(ctx, repoID)
	if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatal(err)
	}
	holdRun, err := g.st.GetReleaseTrainHoldRunID(ctx, repoID)
	if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
		t.Fatal(err)
	}
	if rt.DeployHold || (rt.ReleaseHold && holdRun == "") {
		call(http.MethodPost, repoURL+"/release-train/holds", `{"releaseHold":false,"deployHold":false,"reason":"incident over"}`)
	}

	// Every run that has not ended is cancelled (a run attached after the
	// seeded one ended included); the seeded run's freeze is then undone.
	for _, run := range openRuns(t, g) {
		call(http.MethodPost, repoURL+"/release-runs/"+run.RunID+"/cancel", `{"note":"leaving the release"}`)
	}
	call(http.MethodPost, repoURL+"/release-runs/"+escRun+"/unfreeze", `{"note":"undo the run's freeze"}`)

	plans, err := g.st.ListReleasePlans(ctx, hubstore.ReleasePlanFilter{HubRepoID: repoID, States: []string{hubstore.ReleasePlanFrozen}})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plans {
		call(http.MethodPost, repoURL+"/release-plans/"+p.PlanID+"/unfreeze", `{"reason":"admin's way out"}`)
	}
	if card != "" {
		if p := g.plan(t, escColliding); slices.Contains([]string{hubstore.ReleasePlanDraft, hubstore.ReleasePlanAwaitingPlanApproval}, p.State) {
			call(http.MethodPost, base+"/api/v1/approvals/"+card+"/decide", `{"decision":"reject","note":"collides with plan-1"}`)
		}
	}
	if _, err := g.st.GetReleaseOwner(ctx, repoID); err == nil {
		call(http.MethodDelete, repoURL+"/release-owner", "")
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#An admin can always leave a release run, plan or freeze
// Every stored run state crossed with every hold, freeze, collision and
// owner: the admin leaves each through the hub's routes, and the hub's
// next passes bring nothing back.
func TestReleaseControlAdminAlwaysHasAWayOut(t *testing.T) {
	holds := []string{escHoldNone, escHoldPersonRelease, escHoldPersonDeploy, escHoldRun}
	freezes := []string{escFreezeNone, escFreezeOwnPlan, escFreezeOtherRun}
	collisions := []string{escCollisionNone, escCollisionOpen, escCollisionFrozen}
	owners := []string{escOwnerNone, escOwnerAdmin}
	var cells []escapeCell
	for _, st := range releasecontrol.RunStates {
		for _, h := range holds {
			for _, f := range freezes {
				for _, col := range collisions {
					for _, o := range owners {
						cells = append(cells, escapeCell{state: st, hold: h, freeze: f, collision: col, ownership: o})
					}
				}
			}
		}
	}
	if !slices.Contains(releasecontrol.RunStates, releasecontrol.StateFixing) {
		t.Fatal("the table must cover every stored run state, fixing included")
	}
	dir := t.TempDir()
	template := sync.OnceValues(func() (string, error) {
		path := filepath.Join(dir, "hub.sqlite")
		st, err := hubstore.Open(context.Background(), hubstore.Config{DSN: path})
		if err != nil {
			return "", err
		}
		if err := st.UpsertRepo(context.Background(), hubstore.Repo{HubRepoID: repoID, RepoName: repoID}); err != nil {
			_ = st.Close()
			return "", err
		}
		return path, st.Close()
	})
	for _, c := range cells {
		t.Run(c.name(), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			g := newRCRigOn(t, escapeStore(t, template), lotanControl)
			card := seedEscapeCell(t, g, c)
			base := g.hub(t)
			// The hub has seen the cell, and the supervisor attaches the
			// plan's contents again: a plan has at most one run that has
			// not ended, so nothing new appears to escape from.
			for range 2 {
				_ = tickAnyway(g)
			}
			// Contents differing from the seeded ones, so a refusal is the
			// fixing guard and not the unchanged-contents no-op.
			changed := strings.Replace(g.control, `"databaseRollback"`, `"soakMinutes":30,"databaseRollback"`, 1)
			_, err := g.c.AttachControl(ctx, repoID, rcPlan, []byte(changed), supActor)
			if c.state == releasecontrol.StateFixing && c.freeze != escFreezeOwnPlan && c.ownership == escOwnerNone {
				if !errors.Is(err, hubsupervisor.ErrReleaseRunState) {
					t.Errorf("AttachControl on a fixing run = %v, want ErrReleaseRunState", err)
				}
				if run := g.run(t, escRun); run.State != string(releasecontrol.StateFixing) || run.ControlJSON != g.control {
					t.Errorf("fixing run after a refused attach = %s with contents %s, want fixing with the seeded contents", run.State, run.ControlJSON)
				}
			}
			if open := openRuns(t, g); !c.state.Terminal() && (len(open) != 1 || open[0].RunID != escRun) {
				t.Errorf("runs of plan %s not ended = %+v, want only %s while it is %s", rcPlan, open, escRun, c.state)
			}

			escape(t, g, base, card)
			g.ticks(t, 3)

			for _, run := range openRuns(t, g) {
				t.Errorf("run %s = %s, want released or cancelled", run.RunID, run.State)
			}
			frozen, err := g.st.ListReleasePlans(ctx, hubstore.ReleasePlanFilter{HubRepoID: repoID, States: []string{hubstore.ReleasePlanFrozen}})
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range frozen {
				t.Errorf("plan %s is still frozen (%q)", p.PlanID, p.FreezeReason)
			}
			rt, err := g.st.GetReleaseTrain(ctx, repoID)
			if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
				t.Fatal(err)
			}
			holdRun, err := g.st.GetReleaseTrainHoldRunID(ctx, repoID)
			if err != nil && !errors.Is(err, hubstore.ErrNotFound) {
				t.Fatal(err)
			}
			if rt.ReleaseHold || rt.DeployHold || holdRun != "" {
				t.Errorf("release train = %+v (hold_run_id %q), want no hold left that the admin did not set", rt, holdRun)
			}
			if c.collision != escCollisionNone {
				if p := g.plan(t, escColliding); p.State != hubstore.ReleasePlanCancelled {
					t.Errorf("colliding plan = %s, want cancelled by the admin's rejection", p.State)
				}
			}
		})
	}
}
