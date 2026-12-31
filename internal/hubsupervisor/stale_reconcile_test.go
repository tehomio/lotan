package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/model"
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
	forge.PRs = []supervisorforge.PRSummary{{Number: 5, HeadSHA: shaB}, {Number: 6, HeadSHA: shaA}, {Number: 7, HeadSHA: shaA}}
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
		{ApprovalID: "ap-current", Kind: supervisorflows.RenovateMergeApprovalKind, TargetRef: "#7", DetailsJSON: `{"head_sha":"` + shaA + `"}`},
		{ApprovalID: "ap-bead", Kind: supervisorflows.DeployCardKind, TargetRef: "b-closed", DetailsJSON: `{"bead":"b-closed"}`},
		{ApprovalID: "ap-live", Kind: supervisorflows.DeployCardKind, TargetRef: "b-open", DetailsJSON: `{"bead":"b-open"}`},
	} {
		a.HubRepoID, a.Summary, a.CreatedAt = repoID, "card", time.Now()
		if _, err := st.PutApproval(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	esc := func(id, flow, repo, target, bead string) *hubpb.SupervisorEscalation {
		return &hubpb.SupervisorEscalation{Id: id, Flow: flow, Kind: "k", Repo: repo, Target: target, BeadId: bead, Severity: string(supervisorflows.Sev2)}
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

const obsoleteFixTitle = "fix(deps): repair failing checks on Renovate PR #3486"

// obsoleteFixRig is a hub repo with a renovate-fix bead for PR #3486, a drain
// and a live lease on it, and escalations about it.
type obsoleteFixRig struct {
	st      hubstore.Store
	forge   *supervisorforge.FakeClient
	tracker *fakeDoltTracker
	relay   *fakeEscalations
	aborter *fakeLeaseAborter
	waker   *fakeWaker
	lease   hubstore.Lease
}

func newObsoleteFixRig(t *testing.T, extra ...beads.Record) *obsoleteFixRig {
	t.Helper()
	ctx := context.Background()
	st := newStore(t)
	recs := append([]beads.Record{{
		ID: "b-fix", Title: obsoleteFixTitle, Labels: []string{"no-spec", "renovate-fix"}, Status: beads.StatusInProgress,
	}}, extra...)
	if err := st.PutDrain(ctx, hubstore.Drain{HubRepoID: repoID, BeadID: "b-fix", Kind: "bead", SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	lease, err := st.CreateLease(ctx, hubstore.NewLease{
		HubRepoID: repoID, BeadID: "b-fix", WorkerClientID: "w1", Now: now, ExpiresAt: now.Add(time.Hour),
	})
	if err != nil {
		t.Fatal(err)
	}
	esc := func(id, target, bead string) *hubpb.SupervisorEscalation {
		return &hubpb.SupervisorEscalation{Id: id, Flow: supervisorflows.RenovateFlowName, Kind: "k", Repo: repoID, Target: target, BeadId: bead}
	}
	return &obsoleteFixRig{
		st: st, forge: supervisorforge.NewFakeClient(), tracker: newFakeDoltTracker("b", recs...),
		relay:   newFakeEscalations("sup-1", esc("e-bead", "x", "b-fix"), esc("e-target", "#3486", "")),
		aborter: &fakeLeaseAborter{}, waker: &fakeWaker{}, lease: lease,
	}
}

func (g *obsoleteFixRig) reconciler(tracker beads.Client) *hubsupervisor.StaleReconciler {
	return &hubsupervisor.StaleReconciler{
		Repos: g.st, Escalations: g.relay, Forge: fakePRSummaries{g.forge},
		Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		Fixes:    g.st, Leases: g.aborter, Wake: g.waker,
	}
}

func (g *obsoleteFixRig) drains(t *testing.T) int {
	t.Helper()
	ds, err := g.st.ListDrains(context.Background(), repoID)
	if err != nil {
		t.Fatal(err)
	}
	return len(ds)
}

func (g *obsoleteFixRig) audits(t *testing.T) []hubstore.AuditEntry {
	t.Helper()
	as, err := g.st.ListAudit(context.Background(), hubstore.AuditFilter{Action: "bead.close"})
	if err != nil {
		t.Fatal(err)
	}
	return as
}

// TestStaleReconcilerClosesRenovateFixOfGonePR pins the obsolete-fix rule: a
// renovate-fix bead whose pull request is absent from a complete open list is
// closed with its drain removed, its live lease aborted and the close audited,
// and its escalations resolve in the same tick; an open PR, an unreadable or
// capped list, or a bead without the label leaves everything alone, and a
// failed close is audited and keeps the drain and lease.
func TestStaleReconcilerClosesRenovateFixOfGonePR(t *testing.T) {
	ctx := context.Background()

	t.Run("closes the bead of a gone PR", func(t *testing.T) {
		g := newObsoleteFixRig(t)
		g.forge.PRs = []supervisorforge.PRSummary{{Number: 7}}
		if err := g.reconciler(g.tracker).Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if got := g.tracker.closedIDs(); !slices.Equal(got, []string{"b-fix"}) {
			t.Fatalf("closed = %v, want b-fix", got)
		}
		if g.drains(t) != 0 {
			t.Fatal("drain was kept")
		}
		if got := g.aborter.got(); !slices.Equal(got, []string{g.lease.LeaseID}) {
			t.Fatalf("aborted leases = %v, want %s", got, g.lease.LeaseID)
		}
		as := g.audits(t)
		if len(as) != 1 || as[0].Outcome != hubstore.AuditOK || as[0].Target != "b-fix" || as[0].ActorRole != hubstore.RoleSupervisor ||
			as[0].DetailJSON != `{"pr":3486,"rule":"obsolete-renovate-fix"}` {
			t.Fatalf("audit = %+v, want one ok bead.close row for PR 3486", as)
		}
		if n := g.waker.calls.Load(); n != 1 {
			t.Fatalf("wake calls = %d, want 1", n)
		}
		if got := g.relay.state("sup-1"); len(got) != 0 {
			t.Fatalf("escalations = %v, want both resolved in the same tick", got)
		}
	})

	t.Run("names the PR in the description when the title does not", func(t *testing.T) {
		g := newObsoleteFixRig(t, beads.Record{
			ID: "b-desc", Title: "fix(deps): update foo", Labels: []string{"renovate-fix"},
			Description: "PR: https://github.com/tehomio/tevel/pull/3486\nheadRefName: renovate/foo",
		})
		if err := g.reconciler(g.tracker).Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if got := g.tracker.closedIDs(); !slices.Equal(got, []string{"b-desc", "b-fix"}) {
			t.Fatalf("closed = %v, want b-desc and b-fix", got)
		}
	})

	capped := make([]supervisorforge.PRSummary, hubforge.OpenPRListCap)
	for i := range capped {
		capped[i].Number = 10000 + i
	}
	for _, tc := range []struct {
		name  string
		setup func(g *obsoleteFixRig)
	}{
		{name: "PR still open", setup: func(g *obsoleteFixRig) { g.forge.PRs = []supervisorforge.PRSummary{{Number: 3486}} }},
		{name: "open list unreadable", setup: func(g *obsoleteFixRig) { g.forge.Err = errors.New("forge down") }},
		{name: "open list at the cap", setup: func(g *obsoleteFixRig) { g.forge.PRs = capped }},
	} {
		t.Run(tc.name+" leaves the bead", func(t *testing.T) {
			g := newObsoleteFixRig(t)
			tc.setup(g)
			if err := g.reconciler(g.tracker).Tick(ctx); err != nil {
				t.Fatal(err)
			}
			if len(g.tracker.closedIDs()) != 0 || g.drains(t) != 1 || len(g.aborter.got()) != 0 || len(g.audits(t)) != 0 || g.waker.calls.Load() != 0 {
				t.Fatal("bead, drain or lease was touched")
			}
		})
	}

	t.Run("a bead without the renovate-fix label is untouched", func(t *testing.T) {
		g := newObsoleteFixRig(t, beads.Record{ID: "b-other", Title: obsoleteFixTitle, Labels: []string{"no-spec"}})
		if err := g.reconciler(g.tracker).Tick(ctx); err != nil {
			t.Fatal(err)
		}
		if got := g.tracker.closedIDs(); slices.Contains(got, "b-other") {
			t.Fatalf("closed = %v, b-other must stay open", got)
		}
	})

	t.Run("a failed close is audited and keeps the drain and lease", func(t *testing.T) {
		g := newObsoleteFixRig(t)
		if err := g.reconciler(failCloseTracker{g.tracker, errors.New("dolt down")}).Tick(ctx); err != nil {
			t.Fatal(err)
		}
		as := g.audits(t)
		if len(as) != 1 || as[0].Outcome != hubstore.AuditFailed {
			t.Fatalf("audit = %+v, want one failed row", as)
		}
		if g.drains(t) != 1 || len(g.aborter.got()) != 0 || g.waker.calls.Load() != 0 {
			t.Fatal("drain was removed, lease aborted or dispatcher woken despite the failed close")
		}
	})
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

// TestPruneLevelAlertsClosesOnlyHubEscalations pins that hub-side level pruning
// for the alerts flow resolves only escalations emitted by the hub's own
// AlertsFlow (marked with AlertsHubDedupPrefix) and never closes escalations
// emitted by a local supervisor's AlertsFlow — including a local source named
// "hub" or a local escalation whose Repo matches a hub repo name.
func TestPruneLevelAlertsClosesOnlyHubEscalations(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "repo-alpha", RepoName: "tehomio/alpha"}); err != nil {
		t.Fatal(err)
	}
	relay := newFakeEscalations("sup-local",
		&hubpb.SupervisorEscalation{
			Id: "e-local", Flow: supervisorflows.AlertsFlowName, Kind: supervisorflows.AlertsWakeSourceDown,
			Target:   "zaphon-alerts|no-target-repo",
			DedupKey: "alerts|alert-source-unavailable|zaphon-alerts|no-target-repo",
		},
		&hubpb.SupervisorEscalation{
			Id: "e-local-hub-named", Flow: supervisorflows.AlertsFlowName, Kind: supervisorflows.AlertsWakeSourceDown,
			Target:   "hub|no-target-repo",
			DedupKey: "alerts|alert-source-unavailable|hub|no-target-repo",
		},
		&hubpb.SupervisorEscalation{
			Id: "e-local-repo-match", Flow: supervisorflows.AlertsFlowName, Kind: supervisorflows.AlertsWakeSourceDown,
			Repo:     "tehomio/alpha",
			Target:   "local-feed|poll-failed",
			DedupKey: "alerts|alert-source-unavailable|local-feed|poll-failed",
		},
		&hubpb.SupervisorEscalation{
			Id: "e-hub", Flow: supervisorflows.AlertsFlowName, Kind: supervisorflows.AlertsWakeSourceDown,
			Target:   "hub-alerts|no-target-repo",
			DedupKey: supervisorflows.AlertsHubDedupPrefix + "hub-alerts|no-target-repo",
		},
		&hubpb.SupervisorEscalation{
			Id: "e-hub-repo", Flow: supervisorflows.AlertsFlowName, Kind: supervisorflows.AlertsWakeSourceDown,
			Repo:     "tehomio/alpha",
			Target:   "hub-feed|poll-failed",
			DedupKey: supervisorflows.AlertsHubDedupPrefix + "hub-feed|poll-failed",
		},
	)
	cfg := config.DefaultSupervisor()
	cfg.Alerts.Enabled = true
	h := newHost(t, hubsupervisor.Options{
		Config: cfg,
		Flows: []supervisorflows.Flow{&supervisorflows.AlertsFlow{
			StateStore: &hubsupervisor.HubAlertsStateStore{Store: st},
		}},
		Sink:  &fakeSink{},
		Stale: &hubsupervisor.StaleReconciler{Repos: st, Escalations: relay},
	})
	if err := h.RunFlow(ctx, supervisorflows.AlertsFlowName); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"e-local-hub-named:needs_decision",
		"e-local-repo-match:needs_decision",
		"e-local:needs_decision",
	}
	if got := relay.state("sup-local"); !slices.Equal(got, want) {
		t.Fatalf("escalations = %v, want %v (hub e-hub/e-hub-repo closed and all local escalations kept)", got, want)
	}

	t.Run("webhook-unroutable-persists-across-hub-tick", func(t *testing.T) {
		wst := newStore(t)
		if err := wst.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "repo-alpha", RepoName: "tehomio/alpha"}); err != nil {
			t.Fatal(err)
		}
		webhooks := &hubsupervisor.WebhookRegistry{
			Repos: wst,
			Webhooks: map[string]hubsupervisor.WebhookConfig{
				"grafana": {
					Source: config.AlertSource{
						Enabled:      true,
						ChannelRepos: map[string]string{"ok-*": "tehomio/alpha"},
					},
				},
			},
		}
		wantKey := supervisorflows.AlertsHubDedupPrefix + "grafana|" + supervisorflows.AlertsReasonNoTargetRepo
		wrelay := newFakeEscalations("sup-local",
			&hubpb.SupervisorEscalation{
				Id: "e-wh-grafana", Flow: supervisorflows.AlertsFlowName, Kind: supervisorflows.AlertsWakeSourceDown,
				Target:   "grafana|" + supervisorflows.AlertsReasonNoTargetRepo,
				DedupKey: wantKey,
			},
		)
		wh := newHost(t, hubsupervisor.Options{
			Config: cfg,
			Flows: []supervisorflows.Flow{&supervisorflows.AlertsFlow{
				StateStore: &hubsupervisor.HubAlertsStateStore{Store: wst},
			}},
			Webhooks: webhooks,
			Sink:     &fakeSink{},
			Stale:    &hubsupervisor.StaleReconciler{Repos: wst, Escalations: wrelay},
		})
		res, err := wh.IngestAlertWebhook(ctx, "grafana", []supervisorflows.AlertsFeedMessage{{
			ID: "wh-1", ChannelName: "orphan", Title: "OrphanDown", State: "firing",
		}})
		if err != nil {
			t.Fatalf("IngestAlertWebhook() = %v", err)
		}
		if res.Processed != 1 || len(res.Wakes) != 1 || res.Wakes[0].DedupKey != wantKey {
			t.Fatalf("ingest = %+v, want processed=1 and wake %q", res, wantKey)
		}
		if !strings.Contains(res.Wakes[0].Summary, "1 alert(s) dropped in channel orphan: no target repo") {
			t.Fatalf("webhook wake summary = %q, want dropped-alert summary", res.Wakes[0].Summary)
		}

		// Hub alerts tick + PruneLevel must keep the webhook escalation open while
		// the channel remains unroutable.
		if err := wh.RunFlow(ctx, supervisorflows.AlertsFlowName); err != nil {
			t.Fatal(err)
		}
		if got := wrelay.state("sup-local"); !slices.Equal(got, []string{"e-wh-grafana:needs_decision"}) {
			t.Fatalf("after hub tick with unroutable webhook: escalations = %v, want e-wh-grafana kept", got)
		}

		// Fixing webhook routing resolves the escalation on the next hub tick.
		wc := webhooks.Webhooks["grafana"]
		wc.Source.ChannelRepos["orphan*"] = "tehomio/alpha"
		webhooks.Webhooks["grafana"] = wc
		if err := wh.RunFlow(ctx, supervisorflows.AlertsFlowName); err != nil {
			t.Fatal(err)
		}
		if got := wrelay.state("sup-local"); len(got) != 0 {
			t.Fatalf("after webhook routing fix: escalations = %v, want resolved", got)
		}
	})

	t.Run("webhook-resolved-alert-closes-its-escalation", func(t *testing.T) {
		wst := newStore(t)
		if err := wst.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "repo-alpha", RepoName: "tehomio/alpha"}); err != nil {
			t.Fatal(err)
		}
		webhooks := &hubsupervisor.WebhookRegistry{
			Repos: wst,
			Webhooks: map[string]hubsupervisor.WebhookConfig{
				"grafana": {Source: config.AlertSource{Enabled: true, ChannelRepos: map[string]string{"alerts-*": "tehomio/alpha"}}},
			},
		}
		wrelay := newFakeEscalations("sup-local")
		wh := newHost(t, hubsupervisor.Options{
			Config:   cfg,
			Flows:    []supervisorflows.Flow{&supervisorflows.AlertsFlow{StateStore: &hubsupervisor.HubAlertsStateStore{Store: wst}}},
			Webhooks: webhooks,
			Sink:     &fakeSink{},
			Stale:    &hubsupervisor.StaleReconciler{Repos: wst, Escalations: wrelay},
		})
		msg := supervisorflows.AlertsFeedMessage{ID: "wh-1", ChannelName: "alerts-prod", Title: "DiskFull", State: "firing"}
		res, err := wh.IngestAlertWebhook(ctx, "grafana", []supervisorflows.AlertsFeedMessage{msg})
		if err != nil || len(res.Wakes) != 1 {
			t.Fatalf("firing ingest = %+v, %v; want one wake", res, err)
		}
		cause, _ := res.Wakes[0].Facts[supervisorflows.FactCause].(string)
		if cause == "" {
			t.Fatalf("firing wake facts = %v, want a cause", res.Wakes[0].Facts)
		}
		wrelay.mu.Lock()
		wrelay.sups["sup-local"] = []*hubpb.SupervisorEscalation{{
			Id: "e-disk", Flow: supervisorflows.AlertsFlowName, Kind: res.Wakes[0].Kind, Cause: cause,
		}}
		wrelay.mu.Unlock()

		msg.ID, msg.State = "wh-2", "resolved"
		if _, err := wh.IngestAlertWebhook(ctx, "grafana", []supervisorflows.AlertsFeedMessage{msg}); err != nil {
			t.Fatal(err)
		}
		if got := wrelay.state("sup-local"); len(got) != 0 {
			t.Fatalf("after the resolved webhook alert: escalations = %v, want e-disk closed", got)
		}
	})
}

// TestStaleReconcilerNeverHidesASev1OnAMention pins that a pending approval
// card on a PR closes, and an open bead naming the PR (or a closeout's epic,
// or a child of that epic) parks, only a non-sev1 escalation about it: a sev1
// (or one with no severity, from an older supervisor) stays in front of the
// operator, even while an open child of its epic waits for a person.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
// @spec-drift-reviewed: lotan-2lbf (closeout release-failed sev2/sev1 split leaves stale reconciler sev1/sev2 handling unchanged; new behavior pinned elsewhere)
func TestStaleReconcilerNeverHidesASev1OnAMention(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	prs := supervisorforge.NewFakeClient()
	prs.PRs = []supervisorforge.PRSummary{{Number: 7, HeadSHA: shaA}, {Number: 8, HeadSHA: shaA}}
	tracker := newFakeDoltTracker("b", beads.Record{ID: "fix-8", Status: beads.StatusInProgress, Title: "fix(ci): repair PR #8"},
		beads.Record{ID: "b-ep1", IssueType: "epic"}, beads.Record{ID: "b-docs", Title: "docs: mention b-ep1 in changelog"},
		beads.Record{ID: "b-ep1.1", Parent: "b-ep1", Labels: []string{"needs-human"}})
	if _, err := st.PutApproval(ctx, hubstore.Approval{HubRepoID: repoID, ApprovalID: "ap-7", Kind: supervisorflows.RenovateMergeApprovalKind,
		TargetRef: "#7", Summary: "card", DetailsJSON: `{"head_sha":"` + shaA + `"}`, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	esc := func(id, target, sev string) *hubpb.SupervisorEscalation {
		return &hubpb.SupervisorEscalation{Id: id, Flow: supervisorflows.CloseoutFlowName, Kind: "k", Repo: repoID, Target: target, Severity: sev}
	}
	relay := newFakeEscalations("sup-1",
		esc("card-sev1", "7", "sev1"), esc("card-legacy", "7", ""), esc("card-sev2", "7", "sev2"),
		esc("fix-sev1", "8", "sev1"), esc("fix-sev2", "8", "sev2"),
		&hubpb.SupervisorEscalation{Id: "fix-sev1-parked", Flow: supervisorflows.CloseoutFlowName, Kind: "k2", Repo: repoID, Target: "8", Severity: "sev1",
			Disposition: "parked", ParkedReason: "auto: superseded by active fix bead fix-8"},
		&hubpb.SupervisorEscalation{Id: "release-sev1", Flow: supervisorflows.CloseoutFlowName, Kind: supervisorflows.WakeReleaseFailed, Repo: repoID,
			Target: "b-ep1", BeadId: "b-ep1", Severity: "sev1"},
		&hubpb.SupervisorEscalation{Id: "release-sev2", Flow: supervisorflows.CloseoutFlowName, Kind: "release-stuck", Repo: repoID,
			Target: "b-ep1", BeadId: "b-ep1", Severity: "sev2"},
		&hubpb.SupervisorEscalation{Id: "card-owner-decision", Flow: supervisorflows.CloseoutFlowName, Kind: "cost-gate", SuggestedAction: supervisorflows.OwnerDecisionAction,
			Repo: repoID, Target: "7", Severity: "sev2"},
		&hubpb.SupervisorEscalation{Id: "fix-parked-owner", Flow: supervisorflows.UnblockFlowName, Kind: supervisorflows.WakeParkedNeedsHuman,
			Repo: repoID, Target: "8", Cause: "pr:#8", Severity: "sev2"},
	)
	r := &hubsupervisor.StaleReconciler{
		Repos: st, Approvals: st, Escalations: relay, Forge: fakePRSummaries{prs},
		Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
	}
	if err := r.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if got := relay.state("sup-1"); !slices.Equal(got, []string{
		"card-legacy:needs_decision", "card-owner-decision:needs_decision", "card-sev1:needs_decision",
		"fix-parked-owner:needs_decision", "fix-sev1-parked:needs_decision", "fix-sev1:needs_decision", "fix-sev2:parked",
		"release-sev1:needs_decision", "release-sev2:parked",
	}) {
		t.Fatalf("escalations = %v, want every sev1 and owner-decision shown, the sev2 duplicate of the card closed and the sev2 the fix drains parked", got)
	}
}

// TestStaleReconcilerClosesAWorkflowCauseOnlyOnALaterSuccessOfIt pins that a
// workflow:<name> cause closes only on a successful run of that workflow
// that started after the escalation was created; an older success, a run of
// an unknown workflow id, or runs of two workflows sharing the name, close
// nothing.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestStaleReconcilerClosesAWorkflowCauseOnlyOnALaterSuccessOfIt(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	created := time.Date(2026, 12, 24, 5, 0, 0, 0, time.UTC)
	relay := newFakeEscalations("sup-1", &hubpb.SupervisorEscalation{Id: "e-release", Kind: "release-stuck", Repo: repoID, Target: "v1.2.3",
		Cause: "workflow:release", Severity: "sev1", CreatedAt: created.Format(time.RFC3339)})
	actions := &fakeActions{}
	r := &hubsupervisor.StaleReconciler{Repos: st, Escalations: relay, Workflows: actions}
	tickWith := func(runs ...forge.ActionsRun) []string {
		t.Helper()
		actions.mu.Lock()
		actions.runs = runs
		actions.mu.Unlock()
		if err := r.Tick(ctx); err != nil {
			t.Fatal(err)
		}
		return relay.state("sup-1")
	}

	// Yesterday's success on main says nothing about today's failure.
	if got := tickWith(forge.ActionsRun{ID: 1, WorkflowID: 10, Workflow: "release", Branch: "main", Conclusion: "success", StartedAt: created.Add(-24 * time.Hour)}); len(got) != 1 {
		t.Fatalf("after an older success: %v, want the escalation open", got)
	}
	// Two workflows named release: a later success of one of them is not sure.
	if got := tickWith(
		forge.ActionsRun{ID: 3, WorkflowID: 11, Workflow: "release", Branch: "main", Conclusion: "success", StartedAt: created.Add(time.Hour)},
		forge.ActionsRun{ID: 2, WorkflowID: 10, Workflow: "release", Branch: "main", Conclusion: "failure", StartedAt: created.Add(time.Minute)},
	); len(got) != 1 {
		t.Fatalf("after a success of a namesake workflow: %v, want the escalation open", got)
	}
	// A later success of a run that names no workflow id is not sure either.
	if got := tickWith(forge.ActionsRun{ID: 5, Workflow: "release", Branch: "main", Conclusion: "success", StartedAt: created.Add(time.Hour)}); len(got) != 1 {
		t.Fatalf("after a success of an unknown workflow: %v, want the escalation open", got)
	}
	// A success of the workflow that started after the escalation closes it.
	if got := tickWith(forge.ActionsRun{ID: 4, WorkflowID: 10, Workflow: "release", Branch: "main", Conclusion: "success", StartedAt: created.Add(time.Hour)}); len(got) != 0 {
		t.Fatalf("after a later success: %v, want the escalation closed", got)
	}
}

// TestPruneClearedNeverClosesASev1ForQuiet pins that an alert that went quiet
// closes only the non-sev1 escalations of its cause; a resolve closes all.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestPruneClearedNeverClosesASev1ForQuiet(t *testing.T) {
	ctx := context.Background()
	const cause = "alert:grafana|disk"
	relay := newFakeEscalations("sup-1",
		&hubpb.SupervisorEscalation{Id: "e-sev1", Kind: "k", Cause: cause, Severity: "sev1"},
		&hubpb.SupervisorEscalation{Id: "e-legacy", Kind: "k", Cause: cause},
		&hubpb.SupervisorEscalation{Id: "e-sev2", Kind: "k", Cause: cause, Severity: "sev2"},
	)
	r := &hubsupervisor.StaleReconciler{Escalations: relay}
	r.PruneCleared(ctx, []string{supervisorflows.QuietCleared(cause)})
	if got := relay.state("sup-1"); !slices.Equal(got, []string{"e-legacy:needs_decision", "e-sev1:needs_decision"}) {
		t.Fatalf("after a quiet clear: %v, want only the sev2 closed", got)
	}
	r.PruneCleared(ctx, []string{cause})
	if got := relay.state("sup-1"); len(got) != 0 {
		t.Fatalf("after a resolve: %v, want every escalation of the cause closed", got)
	}
}

// TestPruneLevelKeepsACardWhileAMergedKeyIsStillEmitted pins N1 of the
// release review: a release-failed sev1 the runner merged into an open
// release-pr-approval card (the head moved and its CI went red) stays open on
// a server closeout run that emits only the merged key, as does a card holding
// a key merged from another flow (QA N1), while a card none of whose keys the
// run emitted still closes.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestPruneLevelKeepsACardWhileAMergedKeyIsStillEmitted(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	forge := supervisorforge.NewFakeClient()
	forge.PRs = append(forge.PRs, supervisorforge.PRSummary{
		Number: 9, HeadRef: "release-please--branches--main", BaseRef: "main", HeadSHA: shaB,
		Title: "chore(main): release 0.14.1", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
	})
	key := func(kind, sha string) string {
		return strings.Join([]string{supervisorflows.CloseoutFlowName, kind, repoID, "9", sha}, "|")
	}
	approval := func(id string, merged ...string) *hubpb.SupervisorEscalation {
		return &hubpb.SupervisorEscalation{
			Id: id, Flow: supervisorflows.CloseoutFlowName, Kind: supervisorflows.WakeReleasePRApproval, Repo: repoID, Target: "9",
			DedupKey: key(supervisorflows.WakeReleasePRApproval, shaA), MergedKeys: merged, Severity: string(supervisorflows.Sev1),
		}
	}
	relay := newFakeEscalations("sup-1",
		approval("e-card", key(supervisorflows.WakeReleaseFailed, shaB)),
		approval("e-stale"),
		// An unblock epic-wedged wake merged in: only unblock's run can
		// tell it is gone.
		approval("e-cross", "unblock|epic-wedged|c1|e1"),
	)
	cfg := config.DefaultSupervisor()
	cfg.Closeout.Enabled = true
	h := newHost(t, hubsupervisor.Options{
		Config: cfg,
		Flows: []supervisorflows.Flow{&supervisorflows.CloseoutFlow{
			Source: &supervisorflows.FakeCloseoutSource{List: []supervisorflows.CloseoutEpic{{
				Repo: repoID, Epic: "e1", Stage: model.CloseoutAwaitingReleasePR, ReleaseMode: "release-please",
				ReleasePRMerge: "human", ReleasePRNumber: 9,
			}}},
			Git: &supervisorflows.FakeCloseoutGit{},
			GH:  &supervisorflows.FakeCloseoutGH{CI: map[string]model.CiState{shaB: model.CiFailure}},
		}},
		Forge:    hubsupervisor.ServerForge{Forges: fakeForges{forge}, Trains: st},
		Counters: &hubsupervisor.Counters{Store: st},
		Sink:     &fakeSink{},
		Stale:    &hubsupervisor.StaleReconciler{Repos: st, Escalations: relay},
	})
	if err := h.RunFlow(ctx, supervisorflows.CloseoutFlowName); err != nil {
		t.Fatal(err)
	}
	if got := relay.state("sup-1"); !slices.Equal(got, []string{"e-card:needs_decision", "e-cross:needs_decision"}) {
		t.Fatalf("escalations = %v, want e-card kept by its merged release-failed key, e-cross by unblock's key, e-stale closed", got)
	}
}

// lagSupervisor is a supervisor whose state reaches the hub late: a wake
// about the target of an open escalation merges into it at once, but the hub
// sees the merged key only after push, as with the once-a-second state push;
// any other wake opens a new escalation.
type lagSupervisor struct {
	esc    *fakeEscalations
	id     string
	merged map[string][]string // escalation id -> keys not yet pushed
	opened int
}

func (s *lagSupervisor) SendSupervisorWake(_ context.Context, w *hubpb.SupervisorWake) (int, error) {
	var e supervisorflows.WakeException
	if err := json.Unmarshal([]byte(w.GetDetailsJson()), &e); err != nil {
		return 0, err
	}
	s.esc.mu.Lock()
	defer s.esc.mu.Unlock()
	for _, open := range s.esc.sups[s.id] {
		if open.GetRepo() == w.GetHubRepoId() && open.GetTarget() == w.GetTarget() {
			s.merged[open.GetId()] = append(s.merged[open.GetId()], e.DedupKey)
			return 1, nil
		}
	}
	s.opened++
	s.esc.sups[s.id] = append(s.esc.sups[s.id], &hubpb.SupervisorEscalation{
		Id: fmt.Sprintf("e-new%d", s.opened), Flow: w.GetFlow(), Kind: w.GetKind(), Repo: w.GetHubRepoId(), Target: w.GetTarget(), DedupKey: e.DedupKey,
	})
	return 1, nil
}

// push delivers the merged keys to the hub.
func (s *lagSupervisor) push() {
	s.esc.mu.Lock()
	defer s.esc.mu.Unlock()
	for _, open := range s.esc.sups[s.id] {
		open.MergedKeys = append(open.MergedKeys, s.merged[open.GetId()]...)
	}
	s.merged = map[string][]string{}
}

// keys is every dedup key, own or merged, the hub sees on an open escalation.
func (s *lagSupervisor) keys() []string {
	s.esc.mu.Lock()
	defer s.esc.mu.Unlock()
	var out []string
	for _, open := range s.esc.sups[s.id] {
		out = append(out, open.GetDedupKey())
		out = append(out, open.GetMergedKeys()...)
	}
	slices.Sort(out)
	return out
}

// TestALevelRunClosesTheOldCardBeforeItsWakeMerges pins that a server level
// run prunes the escalations it no longer reports before its wakes go out: a
// new condition about the same subject (a release-failed on a new head while
// the approval card of the old head is open) opens its own card rather than
// merging into the old one, which the same run then closes before the
// supervisor's state push tells the hub of the merged key.
func TestALevelRunClosesTheOldCardBeforeItsWakeMerges(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/alpha"}); err != nil {
		t.Fatal(err)
	}
	flow := &supervisorflows.FakeFlow{FlowName: "lvl", Level: []string{"approval", "failed"}}
	esc := newFakeEscalations("sup-1", &hubpb.SupervisorEscalation{
		Id: "e-approval", Flow: "lvl", Kind: "approval", Repo: repoID, Target: "9", DedupKey: "lvl|approval|9|A",
	})
	sup := &lagSupervisor{esc: esc, id: "sup-1", merged: map[string][]string{}}
	h := newHost(t, hubsupervisor.Options{
		Config: config.DefaultSupervisor(),
		Flows:  []supervisorflows.Flow{flow},
		Sink:   sup,
		Stale:  &hubsupervisor.StaleReconciler{Repos: st, Escalations: esc},
	})
	flow.Set(nil, supervisorflows.WakeException{
		Kind: "failed", Severity: supervisorflows.WakeEscalate, Repo: repoID, Target: "9", DedupKey: "lvl|failed|9|B",
	})
	if err := h.RunFlow(ctx, "lvl"); err != nil {
		t.Fatal(err)
	}
	sup.push()
	if got := sup.keys(); !slices.Equal(got, []string{"lvl|failed|9|B"}) {
		t.Fatalf("open escalation keys = %v, want only the new release-failed card", got)
	}
	// The next run, still reporting the failure, keeps it.
	if err := h.RunFlow(ctx, "lvl"); err != nil {
		t.Fatal(err)
	}
	sup.push()
	if got := sup.keys(); !slices.Equal(got, []string{"lvl|failed|9|B"}) {
		t.Fatalf("open escalation keys after a second run = %v, want the release-failed card kept", got)
	}
}
