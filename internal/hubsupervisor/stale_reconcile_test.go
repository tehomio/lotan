package hubsupervisor_test

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// TestStaleReconcilerClearsWhatNoLongerNeedsAHuman pins the reconcile rules:
// an escalation or pending card whose bead closed or whose pull request
// merged, closed or moved on is closed or withdrawn; an escalation a fix bead
// is already draining is parked until that bead is no longer active; anything
// still live, outside a hub repository or not about a PR is left alone, as is
// a closeout escalation whose epic's only open children are post-merge work
// (which cannot run until the release succeeds) or a research epic left open.
func TestStaleReconcilerClearsWhatNoLongerNeedsAHuman(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	forge := supervisorforge.NewFakeClient()
	forge.PRs = []supervisorforge.PRSummary{{Number: 5, HeadSHA: shaB}, {Number: 6, HeadSHA: shaA}}
	tracker := newFakeDoltTracker("b",
		beads.Record{ID: "b-open"},
		beads.Record{ID: "b-closed", Status: beads.StatusClosed},
		beads.Record{ID: "fix-1", Status: beads.StatusInProgress, Title: "fix(ci): repair PR #6"},
		beads.Record{ID: "b-epic", IssueType: "epic"},
		beads.Record{ID: "b-epic.1", Parent: "b-epic", Labels: []string{"post-merge"}},
		beads.Record{ID: "b-res", IssueType: "epic"},
		beads.Record{ID: "b-res.1", Parent: "b-res"},
	)
	for _, a := range []hubstore.Approval{
		{ApprovalID: "ap-merged", Kind: supervisorflows.RenovateMergeApprovalKind, TargetRef: "#4", DetailsJSON: `{"head_sha":"` + shaA + `"}`},
		{ApprovalID: "ap-moved", Kind: supervisorflows.RenovateMergeApprovalKind, TargetRef: "#5", DetailsJSON: `{"head_sha":"` + shaA + `"}`},
		{ApprovalID: "ap-current", Kind: supervisorflows.RenovateMergeApprovalKind, TargetRef: "#6", DetailsJSON: `{"head_sha":"` + shaA + `"}`},
		{ApprovalID: "ap-bead", Kind: supervisorflows.DeployCardKind, TargetRef: "b-closed", DetailsJSON: `{"bead":"b-closed"}`},
		{ApprovalID: "ap-live", Kind: supervisorflows.DeployCardKind, TargetRef: "b-open", DetailsJSON: `{"bead":"b-open"}`},
	} {
		a.HubRepoID, a.Summary, a.CreatedAt = repoID, "card", time.Now()
		if _, err := st.PutApproval(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	esc := func(id, flow, repo, target, bead string) *hubpb.SupervisorEscalation {
		return &hubpb.SupervisorEscalation{Id: id, Flow: flow, Kind: "k", Repo: repo, Target: target, BeadId: bead}
	}
	relay := newFakeEscalations("sup-1",
		esc("e-bead", "deploy", repoID, "x", "b-closed"),
		esc("e-pr-gone", supervisorflows.CloseoutFlowName, "tehomio/alpha", "4", ""),
		esc("e-fixing", supervisorflows.CloseoutFlowName, repoID, "6", ""),
		esc("e-live", supervisorflows.CloseoutFlowName, repoID, "5", ""),
		esc("e-card", supervisorflows.RenovateMergeApprovalKind, repoID, "ap-moved", ""),
		esc("e-local", supervisorflows.CloseoutFlowName, "/home/op/alpha", "4", "b-closed"),
		esc("e-alert", supervisorflows.AlertsFlowName, repoID, "4", ""),
		&hubpb.SupervisorEscalation{Id: "e-release", Flow: supervisorflows.CloseoutFlowName, Kind: supervisorflows.WakeReleaseFailed, Repo: repoID, Target: "b-epic", BeadId: "b-epic"},
		&hubpb.SupervisorEscalation{Id: "e-research", Flow: supervisorflows.CloseoutFlowName, Kind: supervisorflows.WakeResearchEpicOpen, Repo: repoID, Target: "b-res", BeadId: "b-res"},
	)
	var changed []string
	r := &hubsupervisor.StaleReconciler{
		Repos: st, Approvals: st, Escalations: relay, Forge: fakePRSummaries{forge},
		Trackers:          func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		OnApprovalsChange: func(id string) { changed = append(changed, id) },
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}

	pending, err := st.ListApprovals(ctx, hubstore.ApprovalFilter{Status: hubstore.ApprovalPending})
	if err != nil {
		t.Fatal(err)
	}
	var left []string
	for _, a := range pending {
		left = append(left, a.ApprovalID)
	}
	slices.Sort(left)
	if !slices.Equal(left, []string{"ap-current", "ap-live"}) || !slices.Equal(changed, []string{repoID}) {
		t.Fatalf("pending cards = %v (changes %v), want only ap-current and ap-live after one change", left, changed)
	}
	if got := relay.state("sup-1"); !slices.Equal(got, []string{
		"e-alert:needs_decision", "e-fixing:parked", "e-live:needs_decision", "e-local:needs_decision",
		"e-release:needs_decision", "e-research:needs_decision",
	}) {
		t.Fatalf("escalations = %v, want stale ones closed and the one a fix drains parked", got)
	}

	// Once the fix bead is no longer active, the parked escalation returns to
	// the operator's queue.
	if err := tracker.Close("fix-1", "done"); err != nil {
		t.Fatal(err)
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if got := relay.state("sup-1"); !slices.Contains(got, "e-fixing:needs_decision") {
		t.Fatalf("escalations = %v, want e-fixing back in needs_decision", got)
	}
}

// TestLevelFlowRunClosesEscalationsItNoLongerReports pins the server-side twin
// of the runner's level pruning: after a successful run of a server flow, its
// escalations of a level kind that the run no longer emitted are closed, while
// other kinds, other flows, a failed run and a run that could not observe the
// escalation's repository (or anything) change nothing. An escalation with no
// repository is closed only for a hub-wide flow (vault).
func TestLevelFlowRunClosesEscalationsItNoLongerReports(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha"}); err != nil {
		t.Fatal(err)
	}
	flow := &supervisorflows.FakeFlow{FlowName: "lvl", Level: []string{"stuck"}}
	stuckA := supervisorflows.WakeException{Kind: "stuck", Severity: supervisorflows.WakeEscalate, Repo: repoID, Target: "a", DedupKey: "lvl|stuck|a"}
	relay := newFakeEscalations("sup-1",
		&hubpb.SupervisorEscalation{Id: "e-a", Flow: "lvl", Kind: "stuck", Repo: repoID, DedupKey: "lvl|stuck|a"},
		&hubpb.SupervisorEscalation{Id: "e-b", Flow: "lvl", Kind: "stuck", Repo: repoID, DedupKey: "lvl|stuck|b"},
		&hubpb.SupervisorEscalation{Id: "e-norepo", Flow: "lvl", Kind: "stuck", DedupKey: "lvl|stuck|z"},
		&hubpb.SupervisorEscalation{Id: "e-once", Flow: "lvl", Kind: "once", Repo: repoID, DedupKey: "lvl|once|c"},
		&hubpb.SupervisorEscalation{Id: "e-other", Flow: "other", Kind: "stuck", Repo: repoID, DedupKey: "other|stuck|b"},
		&hubpb.SupervisorEscalation{Id: "e-vault", Flow: hubsupervisor.VaultFlowName, Kind: hubsupervisor.WakeVaultReauth, DedupKey: "vault|reauth"},
	)
	h := newHost(t, hubsupervisor.Options{
		Config: config.DefaultSupervisor(),
		Flows:  []supervisorflows.Flow{flow, &hubsupervisor.VaultFlow{Renewer: fakeRenewer{}}},
		Sink:   &fakeSink{},
		Stale:  &hubsupervisor.StaleReconciler{Repos: st, Escalations: relay},
	})

	flow.Set(context.Canceled)
	if err := h.RunFlow(ctx, "lvl"); err == nil {
		t.Fatal("RunFlow of a failing flow succeeded")
	}
	if got := relay.state("sup-1"); len(got) != 6 {
		t.Fatalf("escalations after a failed run = %v, want all 6 kept", got)
	}

	flow.Set(nil, stuckA)
	for _, gap := range []string{"", repoID, "tehomio/alpha"} {
		flow.Hook = func(_ context.Context, env supervisorflows.Env) { env.Unobserved(gap) }
		if err := h.RunFlow(ctx, "lvl"); err != nil {
			t.Fatal(err)
		}
		if got := relay.state("sup-1"); len(got) != 6 {
			t.Fatalf("escalations after a run that did not observe %q = %v, want all 6 kept", gap, got)
		}
	}

	flow.Hook = nil
	if err := h.RunFlow(ctx, "lvl"); err != nil {
		t.Fatal(err)
	}
	if err := h.RunFlow(ctx, hubsupervisor.VaultFlowName); err != nil {
		t.Fatal(err)
	}
	if got := relay.state("sup-1"); !slices.Equal(got, []string{"e-a:needs_decision", "e-norepo:needs_decision", "e-once:needs_decision", "e-other:needs_decision"}) {
		t.Fatalf("escalations = %v, want lvl's unreported level escalation e-b and the renewed vault's e-vault closed", got)
	}
}

// TestUnblockRunKeepsEpicWedgedOfAnUnreadableRepo pins that a server unblock
// run whose tracker read fails for a repository reports it unobserved, so
// level pruning keeps that repository's open epic-wedged escalation.
func TestUnblockRunKeepsEpicWedgedOfAnUnreadableRepo(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: repoID, BeadID: "wg-epic", Kind: string(drains.KindEpic), SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	relay := newFakeEscalations("sup-1", &hubpb.SupervisorEscalation{
		Id: "e-wedged", Flow: supervisorflows.UnblockFlowName, Kind: supervisorflows.WakeEpicWedged, Repo: repoID,
		DedupKey: "unblock|epic-wedged|hub:" + repoID + "|wg-epic",
	})
	cfg := config.DefaultSupervisor()
	cfg.Unblock.Enabled = true
	h := newHost(t, hubsupervisor.Options{
		Config: cfg,
		Flows: []supervisorflows.Flow{&supervisorflows.UnblockFlow{Source: &hubsupervisor.ServerUnblockSource{
			Store:    st,
			Trackers: func(hubstore.Repo) (beads.Client, error) { return nil, errors.New("dolt down") },
		}}},
		Relay:    &supervisorflows.FakeRelay{},
		Counters: &hubsupervisor.Counters{Store: st},
		Sink:     &fakeSink{},
		Stale:    &hubsupervisor.StaleReconciler{Repos: st, Escalations: relay},
	})
	if err := h.RunFlow(ctx, supervisorflows.UnblockFlowName); err != nil {
		t.Fatal(err)
	}
	if got := relay.state("sup-1"); !slices.Equal(got, []string{"e-wedged:needs_decision"}) {
		t.Fatalf("escalations = %v, want the unreadable repo's e-wedged kept", got)
	}
}
