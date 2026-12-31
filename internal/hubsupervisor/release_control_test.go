package hubsupervisor_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
	"github.com/tehomio/lotan/internal/releasesoak"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

const (
	rcTevel     = "tehomio/tevel"
	rcFile      = "infra/lotan-server/helmrelease.yaml"
	rcMarker    = "flux-system:lotan-server:tag"
	rcPlan      = "plan-1"
	rcItemSHA   = "1111111111111111111111111111111111111111"
	rcMainSHA   = "2222222222222222222222222222222222222222"
	rcRelSHA    = "3333333333333333333333333333333333333333"
	rcFluxHead  = "4444444444444444444444444444444444444444"
	rcFluxBase  = "5555555555555555555555555555555555555555"
	rcRelSHA2   = "6666666666666666666666666666666666666666"
	rcMainSHA2  = "7777777777777777777777777777777777777777"
	rcCompanion = 3598
	rcFluxPR    = 3597
)

var (
	adminActor = hubsupervisor.ReleaseActor{Role: releaseplan.ActorAdmin, Name: "aaron"}
	supActor   = hubsupervisor.ReleaseActor{Role: releaseplan.ActorSupervisor, Name: "sup"}
)

func markerLine(tag string) string {
	return `      tag: "` + tag + `" # {"$imagepolicy": "` + rcMarker + `"}`
}

// rcRig is one hub (real store) with a release-controlled versioned-artifact
// repository, its GitOps rollout repository and a fake GitHub.
type rcRig struct {
	st      hubstore.Store
	f       *fakeRCForge
	clk     *clock
	rt      *fakeRuntime
	fleet   *fakeFleet
	pol     hubsupervisor.ReleaseControlRepoPolicy
	c       *hubsupervisor.ReleaseController
	control string
	wakes   []supervisorflows.WakeException
	// sides, when set, answers the combined-change review rule.
	sides *fakeSides
	// itemRisk, when set, scores the planned pull requests.
	itemRisk hubsupervisor.ReleaseItemRisk
	// holdPushes is release_hold as the store read at each
	// DeployHoldChanged call.
	holdPushes []bool
	// ctlStore, when set, is the store the controller uses (a wrapper of
	// st); lock is its LockReleaseState.
	ctlStore hubstore.Store
	lock     func(hubRepoID string) func()
	// clientVersions, when set, is the dispatcher the controller applies a
	// plan's minClientVersion to.
	clientVersions hubsupervisor.ReleaseClientVersions
	// fixBeads, when set, files and drains conflict and review fix beads.
	fixBeads *hubsupervisor.ReleaseFixBeads
}

func newRCRig(t *testing.T, control string) *rcRig {
	t.Helper()
	return newRCRigOn(t, newStore(t), control)
}

// newRCRigOn is newRCRig over the store st (newStore's repository).
func newRCRigOn(t *testing.T, st hubstore.Store, control string) *rcRig {
	t.Helper()
	ctx := context.Background()
	g := &rcRig{st: st, f: newFakeRCForge(), clk: &clock{t: rpStart}, rt: &fakeRuntime{}, fleet: &fakeFleet{}, control: control}
	g.rt.set("0.15.0", "boot-1", rpStart.Add(-time.Hour))
	g.pol = hubsupervisor.ReleaseControlRepoPolicy{
		Enabled: true, SoakMinutes: 15, GatePaths: []string{".github/workflows/**"},
		RolloutRepo: rcTevel, RolloutFile: rcFile, RolloutMarker: rcMarker, Fleet: true,
		OperatorTargets: map[string]hubsupervisor.ReleaseOperatorTarget{
			"tf/vault-prod": {Repo: rcTevel, Workflow: "release_tf_vault_prod.yml"},
			"prod/moloch":   {Repo: rcTevel},
		},
		Soak: releasesoak.Sources{Health: g.rt, Restarts: g.rt, LogRate: quietSignals{}, Clients: quietSignals{},
			Drains: quietSignals{}, StuckWork: quietSignals{}, Alerts: quietSignals{}},
	}
	if _, err := g.st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: rcPlan, HubRepoID: repoID, Archetype: string(releasecontrol.ArchetypeVersionedArtifact), TrainKind: hubstore.ReleaseTrainKindBatchable,
		State: hubstore.ReleasePlanActive, TargetVersion: "0.16.0", RequiresPlanApproval: true, CreatedAt: rpStart, UpdatedAt: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
	// The planned capability PR, main's CI, the release and the rollout
	// repository: the settings companion and Flux's tag-only PR.
	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 10, Title: "feat(hub): widget", HeadRef: "epic/lotan-x1", BaseRef: "main",
		HeadSHA: rcItemSHA, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"}, "internal/hubserver/widget.go")
	g.f.heads[repoID+"/main"] = rcMainSHA
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA})
	g.f.releases["v0.16.0"] = &supervisorforge.ReleaseView{TagName: "v0.16.0", Assets: []supervisorforge.ReleaseAsset{{Name: "lotan-linux-amd64"}}}
	g.f.addPR(rcTevel, supervisorforge.PRSummary{Number: rcCompanion, Title: "feat(lotan): acceptance settings", HeadRef: "lotan-settings", BaseRef: "main",
		HeadSHA: "8888888888888888888888888888888888888888", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"}, rcFile)
	g.f.putFile(rcTevel, "lotan-settings", rcFile, "spec:\n"+markerLine("v0.15.0")+"\n      acceptance: required\n")
	g.f.addPR(rcTevel, supervisorforge.PRSummary{Number: rcFluxPR, Title: "chore: update lotan-server", HeadRef: "flux-image-updates", BaseRef: "main",
		HeadSHA: rcFluxHead, BaseSHA: rcFluxBase, Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"}, rcFile)
	g.f.putFile(rcTevel, rcFluxHead, rcFile, "spec:\n"+markerLine("v0.16.0")+"\n")
	g.f.putFile(rcTevel, rcFluxBase, rcFile, "spec:\n"+markerLine("v0.15.0")+"\n")
	// Merging the rollout makes Flux replace the hub with the new version.
	g.f.onMerge = func(repo string, n int) {
		if repo == rcTevel && n == rcCompanion {
			g.rt.set("0.16.0", "boot-2", g.clk.now())
		}
		if repo == rcTevel && n > 4000 {
			g.rt.set("0.15.0", "boot-3", g.clk.now())
		}
	}
	g.c = g.controller(t)
	return g
}

// controller builds a controller over the rig; a second one is a restarted
// server.
func (g *rcRig) controller(t *testing.T) *hubsupervisor.ReleaseController {
	t.Helper()
	store := g.st
	if g.ctlStore != nil {
		store = g.ctlStore
	}
	o := hubsupervisor.ReleaseControllerOptions{
		Store: store, Forge: g.f, LockReleaseState: g.lock, Policy: func(hubstore.Repo) hubsupervisor.ReleaseControlRepoPolicy { return g.pol },
		Pipeline: &hubsupervisor.ReleasePipelineManager{Store: g.st, Now: g.clk.now,
			Policy: func(hubstore.Repo) hubsupervisor.ReleasePipelineRepoPolicy { return pipelinePolicy() }},
		Runtime: g.rt, Fleet: g.fleet, Reverter: noReverter{}, InstanceID: "hub-a", Now: g.clk.now,
		DeployHoldChanged: func(ctx context.Context, hubRepoID string) {
			rt, err := g.st.GetReleaseTrain(ctx, hubRepoID)
			if err != nil || hubRepoID != repoID {
				t.Errorf("deploy hold pushed for %q: %+v, %v", hubRepoID, rt, err)
			}
			g.holdPushes = append(g.holdPushes, rt.ReleaseHold)
		},
	}
	if g.clientVersions != nil {
		o.ClientVersions = g.clientVersions
	}
	if g.fixBeads != nil {
		o.FixBeads = g.fixBeads
	}
	if g.sides != nil {
		o.Sides = g.sides
	}
	if g.itemRisk != nil {
		o.ItemRisk = g.itemRisk
	}
	c, err := hubsupervisor.NewReleaseController(o)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// attach stores the control document and approves its contents card.
func (g *rcRig) attach(t *testing.T) hubstore.ReleaseRun {
	t.Helper()
	ctx := context.Background()
	got, err := g.c.AttachControl(ctx, repoID, rcPlan, []byte(g.control), supActor)
	if err != nil {
		t.Fatal(err)
	}
	run := got.Run
	g.tick(t)
	cards, err := g.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: hubsupervisor.ReleaseControlApproveKind, Status: hubstore.ApprovalPending})
	if err != nil || len(cards) != 1 {
		t.Fatalf("contents cards = %v, %v; want one pending card", cards, err)
	}
	g.approve(t, cards[0].ApprovalID)
	g.tick(t)
	if got := g.run(t, run.RunID); got.ControlDigest == "" {
		t.Fatal("the approved contents card did not bind the run's digest")
	}
	return run
}

func (g *rcRig) approve(t *testing.T, id string) {
	t.Helper()
	if err := g.st.ResolveApproval(context.Background(), hubstore.ApprovalDecision{ApprovalID: id, Status: hubstore.ApprovalApproved, DecidedBy: "aaron", Now: g.clk.now()}); err != nil {
		t.Fatal(err)
	}
}

func (g *rcRig) tick(t *testing.T) {
	t.Helper()
	wakes, err := g.c.Tick(context.Background())
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	g.wakes = append(g.wakes, wakes...)
}

func (g *rcRig) run(t *testing.T, id string) hubstore.ReleaseRun {
	t.Helper()
	run, err := g.st.GetReleaseRun(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// until ticks a minute at a time until the run reaches state.
func (g *rcRig) until(t *testing.T, id, state string, maxTicks int) hubstore.ReleaseRun {
	t.Helper()
	for range maxTicks {
		if run := g.run(t, id); run.State == state {
			return run
		}
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	run := g.run(t, id)
	if run.State != state {
		steps, _ := g.st.ListReleaseSteps(context.Background(), id, run.Attempt)
		t.Fatalf("run is %s after %d ticks, want %s; steps %+v", run.State, maxTicks, state, steps)
	}
	return run
}

// qualify records what lotan-xc5p6's pipeline records for a qualified,
// promoted and released head: the passing qualification, the promoting
// plan and the released Release Please PR.
func (g *rcRig) qualify(t *testing.T, head, version string) {
	t.Helper()
	ctx := context.Background()
	done := g.clk.now()
	if _, err := g.st.UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
		QualID: "q-" + head[:6], HubRepoID: repoID, PlanID: rcPlan, HeadSHA: head, Status: hubstore.ReleaseQualPassed,
		StartedAt: done, CompletedAt: &done, UpdatedAt: done,
	}); err != nil {
		t.Fatal(err)
	}
	p, err := g.st.GetReleasePlan(ctx, rcPlan)
	if err != nil {
		t.Fatal(err)
	}
	from := p.State
	p.State, p.RCHeadSHA, p.UpdatedAt = hubstore.ReleasePlanPromoting, head, done
	if err := g.st.UpdateReleasePlanIfState(ctx, p, from); err != nil {
		t.Fatal(err)
	}
	if err := g.st.UpsertReleasePR(ctx, hubstore.ReleasePR{
		HubRepoID: repoID, PRNumber: 77, HeadRef: "release-please--branches--main", HeadSHA: head, Version: version,
		State: hubstore.ReleasePRReleased, BumpKind: hubstore.ReleasePRBumpMinor, FirstSeenAt: done, UpdatedAt: done,
	}); err != nil {
		t.Fatal(err)
	}
}

func (g *rcRig) steps(t *testing.T, id string, attempt int) map[string]hubstore.ReleaseStep {
	t.Helper()
	rows, err := g.st.ListReleaseSteps(context.Background(), id, attempt)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]hubstore.ReleaseStep{}
	for _, r := range rows {
		key := r.Kind
		if r.Kind == string(releasecontrol.StepOperator) {
			var d struct {
				Target string `json:"target"`
			}
			_ = json.Unmarshal([]byte(r.DetailJSON), &d)
			key += ":" + d.Target
		}
		out[key] = r
	}
	return out
}

func (g *rcRig) woke(kind string) []supervisorflows.WakeException {
	var out []supervisorflows.WakeException
	for _, w := range g.wakes {
		if w.Kind == kind {
			out = append(out, w)
		}
	}
	return out
}

func (g *rcRig) plan(t *testing.T, id string) hubstore.ReleasePlan {
	t.Helper()
	p, err := g.st.GetReleasePlan(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

const lotanControl = `{"items":[{"pr":10,"epic":"lotan-x1","coupling":"companion"}],
 "companions":[{"repo":"tehomio/tevel","pr":3598,"kind":"rollout"}],
 "hostSettings":[{"repo":"tehomio/zaphon","key":"acceptance.mode","value":"off","minVersion":"0.16.0"}],
 "databaseRollback":"proven"}`

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Persisted release runs that survive restarts
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
func TestReleaseControlRunsALotanReleaseFromApprovedPlanToReleased(t *testing.T) {
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")

	run = g.until(t, run.RunID, hubstore.ReleaseRunReleased, 60)

	if g.f.count("merge r1#10") != 1 || g.f.count("merge "+rcTevel+"#3598") != 1 {
		t.Fatalf("calls = %v, want the planned PR and the rollout companion merged once each", g.f.calls)
	}
	// The tag rides on the companion's settings; Flux's tag-only PR is closed.
	if got := g.f.file(rcTevel, "lotan-settings", rcFile); !strings.Contains(got, markerLine("v0.16.0")) || !strings.Contains(got, "acceptance: required") {
		t.Fatalf("rollout file = %q, want the new tag next to the companion's settings", got)
	}
	if g.f.count("close "+rcTevel+"#3597") != 1 {
		t.Fatalf("calls = %v, want Flux's tag-only PR closed", g.f.calls)
	}
	if ts := g.fleet.targets(); len(ts) != 1 || ts[0].Version != "0.16.0" || ts[0].Rollback || len(ts[0].Settings) != 1 {
		t.Fatalf("fleet targets = %+v, want 0.16.0 with its host setting", ts)
	}
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanReleased {
		t.Fatalf("plan = %s, want released by the controller's soak", p.State)
	}
	if run.Attempt != 1 {
		t.Fatalf("attempt = %d, want 1", run.Attempt)
	}
	if len(g.woke(hubsupervisor.WakeReleaseSoakCheck)) < 2 {
		t.Fatalf("wakes = %+v, want soak-check wakes at the start and the end", g.wakes)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Persisted release runs that survive restarts
func TestReleaseControlAdoptsTheRolloutItsReplacedServerMerged(t *testing.T) {
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.pr.ChecksState = "PENDING" })
	g.until(t, run.RunID, hubstore.ReleaseRunRollingOut, 30)
	for range 3 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	// The old server merged the rollout, and Flux replaced it before it
	// recorded the merge.
	g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) { p.merged, p.mergeSHA = true, "9999999999999999999999999999999999999999" })
	g.rt.set("0.16.0", "boot-2", g.clk.now())
	g.c = g.controller(t)

	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 5)

	if n := g.f.count("merge " + rcTevel); n != 0 {
		t.Fatalf("calls = %v, want the merged rollout adopted, not merged again", g.f.calls)
	}
	if g.f.count("revert") != 0 {
		t.Fatal("opened a pull request after a restart")
	}
	var d map[string]any
	_ = json.Unmarshal([]byte(g.steps(t, run.RunID, 1)["rollout"].DetailJSON), &d)
	if d["rollout_merge_sha"] != "9999999999999999999999999999999999999999" {
		t.Fatalf("rollout detail = %v, want the adopted merge recorded", d)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Persisted release runs that survive restarts
func TestReleaseControlFinishesTheStepInFlightButStartsNoneWhileAnAdminOwnsTheRelease(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "in_progress", HeadSHA: rcMainSHA})
	g.until(t, run.RunID, hubstore.ReleaseRunMerging, 10)
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t) // main CI is in flight
	if _, err := g.st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{HubRepoID: repoID, OwnerRole: "admin", OwnerName: "aaron", Now: g.clk.now()}); err != nil {
		t.Fatal(err)
	}
	g.qualify(t, rcRelSHA, "0.16.0")
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA})
	for range 5 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	steps := g.steps(t, run.RunID, 1)
	if steps["main_ci"].Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("main CI = %s, want the step in flight finished and recorded", steps["main_ci"].Status)
	}
	if steps["qualification"].Status != hubstore.ReleaseStepPending {
		t.Fatalf("qualification = %s, want no new step started while the release is owned", steps["qualification"].Status)
	}
	if err := g.st.DeleteReleaseOwner(ctx, repoID); err != nil {
		t.Fatal(err)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunRollingOut, 10)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
// A rollout is a deploy: under a person's deploy_hold the run merges no
// rollout and resumes once the hold is lifted.
func TestReleaseControlStartsNoRolloutUnderADeployHold(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	if err := g.st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModePatchOnly,
		DeployHold: true, HoldReason: "incident", UpdatedBy: "aaron", UpdatedAt: g.clk.now()}); err != nil {
		t.Fatal(err)
	}
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunRollingOut, 40)
	for range 5 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	if n := g.f.count("merge " + rcTevel); n != 0 {
		t.Fatalf("calls = %v, want no rollout merged under deploy_hold", g.f.calls)
	}
	var d map[string]any
	_ = json.Unmarshal([]byte(g.steps(t, run.RunID, 1)["rollout"].DetailJSON), &d)
	if w, _ := d["waiting"].(string); !strings.Contains(w, "deploy_hold") {
		t.Fatalf("rollout detail = %v, want it waiting on deploy_hold", d)
	}
	if err := g.st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: repoID, Mode: hubstore.ModePatchOnly,
		UpdatedBy: "aaron", UpdatedAt: g.clk.now()}); err != nil {
		t.Fatal(err)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 20)
	if n := g.f.count("merge " + rcTevel + "#3598"); n != 1 {
		t.Fatalf("calls = %v, want the rollout merged once after the hold lifted", g.f.calls)
	}
}

// soakFailed drives a run into its soak and fails it as the supervisor.
func soakFailed(t *testing.T, g *rcRig, runID string) {
	t.Helper()
	g.until(t, runID, hubstore.ReleaseRunSoaking, 40)
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if _, err := g.c.FailSoak(context.Background(), runID, "acceptance runs never finish", supActor); err != nil {
		t.Fatal(err)
	}
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
}

func queueOtherPlan(t *testing.T, g *rcRig) {
	t.Helper()
	if _, err := g.st.PutReleasePlan(context.Background(), hubstore.ReleasePlan{
		PlanID: "plan-2", HubRepoID: repoID, Archetype: string(releasecontrol.ArchetypeVersionedArtifact), TrainKind: hubstore.ReleaseTrainKindBatchable,
		State: hubstore.ReleasePlanAwaitingPlanApproval, CreatedAt: rpStart, UpdatedAt: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A failed release retries at most twice before a human decides
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/auth-and-relay/spec.md#Hub blanket deploy authorization persistence, RBAC API, and live worker push
func TestReleaseControlRollsBackAFailedSoakAndRetriesThroughItsOwnHold(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	queueOtherPlan(t, g)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)

	// Rolled back with one revert of the rollout merge, behind the run's hold.
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	if g.f.count("revert "+rcTevel) != 1 || g.f.count("merge "+rcTevel+"#4001") != 1 {
		t.Fatalf("calls = %v, want one rollback PR opened and merged", g.f.calls)
	}
	rt, err := g.st.GetReleaseTrain(ctx, repoID)
	if err != nil || !rt.ReleaseHold {
		t.Fatalf("release train = %+v, %v; want the hold set", rt, err)
	}
	if hold, _ := g.st.GetReleaseTrainHoldRunID(ctx, repoID); hold != run.RunID {
		t.Fatalf("hold_run_id = %q, want %q", hold, run.RunID)
	}
	if p := g.plan(t, "plan-2"); p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("other plan = %s, want frozen", p.State)
	}
	if len(g.woke(hubsupervisor.WakeReleaseStepFailed)) == 0 {
		t.Fatal("the supervisor was not woken to diagnose the failed soak")
	}
	// The freeze is pushed to the deploy authorization's subscribers.
	if !slices.Equal(g.holdPushes, []bool{true}) {
		t.Fatalf("deploy hold pushes = %v, want one with release_hold set", g.holdPushes)
	}

	// The run's fix passes its own hold; then the second attempt goes
	// ahead without a new approval.
	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 11, Title: "fix(hub): finish acceptance runs", HeadRef: "fix/acceptance", BaseRef: "main",
		HeadSHA: rcItemSHA, Labels: []string{hubsupervisor.ReleaseFixLabelPrefix + run.RunID}, ChecksState: "SUCCESS"}, "internal/acceptance/run.go")
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	auth, err := g.c.PlanAuthorization(ctx, hubstore.Repo{HubRepoID: repoID})
	if err != nil || !slices.Contains(auth.FixPRs, 11) {
		t.Fatalf("authorization = %+v, %v; want #11 as the run's fix PR", auth, err)
	}
	g.f.setPR(repoID, 11, func(p *fakeRCPR) { p.merged = true })
	g.f.heads[repoID+"/main"] = rcMainSHA2
	g.f.setRuns(rcMainSHA2, github.WorkflowRun{DatabaseID: 901, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA2})
	g.f.releases["v0.16.1"] = &supervisorforge.ReleaseView{TagName: "v0.16.1", Assets: []supervisorforge.ReleaseAsset{{Name: "x"}}}
	g.f.putFile(rcTevel, "lotan-settings-2", rcFile, "spec:\n"+markerLine("v0.15.0")+"\n")
	run = g.until(t, run.RunID, hubstore.ReleaseRunPreparing, 5)
	if run.Attempt != 2 {
		t.Fatalf("attempt = %d, want 2", run.Attempt)
	}
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanActive || p.RCHeadSHA != "" {
		t.Fatalf("plan = %s at %q, want active again with the failed attempt's RC head cleared", p.State, p.RCHeadSHA)
	}
	quals, err := g.st.ListReleaseQualifications(ctx, hubstore.ReleaseQualificationFilter{HubRepoID: repoID, PlanID: rcPlan})
	if err != nil || len(quals) != 1 || quals[0].Status != hubstore.ReleaseQualSuperseded {
		t.Fatalf("qualifications = %+v, %v; want the failed attempt's superseded", quals, err)
	}
	// Even a plan promoted at the failed head again does not qualify the
	// second attempt: it never releases the failed version twice.
	g.qualify(t, rcRelSHA, "0.16.0")
	for range 5 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunQualifying {
		t.Fatalf("run = %s, want the second attempt waiting for a new qualification", got.State)
	}
	g.qualify(t, rcRelSHA2, "0.16.1")
	// The second rollout is a fresh companion of the same settings.
	g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) {
		p.merged, p.closed = false, false
		p.pr.HeadSHA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	})
	g.f.onMerge = func(repo string, n int) {
		if repo == rcTevel && n == rcCompanion {
			g.rt.set("0.16.1", "boot-4", g.clk.now())
		}
	}
	g.until(t, run.RunID, hubstore.ReleaseRunReleased, 60)

	rt, _ = g.st.GetReleaseTrain(ctx, repoID)
	if rt.ReleaseHold {
		t.Fatal("the run's hold stayed after it released")
	}
	if !slices.Equal(g.holdPushes, []bool{true, false}) {
		t.Fatalf("deploy hold pushes = %v, want the lifted hold pushed after the release", g.holdPushes)
	}
	if p := g.plan(t, "plan-2"); p.State != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("other plan = %s, want its earlier state back", p.State)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
func TestReleaseControlAsksInsteadOfRollingBackAnUnprovenDatabase(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, strings.Replace(lotanControl, `"proven"`, `"unproven"`, 1))
	queueOtherPlan(t, g)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	promo := seedRing1(t, g.st, rcPlan, "relpromo-1")
	soakFailed(t, g, run.RunID)
	if got, err := g.st.GetReleasePromotion(ctx, promo); err != nil || got.Status != hubstore.ReleasePromoFrozen {
		t.Fatalf("Ring 1 promotion = %+v, %v; want the failed soak recorded on it", got, err)
	}

	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 3)
	if g.f.count("revert") != 0 {
		t.Fatalf("calls = %v, want no rollback for an unproven database rollback", g.f.calls)
	}
	if p := g.plan(t, "plan-2"); p.State != hubstore.ReleasePlanFrozen {
		t.Fatalf("other plan = %s, want frozen", p.State)
	}
	if rt, _ := g.st.GetReleaseTrain(ctx, repoID); !rt.ReleaseHold {
		t.Fatal("no hold after the failed soak")
	}
	nh := g.woke(hubsupervisor.WakeReleaseNeedsHuman)
	if len(nh) == 0 || !strings.Contains(strings.Join(nh[len(nh)-1].Facts["stops"].([]string), ","), string(releasecontrol.StopRollbackImpossible)) {
		t.Fatalf("needs-human wakes = %+v, want the rollback-impossible stop", nh)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A failed release retries at most twice before a human decides
func TestReleaseControlEscalatesAFixThatRaisesATestLimit(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA})
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 12, Title: "fix(ci): raise the integration timeout", HeadRef: "fix/timeout", BaseRef: "main",
		HeadSHA: rcItemSHA, Labels: []string{hubsupervisor.ReleaseFixLabelPrefix + run.RunID}, ChecksState: "SUCCESS"}, ".github/workflows/ci.yml")

	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 3)
	auth, err := g.c.PlanAuthorization(ctx, hubstore.Repo{HubRepoID: repoID})
	if err != nil || slices.Contains(auth.FixPRs, 12) {
		t.Fatalf("authorization = %+v, %v; want the gate-changing fix kept out of the run's fixes", auth, err)
	}
	nh := g.woke(hubsupervisor.WakeReleaseNeedsHuman)
	if len(nh) == 0 || !strings.Contains(strings.Join(nh[len(nh)-1].Facts["stops"].([]string), ","), string(releasecontrol.StopGateChange)) {
		t.Fatalf("needs-human wakes = %+v, want the gate-change stop", nh)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A failed release retries at most twice before a human decides
func TestReleaseControlRerunsHeldMainCIOnceThenAsksForADiagnosis(t *testing.T) {
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "action_required", HeadSHA: rcMainSHA})

	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 15)

	if g.f.count("rerun") != 1 {
		t.Fatalf("calls = %v, want exactly one rerun of the held run", g.f.calls)
	}
	if len(g.woke(hubsupervisor.WakeReleaseStepFailed)) == 0 {
		t.Fatal("the supervisor was not woken to diagnose the failed main CI")
	}
	if g.run(t, run.RunID).Attempt != 1 {
		t.Fatal("the failure started an attempt before its fixes merged")
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator steps run only in authorized CI jobs
func TestReleaseControlDispatchesAnOperatorStepOnceAndNeverRetriesIt(t *testing.T) {
	g := newRCRig(t, strings.Replace(lotanControl, `"databaseRollback"`, `"operatorSteps":[{"target":"tf/vault-prod","after":"rollout"}],"databaseRollback"`, 1))
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	for range 40 {
		if g.f.count("dispatch") > 0 {
			break
		}
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	if g.f.count("dispatch "+rcTevel+"/release_tf_vault_prod.yml@main") != 1 {
		t.Fatalf("calls = %v, want the operator workflow dispatched on main", g.f.calls)
	}
	in := g.f.inputs[0]
	step := g.steps(t, run.RunID, 1)["operator:tf/vault-prod"]
	sum := sha256.Sum256([]byte(in["nonce"]))
	if in["step_id"] != step.StepID || !strings.Contains(step.DetailJSON, hex.EncodeToString(sum[:])) || strings.Contains(step.DetailJSON, in["nonce"]) {
		t.Fatalf("inputs %v, step %+v: want the step id and a nonce whose hash alone is stored", in, step)
	}
	// No job claims it within 15 minutes: the step fails and asks.
	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 20)
	if g.f.count("dispatch") != 1 {
		t.Fatalf("calls = %v, want the step dispatched only once", g.f.calls)
	}
	if !strings.Contains(g.steps(t, run.RunID, 1)["operator:tf/vault-prod"].DetailJSON, `"nonce_voided":true`) {
		t.Fatal("the unclaimed step's nonce was not voided")
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator steps run only in authorized CI jobs
func TestReleaseControlPausesAnOperatorStepWithoutAWorkflowForAConfirmation(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, strings.Replace(lotanControl, `"databaseRollback"`, `"operatorSteps":[{"target":"prod/moloch","after":"merge"}],"databaseRollback"`, 1))
	run := g.attach(t)
	for range 10 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	step := g.steps(t, run.RunID, 1)["operator:prod/moloch"]
	if step.Status != hubstore.ReleaseStepWaiting || g.f.count("dispatch") != 0 {
		t.Fatalf("operator step = %s, calls %v; want it paused for a person", step.Status, g.f.calls)
	}
	if _, err := g.c.ConfirmStep(ctx, step.StepID, supActor); err == nil {
		t.Fatal("a supervisor confirmed an operator step")
	}
	if _, err := g.c.ConfirmStep(ctx, step.StepID, adminActor); err != nil {
		t.Fatal(err)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunQualifying, 5)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator steps run only in authorized CI jobs
// An operator job applies infrastructure: under deploy_hold on the released
// repository or on the job's own repository it is neither dispatched nor
// handed to a person, and it goes ahead once when the hold is lifted.
func TestReleaseControlHoldsAnOperatorStepUnderADeployHold(t *testing.T) {
	for _, tc := range []struct {
		name, target, heldRepo string
		// byHand: the target has no workflow, so a person is asked.
		byHand bool
	}{
		{name: "workflow, released repository held", target: "tf/vault-prod", heldRepo: repoID},
		{name: "workflow, rollout repository held", target: "tf/vault-prod", heldRepo: rcTevel},
		{name: "by hand, released repository held", target: "prod/moloch", heldRepo: repoID, byHand: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			g := newRCRig(t, strings.Replace(lotanControl, `"databaseRollback"`, `"operatorSteps":[{"target":"`+tc.target+`","after":"merge"}],"databaseRollback"`, 1))
			if tc.heldRepo != repoID {
				if err := g.st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: tc.heldRepo, RepoName: tc.heldRepo, DefaultBranch: "main"}); err != nil {
					t.Fatal(err)
				}
			}
			setHold := func(held bool) {
				t.Helper()
				if err := g.st.UpsertReleaseTrain(ctx, hubstore.ReleaseTrain{HubRepoID: tc.heldRepo, Mode: hubstore.ModePatchOnly,
					DeployHold: held, HoldReason: "incident", UpdatedBy: "aaron", UpdatedAt: g.clk.now()}); err != nil {
					t.Fatal(err)
				}
			}
			setHold(true)
			run := g.attach(t)
			for range 10 {
				g.clk.t = g.clk.t.Add(time.Minute)
				g.tick(t)
			}
			step := g.steps(t, run.RunID, 1)["operator:"+tc.target]
			var d map[string]any
			_ = json.Unmarshal([]byte(step.DetailJSON), &d)
			if w, _ := d["waiting"].(string); step.Status != hubstore.ReleaseStepPending || !strings.Contains(w, "deploy_hold is set for "+tc.heldRepo) {
				t.Fatalf("operator step = %s %v, want it pending on deploy_hold", step.Status, d)
			}
			if g.f.count("dispatch") != 0 || len(g.woke(hubsupervisor.WakeReleaseNeedsHuman)) != 0 {
				t.Fatalf("calls = %v, wakes = %+v; want no dispatch and no person asked under deploy_hold", g.f.calls, g.wakes)
			}

			setHold(false)
			for range 3 {
				g.clk.t = g.clk.t.Add(time.Minute)
				g.tick(t)
			}
			step = g.steps(t, run.RunID, 1)["operator:"+tc.target]
			if tc.byHand {
				if step.Status != hubstore.ReleaseStepWaiting || len(g.woke(hubsupervisor.WakeReleaseNeedsHuman)) != 1 || g.f.count("dispatch") != 0 {
					t.Fatalf("operator step = %s, wakes = %+v; want one person asked after the hold lifted", step.Status, g.wakes)
				}
				return
			}
			if step.Status != hubstore.ReleaseStepDispatched || g.f.count("dispatch "+rcTevel+"/release_tf_vault_prod.yml@main") != 1 {
				t.Fatalf("operator step = %s, calls = %v; want exactly one dispatch after the hold lifted", step.Status, g.f.calls)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One approval covers the declared contents of a release plan
func TestReleaseControlHoldsMergesWhenANewMigrationVoidsTheApproval(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	g.attach(t)
	p := g.plan(t, rcPlan)
	p.MigrationVersionsJSON, p.UpdatedAt = "[14]", g.clk.now()
	if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	if g.f.count("merge") != 0 {
		t.Fatalf("calls = %v, want no merge while the approval does not cover the new migration", g.f.calls)
	}
	cards, err := g.st.ListApprovals(ctx, hubstore.ApprovalFilter{HubRepoID: repoID, Kind: hubsupervisor.ReleaseControlApproveKind, Status: hubstore.ApprovalPending})
	if err != nil || len(cards) != 1 || !strings.Contains(cards[0].DetailsJSON, "migrations changed") {
		t.Fatalf("cards = %+v, %v; want one new card showing the change", cards, err)
	}
	g.approve(t, cards[0].ApprovalID)
	for range 3 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	if g.f.count("merge r1#10") != 1 {
		t.Fatalf("calls = %v, want the planned PR merged under the new approval", g.f.calls)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Persisted release runs that survive restarts
func TestReleaseControlRunsAGitOpsPlanQualifiedOnItsPullRequestBeforeTheMerge(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
	g.pol.Fleet = false
	g.pol.Soak.Probes = quietSignals{}
	p := g.plan(t, rcPlan)
	p.Archetype, p.UpdatedAt = string(releasecontrol.ArchetypeContinuousGitOps), g.clk.now()
	if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
		t.Fatal(err)
	}
	run := g.attach(t)
	for range 4 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	if g.f.count("merge") != 0 {
		t.Fatal("merged a continuous-gitops PR before its qualification")
	}
	g.qualify(t, rcItemSHA, "")
	merge := "0000000000000000000000000000000000abc00a"
	for _, wf := range []string{"infra_deploy_safe.yml", "hosts_apply.yml"} {
		g.f.setWorkflowRuns(repoID, wf, github.WorkflowRun{DatabaseID: 1, Status: "completed", Conclusion: "success", HeadSHA: merge})
	}
	g.until(t, run.RunID, hubstore.ReleaseRunReleased, 40)
	if g.f.count("merge r1#10") != 1 {
		t.Fatalf("calls = %v, want the planned PR merged once after qualification", g.f.calls)
	}
	if steps := g.steps(t, run.RunID, 1); steps["rollout"].Status != hubstore.ReleaseStepSucceeded || steps["release"].StepID != "" {
		t.Fatalf("steps = %+v, want a verified rollout and no release step", steps)
	}
	if len(g.fleet.targets()) != 0 {
		t.Fatal("published a fleet target for a repository without fleet")
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Persisted release runs that survive restarts
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
func TestReleaseControlRollsAStagedMonorepoComponentOutThroughItsInstancePin(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
	g.pol.Fleet, g.pol.RolloutRepo, g.pol.RolloutFile, g.pol.RolloutMarker = false, "", "", ""
	g.pol.Soak.Probes = quietSignals{}
	p := g.plan(t, rcPlan)
	p.Archetype, p.UpdatedAt = string(releasecontrol.ArchetypeStagedMonorepo), g.clk.now()
	if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
		t.Fatal(err)
	}
	const pin = 20
	g.f.addPR(repoID, supervisorforge.PRSummary{Number: pin, Title: "chore: pin instances to 0.16.0", HeadRef: "release-pin/0.16.0", BaseRef: "main",
		HeadSHA: "9999999999999999999999999999999999999999", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"}, "instances/prod.yaml")
	merge := fmt.Sprintf("%040x", 0xabc000+pin)
	g.f.setWorkflowRuns(repoID, "asherah_deploy.yml", github.WorkflowRun{DatabaseID: 2, Status: "completed", Conclusion: "success", HeadSHA: merge})
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")

	g.until(t, run.RunID, hubstore.ReleaseRunReleased, 60)

	if g.f.count("merge r1#10") != 1 || g.f.count(fmt.Sprintf("merge r1#%d", pin)) != 1 {
		t.Fatalf("calls = %v, want the planned PR and the instance pin PR merged once each", g.f.calls)
	}
	if g.f.count("merge "+rcTevel) != 0 {
		t.Fatalf("calls = %v, want no GitOps rollout for a staged-monorepo component", g.f.calls)
	}
	if steps := g.steps(t, run.RunID, 1); steps["rollout"].Status != hubstore.ReleaseStepSucceeded || steps["fleet"].StepID != "" {
		t.Fatalf("steps = %+v, want a verified rollout and no fleet step", steps)
	}
	if p := g.plan(t, rcPlan); p.State != hubstore.ReleasePlanReleased {
		t.Fatalf("plan = %s, want released by the controller's soak", p.State)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#The hub measures the soak and the supervisor can only be stricter
func TestReleaseControlSupervisorCanExtendButNotShortenASoak(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	if _, err := g.c.ExtendSoak(ctx, run.RunID, -time.Minute, "shorter", supActor); err == nil {
		t.Fatal("a supervisor shortened the soak")
	}
	if _, err := g.c.ExtendSoak(ctx, run.RunID, time.Hour, "too long", supActor); !errors.Is(err, releasesoak.ErrExtendCapReached) {
		t.Fatalf("extend past twice the planned length = %v, want refused", err)
	}
	dec, err := g.c.ExtendSoak(ctx, run.RunID, 10*time.Minute, "borderline drains", supActor)
	if err != nil {
		t.Fatal(err)
	}
	for range 40 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if g.run(t, run.RunID).State != hubstore.ReleaseRunSoaking {
			break
		}
	}
	if g.run(t, run.RunID).State == hubstore.ReleaseRunSoaking {
		t.Fatal("the extended soak never ended")
	}
	if g.clk.now().Before(dec.EndAt) {
		t.Fatalf("the soak ended at %s, before its extended end %s", g.clk.now(), dec.EndAt)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Ringed post-release promotion and automatic train freeze on soak failure
// @spec-drift-reviewed: lotan-cxpa7.14
func TestReleasePipelineLeavesTheSoakAndTheCycleCapToReleaseControl(t *testing.T) {
	ctx := context.Background()
	rig := newPipeline(t, pipelinePolicy())
	g := &rcRig{st: rig.st, clk: &clock{t: rpStart}}
	g.pol = hubsupervisor.ReleaseControlRepoPolicy{Enabled: true}
	c, err := hubsupervisor.NewReleaseController(hubsupervisor.ReleaseControllerOptions{
		Store: rig.st, Forge: newFakeRCForge(), Policy: func(hubstore.Repo) hubsupervisor.ReleaseControlRepoPolicy { return g.pol },
	})
	if err != nil {
		t.Fatal(err)
	}
	rig.m.Control = c
	putPlan(t, rig.st, hubstore.ReleasePlan{
		PlanID: "p-soak", HubRepoID: repoID, Archetype: string(releasecontrol.ArchetypeVersionedArtifact), TrainKind: hubstore.ReleaseTrainKindBatchable,
		State: hubstore.ReleasePlanSoaking, RCHeadSHA: rcRelSHA, CreatedAt: rpStart, UpdatedAt: rpStart,
	})
	promo := seedRing1(t, rig.st, "p-soak", "relpromo-x")
	if _, err := rig.m.HandleSoakHealthy(ctx, repoID, promo); !errors.Is(err, hubsupervisor.ErrSoakControlled) {
		t.Fatalf("healthy soak report = %v, want refused: only the controller measures the soak", err)
	}
	if got, err := rig.st.GetReleasePromotion(ctx, promo); err != nil || got.Status != hubstore.ReleasePromoSoaking {
		t.Fatalf("Ring 1 promotion = %+v, %v; want it still soaking", got, err)
	}
	// Two failed RC cycles do not escalate the plan: the run counts attempts.
	if _, err := rig.st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: "p-rc", HubRepoID: repoID, Archetype: string(releasecontrol.ArchetypeVersionedArtifact), TrainKind: hubstore.ReleaseTrainKindBatchable, State: hubstore.ReleasePlanQualifying,
		RCHeadSHA: rcRelSHA, RCCyclesUsed: 1, CreatedAt: rpStart, UpdatedAt: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
	done := rpStart
	if _, err := rig.st.UpsertReleaseQualification(ctx, hubstore.ReleaseQualification{
		QualID: "q-rc", HubRepoID: repoID, PlanID: "p-rc", HeadSHA: rcRelSHA, Cycle: 2, Status: hubstore.ReleaseQualFailed,
		StartedAt: done, CompletedAt: &done, UpdatedAt: done,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := rig.m.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if p, _ := rig.st.GetReleasePlan(ctx, "p-rc"); p.State != hubstore.ReleasePlanActive {
		t.Fatalf("plan = %s, want active: release control replaces the RC cycle cap", p.State)
	}
}

// seedRing1 stores plan planID's soaking Ring 1 promotion.
func seedRing1(t *testing.T, st hubstore.Store, planID, promoID string) string {
	t.Helper()
	if _, err := st.UpsertReleasePromotion(context.Background(), hubstore.ReleasePromotion{
		PromoID: promoID, HubRepoID: repoID, PlanID: planID, ReleaseTag: "v0.16.0", CommitSHA: rcRelSHA,
		Ring: hubstore.ReleaseRing1ProdSoak, Status: hubstore.ReleasePromoSoaking, StartedAt: rpStart, UpdatedAt: rpStart,
	}); err != nil {
		t.Fatal(err)
	}
	return promoID
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Persisted release runs that survive restarts
func TestReleaseControlHoldsAPlannedMergeWhoseMovedHeadNeedsACombinedReview(t *testing.T) {
	g := newRCRig(t, lotanControl)
	g.sides = &fakeSides{}
	g.c = g.controller(t)
	g.f.setPR(repoID, 10, func(p *fakeRCPR) { p.pr.ChecksState = "PENDING" })
	run := g.attach(t)
	g.until(t, run.RunID, hubstore.ReleaseRunMerging, 10)
	// A sync moves the head; both sides now changed the same package.
	const moved = "abababababababababababababababababababab"
	g.sides.share(moved)
	g.f.setPR(repoID, 10, func(p *fakeRCPR) { p.pr.HeadSHA, p.pr.ChecksState = moved, "SUCCESS" })
	for range 3 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	if g.f.count("merge r1#10") != 0 {
		t.Fatalf("calls = %v, want the moved head held for its combined-change review", g.f.calls)
	}
	if len(g.woke(hubsupervisor.WakeReleaseReviewNeeded)) != 1 {
		t.Fatalf("wakes = %+v, want one review request for the moved head", g.wakes)
	}
	if err := g.c.RecordReview(context.Background(), run.RunID, 10, moved, "pass", "", supActor); err != nil {
		t.Fatal(err)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunQualifying, 5)
	if g.f.count("merge r1#10") != 1 {
		t.Fatalf("calls = %v, want the reviewed head merged", g.f.calls)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#One approval covers the declared contents of a release plan
func TestReleaseControlKeepsTheApprovedRunsAuthorityWhenAnotherPlanGetsADraft(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	queueOtherPlan(t, g)
	run := g.attach(t)
	g.clk.t = g.clk.t.Add(time.Minute)
	if _, err := g.c.AttachControl(ctx, repoID, "plan-2", []byte(`{"items":[{"pr":30,"coupling":"none"}],"databaseRollback":"proven"}`), supActor); err != nil {
		t.Fatal(err)
	}
	auth, err := g.c.PlanAuthorization(ctx, hubstore.Repo{HubRepoID: repoID})
	if err != nil || auth == nil || auth.RunID != run.RunID || !auth.Approved {
		t.Fatalf("authorization = %+v, %v; want the approved run's, not the newer draft's", auth, err)
	}
	g.qualify(t, rcRelSHA, "0.16.0")
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 40)
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator steps run only in authorized CI jobs
func TestReleaseControlNeverOverwritesAClaimThatLandsWhileItLooksTheJobUp(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, strings.Replace(lotanControl, `"databaseRollback"`, `"operatorSteps":[{"target":"tf/vault-prod","after":"merge"}],"databaseRollback"`, 1))
	run := g.attach(t)
	for range 10 {
		if g.f.count("dispatch") > 0 {
			break
		}
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	step := g.steps(t, run.RunID, 1)["operator:tf/vault-prod"]
	if step.Status != hubstore.ReleaseStepDispatched {
		t.Fatalf("operator step = %s, want dispatched", step.Status)
	}
	// Past the claim timeout the hub looks the job up; the job claims the
	// step while it does, and its run is still in progress.
	g.f.setWorkflowRuns(rcTevel, "release_tf_vault_prod.yml", github.WorkflowRun{DatabaseID: 555, Status: "in_progress"})
	g.f.onListRuns = func() {
		g.f.onListRuns = nil
		if err := g.st.TransitionReleaseStepStatus(ctx, step.StepID, hubstore.ReleaseStepDispatched, hubstore.ReleaseStepRunning, "555", step.DetailJSON, g.clk.now()); err != nil {
			t.Error(err)
		}
	}
	g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseOperatorClaimTimeout + time.Minute)
	g.tick(t)
	got := g.steps(t, run.RunID, 1)["operator:tf/vault-prod"]
	if got.Status != hubstore.ReleaseStepRunning || got.ExternalRef != "555" {
		t.Fatalf("operator step = %s (%q), want the claim kept", got.Status, got.ExternalRef)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A failed release retries at most twice before a human decides
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Rollout and rollback move a version and its settings together
func TestReleaseControlRetriesAStagedMonorepoPinThroughItsOwnHold(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
	g.pol.Fleet, g.pol.RolloutRepo, g.pol.RolloutFile, g.pol.RolloutMarker = false, "", "", ""
	g.pol.Soak.Probes = quietSignals{}
	p := g.plan(t, rcPlan)
	p.Archetype, p.UpdatedAt = string(releasecontrol.ArchetypeStagedMonorepo), g.clk.now()
	if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
		t.Fatal(err)
	}
	pin := func(n int, version string) {
		g.f.addPR(repoID, supervisorforge.PRSummary{Number: n, Title: "chore: pin instances to " + version, HeadRef: "release-pin/" + version, BaseRef: "main",
			HeadSHA: fmt.Sprintf("%040x", 0xbeef00+n), Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS"}, "instances/prod.yaml")
	}
	deployed := func(ns ...int) {
		var runs []github.WorkflowRun
		for _, n := range ns {
			runs = append(runs, github.WorkflowRun{DatabaseID: int64(n), Status: "completed", Conclusion: "success", HeadSHA: fmt.Sprintf("%040x", 0xabc000+n)})
		}
		g.f.setWorkflowRuns(repoID, "asherah_deploy.yml", runs...)
	}
	pin(20, "0.16.0")
	deployed(20, 4001, 21)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	if hold, _ := g.st.GetReleaseTrainHoldRunID(ctx, repoID); hold != run.RunID {
		t.Fatalf("hold_run_id = %q, want the run's own hold", hold)
	}

	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 11, Title: "fix: deploy", HeadRef: "fix/deploy", BaseRef: "main",
		HeadSHA: rcItemSHA, Labels: []string{hubsupervisor.ReleaseFixLabelPrefix + run.RunID}, ChecksState: "SUCCESS"}, "internal/deploy.go")
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	g.f.setPR(repoID, 11, func(p *fakeRCPR) { p.merged = true })
	g.f.heads[repoID+"/main"] = rcMainSHA2
	g.f.setRuns(rcMainSHA2, github.WorkflowRun{DatabaseID: 901, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA2})
	g.f.releases["v0.16.1"] = &supervisorforge.ReleaseView{TagName: "v0.16.1", Assets: []supervisorforge.ReleaseAsset{{Name: "x"}}}
	run = g.until(t, run.RunID, hubstore.ReleaseRunPreparing, 5)
	g.qualify(t, rcRelSHA2, "0.16.1")
	pin(21, "0.16.1")

	g.until(t, run.RunID, hubstore.ReleaseRunReleased, 60)
	if g.f.count("merge r1#21") != 1 {
		t.Fatalf("calls = %v, want the retry's pin merged inside the run's own hold", g.f.calls)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Persisted release runs that survive restarts
func TestReleaseControlVerifiesAGitOpsRolloutOnItsOwnMergeNotItsCompanions(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, `{"items":[{"pr":10,"coupling":"companion"}],"companions":[{"repo":"tehomio/tevel","pr":3598,"kind":"change"}],"databaseRollback":"proven"}`)
	g.pol.Fleet = false
	g.pol.Soak.Probes = quietSignals{}
	p := g.plan(t, rcPlan)
	p.Archetype, p.UpdatedAt = string(releasecontrol.ArchetypeContinuousGitOps), g.clk.now()
	if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
		t.Fatal(err)
	}
	run := g.attach(t)
	g.qualify(t, rcItemSHA, "")
	merge := fmt.Sprintf("%040x", 0xabc000+10)
	for _, wf := range []string{"infra_deploy_safe.yml", "hosts_apply.yml"} {
		g.f.setWorkflowRuns(repoID, wf, github.WorkflowRun{DatabaseID: 1, Status: "completed", Conclusion: "success", HeadSHA: merge})
	}
	g.until(t, run.RunID, hubstore.ReleaseRunReleased, 40)
	if g.f.count("merge "+rcTevel+"#3598") != 1 {
		t.Fatalf("calls = %v, want the companion merged too", g.f.calls)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A failed release retries at most twice before a human decides
func TestReleaseControlRetriesOnlyAfterAFixMergesAndKeepsEveryNewFix(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA})
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	label := []string{hubsupervisor.ReleaseFixLabelPrefix + run.RunID}
	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 12, Title: "fix: a", HeadRef: "fix/a", BaseRef: "main", HeadSHA: rcItemSHA, Labels: label, ChecksState: "SUCCESS"}, "internal/a.go")
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	// The first fix is abandoned and a second one replaces it.
	g.f.setPR(repoID, 12, func(p *fakeRCPR) { p.closed = true })
	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 13, Title: "fix: b", HeadRef: "fix/b", BaseRef: "main", HeadSHA: rcItemSHA, Labels: label, ChecksState: "SUCCESS"}, "internal/b.go")
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	auth, err := g.c.PlanAuthorization(ctx, hubstore.Repo{HubRepoID: repoID})
	if err != nil || !slices.Contains(auth.FixPRs, 13) {
		t.Fatalf("authorization = %+v, %v; want the new fix #13 stored at once", auth, err)
	}
	g.f.setPR(repoID, 13, func(p *fakeRCPR) { p.closed = true })
	for range 3 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRetrying || got.Attempt != 1 {
		t.Fatalf("run = %s attempt %d, want no retry without a merged fix", got.State, got.Attempt)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#A failed release retries at most twice before a human decides
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestReleaseControlAsksAtOnceAfterTheLastAttemptRollsBack(t *testing.T) {
	g := newRCRig(t, lotanControl)
	g.pol.MaxAttempts = 1
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)

	g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 10)
	if g.f.count("merge "+rcTevel+"#4001") != 1 {
		t.Fatalf("calls = %v, want the failed version rolled back first", g.f.calls)
	}
	nh := g.woke(hubsupervisor.WakeReleaseNeedsHuman)
	if len(nh) == 0 || !strings.Contains(strings.Join(nh[len(nh)-1].Facts["stops"].([]string), ","), string(releasecontrol.StopAttemptsExhausted)) {
		t.Fatalf("needs-human wakes = %+v, want the attempts-exhausted stop", nh)
	}
	if !isSev1(nh[len(nh)-1]) {
		t.Fatalf("needs-human wake = %+v, want a sev1 that skips triage", nh[len(nh)-1])
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestReleaseControlReopensAnAnsweredFreezeWhenTheRetryFailsAgain(t *testing.T) {
	g := newRCRig(t, lotanControl)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")
	soakFailed(t, g, run.RunID)
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 10)
	first := freezes(g)
	if len(first) != 1 {
		t.Fatalf("freeze wakes = %+v, want one for the first attempt", first)
	}

	// A person answers that freeze; the run's fix lands and the second
	// attempt fails its soak the same way.
	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 11, Title: "fix(hub): finish acceptance runs", HeadRef: "fix/acceptance", BaseRef: "main",
		HeadSHA: rcItemSHA, Labels: []string{hubsupervisor.ReleaseFixLabelPrefix + run.RunID}, ChecksState: "SUCCESS"}, "internal/acceptance/run.go")
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	g.f.setPR(repoID, 11, func(p *fakeRCPR) { p.merged = true })
	g.f.heads[repoID+"/main"] = rcMainSHA2
	g.f.setRuns(rcMainSHA2, github.WorkflowRun{DatabaseID: 901, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA2})
	g.f.releases["v0.16.1"] = &supervisorforge.ReleaseView{TagName: "v0.16.1", Assets: []supervisorforge.ReleaseAsset{{Name: "x"}}}
	g.f.putFile(rcTevel, "lotan-settings-2", rcFile, "spec:\n"+markerLine("v0.15.0")+"\n")
	g.until(t, run.RunID, hubstore.ReleaseRunPreparing, 5)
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
	soakFailed(t, g, run.RunID)
	all := freezes(g)
	if len(all) != 2 {
		t.Fatalf("freeze wakes = %+v, want one per failed attempt", all)
	}
	// The same subject, worse than the answered state: the supervisor
	// reopens it as an open sev1 instead of keeping it quiet.
	a, b := all[0], all[1]
	if supervisorflows.Subject(a.Flow, a.Kind, a.Repo, a.Target, a.Facts) != supervisorflows.Subject(b.Flow, b.Kind, b.Repo, b.Target, b.Facts) {
		t.Fatalf("freeze subjects differ: %+v vs %+v", a, b)
	}
	if worse, _ := supervisorflows.Worse(snapshotOf(a), snapshotOf(b)); !worse || !isSev1(b) {
		t.Fatalf("second freeze = %+v after %+v, want a sev1 worse than the answered first", b, a)
	}
}

// freezes are the sev1 train-freeze wakes of the release runs.
func freezes(g *rcRig) []supervisorflows.WakeException {
	var out []supervisorflows.WakeException
	for _, w := range g.woke(hubsupervisor.WakeReleaseStepFailed) {
		if isSev1(w) {
			out = append(out, w)
		}
	}
	return out
}

// snapshotOf is the state of e's subject an answer to it remembers.
func snapshotOf(e supervisorflows.WakeException) supervisorflows.Snapshot {
	sev, atRisk, _ := supervisorflows.Classify(e.Flow, e.Kind, e.Severity, e.Facts)
	return supervisorflows.NewSnapshot(sev, atRisk, e.Facts)
}

// isSev1 reports whether e classifies as a sev1: an open needs_decision
// escalation that counts as needs-you.
func isSev1(e supervisorflows.WakeException) bool {
	sev, _, _ := supervisorflows.Classify(e.Flow, e.Kind, e.Severity, e.Facts)
	return sev == supervisorflows.Sev1
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Operator claims and release pull request merges read the holds at that moment
// P3-3: When a hold arrives after an operator step is dispatched (and the job's claim is refused),
// the step does not fail after ReleaseOperatorClaimTimeout or freeze other plans; once the job finishes
// and the hold lifts, the controller resets dispatched -> pending, voids the old nonce, re-dispatches
// a fresh job with a new nonce, and the fresh job claims and succeeds.
func TestReleaseControlRedispatchesOperatorStepHeldAfterDispatch(t *testing.T) {
	ctx := context.Background()
	ctrl := strings.Replace(lotanControl, `"databaseRollback"`, `"operatorSteps":[{"target":"tf/vault-prod","after":"rollout"}],"databaseRollback"`, 1)
	g := newRCRig(t, ctrl)
	run := g.attach(t)
	g.qualify(t, rcRelSHA, "0.16.0")

	// Queue another plan to ensure it is never frozen.
	const otherPlan = "plan-queued-op"
	if _, err := g.st.PutReleasePlan(ctx, hubstore.ReleasePlan{
		PlanID: otherPlan, HubRepoID: repoID, Archetype: hubstore.ReleaseArchetypeVersionedArtifact,
		TrainKind: hubstore.ReleaseTrainKindPatch, TargetVersion: "0.17.0",
		State: hubstore.ReleasePlanAwaitingPlanApproval, CreatedAt: g.clk.now(), UpdatedAt: g.clk.now(),
	}); err != nil {
		t.Fatal(err)
	}

	// Advance until the operator step is dispatched (after rollout succeeds).
	for range 50 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if st := g.steps(t, run.RunID, 1)["operator:tf/vault-prod"]; st.Status == hubstore.ReleaseStepDispatched {
			break
		}
	}
	op := g.steps(t, run.RunID, 1)["operator:tf/vault-prod"]
	if op.Status != hubstore.ReleaseStepDispatched {
		t.Fatalf("operator step = %s, want dispatched", op.Status)
	}
	firstNonceHash, _ := stepDetail(t, op)["nonce_hash"].(string)
	if firstNonceHash == "" {
		t.Fatalf("first dispatch has empty nonce_hash")
	}

	// Set deploy_hold after dispatch; simulate the dispatched job running and completing after 409 claim refusal.
	setPersonHold(t, g, false, true)
	g.f.setWorkflowRuns(repoID, "vault-apply.yml", github.WorkflowRun{
		DatabaseID: 501, Event: "workflow_dispatch", Status: "completed", Conclusion: "failure", CreatedAt: g.clk.now(),
	})

	// Advance well past ReleaseOperatorClaimTimeout while held: must not fail or freeze other plans.
	for range 20 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
	}
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingOut {
		t.Fatalf("run = %s while held past claim timeout, want rolling_out (not failed/rolling_back)", got.State)
	}
	if p := g.plan(t, otherPlan); p.State != hubstore.ReleasePlanAwaitingPlanApproval {
		t.Fatalf("other plan = %s, want awaiting_plan_approval (not frozen)", p.State)
	}
	if st := g.steps(t, run.RunID, 1)["operator:tf/vault-prod"]; st.Status != hubstore.ReleaseStepPending {
		t.Fatalf("operator step while held after job finished = %s, want pending", st.Status)
	}

	// Lift the hold: controller re-dispatches with a fresh nonce.
	setPersonHold(t, g, false, false)
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	op2 := g.steps(t, run.RunID, 1)["operator:tf/vault-prod"]
	if op2.Status != hubstore.ReleaseStepDispatched {
		t.Fatalf("operator step after hold lifted = %s, want dispatched", op2.Status)
	}
	secondNonceHash, _ := stepDetail(t, op2)["nonce_hash"].(string)
	if secondNonceHash == "" || secondNonceHash == firstNonceHash {
		t.Fatalf("second nonce_hash = %q, want a fresh nonce different from %q", secondNonceHash, firstNonceHash)
	}
	if g.f.count("dispatch") != 2 {
		t.Fatalf("dispatch count = %d, want 2", g.f.count("dispatch"))
	}
	// Simulate the fresh job claiming and succeeding.
	if err := g.st.TransitionReleaseStepStatus(ctx, op2.StepID, hubstore.ReleaseStepDispatched, hubstore.ReleaseStepSucceeded, "502", op2.DetailJSON, g.clk.now()); err != nil {
		t.Fatal(err)
	}
	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 5)
}

func TestReleaseControlRequiredProbesWithoutReaderNeverPass(t *testing.T) {
	t.Run("continuous-gitops plan without config opt-out waits in rollout and escalates in soak without probes", func(t *testing.T) {
		ctx := context.Background()
		g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
		g.pol.Fleet = false
		g.pol.RequireProbes = nil
		g.pol.Probes = nil
		g.pol.Soak.Probes = nil
		p := g.plan(t, rcPlan)
		p.Archetype, p.UpdatedAt = string(releasecontrol.ArchetypeContinuousGitOps), g.clk.now()
		if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
			t.Fatal(err)
		}
		run := g.attach(t)
		g.qualify(t, rcItemSHA, "")
		merge := "0000000000000000000000000000000000abc00a"
		for _, wf := range []string{"infra_deploy_safe.yml", "hosts_apply.yml"} {
			g.f.setWorkflowRuns(repoID, wf, github.WorkflowRun{DatabaseID: 1, Status: "completed", Conclusion: "success", HeadSHA: merge})
		}
		for range 10 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
		}
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingOut {
			t.Fatalf("state = %s, want rolling_out (must wait when plan archetype requires probes and none are configured)", got.State)
		}
		if step := g.steps(t, run.RunID, 1)["rollout"]; !strings.Contains(step.DetailJSON, "probe") {
			t.Fatalf("rollout detail = %s, want waiting reason mentioning probes", step.DetailJSON)
		}

		// Once rollout completes, soak also enforces probes by plan archetype and
		// escalates instead of passing when no probe reader is available.
		g.pol.Soak.Probes = quietSignals{}
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		g.pol.Soak.Probes = nil
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 60)
		if step := g.steps(t, run.RunID, 1)["soak"]; step.Status != hubstore.ReleaseStepFailed || !strings.Contains(step.DetailJSON, "probes") {
			t.Fatalf("soak step = %+v, want failed/escalated mentioning probes", step)
		}
	})

	t.Run("soak escalates instead of passing when probes are required without reader", func(t *testing.T) {
		g := newRCRig(t, lotanControl)
		g.pol.RequireProbes = new(true)
		g.pol.Soak.Probes = nil
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		g.until(t, run.RunID, hubstore.ReleaseRunNeedsHuman, 60)
		if step := g.steps(t, run.RunID, 1)["soak"]; step.Status != hubstore.ReleaseStepFailed || !strings.Contains(step.DetailJSON, "probes") {
			t.Fatalf("soak step = %+v, want failed/escalated mentioning probes", step)
		}
	})
}

func TestVerifyWorkflowsTimesOutAfterRolloutVerifyTimeout(t *testing.T) {
	t.Run("rollout verification fails after ReleaseRolloutVerifyTimeout and propagates merge timestamp", func(t *testing.T) {
		ctx := context.Background()
		g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
		g.pol.Fleet = false
		g.pol.RequireProbes = new(true)
		probes := &recordingProbeReader{ok: false, detail: "HTTP 503"}
		g.pol.Soak.Probes = probes
		p := g.plan(t, rcPlan)
		p.Archetype, p.UpdatedAt = string(releasecontrol.ArchetypeContinuousGitOps), g.clk.now()
		if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
			t.Fatal(err)
		}
		run := g.attach(t)
		g.qualify(t, rcItemSHA, "")
		merge := "0000000000000000000000000000000000abc00a"
		for _, wf := range []string{"infra_deploy_safe.yml", "hosts_apply.yml"} {
			g.f.setWorkflowRuns(repoID, wf, github.WorkflowRun{DatabaseID: 1, Status: "completed", Conclusion: "success", HeadSHA: merge})
		}
		// Advance to rollout step.
		for range 10 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			if g.run(t, run.RunID).State == hubstore.ReleaseRunRollingOut {
				break
			}
		}
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingOut {
			t.Fatalf("state = %s, want rolling_out", got.State)
		}
		// One tick during rollout should have passed MergedAt via ProbeMinCreatedAt.
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		probes.mu.Lock()
		seenCount := len(probes.minSeen)
		probes.mu.Unlock()
		if seenCount == 0 {
			t.Fatal("verifyWorkflows did not attach rollout merge timestamp to probe context")
		}
		// Advance past ReleaseRolloutVerifyTimeout (20m) with probe still failing.
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseRolloutVerifyTimeout + time.Minute)
		g.tick(t)
		step := g.steps(t, run.RunID, 1)["rollout"]
		if step.Status != hubstore.ReleaseStepFailed {
			t.Fatalf("rollout step after %s with bad probe = %s (%s), want failed", hubsupervisor.ReleaseRolloutVerifyTimeout, step.Status, step.DetailJSON)
		}
	})

	t.Run("rollback verification fails and escalates to needs_human after ReleaseRolloutVerifyTimeout", func(t *testing.T) {
		ctx := context.Background()
		g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
		g.pol.Fleet = false
		g.pol.RequireProbes = new(true)
		probes := &recordingProbeReader{ok: true, detail: "HTTP 200"}
		g.pol.Soak.Probes = probes
		p := g.plan(t, rcPlan)
		p.Archetype, p.UpdatedAt = string(releasecontrol.ArchetypeContinuousGitOps), g.clk.now()
		if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
			t.Fatal(err)
		}
		run := g.attach(t)
		g.qualify(t, rcItemSHA, "")
		merge := "0000000000000000000000000000000000abc00a"
		for _, wf := range []string{"infra_deploy_safe.yml", "hosts_apply.yml"} {
			g.f.setWorkflowRuns(repoID, wf, github.WorkflowRun{DatabaseID: 1, Status: "completed", Conclusion: "success", HeadSHA: merge})
		}
		g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 30)

		// Fail soak (2 consecutive probe failures) -> triggers rollback.
		probes.mu.Lock()
		probes.ok, probes.detail = false, "HTTP 503"
		probes.mu.Unlock()
		g.until(t, run.RunID, hubstore.ReleaseRunRollingBack, 15)

		// Let revert PR open and merge, and set apply workflows green on the revert commit
		// while probes stay bad.
		for range 10 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			rb := g.steps(t, run.RunID, 1)["rollback"]
			if strings.Contains(rb.DetailJSON, `"rollout_merge_sha"`) {
				var det struct {
					RolloutMergeSHA string `json:"rollout_merge_sha"`
				}
				_ = json.Unmarshal([]byte(rb.DetailJSON), &det)
				if det.RolloutMergeSHA != "" {
					for _, wf := range []string{"infra_deploy_safe.yml", "hosts_apply.yml"} {
						g.f.setWorkflowRuns(repoID, wf, github.WorkflowRun{DatabaseID: 2, Status: "completed", Conclusion: "success", HeadSHA: det.RolloutMergeSHA})
					}
					break
				}
			}
		}

		// Advance past ReleaseRolloutVerifyTimeout with probe still failing -> rollback fails to needs_human.
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseRolloutVerifyTimeout + time.Minute)
		g.tick(t)
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunNeedsHuman {
			t.Fatalf("state after rollback verify timeout = %s, want needs_human", got.State)
		}
		if rb := g.steps(t, run.RunID, 1)["rollback"]; rb.Status != hubstore.ReleaseStepFailed {
			t.Fatalf("rollback step = %s (%s), want failed", rb.Status, rb.DetailJSON)
		}

		// A person resumes the timed-out rollback: it must get a fresh verification
		// window instead of failing immediately against the old revert-merge time.
		g.clk.t = g.clk.t.Add(time.Minute)
		if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
			t.Fatal(err)
		}
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingBack {
			t.Fatalf("state on first tick after resuming timed-out rollback = %s, want rolling_back", got.State)
		}
		if rb := g.steps(t, run.RunID, 1)["rollback"]; rb.Status != hubstore.ReleaseStepRunning {
			t.Fatalf("rollback step after resume = %s (%s), want running", rb.Status, rb.DetailJSON)
		}
		// Probes recover within the fresh window -> rollback succeeds and advances to retrying.
		probes.mu.Lock()
		probes.ok, probes.detail = true, "HTTP 200"
		probes.mu.Unlock()
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if rb := g.steps(t, run.RunID, 1)["rollback"]; rb.Status != hubstore.ReleaseStepSucceeded {
			t.Fatalf("rollback step after probes recover = %s (%s), want succeeded", rb.Status, rb.DetailJSON)
		}
	})

	t.Run("continuous-gitops rollout reached >20 min after merge step does not fail immediately", func(t *testing.T) {
		ctx := context.Background()
		g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
		g.pol.Fleet = false
		g.pol.RequireProbes = new(true)
		probes := &recordingProbeReader{ok: false, detail: "HTTP 503"}
		g.pol.Soak.Probes = probes
		p := g.plan(t, rcPlan)
		p.Archetype, p.UpdatedAt = string(releasecontrol.ArchetypeContinuousGitOps), g.clk.now()
		if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
			t.Fatal(err)
		}
		run := g.attach(t)
		g.qualify(t, rcItemSHA, "")
		merge := "0000000000000000000000000000000000abc00a"
		// Hold main_ci in progress for longer than ReleaseRolloutVerifyTimeout after the merge.
		g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 1, Status: "in_progress", HeadSHA: rcMainSHA})
		for range 10 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			if st := g.steps(t, run.RunID, 1)["main_ci"]; st.Status == hubstore.ReleaseStepRunning {
				break
			}
		}
		if st := g.steps(t, run.RunID, 1)["main_ci"]; st.Status != hubstore.ReleaseStepRunning {
			t.Fatalf("main_ci step = %+v, want running", st)
		}
		// Advance past ReleaseRolloutVerifyTimeout while main_ci is running, then pass main_ci.
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseRolloutVerifyTimeout + 5*time.Minute)
		g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 1, Status: "completed", Conclusion: "success", HeadSHA: rcMainSHA})
		for _, wf := range []string{"infra_deploy_safe.yml", "hosts_apply.yml"} {
			g.f.setWorkflowRuns(repoID, wf, github.WorkflowRun{DatabaseID: 2, Status: "completed", Conclusion: "success", HeadSHA: merge})
		}
		for range 5 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			if g.run(t, run.RunID).State == hubstore.ReleaseRunRollingOut {
				break
			}
		}
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingOut {
			t.Fatalf("state = %s, want rolling_out", got.State)
		}
		// First verification tick must NOT fail immediately despite merge being >20m old.
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if step := g.steps(t, run.RunID, 1)["rollout"]; step.Status != hubstore.ReleaseStepRunning {
			t.Fatalf("rollout step immediately after entering rolling_out = %s (%s), want running", step.Status, step.DetailJSON)
		}
		// Once ReleaseRolloutVerifyTimeout elapses from verification start, it DOES time out.
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseRolloutVerifyTimeout + time.Minute)
		g.tick(t)
		if step := g.steps(t, run.RunID, 1)["rollout"]; step.Status != hubstore.ReleaseStepFailed {
			t.Fatalf("rollout step after %s of verification = %s (%s), want failed", hubsupervisor.ReleaseRolloutVerifyTimeout, step.Status, step.DetailJSON)
		}
	})

	t.Run("adopted staged-monorepo pin PR merged earlier finds its deploy run by commit SHA", func(t *testing.T) {
		ctx := context.Background()
		g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
		g.pol.Fleet, g.pol.RolloutRepo, g.pol.RolloutFile, g.pol.RolloutMarker = false, "", "", ""
		g.pol.Soak.Probes = quietSignals{}
		p := g.plan(t, rcPlan)
		p.Archetype, p.UpdatedAt = string(releasecontrol.ArchetypeStagedMonorepo), g.clk.now()
		if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
			t.Fatal(err)
		}
		const pin = 20
		mergeSHA := fmt.Sprintf("%040x", 0xabc000+pin)
		// Start with checks PENDING so the hub discovers the open pin PR and records RolloutPR=20 without merging it.
		g.f.addPR(repoID, supervisorforge.PRSummary{Number: pin, Title: "chore: pin instances to 0.16.0", HeadRef: "release-pin/0.16.0", BaseRef: "main",
			HeadSHA: "9999999999999999999999999999999999999999", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "PENDING"}, "instances/prod.yaml")
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")

		for range 20 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			if st := g.steps(t, run.RunID, 1)["rollout"]; strings.Contains(st.DetailJSON, `"rollout_pr":20`) {
				break
			}
		}
		if st := g.steps(t, run.RunID, 1)["rollout"]; !strings.Contains(st.DetailJSON, `"rollout_pr":20`) {
			t.Fatalf("rollout step did not record pin PR 20: %+v", st)
		}
		// Hand-merge the pin PR and record its deploy run at the real merge time (30m before hub notices).
		realMergeAt := g.clk.now()
		g.f.setPR(repoID, pin, func(pr *fakeRCPR) {
			pr.merged = true
			pr.mergeSHA = mergeSHA
			pr.pr.MergedAt = realMergeAt
		})
		g.f.setWorkflowRuns(repoID, "asherah_deploy.yml", github.WorkflowRun{
			DatabaseID: 2, Status: "completed", Conclusion: "success", HeadSHA: mergeSHA, CreatedAt: realMergeAt,
		})
		// Hub wakes up 30 minutes later: must adopt the merge, record the PR's real merged_at, and find the 30-min-old deploy run by SHA.
		g.clk.t = g.clk.t.Add(30 * time.Minute)
		g.tick(t)
		st := g.steps(t, run.RunID, 1)["rollout"]
		if st.Status != hubstore.ReleaseStepSucceeded {
			t.Fatalf("rollout step after adopting 30m-old merge = %s (%s), want succeeded", st.Status, st.DetailJSON)
		}
		var pinDet struct {
			MergedAt *time.Time `json:"merged_at"`
		}
		if err := json.Unmarshal([]byte(st.DetailJSON), &pinDet); err != nil || pinDet.MergedAt == nil || !pinDet.MergedAt.Equal(realMergeAt) {
			t.Fatalf("rollout merged_at = %v (err=%v), want %s (detail=%s)", pinDet.MergedAt, err, realMergeAt, st.DetailJSON)
		}
	})

	t.Run("adopted versioned-artifact merge discovered late waits for runtime instead of diagnosing immediately", func(t *testing.T) {
		g := newRCRig(t, `{"items":[{"pr":10,"coupling":"companion"}],"companions":[{"repo":"tehomio/tevel","pr":3598,"kind":"rollout"}],"databaseRollback":"proven"}`)
		g.pol.Fleet = false
		g.f.onMerge = nil
		// Keep companion checks PENDING so the hub commits the tag and records rollout_pr without merging.
		g.f.setPR(rcTevel, rcCompanion, func(pr *fakeRCPR) {
			pr.pr.ChecksState = "PENDING"
		})
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")

		for range 20 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			if st := g.steps(t, run.RunID, 1)["rollout"]; strings.Contains(st.DetailJSON, fmt.Sprintf(`"rollout_pr":%d`, rcCompanion)) {
				break
			}
		}
		if st := g.steps(t, run.RunID, 1)["rollout"]; !strings.Contains(st.DetailJSON, fmt.Sprintf(`"rollout_pr":%d`, rcCompanion)) {
			t.Fatalf("rollout step did not record companion PR %d: %+v", rcCompanion, st)
		}

		// Hand-merge the companion PR 30 minutes before the hub notices; runtime is still on 0.15.0.
		realMergeAt := g.clk.now()
		g.f.setPR(rcTevel, rcCompanion, func(pr *fakeRCPR) {
			pr.merged = true
			pr.mergeSHA = fmt.Sprintf("%040x", 0xabc000+rcCompanion)
			pr.pr.MergedAt = realMergeAt
		})
		g.clk.t = g.clk.t.Add(30 * time.Minute)
		g.tick(t)
		st := g.steps(t, run.RunID, 1)["rollout"]
		if st.Status != hubstore.ReleaseStepRunning {
			t.Fatalf("rollout step on first check after 30m-old adopted merge = %s (%s), want running (waiting for runtime)", st.Status, st.DetailJSON)
		}
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingOut {
			t.Fatalf("run state = %s, want rolling_out", got.State)
		}

		// Once the hub restarts on 0.16.0 within ReleaseRolloutVerifyTimeout of VerifySince, rollout succeeds.
		g.rt.set("0.16.0", "boot-2", g.clk.now())
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if st := g.steps(t, run.RunID, 1)["rollout"]; st.Status != hubstore.ReleaseStepSucceeded {
			t.Fatalf("rollout step after runtime reached 0.16.0 = %s (%s), want succeeded", st.Status, st.DetailJSON)
		}
	})

	t.Run("adopted versioned-artifact revert discovered late waits for runtime instead of failing rollback immediately", func(t *testing.T) {
		g := newRCRig(t, `{"items":[{"pr":10,"coupling":"companion"}],"companions":[{"repo":"tehomio/tevel","pr":3598,"kind":"rollout"}],"databaseRollback":"proven"}`)
		g.pol.Fleet = false
		g.f.revertChecks = "PENDING"
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 30)

		// Fail soak -> triggers rollback. Hub opens revert PR with PENDING checks and waits.
		if _, err := g.c.FailSoak(context.Background(), run.RunID, "regression", supActor); err != nil {
			t.Fatal(err)
		}
		g.f.onMerge = nil
		var revertPR int
		for range 10 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			rb := g.steps(t, run.RunID, 1)["rollback"]
			var det struct {
				RolloutPR int `json:"rollout_pr"`
			}
			_ = json.Unmarshal([]byte(rb.DetailJSON), &det)
			if det.RolloutPR > 0 {
				revertPR = det.RolloutPR
				break
			}
		}
		if revertPR == 0 {
			t.Fatal("rollback did not open revert PR")
		}

		// Hand-merge the revert PR 30 minutes before the hub notices; runtime is still on 0.16.0.
		realRevertAt := g.clk.now()
		g.f.setPR(rcTevel, revertPR, func(pr *fakeRCPR) {
			pr.merged = true
			pr.mergeSHA = fmt.Sprintf("%040x", 0xdead00+revertPR)
			pr.pr.MergedAt = realRevertAt
		})
		g.clk.t = g.clk.t.Add(30 * time.Minute)
		g.tick(t)
		rb := g.steps(t, run.RunID, 1)["rollback"]
		if rb.Status != hubstore.ReleaseStepRunning {
			t.Fatalf("rollback step on first check after 30m-old adopted revert = %s (%s), want running (waiting for runtime)", rb.Status, rb.DetailJSON)
		}

		// Once the hub restarts on 0.15.0 within ReleaseRolloutVerifyTimeout of VerifySince, rollback succeeds.
		g.rt.set("0.15.0", "boot-3", g.clk.now())
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if rb := g.steps(t, run.RunID, 1)["rollback"]; rb.Status != hubstore.ReleaseStepSucceeded {
			t.Fatalf("rollback step after runtime returned to 0.15.0 = %s (%s), want succeeded", rb.Status, rb.DetailJSON)
		}
	})

	t.Run("adopted revert PR merged earlier finds its deploy run by commit SHA", func(t *testing.T) {
		ctx := context.Background()
		g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
		g.pol.Fleet = false
		g.pol.RequireProbes = new(true)
		probes := &recordingProbeReader{ok: true, detail: "HTTP 200"}
		g.pol.Soak.Probes = probes
		g.f.revertChecks = "PENDING"
		p := g.plan(t, rcPlan)
		p.Archetype, p.UpdatedAt = string(releasecontrol.ArchetypeContinuousGitOps), g.clk.now()
		if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
			t.Fatal(err)
		}
		run := g.attach(t)
		g.qualify(t, rcItemSHA, "")
		merge := "0000000000000000000000000000000000abc00a"
		for _, wf := range []string{"infra_deploy_safe.yml", "hosts_apply.yml"} {
			g.f.setWorkflowRuns(repoID, wf, github.WorkflowRun{DatabaseID: 1, Status: "completed", Conclusion: "success", HeadSHA: merge})
		}
		g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 30)

		// Fail soak -> triggers rollback. With PENDING checks, the hub opens the revert PR and records rollout_pr without merging it.
		probes.mu.Lock()
		probes.ok, probes.detail = false, "HTTP 503"
		probes.mu.Unlock()
		var revertPR int
		for range 20 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			rb := g.steps(t, run.RunID, 1)["rollback"]
			var det struct {
				RolloutPR       int    `json:"rollout_pr"`
				RolloutMergeSHA string `json:"rollout_merge_sha"`
			}
			_ = json.Unmarshal([]byte(rb.DetailJSON), &det)
			if det.RolloutPR > 0 {
				if det.RolloutMergeSHA != "" {
					t.Fatalf("hub merged revert PR %d despite PENDING checks: %s", det.RolloutPR, rb.DetailJSON)
				}
				revertPR = det.RolloutPR
				break
			}
		}
		if revertPR == 0 {
			t.Fatal("rollback did not open revert PR")
		}

		// Hand-merge the revert PR at realRevertAt and record its deploy runs at that time.
		revertSHA := fmt.Sprintf("%040x", 0xdead00+revertPR)
		realRevertAt := g.clk.now()
		g.f.setPR(repoID, revertPR, func(pr *fakeRCPR) {
			pr.merged = true
			pr.mergeSHA = revertSHA
			pr.pr.MergedAt = realRevertAt
		})
		for _, wf := range []string{"infra_deploy_safe.yml", "hosts_apply.yml"} {
			g.f.setWorkflowRuns(repoID, wf, github.WorkflowRun{
				DatabaseID: 3, Status: "completed", Conclusion: "success", HeadSHA: revertSHA, CreatedAt: realRevertAt,
			})
		}
		probes.mu.Lock()
		probes.ok, probes.detail = true, "HTTP 200"
		probes.mu.Unlock()

		// Hub notices the hand-merged revert 30 minutes later: must adopt it, record realRevertAt, find the 30m-old deploy runs by SHA, and succeed.
		g.clk.t = g.clk.t.Add(30 * time.Minute)
		g.tick(t)
		rb := g.steps(t, run.RunID, 1)["rollback"]
		if rb.Status != hubstore.ReleaseStepSucceeded {
			t.Fatalf("rollback step after adopting 30m-old revert = %s (%s), want succeeded", rb.Status, rb.DetailJSON)
		}
		var rbDet struct {
			MergedAt *time.Time `json:"merged_at"`
		}
		if err := json.Unmarshal([]byte(rb.DetailJSON), &rbDet); err != nil || rbDet.MergedAt == nil || !rbDet.MergedAt.Equal(realRevertAt) {
			t.Fatalf("rollback merged_at = %v (err=%v), want %s (detail=%s)", rbDet.MergedAt, err, realRevertAt, rb.DetailJSON)
		}
	})

	t.Run("missing probe data timeout stops for a person instead of rolling back", func(t *testing.T) {
		ctx := context.Background()
		g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
		g.pol.Fleet = false
		g.pol.RequireProbes = new(true)
		probes := &recordingProbeReader{err: errors.New("probe smoke: no workflow runs found created since merge")}
		g.pol.Soak.Probes = probes
		p := g.plan(t, rcPlan)
		p.Archetype, p.UpdatedAt = string(releasecontrol.ArchetypeContinuousGitOps), g.clk.now()
		if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
			t.Fatal(err)
		}
		run := g.attach(t)
		g.qualify(t, rcItemSHA, "")
		merge := "0000000000000000000000000000000000abc00a"
		for _, wf := range []string{"infra_deploy_safe.yml", "hosts_apply.yml"} {
			g.f.setWorkflowRuns(repoID, wf, github.WorkflowRun{DatabaseID: 1, Status: "completed", Conclusion: "success", HeadSHA: merge})
		}
		for range 10 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			if g.run(t, run.RunID).State == hubstore.ReleaseRunRollingOut {
				break
			}
		}
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingOut {
			t.Fatalf("state = %s, want rolling_out", got.State)
		}
		// Advance past ReleaseRolloutVerifyTimeout (20m) with missing probe data (no definite failure).
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseRolloutVerifyTimeout + time.Minute)
		g.tick(t)
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunNeedsHuman {
			t.Fatalf("state after missing-data verify timeout = %s, want needs_human (must not roll back on missing data)", got.State)
		}
		if rb := g.steps(t, run.RunID, 1)["rollback"]; rb.StepID != "" {
			t.Fatalf("unexpected rollback step created on missing-data verify timeout: %+v", rb)
		}
	})
}

func TestContinuousGitOpsRetryProbeCutoffUsesMainCIStart(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
	g.pol.Fleet = false
	g.pol.RequireProbes = new(true)
	probes := &recordingProbeReader{ok: true, detail: "HTTP 200"}
	g.pol.Soak.Probes = probes
	p := g.plan(t, rcPlan)
	p.Archetype, p.UpdatedAt = string(releasecontrol.ArchetypeContinuousGitOps), g.clk.now()
	if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
		t.Fatal(err)
	}
	run := g.attach(t)
	g.qualify(t, rcItemSHA, "")
	merge := "0000000000000000000000000000000000abc00a"
	for _, wf := range []string{"infra_deploy_safe.yml", "hosts_apply.yml"} {
		g.f.setWorkflowRuns(repoID, wf, github.WorkflowRun{DatabaseID: 1, Status: "completed", Conclusion: "success", HeadSHA: merge})
	}
	// Fail attempt 1 at main_ci so it enters retrying without a rollback (rollback would refuse attempt 2 on continuous-gitops).
	g.f.setRuns(rcMainSHA, github.WorkflowRun{DatabaseID: 900, Status: "completed", Conclusion: "failure", HeadSHA: rcMainSHA})
	g.until(t, run.RunID, hubstore.ReleaseRunRetrying, 15)
	failureRecordedAt := g.clk.now()

	// Open a fix PR so the hub tracks it, then 60 minutes later it merges to main
	// (an hourly probe at +30m on the old code must not pass attempt 2).
	fixSHA := "0000000000000000000000000000000000fix002"
	label := []string{hubsupervisor.ReleaseFixLabelPrefix + run.RunID}
	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 12, Title: "fix: probe", HeadRef: "fix/probe", BaseRef: "main", HeadSHA: fixSHA, Labels: label, ChecksState: "PENDING"}, "internal/a.go")
	g.clk.t = g.clk.t.Add(time.Minute)
	g.tick(t)
	g.clk.t = g.clk.t.Add(59 * time.Minute)
	g.f.setPR(repoID, 12, func(pr *fakeRCPR) {
		pr.merged = true
		pr.mergeSHA = fixSHA
	})
	g.f.heads[repoID+"/main"] = fixSHA
	g.f.setRuns(fixSHA, github.WorkflowRun{DatabaseID: 901, Status: "completed", Conclusion: "success", HeadSHA: fixSHA})
	for _, wf := range []string{"infra_deploy_safe.yml", "hosts_apply.yml"} {
		g.f.setWorkflowRuns(repoID, wf, github.WorkflowRun{DatabaseID: 2, Status: "completed", Conclusion: "success", HeadSHA: fixSHA})
	}
	g.until(t, run.RunID, hubstore.ReleaseRunQualifying, 10)
	g.clk.t = g.clk.t.Add(time.Minute)
	g.qualify(t, fixSHA, "")

	probes.mu.Lock()
	probes.minSeen = nil
	probes.mu.Unlock()

	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 20)

	probes.mu.Lock()
	seen := slices.Clone(probes.minSeen)
	probes.mu.Unlock()
	if len(seen) == 0 {
		t.Fatal("attempt 2 rollout did not pass ProbeMinCreatedAt to probe reader")
	}
	oldHourlyProbeAt := failureRecordedAt.Add(30 * time.Minute)
	for _, cutoff := range seen {
		if cutoff.Before(oldHourlyProbeAt) {
			t.Fatalf("attempt 2 probe cutoff = %s, before old hourly probe %s (failure recorded at %s); want >= attempt 2 main_ci start",
				cutoff.Format(time.RFC3339), oldHourlyProbeAt.Format(time.RFC3339), failureRecordedAt.Format(time.RFC3339))
		}
	}
}

// R3: verifyWorkflows must read all deploy workflows and probes before deciding
// so a hanging/missing workflow never hides a definite workflow or probe failure.
func TestVerifyWorkflowsDefiniteFailureNotHiddenByHangingWorkflow(t *testing.T) {
	setupGitOps := func(t *testing.T, probes releasesoak.ProbeReader) (*rcRig, hubstore.ReleaseRun, string) {
		t.Helper()
		ctx := context.Background()
		g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
		g.pol.Fleet = false
		g.pol.RequireProbes = new(true)
		g.pol.Soak.Probes = probes
		p := g.plan(t, rcPlan)
		p.Archetype, p.UpdatedAt = string(releasecontrol.ArchetypeContinuousGitOps), g.clk.now()
		if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
			t.Fatal(err)
		}
		run := g.attach(t)
		g.qualify(t, rcItemSHA, "")
		mergeSHA := "0000000000000000000000000000000000abc00a"
		return g, run, mergeSHA
	}

	t.Run("hanging first workflow does not hide later failed workflow", func(t *testing.T) {
		probes := &recordingProbeReader{ok: true, detail: "HTTP 200"}
		g, run, mergeSHA := setupGitOps(t, probes)
		g.f.setWorkflowRuns(repoID, "infra_deploy_safe.yml", github.WorkflowRun{
			DatabaseID: 1, Status: "in_progress", HeadSHA: mergeSHA,
		})
		g.f.setWorkflowRuns(repoID, "hosts_apply.yml", github.WorkflowRun{
			DatabaseID: 2, Status: "completed", Conclusion: "failure", HeadSHA: mergeSHA,
		})
		g.until(t, run.RunID, hubstore.ReleaseRunRollingBack, 15)
		ro := g.steps(t, run.RunID, 1)["rollout"]
		if ro.Status != hubstore.ReleaseStepFailed {
			t.Fatalf("rollout status = %s, want failed", ro.Status)
		}
		if !strings.Contains(ro.DetailJSON, "hosts_apply.yml") {
			t.Fatalf("rollout detail = %s, want it to name hosts_apply.yml", ro.DetailJSON)
		}
	})

	t.Run("hanging workflow does not hide failing URL probe", func(t *testing.T) {
		probes := &recordingProbeReader{ok: false, detail: "HTTP 503"}
		g, run, mergeSHA := setupGitOps(t, probes)
		g.f.setWorkflowRuns(repoID, "infra_deploy_safe.yml", github.WorkflowRun{
			DatabaseID: 1, Status: "in_progress", HeadSHA: mergeSHA,
		})
		g.f.setWorkflowRuns(repoID, "hosts_apply.yml", github.WorkflowRun{
			DatabaseID: 2, Status: "completed", Conclusion: "success", HeadSHA: mergeSHA,
		})
		for range 10 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			if g.run(t, run.RunID).State == hubstore.ReleaseRunRollingOut {
				break
			}
		}
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingOut {
			t.Fatalf("state = %s, want rolling_out", got.State)
		}
		// Advance past ReleaseRolloutVerifyTimeout: definite probe failure must trigger
		// diagnosis/rollback (not needs_human on missing data) and name HTTP 503.
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseRolloutVerifyTimeout + time.Minute)
		g.tick(t)
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingBack {
			t.Fatalf("state after hanging workflow + 503 probe = %s, want rolling_back", got.State)
		}
		ro := g.steps(t, run.RunID, 1)["rollout"]
		for _, want := range []string{"HTTP 503", "infra_deploy_safe.yml"} {
			if !strings.Contains(ro.DetailJSON, want) {
				t.Fatalf("rollout detail = %s, want it to include %q", ro.DetailJSON, want)
			}
		}
	})

	t.Run("missing data timeout names all missing workflows and probes", func(t *testing.T) {
		probes := &recordingProbeReader{err: errors.New("probe smoke: no workflow runs")}
		g, run, mergeSHA := setupGitOps(t, probes)
		g.f.setWorkflowRuns(repoID, "infra_deploy_safe.yml", github.WorkflowRun{
			DatabaseID: 1, Status: "in_progress", HeadSHA: mergeSHA,
		})
		// hosts_apply.yml has no run yet; probe reader returns an error.
		for range 10 {
			g.clk.t = g.clk.t.Add(time.Minute)
			g.tick(t)
			if g.run(t, run.RunID).State == hubstore.ReleaseRunRollingOut {
				break
			}
		}
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseRolloutVerifyTimeout + time.Minute)
		g.tick(t)
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunNeedsHuman {
			t.Fatalf("state = %s, want needs_human", got.State)
		}
		ro := g.steps(t, run.RunID, 1)["rollout"]
		for _, want := range []string{"infra_deploy_safe.yml", "hosts_apply.yml", "probe smoke"} {
			if !strings.Contains(ro.DetailJSON, want) {
				t.Fatalf("rollout detail = %s, want missing item %q", ro.DetailJSON, want)
			}
		}
	})
}

type timestampedProbeRun struct {
	createdAt time.Time
	ok        bool
	detail    string
}

type workflowCutoffProbeReader struct {
	mu      sync.Mutex
	runs    []timestampedProbeRun
	minSeen []time.Time
}

func (p *workflowCutoffProbeReader) RunProbes(ctx context.Context) ([]releasesoak.ProbeReading, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	cutoff, hasMin := releasesoak.ProbeMinCreatedAt(ctx)
	if hasMin {
		p.minSeen = append(p.minSeen, cutoff)
	}
	for i := len(p.runs) - 1; i >= 0; i-- {
		r := p.runs[i]
		if hasMin && r.createdAt.Before(cutoff.UTC().Truncate(time.Second)) {
			continue
		}
		return []releasesoak.ProbeReading{{Name: "smoke", OK: r.ok, Detail: r.detail}}, nil
	}
	return nil, errors.New("probe smoke: no workflow runs found created since cutoff")
}

// R4: workflow probe cut-off must be the completion time of the last deploy
// workflow run (not the merge timestamp), both during rollout verification and
// during the soak.
func TestWorkflowProbeCutoffUsesLastDeployWorkflowCompletion(t *testing.T) {
	ctx := context.Background()
	g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
	g.pol.Fleet = false
	g.pol.RequireProbes = new(true)
	g.pol.SoakMinutes = 15
	probes := &workflowCutoffProbeReader{}
	g.pol.Soak.Probes = probes

	p := g.plan(t, rcPlan)
	p.Archetype, p.UpdatedAt = string(releasecontrol.ArchetypeContinuousGitOps), g.clk.now()
	if err := g.st.UpdateReleasePlanIfState(ctx, p, p.State); err != nil {
		t.Fatal(err)
	}
	run := g.attach(t)
	g.qualify(t, rcItemSHA, "")

	// Advance to merge (T = 0:00).
	mergeSHA := "0000000000000000000000000000000000abc00a"
	for range 10 {
		g.tick(t)
		if g.steps(t, run.RunID, 1)["merge"].Status == hubstore.ReleaseStepSucceeded {
			break
		}
	}
	mergeAt := g.clk.now()

	// T = 0:01: a workflow probe runs on the OLD code and passes.
	probes.mu.Lock()
	probes.runs = append(probes.runs, timestampedProbeRun{createdAt: mergeAt.Add(time.Minute), ok: true, detail: "old-code green"})
	probes.mu.Unlock()

	// T = 0:05: first deploy workflow finishes; T = 0:10: second deploy workflow finishes.
	deployDoneAt := mergeAt.Add(10 * time.Minute)
	g.f.setWorkflowRuns(repoID, "infra_deploy_safe.yml", github.WorkflowRun{
		DatabaseID: 1, Status: "completed", Conclusion: "success", HeadSHA: mergeSHA,
		CreatedAt: mergeAt, UpdatedAt: mergeAt.Add(5 * time.Minute),
	})
	g.f.setWorkflowRuns(repoID, "hosts_apply.yml", github.WorkflowRun{
		DatabaseID: 2, Status: "completed", Conclusion: "success", HeadSHA: mergeSHA,
		CreatedAt: mergeAt.Add(5 * time.Minute), UpdatedAt: deployDoneAt,
	})

	// At T = 0:11 with only the 0:01 pre-deploy probe, rollout must still be waiting.
	g.clk.t = deployDoneAt.Add(time.Minute)
	g.tick(t)
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunRollingOut {
		t.Fatalf("state at T=0:11 with only pre-deploy probe = %s, want rolling_out", got.State)
	}

	// At T = 0:12 a post-deploy probe passes: rollout succeeds and enters soaking.
	g.clk.t = deployDoneAt.Add(2 * time.Minute)
	probes.mu.Lock()
	probes.runs = append(probes.runs, timestampedProbeRun{createdAt: deployDoneAt.Add(2 * time.Minute), ok: true, detail: "new-code green"})
	probes.mu.Unlock()

	g.until(t, run.RunID, hubstore.ReleaseRunSoaking, 10)
	probes.mu.Lock()
	probes.minSeen = nil
	probes.mu.Unlock()

	// Advance through soak and verify soak passed deployDoneAt as ProbeMinCreatedAt.
	for range 20 {
		g.clk.t = g.clk.t.Add(time.Minute)
		g.tick(t)
		if g.run(t, run.RunID).State == hubstore.ReleaseRunReleased {
			break
		}
	}
	if got := g.run(t, run.RunID); got.State != hubstore.ReleaseRunReleased {
		t.Fatalf("state after post-deploy probe and soak = %s, want released", got.State)
	}
	probes.mu.Lock()
	soakCutoffs := slices.Clone(probes.minSeen)
	probes.mu.Unlock()
	if len(soakCutoffs) == 0 {
		t.Fatal("soak did not invoke probe reader")
	}
	for _, cutoff := range soakCutoffs {
		if !cutoff.Equal(deployDoneAt) {
			t.Fatalf("soak probe cutoff = %s, want last deploy completion %s", cutoff.Format(time.RFC3339), deployDoneAt.Format(time.RFC3339))
		}
	}
}

func TestReleaseControlIngestsMainTipQualAndAcceptsBaseCommitReleasePR(t *testing.T) {
	ctx := context.Background()
	const otherMainSHA = "9999999999999999999999999999999999999999"

	g := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
	run := g.attach(t)

	// Advance through prepare, merge, and main_ci so StepMainCI records rcMainSHA.
	for range 10 {
		g.tick(t)
		if g.steps(t, run.RunID, 1)[string(releasecontrol.StepMainCI)].Status == hubstore.ReleaseStepSucceeded {
			break
		}
	}
	if got := g.steps(t, run.RunID, 1)[string(releasecontrol.StepMainCI)]; got.Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("StepMainCI = %s, want succeeded", got.Status)
	}

	// Move branch tip in forge to another SHA: execQualification MUST use
	// StepMainCI's detail.HeadSHA (rcMainSHA), not a fresh BranchHeadSHA read.
	g.f.heads[repoID+"/main"] = otherMainSHA
	g.f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow,
		github.WorkflowRun{
			DatabaseID: 701, HeadSHA: rcMainSHA, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "success", RunAttempt: 1,
			CreatedAt: g.clk.now(), UpdatedAt: g.clk.now(),
		},
	)
	g.f.setRunJobs(701, forge.RunJobsResult{Jobs: []forge.ActionsJob{
		{Name: "rc_sandbox_layer1", Status: "completed", Conclusion: "success", RunMS: 12000},
		{Name: "rc_attest", Status: "completed", Conclusion: "success", RunMS: 2000},
	}})
	g.f.setArtifact(repoID, 701, "rc-sandbox-report", "lotan-rc-sandbox-report.json",
		[]byte(`{"schema":"lotan.release.sandbox/v1","rc_version":"0.16.0-rc.1","head_sha":"`+rcMainSHA+`","verdict":"passed","database_rollback":"proven","elapsed_s":12,"stages":[{"name":"golden_tier_a","status":"passed","duration_ms":1000}]}`))

	// Tick controller (ingests qualification), then advance pipeline so plan moves past qualifying.
	g.tick(t)
	plMgr := &hubsupervisor.ReleasePipelineManager{
		Store: g.st, Forge: g.f, Control: g.c, Now: g.clk.now,
		Policy: func(hubstore.Repo) hubsupervisor.ReleasePipelineRepoPolicy { return pipelinePolicy() },
	}
	if _, err := plMgr.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	q, err := g.st.LatestQualificationForSHA(ctx, repoID, rcMainSHA, "")
	if err != nil {
		t.Fatalf("expected ingested qualification for %s: %v", rcMainSHA, err)
	}
	if q.Status != hubstore.ReleaseQualPassed || q.PlanID != rcPlan {
		t.Fatalf("ingested qualification = %+v, want passed for %s", q, rcPlan)
	}

	// Advance through qualification and promote into release.
	for range 10 {
		g.tick(t)
		if g.steps(t, run.RunID, 1)[string(releasecontrol.StepPromote)].Status == hubstore.ReleaseStepSucceeded {
			break
		}
	}
	if got := g.steps(t, run.RunID, 1)[string(releasecontrol.StepQualification)]; got.Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("StepQualification = %s, want succeeded", got.Status)
	}

	// Register a released Release Please PR whose HeadSHA != rcMainSHA but BaseSHA == rcMainSHA.
	if err := g.st.UpsertReleasePR(ctx, hubstore.ReleasePR{
		HubRepoID: repoID, PRNumber: 30, HeadRef: "release-please--branches--main", BaseRef: "main",
		HeadSHA: rcRelSHA, BaseSHA: rcMainSHA, State: hubstore.ReleasePRReleased,
		Version: "0.16.0", BumpKind: hubstore.ReleasePRBumpMinor,
	}); err != nil {
		t.Fatal(err)
	}

	// Extra file fails closed: StepRelease must stay waiting.
	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 30, HeadSHA: rcRelSHA, BaseRef: "main", BaseSHA: rcMainSHA},
		".release-please-manifest.json", "CHANGELOG.md", "go.mod")
	g.tick(t)
	if got := g.steps(t, run.RunID, 1)[string(releasecontrol.StepRelease)]; got.Status == hubstore.ReleaseStepSucceeded {
		t.Fatalf("StepRelease succeeded with disallowed file in release PR")
	}

	// Forge error fails closed: StepRelease must stay waiting.
	g.f.addPR(repoID, supervisorforge.PRSummary{Number: 30, HeadSHA: rcRelSHA, BaseRef: "main", BaseSHA: rcMainSHA},
		".release-please-manifest.json", "CHANGELOG.md")
	g.f.readFileErr = errors.New("forge 503")
	g.tick(t)
	if got := g.steps(t, run.RunID, 1)[string(releasecontrol.StepRelease)]; got.Status == hubstore.ReleaseStepSucceeded {
		t.Fatalf("StepRelease succeeded on forge read error")
	}
	g.f.readFileErr = nil

	// Manifest + changelog only: StepRelease succeeds via baseSHA.
	g.tick(t)
	if got := g.steps(t, run.RunID, 1)[string(releasecontrol.StepRelease)]; got.Status != hubstore.ReleaseStepSucceeded {
		t.Fatalf("StepRelease = %s (%s), want succeeded via verified baseSHA", got.Status, got.DetailJSON)
	}

	// Attempt 2 ignores attempt 1's SHA (rcMainSHA) during execQualification.
	t.Run("attempt 2 ignores attempt 1 mainTip SHA", func(t *testing.T) {
		g2 := newRCRig(t, `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`)
		run2 := g2.attach(t)
		// Seed attempt 1 StepQualification with rcMainSHA and move run2 to attempt 2 at StepQualification.
		now := g2.clk.now()
		if _, err := g2.st.CreateReleaseStep(ctx, hubstore.ReleaseStep{
			StepID: "a1-qual", RunID: run2.RunID, Attempt: 1, Seq: 4, Kind: string(releasecontrol.StepQualification),
			Status: hubstore.ReleaseStepSucceeded, DetailJSON: `{"head_sha":"` + rcMainSHA + `"}`, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		rRow := g2.run(t, run2.RunID)
		prevUpdated := rRow.UpdatedAt
		rRow.Attempt = 2
		rRow.State = hubstore.ReleaseRunQualifying
		rRow.UpdatedAt = now
		if err := g2.st.UpdateReleaseRunIfState(ctx, rRow, hubstore.ReleaseRunPreparing, prevUpdated); err != nil {
			t.Fatal(err)
		}
		for _, stp := range []hubstore.ReleaseStep{
			{StepID: "a2-prep", RunID: run2.RunID, Attempt: 2, Seq: 1, Kind: string(releasecontrol.StepPrepare), Status: hubstore.ReleaseStepSucceeded, DetailJSON: `{}`, UpdatedAt: now},
			{StepID: "a2-merge", RunID: run2.RunID, Attempt: 2, Seq: 2, Kind: string(releasecontrol.StepMerge), Status: hubstore.ReleaseStepSucceeded, DetailJSON: `{}`, UpdatedAt: now},
			{StepID: "a2-mainci", RunID: run2.RunID, Attempt: 2, Seq: 3, Kind: string(releasecontrol.StepMainCI), Status: hubstore.ReleaseStepSucceeded, DetailJSON: `{"head_sha":"` + rcMainSHA + `"}`, UpdatedAt: now},
			{StepID: "a2-qual", RunID: run2.RunID, Attempt: 2, Seq: 4, Kind: string(releasecontrol.StepQualification), Status: hubstore.ReleaseStepPending, DetailJSON: `{}`, UpdatedAt: now},
		} {
			if _, err := g2.st.CreateReleaseStep(ctx, stp); err != nil {
				t.Fatal(err)
			}
		}
		g2.f.setWorkflowRuns(repoID, hubsupervisor.DefaultRCQualifyWorkflow, github.WorkflowRun{
			DatabaseID: 702, HeadSHA: rcMainSHA, HeadBranch: "main", Event: "push",
			Status: "completed", Conclusion: "success", RunAttempt: 1,
		})
		g2.f.setRunJobs(702, forge.RunJobsResult{Jobs: []forge.ActionsJob{
			{Name: "rc_sandbox_layer1", Status: "completed", Conclusion: "success"},
			{Name: "rc_attest", Status: "completed", Conclusion: "success"},
		}})
		g2.tick(t)
		if _, err := g2.st.LatestQualificationForSHA(ctx, repoID, rcMainSHA, ""); !errors.Is(err, hubstore.ErrNotFound) {
			t.Fatalf("attempt 2 must not ingest attempt 1 SHA, got err = %v", err)
		}
	})
}

func TestReleaseControlFluxPRTriggersChecksOnce(t *testing.T) {
	ctx := context.Background()

	// Helper: build a tag-only Flux rollout run positioned at StepRollout.
	setupRollout := func(t *testing.T, controlJSON string, checksState string, checksHeld bool) (*rcRig, hubstore.ReleaseRun) {
		t.Helper()
		g := newRCRig(t, controlJSON)
		g.f.setPR(rcTevel, rcFluxPR, func(p *fakeRCPR) {
			p.pr.ChecksState = "PENDING"
			p.pr.ChecksHeld = false
		})
		g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) {
			p.pr.ChecksState = "PENDING"
			p.pr.ChecksHeld = false
		})
		run := g.attach(t)
		g.qualify(t, rcRelSHA, "0.16.0")
		g.until(t, run.RunID, hubstore.ReleaseRunRollingOut, 25)
		g.f.setPR(rcTevel, rcFluxPR, func(p *fakeRCPR) {
			p.pr.ChecksState = checksState
			p.pr.ChecksHeld = checksHeld
		})
		g.f.setPR(rcTevel, rcCompanion, func(p *fakeRCPR) {
			p.pr.ChecksState = checksState
			p.pr.ChecksHeld = checksHeld
		})
		return g, run
	}

	const tagOnlyControl = `{"items":[{"pr":10,"coupling":"none"}],"databaseRollback":"proven"}`

	t.Run("triggers once after grace, never repeats on restart or manual resume", func(t *testing.T) {
		g, run := setupRollout(t, tagOnlyControl, "", false)

		// First tick at rollout records MergeSince; grace has not elapsed yet.
		g.tick(t)
		if g.f.count("empty-commit ") != 0 {
			t.Fatalf("empty commits before grace = %d, want 0", g.f.count("empty-commit "))
		}

		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseFluxChecksGrace)
		g.tick(t)
		if g.f.count("empty-commit ") != 1 {
			t.Fatalf("empty commits after grace = %d, want 1", g.f.count("empty-commit "))
		}
		if stp := g.steps(t, run.RunID, 1)[string(releasecontrol.StepRollout)]; stp.Status == hubstore.ReleaseStepFailed {
			t.Fatalf("rollout step failed right after trigger: %s", stp.DetailJSON)
		}
		if got := g.run(t, run.RunID).State; got == hubstore.ReleaseRunNeedsHuman {
			t.Fatalf("run state right after trigger = %s, want not needs_human", got)
		}

		// If checks stay empty across ticks and across a server restart, never trigger a second time.
		g.clk.t = g.clk.t.Add(2 * hubsupervisor.ReleaseFluxChecksGrace)
		g.tick(t)
		if stp := g.steps(t, run.RunID, 1)[string(releasecontrol.StepRollout)]; stp.Status == hubstore.ReleaseStepFailed {
			t.Fatalf("rollout step failed while waiting for checks after trigger: %s", stp.DetailJSON)
		}
		if got := g.run(t, run.RunID).State; got == hubstore.ReleaseRunNeedsHuman {
			t.Fatalf("run state before 1h timeout = %s, want not needs_human", got)
		}
		g.c = g.controller(t)
		g.clk.t = g.clk.t.Add(2 * hubsupervisor.ReleaseFluxChecksGrace)
		g.tick(t)
		if g.f.count("empty-commit ") != 1 {
			t.Fatalf("empty commits after restart = %d, want 1", g.f.count("empty-commit "))
		}

		// After the 1h merge-wait stall and a manual resume, still never trigger a second time.
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseMergeWaitTimeout)
		g.tick(t)
		if got := g.run(t, run.RunID).State; got != hubstore.ReleaseRunNeedsHuman {
			t.Fatalf("state after merge wait timeout = %s, want needs_human", got)
		}
		nh := escalations(g, hubsupervisor.WakeReleaseNeedsHuman)
		if len(nh) == 0 {
			t.Fatalf("expected WakeReleaseNeedsHuman after 1h timeout")
		}
		last := nh[len(nh)-1]
		stops, _ := last.Facts["stops"].([]string)
		if !slices.Contains(stops, "merge-stuck") || !strings.Contains(last.Summary, "did not merge within") {
			t.Fatalf("1h timeout stop = (stops=%v, summary=%q), want merge-stuck", stops, last.Summary)
		}
		if _, err := g.c.Resume(ctx, run.RunID, false, adminActor); err != nil {
			t.Fatalf("Resume: %v", err)
		}
		g.tick(t) // initializes MergeSince on resumed step
		g.clk.t = g.clk.t.Add(2 * hubsupervisor.ReleaseFluxChecksGrace)
		g.tick(t)
		if g.f.count("empty-commit ") != 1 {
			t.Fatalf("empty commits after manual resume = %d, want 1", g.f.count("empty-commit "))
		}
	})

	t.Run("failed CreateEmptyCommit does not retry after restart", func(t *testing.T) {
		g, _ := setupRollout(t, tagOnlyControl, "", false)
		g.tick(t)
		g.f.emptyCommitErr = errors.New("github 502")
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseFluxChecksGrace)
		g.tick(t)
		g.f.emptyCommitErr = nil
		g.c = g.controller(t)
		g.clk.t = g.clk.t.Add(2 * hubsupervisor.ReleaseFluxChecksGrace)
		g.tick(t)
		g.tick(t)
		g.tick(t)
		if g.f.count("empty-commit ") != 1 {
			t.Fatalf("empty commits after failed attempt and restart = %d, want 1", g.f.count("empty-commit "))
		}
	})

	t.Run("crash after CreateEmptyCommit before post-commit save does not retry after restart", func(t *testing.T) {
		g, _ := setupRollout(t, tagOnlyControl, "", false)
		crashStore := &stepWriteErrStore{Store: g.st}
		g.ctlStore = crashStore
		g.c = g.controller(t)

		// First tick records MergeSince at the initial PR head.
		g.tick(t)

		// Once CreateEmptyCommit succeeds, block all subsequent step writes from
		// the old controller to model a crash before the post-commit save.
		g.f.onEmptyCommit = func() {
			crashStore.setErr(errors.New("process crashed before post-commit save"))
		}
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseFluxChecksGrace)
		if _, err := g.c.Tick(ctx); err == nil {
			t.Fatalf("Tick after simulated crash succeeded, want error from blocked post-commit save")
		}
		if g.f.count("empty-commit ") != 1 {
			t.Fatalf("empty commits at crash = %d, want 1", g.f.count("empty-commit "))
		}

		// Rebuild the controller on the same underlying store. The first tick
		// observes the new head SHA from the empty commit and starts MergeSince;
		// advancing past 2*ReleaseFluxChecksGrace and ticking 3 times must not
		// trigger a second empty commit.
		g.f.onEmptyCommit = nil
		g.ctlStore = nil
		g.c = g.controller(t)
		g.tick(t)
		g.clk.t = g.clk.t.Add(2 * hubsupervisor.ReleaseFluxChecksGrace)
		g.tick(t)
		g.tick(t)
		g.tick(t)
		if g.f.count("empty-commit ") != 1 {
			t.Fatalf("empty commits after crash and restart = %d, want 1", g.f.count("empty-commit "))
		}
	})

	t.Run("ErrCommitConflict waits without failing the step", func(t *testing.T) {
		g, run := setupRollout(t, tagOnlyControl, "", false)
		g.tick(t)
		g.f.emptyCommitErr = hubforge.ErrCommitConflict
		g.clk.t = g.clk.t.Add(hubsupervisor.ReleaseFluxChecksGrace)
		g.tick(t)
		if g.f.count("empty-commit ") != 1 {
			t.Fatalf("empty commits = %d, want 1", g.f.count("empty-commit "))
		}
		if got := g.steps(t, run.RunID, 1)[string(releasecontrol.StepRollout)]; got.Status == hubstore.ReleaseStepFailed {
			t.Fatalf("StepRollout failed on ErrCommitConflict: %s", got.DetailJSON)
		}
	})

	t.Run("never triggers on companion PR, PENDING, or ChecksHeld", func(t *testing.T) {
		cases := []struct {
			name    string
			control string
			checks  string
			held    bool
		}{
			{"companion PR", lotanControl, "", false},
			{"pending checks", tagOnlyControl, "PENDING", false},
			{"held checks", tagOnlyControl, "", true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				g, _ := setupRollout(t, tc.control, tc.checks, tc.held)
				g.tick(t)
				g.clk.t = g.clk.t.Add(2 * hubsupervisor.ReleaseFluxChecksGrace)
				g.tick(t)
				if g.f.count("empty-commit ") != 0 {
					t.Fatalf("empty commits for %s = %d, want 0", tc.name, g.f.count("empty-commit "))
				}
			})
		}
	})

	t.Run("respects release hold and admin ownership", func(t *testing.T) {
		g, _ := setupRollout(t, tagOnlyControl, "", false)
		g.tick(t)
		if _, err := g.st.SetReleaseOwner(ctx, hubstore.ReleaseOwnerUpdate{
			HubRepoID: repoID, OwnerRole: hubserver.RoleAdmin, OwnerName: "aaron", Now: g.clk.now(),
		}); err != nil {
			t.Fatal(err)
		}
		g.clk.t = g.clk.t.Add(2 * hubsupervisor.ReleaseFluxChecksGrace)
		g.tick(t)
		if g.f.count("empty-commit ") != 0 {
			t.Fatalf("empty commits while admin owns release = %d, want 0", g.f.count("empty-commit "))
		}
	})

	t.Run("fork or unknown head repository skips CreateEmptyCommit and waits", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			headRepo string
		}{
			{name: "fork", headRepo: "external-fork/tevel"},
			{name: "unknown_or_deleted_fork", headRepo: ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				g, run := setupRollout(t, tagOnlyControl, "", false)
				g.f.setPR(rcTevel, rcFluxPR, func(p *fakeRCPR) {
					p.pr.HeadRepo = tc.headRepo
				})
				g.tick(t)
				g.clk.t = g.clk.t.Add(2 * hubsupervisor.ReleaseFluxChecksGrace)
				g.tick(t)
				if g.f.count("empty-commit ") != 0 {
					t.Fatalf("empty commits for %s = %d, want 0", tc.name, g.f.count("empty-commit "))
				}
				stp := g.steps(t, run.RunID, 1)[string(releasecontrol.StepRollout)]
				if stp.Status == hubstore.ReleaseStepFailed {
					t.Fatalf("StepRollout failed on %s PR: %s", tc.name, stp.DetailJSON)
				}
				if !strings.Contains(stp.DetailJSON, "fork or unknown repository") {
					t.Fatalf("StepRollout detail = %s, want clear fork/unknown skip reason", stp.DetailJSON)
				}
			})
		}
	})
}
