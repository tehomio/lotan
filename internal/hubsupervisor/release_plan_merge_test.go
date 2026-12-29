package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// approvedPlan is an approved plan of run-1 whose digest still matches.
func approvedPlan() *releasetrain.PlanAuthorization {
	return &releasetrain.PlanAuthorization{
		PlanID: "plan-1", RunID: "run-1", Approved: true,
		ApprovedDigest: "sha256:aa", CurrentDigest: "sha256:aa",
	}
}

func lastAudit(t *testing.T, st hubstore.Store, action string) hubstore.AuditEntry {
	t.Helper()
	rows, err := st.ListAudit(context.Background(), hubstore.AuditFilter{HubRepoID: repoID, Action: action})
	if err != nil || len(rows) == 0 {
		t.Fatalf("audit %s = %v, %v; want a row", action, rows, err)
	}
	return rows[len(rows)-1]
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release Please merge approval cards and fail-closed server execution
// @spec-drift-reviewed: lotan-cxpa7.14
func TestReleasePRsApprovedPlanReplacesTheMergeCard(t *testing.T) {
	st := newStore(t)
	f := &fakeReleaseForge{open: []supervisorforge.PRSummary{rpPR(1, "1.0.0"), rpPR(2, "0.2.0")}}
	pol := autoPolicy()
	pol.ReleasePRMerge = "human"
	plan := approvedPlan()
	plan.ReleaseStep, plan.Component = true, "c2"
	plan.CurrentDigest = "sha256:bb" // a new migration changed what the approval covers
	plans := &fakePlanSource{plan: plan}
	m := newReleaseManager(st, f, &clock{t: rpStart}, pol)
	m.Plans = plans

	tick(t, m)
	if f.count("merge 2") != 0 {
		t.Fatal("merged the run's release PR while the approved digest no longer matches")
	}
	if row := wantState(t, st, 2, hubstore.ReleasePRHeld); !strings.Contains(row.LastError, releasetrain.ReasonPlanDigestChanged) {
		t.Fatalf("held reason = %q, want the digest change", row.LastError)
	}

	plans.set(func(p *releasetrain.PlanAuthorization) { p.CurrentDigest = p.ApprovedDigest })
	tick(t, m)
	if f.count("merge 2") != 1 {
		t.Fatalf("calls = %v, want the minor release PR merged on the plan's authority", f.calls)
	}
	cards := pendingCards(t, st)
	if len(cards) != 1 || cards[0].TargetRef != "#1" {
		t.Fatalf("pending cards = %+v, want only the major release's card", cards)
	}
	var detail map[string]any
	audit := lastAudit(t, st, hubsupervisor.AuditActionReleasePRMerge)
	if err := json.Unmarshal([]byte(audit.DetailJSON), &detail); err != nil || detail["authority"] != "release-plan" || detail["plan_id"] != "plan-1" {
		t.Fatalf("merge audit = %+v, want the plan recorded as the authority", audit)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Server-side Release Please PR lifecycle manager
// @spec-drift-reviewed: lotan-cxpa7.14
func TestReleasePRsRunHoldAdmitsOnlyItsOwnRunsReleasePR(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	f := &fakeReleaseForge{open: []supervisorforge.PRSummary{rpPR(1, "0.1.1")}}
	plan := approvedPlan()
	plan.ReleaseStep, plan.Component = true, "c1"
	m := newReleaseManager(st, f, &clock{t: rpStart}, autoPolicy())
	m.Plans = &fakePlanSource{plan: plan}

	// A person changes the hold through a server that does not know
	// hold_run_id: the run's id is left behind, but the hub no longer owns the hold.
	if _, err := hubsupervisor.SetRunHold(ctx, st, repoID, "run-1", "soak failed", "", rpStart); err != nil {
		t.Fatal(err)
	}
	rt, err := st.GetReleaseTrain(ctx, repoID)
	if err != nil {
		t.Fatal(err)
	}
	rt.HoldReason, rt.UpdatedBy = "hold everything", "aaron"
	if err := st.UpsertReleaseTrain(ctx, rt); err != nil {
		t.Fatal(err)
	}
	tick(t, m)
	wantState(t, st, 1, hubstore.ReleasePRHeld)

	// A run never takes a person's hold over: it stays the person's.
	if held, err := hubsupervisor.SetRunHold(ctx, st, repoID, "run-1", "soak failed", "", rpStart); err != nil || held {
		t.Fatalf("SetRunHold over a person's hold = %v, %v; want the hold left alone", held, err)
	}
	if rt, err := st.GetReleaseTrain(ctx, repoID); err != nil || rt.UpdatedBy != "aaron" || rt.HoldReason != "hold everything" {
		t.Fatalf("release train = %+v, %v; want the person's hold unchanged", rt, err)
	}
	tick(t, m)
	wantState(t, st, 1, hubstore.ReleasePRHeld)

	// Another run's failed soak holds this run's release PR too.
	rt.ReleaseHold = false
	if err := st.UpsertReleaseTrain(ctx, rt); err != nil {
		t.Fatal(err)
	}
	if _, err := hubsupervisor.SetRunHold(ctx, st, repoID, "run-2", "soak failed", "", rpStart); err != nil {
		t.Fatal(err)
	}
	tick(t, m)
	wantState(t, st, 1, hubstore.ReleasePRHeld)
	if f.count("merge 1") != 0 {
		t.Fatalf("calls = %v, want no merge through a foreign hold", f.calls)
	}

	// Its own run's hold lets it through.
	if _, err := hubsupervisor.SetRunHold(ctx, st, repoID, "run-1", "soak failed", "", rpStart); err != nil {
		t.Fatal(err)
	}
	tick(t, m)
	if f.count("merge 1") != 1 {
		t.Fatalf("calls = %v, want the run's release PR merged through its own hold", f.calls)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Planned pull requests get conflicts resolved and combined changes reviewed
func TestBranchSyncFilesConflictBeadsForPlannedPRsThenEscalates(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	tracker := newFakeDoltTracker("r1")
	adapter := &hubsupervisor.HubDefectsAdapter{
		Repos:    st,
		Trackers: func(hubstore.Repo) (hubsupervisor.DefectBeadTracker, error) { return tracker, nil },
	}
	relay := &supervisorflows.FakeRelay{}
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	plan := approvedPlan()
	plan.Epics = []string{"r1-e1"}
	fixes := &hubsupervisor.ReleaseFixBeads{Beads: adapter, Relay: relay, Counters: st, Now: c.now}
	f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{conflictingPR(1, "feat: widget", "alice", "epic/r1-e1")}}
	s := newSyncer(st, f, c)
	s.Plans, s.Fixes = &fakePlanSource{plan: plan}, fixes

	openConflictBeads := func() []beads.Record {
		open, _ := tracker.Unfinished()
		return slices.DeleteFunc(open, func(r beads.Record) bool { return !slices.Contains(r.Labels, "release-conflict") })
	}
	syncTick := func() []supervisorflows.WakeException {
		t.Helper()
		wakes, err := s.Tick(ctx)
		if err != nil {
			t.Fatalf("Tick: %v", err)
		}
		return wakes
	}

	for try := 1; try <= hubsupervisor.MaxReleaseConflictTries; try++ {
		if wakes := syncTick(); len(wakes) != 0 {
			t.Fatalf("try %d: wakes = %+v, want the conflict handed to a fix bead", try, wakes)
		}
		syncTick() // the bead is still open: no second bead
		open := openConflictBeads()
		dedup := "dedup:" + hubsupervisor.ReleaseConflictDedupKey("plan-1", 1, try)
		if len(open) != 1 || !slices.Contains(open[0].Labels, dedup) || open[0].Parent != "r1-e1" {
			t.Fatalf("try %d: open conflict beads = %+v, want one %s on epic r1-e1", try, open, dedup)
		}
		if calls := relay.Calls(); len(drainedBeads(relay)) != try || calls[len(calls)-1] != "drain hub:"+repoID+" "+open[0].ID {
			t.Fatalf("try %d: relay calls = %v, want this try's bead drained", try, calls)
		}
		if err := tracker.Close(open[0].ID, "worker could not resolve it"); err != nil {
			t.Fatal(err)
		}
	}

	wakes := syncTick()
	if len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeReleaseConflictEscalated || wakes[0].Severity != supervisorflows.WakeEscalate {
		t.Fatalf("wakes = %+v, want one escalation after %d failed tries", wakes, hubsupervisor.MaxReleaseConflictTries)
	}
	if wakes := syncTick(); len(wakes) != 0 || len(openConflictBeads()) != 0 {
		t.Fatalf("repeat tick: wakes = %+v, beads = %+v; want neither", wakes, openConflictBeads())
	}
	if n, err := fixes.ConflictTries(ctx, repoID, "plan-1", 1); err != nil || n != hubsupervisor.MaxReleaseConflictTries {
		t.Fatalf("ConflictTries = %d, %v; want %d (the sync had conflicts)", n, err, hubsupervisor.MaxReleaseConflictTries)
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Planned pull requests get conflicts resolved and combined changes reviewed
func TestReleaseReviewFailureFilesOneFixBeadPerHead(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	tracker := newFakeDoltTracker("r1")
	relay := &supervisorflows.FakeRelay{}
	fixes := &hubsupervisor.ReleaseFixBeads{
		Beads: &hubsupervisor.HubDefectsAdapter{
			Repos:    st,
			Trackers: func(hubstore.Repo) (hubsupervisor.DefectBeadTracker, error) { return tracker, nil },
		},
		Relay: relay, Counters: st,
	}
	repo := hubstore.Repo{HubRepoID: repoID}
	pr := supervisorforge.PRSummary{Number: 510, HeadRef: "epic/r1-e1", HeadSHA: shaA}
	finding := "the new gate reads bead metadata that supervisor tokens may now edit"

	first, err := fixes.ReviewFailed(ctx, repo, approvedPlan(), pr, shaA, finding)
	if err != nil || first == "" {
		t.Fatalf("ReviewFailed = %q, %v; want a fix bead", first, err)
	}
	again, err := fixes.ReviewFailed(ctx, repo, approvedPlan(), pr, shaA, finding)
	if err != nil || again != first || !slices.Equal(relay.Calls(), []string{"drain hub:" + repoID + " " + first}) {
		t.Fatalf("repeat ReviewFailed = %q, %v (relay %v); want the same bead, drained exactly once", again, err, relay.Calls())
	}
	rec, err := tracker.Show(first)
	if err != nil || !strings.Contains(rec.Description, finding) || rec.Parent != "r1-e1" {
		t.Fatalf("fix bead = %+v, %v; want the finding on epic r1-e1", rec, err)
	}
}

// The run's own major release PR passes its run's hold and raises its
// release-pr-merge card instead of merging on the plan's authority.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release Please merge approval cards and fail-closed server execution
func TestReleasePRsRunsMajorReleasePRRaisesItsCardThroughItsOwnHold(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	major := rpPR(1, "1.0.0")
	f := &fakeReleaseForge{open: []supervisorforge.PRSummary{major}}
	plan := approvedPlan()
	plan.ReleaseStep, plan.Component = true, "c1"
	m := newReleaseManager(st, f, &clock{t: rpStart}, autoPolicy())
	m.Plans = &fakePlanSource{plan: plan}
	if _, err := hubsupervisor.SetRunHold(ctx, st, repoID, "run-1", "soak failed", "", rpStart); err != nil {
		t.Fatal(err)
	}

	tick(t, m)
	if cards := pendingCards(t, st); len(cards) != 1 || cards[0].TargetRef != "#1" || f.count("merge 1") != 0 {
		t.Fatalf("cards = %+v, calls = %v; want the major release's card and no merge", cards, f.calls)
	}
}

// A conflict that its bead resolved does not count toward the escalation: a
// new conflict starts at try 1 with a fresh, uniquely labelled bead.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Planned pull requests get conflicts resolved and combined changes reviewed
func TestBranchSyncResolvedConflictsDoNotCountTowardEscalation(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	tracker := newFakeDoltTracker("r1")
	relay := &supervisorflows.FakeRelay{}
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	plan := approvedPlan()
	plan.Epics = []string{"r1-e1"}
	f := &fakeSyncForge{base: shaB}
	s := newSyncer(st, f, c)
	s.Plans = &fakePlanSource{plan: plan}
	s.Fixes = &hubsupervisor.ReleaseFixBeads{
		Beads: &hubsupervisor.HubDefectsAdapter{
			Repos:    st,
			Trackers: func(hubstore.Repo) (hubsupervisor.DefectBeadTracker, error) { return tracker, nil },
		},
		Relay: relay, Counters: st, Now: c.now,
	}
	conflicting := conflictingPR(1, "feat: widget", "alice", "epic/r1-e1")
	resolved := behindPR(1, "feat: widget", "alice", "epic/r1-e1")

	for n := 1; n <= hubsupervisor.MaxReleaseConflictTries+1; n++ {
		f.prs = []supervisorforge.PRSummary{conflicting}
		wakes, err := s.Tick(ctx)
		if err != nil || len(wakes) != 0 {
			t.Fatalf("conflict %d: Tick = %+v, %v; want a fix bead, no escalation", n, wakes, err)
		}
		open, _ := tracker.Unfinished()
		dedup := "dedup:" + hubsupervisor.ReleaseConflictDedupKey("plan-1", 1, n)
		if len(open) != 1 || !slices.Contains(open[0].Labels, dedup) || !strings.Contains(open[0].Title, "try 1 of") {
			t.Fatalf("conflict %d: open beads = %+v, want try 1 labelled %s", n, open, dedup)
		}
		if err := tracker.Close(open[0].ID, "resolved"); err != nil {
			t.Fatal(err)
		}
		f.prs = []supervisorforge.PRSummary{resolved}
		if _, err := s.Tick(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if calls := relay.Calls(); len(drainedBeads(relay)) != hubsupervisor.MaxReleaseConflictTries+1 {
		t.Fatalf("relay calls = %v, want every conflict's bead drained", calls)
	}
}

// drainedBeads lists, in order and once each, the beads relay drained.
func drainedBeads(relay *supervisorflows.FakeRelay) []string {
	var out []string
	for _, c := range relay.Calls() {
		f := strings.Fields(c)
		if len(f) == 3 && f[0] == "drain" && !slices.Contains(out, f[2]) {
			out = append(out, f[2])
		}
	}
	return out
}

// newConflictSyncer is a branch syncer over st with plan and real conflict
// fix beads in tracker, drained through relay.
func newConflictSyncer(st hubstore.Store, f *fakeSyncForge, plan *releasetrain.PlanAuthorization, tracker *fakeDoltTracker, relay *supervisorflows.FakeRelay) *hubsupervisor.BranchSyncer {
	c := &clock{t: time.Unix(1_700_000_000, 0)}
	s := newSyncer(st, f, c)
	s.Plans = &fakePlanSource{plan: plan}
	s.Fixes = &hubsupervisor.ReleaseFixBeads{
		Beads: &hubsupervisor.HubDefectsAdapter{
			Repos:    st,
			Trackers: func(hubstore.Repo) (hubsupervisor.DefectBeadTracker, error) { return tracker, nil },
		},
		Relay: relay, Counters: st, Now: c.now,
	}
	return s
}

// A plan whose approval no longer stands gets no conflict bead: its
// capability PR is held like any other and its conflict wakes a person.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Planned pull requests get conflicts resolved and combined changes reviewed
func TestBranchSyncFilesNoConflictBeadOnceTheApprovalNoLongerStands(t *testing.T) {
	st := newStore(t)
	tracker, relay := newFakeDoltTracker("r1"), &supervisorflows.FakeRelay{}
	plan := approvedPlan()
	plan.Epics, plan.CurrentDigest = []string{"r1-e1"}, "sha256:bb"
	f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{conflictingPR(1, "feat: widget", "alice", "epic/r1-e1")}}
	s := newConflictSyncer(st, f, plan, tracker, relay)

	wakes, err := s.Tick(context.Background())
	if err != nil || len(wakes) != 1 || wakes[0].Kind != hubsupervisor.WakeBranchSyncConflict {
		t.Fatalf("Tick = %+v, %v; want the ordinary held-PR conflict wake", wakes, err)
	}
	if open, _ := tracker.Unfinished(); len(open) != 0 || len(relay.Calls()) != 0 {
		t.Fatalf("beads = %+v, relay = %v; want no conflict bead without a standing approval", open, relay.Calls())
	}
}

// A drain that fails is retried on the next tick for the same bead; the
// try is counted only once it drained, and a drained bead that is still
// open is never drained again.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Planned pull requests get conflicts resolved and combined changes reviewed
func TestBranchSyncRetriesAFailedConflictBeadDrain(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	tracker := newFakeDoltTracker("r1")
	relay := &supervisorflows.FakeRelay{Err: map[string]error{"drain": errors.New("relay unavailable")}}
	plan := approvedPlan()
	plan.Epics = []string{"r1-e1"}
	f := &fakeSyncForge{base: shaB, prs: []supervisorforge.PRSummary{conflictingPR(1, "feat: widget", "alice", "epic/r1-e1")}}
	s := newConflictSyncer(st, f, plan, tracker, relay)
	tries := func() int {
		t.Helper()
		n, err := s.Fixes.ConflictTries(ctx, repoID, "plan-1", 1)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	if _, err := s.Tick(ctx); err == nil {
		t.Fatal("Tick hid the failed drain")
	}
	if n := tries(); n != 0 {
		t.Fatalf("ConflictTries after a failed drain = %d, want 0", n)
	}

	relay.Err = nil
	if _, err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	open, _ := tracker.Unfinished()
	if len(open) != 1 {
		t.Fatalf("open beads = %+v, want the one bead", open)
	}
	want := "drain hub:" + repoID + " " + open[0].ID
	if n := tries(); n != 1 || !slices.Equal(relay.Calls(), []string{want, want}) {
		t.Fatalf("ConflictTries = %d, relay = %v; want 1 and exactly [%s %s]", n, relay.Calls(), want, want)
	}

	if _, err := s.Tick(ctx); err != nil {
		t.Fatal(err)
	}
	if calls := relay.Calls(); len(calls) != 2 {
		t.Fatalf("relay = %v; a drained bead that is still open was drained again", calls)
	}
}

// A release-pr-merge card raised before the run reached its release step is
// withdrawn when the plan merges the PR.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#Release Please merge approval cards and fail-closed server execution
func TestReleasePRsPlanMergeWithdrawsAnEarlierCard(t *testing.T) {
	st := newStore(t)
	f := &fakeReleaseForge{open: []supervisorforge.PRSummary{rpPR(2, "0.2.0")}}
	pol := autoPolicy()
	pol.ReleasePRMerge = "human"
	plan := approvedPlan()
	plan.Component = "c2"
	plans := &fakePlanSource{plan: plan}
	m := newReleaseManager(st, f, &clock{t: rpStart}, pol)
	m.Plans = plans

	tick(t, m)
	if cards := pendingCards(t, st); len(cards) != 1 {
		t.Fatalf("cards = %+v, want the human-policy card before the release step", cards)
	}
	plans.set(func(p *releasetrain.PlanAuthorization) { p.ReleaseStep = true })
	tick(t, m)
	if f.count("merge 2") != 1 || len(pendingCards(t, st)) != 0 {
		t.Fatalf("calls = %v, cards = %+v; want merged on the plan's authority and the card withdrawn", f.calls, pendingCards(t, st))
	}
}
