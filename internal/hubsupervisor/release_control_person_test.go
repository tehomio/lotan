package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// A person's hold, freeze, ownership or rejection always wins over a
// release run: these tests set one at the moment the run is about to act.

// fakeItemRisk scores the planned pull requests as the hub does: only items
// with a pull request number get a score.
type fakeItemRisk map[int]string

func (f fakeItemRisk) ItemRisks(_ context.Context, _ hubstore.Repo, _ hubstore.ReleasePlan, c releasecontrol.Control) ([]releasecontrol.ItemRisk, error) {
	var out []releasecontrol.ItemRisk
	for _, it := range c.Items {
		if it.PR > 0 {
			out = append(out, releasecontrol.ItemRisk{PR: it.PR, RiskClass: f[it.PR]})
		}
	}
	return out, nil
}

func (g *rcRig) editPlan(t *testing.T, fn func(p *hubstore.ReleasePlan)) {
	t.Helper()
	p := g.plan(t, rcPlan)
	from := p.State
	fn(&p)
	p.UpdatedAt = g.clk.now()
	if err := g.st.UpdateReleasePlanIfState(context.Background(), p, from); err != nil {
		t.Fatal(err)
	}
}

func (g *rcRig) personHold(t *testing.T) {
	t.Helper()
	if err := g.st.UpsertReleaseTrain(context.Background(), hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModePatchOnly,
		ReleaseHold: true, HoldReason: "incident", UpdatedBy: "aaron", UpdatedAt: g.clk.now()}); err != nil {
		t.Fatal(err)
	}
}

func (g *rcRig) adminTakes(t *testing.T) {
	t.Helper()
	if _, err := g.st.SetReleaseOwner(context.Background(), hubstore.ReleaseOwnerUpdate{HubRepoID: repoID, OwnerRole: "admin", OwnerName: "aaron", Now: g.clk.now()}); err != nil {
		t.Fatal(err)
	}
}

func (g *rcRig) ticks(t *testing.T, n int) {
	t.Helper()
	for range n {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#The release control document is attached to a plan through the hub
// A patch plan's contents are bound without a person only when every item
// is in the plan, scores patch and carries no needs-human label; anything
// else opens the contents card.
func TestReleaseControlBindsAPatchPlanWithoutACardOnlyForItsOwnUnguardedPatchItems(t *testing.T) {
	for _, tc := range []struct {
		name, control, items string
		class                string
		labels               []string
		bound                bool
	}{
		{name: "planned patch item", control: `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`, items: `["#10"]`, class: hubstore.ReleaseTrainKindPatch, bound: true},
		{name: "item outside the plan", control: `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`, items: `["#12"]`, class: hubstore.ReleaseTrainKindPatch},
		{name: "item scoring above patch", control: `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`, items: `["#10"]`, class: hubstore.ReleaseTrainKindBatchable},
		{name: "item labeled needs-human", control: `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`, items: `["#10"]`, class: hubstore.ReleaseTrainKindPatch, labels: []string{"needs-human"}},
		{name: "epic-only item without a score", control: `{"items":[{"epic":"lotan-x1","coupling":"none"}],"databaseRollback":"proven"}`, items: `["lotan-x1"]`, class: hubstore.ReleaseTrainKindPatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			g := newRCRig(t, tc.control)
			g.pol.Fleet = false
			g.itemRisk = fakeItemRisk{10: tc.class}
			g.c = g.controller(t)
			g.f.setPR(repoID, 10, func(p *fakeRCPR) { p.pr.Labels = tc.labels })
			g.editPlan(t, func(p *hubstore.ReleasePlan) {
				p.Archetype, p.TrainKind, p.RequiresPlanApproval, p.ItemsJSON = string(releasecontrol.ArchetypeContinuousGitOps), hubstore.ReleaseTrainKindPatch, false, tc.items
			})
			got, err := g.c.AttachControl(ctx, repoID, rcPlan, []byte(tc.control), supActor)
			if err != nil {
				t.Fatal(err)
			}
			g.ticks(t, 2)

			cards, err := g.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: hubsupervisor.ReleaseControlApproveKind, Status: hubstore.ApprovalPending})
			if err != nil {
				t.Fatal(err)
			}
			if bound := g.run(t, got.Run.RunID).ControlDigest != ""; bound != tc.bound || (len(cards) == 0) != tc.bound {
				t.Fatalf("bound = %v with %d pending contents card(s), want bound %v and a card only when not", bound, len(cards), tc.bound)
			}
			if !tc.bound && g.f.count("merge") != 0 {
				t.Fatalf("calls = %v, want nothing merged without a person", g.f.calls)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#The release control document is attached to a plan through the hub
// A person's rejection of a patch plan's contents card stays final: lifting
// the label that opened the card does not bind the plan without a person.
func TestReleaseControlNeverBindsAPatchPlanWhoseContentsAPersonRejected(t *testing.T) {
	ctx := context.Background()
	control := `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`
	g := newRCRig(t, control)
	g.pol.Fleet = false
	g.itemRisk = fakeItemRisk{10: hubstore.ReleaseTrainKindPatch}
	g.c = g.controller(t)
	g.f.setPR(repoID, 10, func(p *fakeRCPR) { p.pr.Labels = []string{"needs-human"} })
	g.editPlan(t, func(p *hubstore.ReleasePlan) {
		p.Archetype, p.TrainKind, p.RequiresPlanApproval, p.ItemsJSON = string(releasecontrol.ArchetypeContinuousGitOps), hubstore.ReleaseTrainKindPatch, false, `["#10"]`
	})
	got, err := g.c.AttachControl(ctx, repoID, rcPlan, []byte(control), supActor)
	if err != nil {
		t.Fatal(err)
	}
	g.ticks(t, 2)
	cards, err := g.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: hubsupervisor.ReleaseControlApproveKind, Status: hubstore.ApprovalPending})
	if err != nil || len(cards) != 1 {
		t.Fatalf("pending contents cards = %d (%v), want 1", len(cards), err)
	}
	if err := g.st.ResolveApproval(ctx, hubstore.ApprovalDecision{ApprovalID: cards[0].ApprovalID, Status: hubstore.ApprovalRejected, DecidedBy: "aaron", Now: g.clk.now()}); err != nil {
		t.Fatal(err)
	}
	g.ticks(t, 2)
	g.f.setPR(repoID, 10, func(p *fakeRCPR) { p.pr.Labels = nil })
	g.ticks(t, 3)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.ticks(t, 40)
	if run := g.run(t, got.Run.RunID); run.ControlDigest != "" || g.f.count("merge") != 0 {
		t.Fatalf("run %s bound %q, calls = %v; want nothing bound or merged after the person rejected the contents", run.State, run.ControlDigest, g.f.calls)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A person's hold, freeze or ownership stops every release action
// @spec-drift-reviewed: lotan-cxpa7.25
// What a person decides while a run merges its planned pull requests is
// read again before the next merge: the run merges nothing more.
func TestReleaseControlMergesNoFurtherPlannedPRAfterAPersonSaysNo(t *testing.T) {
	for _, tc := range []struct {
		name   string
		decide func(g *rcRig, t *testing.T)
	}{
		{name: "release hold", decide: (*rcRig).personHold},
		{name: "admin takes the release", decide: (*rcRig).adminTakes},
		{name: "plan frozen", decide: func(g *rcRig, t *testing.T) {
			g.editPlan(t, func(p *hubstore.ReleasePlan) { p.State, p.FreezeReason = hubstore.ReleasePlanFrozen, "incident" })
		}},
		{name: "migration collision", decide: func(g *rcRig, t *testing.T) {
			g.editPlan(t, func(p *hubstore.ReleasePlan) { p.CollisionError = "migration 14 collides with main" })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRCRig(t, strings.Replace(lotanControl, `"items":[`, `"items":[{"pr":11,"coupling":"none"},`, 1))
			g.f.addPR(repoID, supervisorforge.PRSummary{Number: 11, Title: "fix(hub): widget", HeadRef: "fix/widget", BaseRef: "main",
				HeadSHA: rcItemSHA, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"}, "internal/hubserver/widget.go")
			onMerge := g.f.onMerge
			g.f.onMerge = func(repo string, n int) {
				if repo == repoID && n == 11 {
					tc.decide(g, t)
				}
				onMerge(repo, n)
			}
			g.attach(t)
			g.ticks(t, 5)
			if g.f.count("merge r1#11") != 1 || g.f.count("merge r1#10") != 0 {
				t.Fatalf("calls = %v, want #11 merged and #10 held after the person's decision", g.f.calls)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A person's hold, freeze or ownership stops every release action
// A person's release hold on the released repository, a frozen plan or an
// admin's ownership stops the rollout, an operator dispatch and the fleet
// update the run was about to make.
func TestReleaseControlDeploysNothingAfterAPersonSaysNo(t *testing.T) {
	freeze := func(g *rcRig, t *testing.T) {
		g.editPlan(t, func(p *hubstore.ReleasePlan) { p.State, p.FreezeReason = hubstore.ReleasePlanFrozen, "incident" })
	}
	for _, tc := range []struct {
		name, control string
		// at is when the person decides: "rollout" while the rollout waits
		// for its checks, "merged" right after the rollout merged, "soak"
		// once the run soaks.
		at       string
		decide   func(g *rcRig, t *testing.T)
		deployed func(g *rcRig) bool
	}{
		{name: "rollout under a release hold", at: "rollout", decide: (*rcRig).personHold,
			deployed: func(g *rcRig) bool { return g.f.count("merge "+rcTevel) > 0 }},
		{name: "rollout of a frozen plan", at: "rollout", decide: freeze,
			deployed: func(g *rcRig) bool { return g.f.count("merge "+rcTevel) > 0 }},
		{name: "rollout while an admin owns the release", at: "rollout", decide: (*rcRig).adminTakes,
			deployed: func(g *rcRig) bool { return g.f.count("merge "+rcTevel) > 0 }},
		{name: "operator step under a release hold", at: "merged", decide: (*rcRig).personHold,
			control:  strings.Replace(lotanControl, `"databaseRollback"`, `"operatorSteps":[{"target":"tf/vault-prod","after":"rollout"}],"databaseRollback"`, 1),
			deployed: func(g *rcRig) bool { return g.f.count("dispatch") > 0 }},
		{name: "fleet under a release hold", at: "soak", decide: (*rcRig).personHold,
			deployed: func(g *rcRig) bool { return len(g.fleet.targets()) > 0 }},
		{name: "fleet of a frozen plan", at: "soak", decide: freeze,
			deployed: func(g *rcRig) bool { return len(g.fleet.targets()) > 0 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			g := newRCRig(t, cmpOr(tc.control, lotanControl))
			run := g.attach(t)
			g.qualify(t, rcRelSHA, "0.16.0")
			switch tc.at {
			case "rollout":
				g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.pr.ChecksState = "PENDING" })
				g.until(t, run.RunID, hubstore.ReleaseRunRollingOut, 40)
				g.ticks(t, 2)
				tc.decide(g, t)
				g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.pr.ChecksState = "SUCCESS" })
			case "merged":
				onMerge := g.f.onMerge
				g.f.onMerge = func(repo string, n int) {
					onMerge(repo, n)
					if repo == rcTevel && n == rcCompanion {
						tc.decide(g, t)
					}
				}
			case "soak":
				g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)
				tc.decide(g, t)
			}
			g.ticks(t, 40)
			if tc.deployed(g) {
				t.Fatalf("calls = %v, fleet = %+v; want nothing deployed after the person's decision", g.f.calls, g.fleet.targets())
			}
		})
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A person's hold, freeze or ownership stops every release action
// An admin who took over to repair production by hand keeps the hub's
// revert out: the rollback waits, asks, and runs once the release returns.
func TestReleaseControlOpensNoRevertWhileAnAdminOwnsTheRelease(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)
	g.ticks(t, 1)
	g.adminTakes(t)
	if _, err := g.c.FailSoak(ctx, run.RunID, "aaron repairs production by hand", adminActor); err != nil {
		t.Fatal(err)
	}
	g.ticks(t, 5)
	if g.f.count("revert") != 0 || g.f.count("merge "+rcTevel+"#4001") != 0 {
		t.Fatalf("calls = %v, want no revert opened or merged while the release is owned", g.f.calls)
	}
	var d map[string]any
	_ = json.Unmarshal([]byte(g.steps(t, run.RunID, 1)["rollback"].DetailJSON), &d)
	if w, _ := d["waiting"].(string); !strings.Contains(w, "owned by aaron") {
		t.Fatalf("rollback detail = %v, want it waiting on the owner", d)
	}
	if len(g.woke(hubsupervisor.WakeReleaseNeedsHuman)) == 0 {
		t.Fatal("the waiting rollback did not escalate")
	}
	if err := g.st.DeleteReleaseOwner(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	if g.f.count("revert "+rcTevel) != 1 {
		t.Fatalf("calls = %v, want the revert opened once the release returned", g.f.calls)
	}
}
