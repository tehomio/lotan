package hubsupervisor_test

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
	"github.com/tehomio/lotan/internal/webview"
)

// parkedRig is a hub repo "tehomio/tevel" with drained beads and a scripted
// open-PR list.
type parkedRig struct {
	st      hubstore.Store
	tracker *fakeDoltTracker
	forge   *supervisorforge.FakeClient
	reg     *hubserver.Registry
}

func newParkedRig(t *testing.T, drained []string, recs ...beads.Record) *parkedRig {
	t.Helper()
	ctx := context.Background()
	g := &parkedRig{
		st:      newStore(t),
		tracker: newFakeDoltTracker("tevel", recs...),
		forge:   &supervisorforge.FakeClient{PRs: []supervisorforge.PRSummary{{Number: 99}}},
		reg:     hubserver.NewRegistry(time.Minute, 5*time.Minute, time.Now),
	}
	if err := g.st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/tevel", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range drained {
		if err := g.st.PutDrain(ctx, hubstore.Drain{HubRepoID: repoID, BeadID: id, Kind: string(drains.KindBead), SetAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
	}
	return g
}

func (g *parkedRig) source() *hubsupervisor.ServerUnblockSource {
	return &hubsupervisor.ServerUnblockSource{
		Store:    g.st,
		Registry: g.reg,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return g.tracker, nil },
		Forge:    fakePRSummaries{f: g.forge},
	}
}

func (g *parkedRig) clients(t *testing.T) []supervisorflows.UnblockClient {
	t.Helper()
	clients, err := g.source().Clients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return clients
}

func (g *parkedRig) wakes(t *testing.T) []supervisorflows.WakeException {
	t.Helper()
	flow := &supervisorflows.UnblockFlow{Source: g.source()}
	reg, err := supervisorflows.NewRegistry(flow)
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Supervisor{Unblock: config.DefaultSupervisorUnblock()}
	cfg.Unblock.Enabled = true
	ws, err := reg.Run(context.Background(), supervisorflows.UnblockFlowName, supervisorflows.Env{
		Config: cfg, Now: time.Now(), Trigger: supervisorflows.TriggerPeriodic,
		Relay: &supervisorflows.FakeRelay{}, Counters: &supervisorflows.FakeCounters{},
	})
	if err != nil {
		t.Fatal(err)
	}
	return ws
}

func parkedOf(clients []supervisorflows.UnblockClient) map[string][]supervisorflows.UnblockParked {
	out := map[string][]supervisorflows.UnblockParked{}
	for _, c := range clients {
		if len(c.Parked) > 0 {
			out[c.ClientID] = c.Parked
		}
	}
	return out
}

// TestServerUnblockSourceSurfacesParkedDrainedBeads pins the tevel-y1ok3r.15
// shape: a drained bead that is blocked + needs-human, whose blocks dep closed
// and whose notes name a merged PR, is surfaced and wakes park-resolved.
func TestServerUnblockSourceSurfacesParkedDrainedBeads(t *testing.T) {
	recs := []beads.Record{
		{
			ID: "tevel-y1ok3r.15", Status: beads.StatusBlocked, Labels: []string{"needs-human", "backend"},
			Notes:        "esc-f43b433c4436: waiting on tevel#3553 merge",
			Dependencies: []beads.Dependency{{IssueID: "tevel-y1ok3r.15", DependsOnID: "tevel-dep", Type: beads.BlockingDependency}},
		},
		// Parked by --dep/--release: open, re-dispatches by itself.
		{
			ID: "tevel-rel", Notes: "waiting on tevel#3553",
			Dependencies: []beads.Dependency{{IssueID: "tevel-rel", DependsOnID: "tevel-open", Type: beads.BlockingDependency}},
		},
		{ID: "tevel-open"},
		// A real tracker still shows a closed bead; drain measurement reads it.
		{ID: "tevel-dep", Status: beads.StatusClosed},
		// Open but held by a label: parked all the same. Its notes name an
		// open PR (#99), a fork's PR (not this repo) and more than five refs.
		{
			ID: "tevel-held", Labels: []string{"claim-replication-halted"},
			Notes: "tehomio/tevel#11 fork/tevel#12 PR #99 PR #13 PR #14 PR #15 PR #16",
		},
	}
	g := newParkedRig(t, []string{"tevel-y1ok3r.15", "tevel-rel", "tevel-held"}, recs...)

	gone := func(n int) supervisorflows.UnblockPRRef {
		return supervisorflows.UnblockPRRef{Number: n, State: supervisorflows.PRRefGone}
	}
	want := map[string][]supervisorflows.UnblockParked{"hub:" + repoID: {
		{
			Bead: "tevel-held", Labels: []string{"claim-replication-halted"},
			PRs: []supervisorflows.UnblockPRRef{
				gone(11), {Number: 99, State: supervisorflows.PRRefOpen}, gone(13), gone(14), gone(15),
			},
		},
		{
			Bead: "tevel-y1ok3r.15", Labels: []string{"needs-human", "backend"},
			ClosedBlockers: []string{"tevel-dep"},
			PRs:            []supervisorflows.UnblockPRRef{gone(3553)},
		},
	}}
	if got := parkedOf(g.clients(t)); !reflect.DeepEqual(got, want) {
		t.Fatalf("parked = %+v, want %+v", got, want)
	}
	ws := g.wakes(t)
	if len(ws) != 1 || ws[0].Kind != supervisorflows.WakeParkResolved || ws[0].Target != "tevel-y1ok3r.15" {
		t.Fatalf("wakes = %+v, want one park-resolved for tevel-y1ok3r.15", ws)
	}
	if want := []any{map[string]any{"number": float64(3553), "state": supervisorflows.PRRefGone}}; !reflect.DeepEqual(ws[0].Facts["prs"], want) {
		t.Errorf("facts.prs = %#v, want %#v", ws[0].Facts["prs"], want)
	}

	t.Run("open list at the cap leaves the PR unknown", func(t *testing.T) {
		g := newParkedRig(t, []string{"tevel-y1ok3r.15"}, recs...)
		g.forge.PRs = make([]supervisorforge.PRSummary, hubforge.OpenPRListCap)
		for i := range g.forge.PRs {
			g.forge.PRs[i].Number = 10000 + i
		}
		parked := parkedOf(g.clients(t))["hub:"+repoID]
		if len(parked) != 1 || len(parked[0].PRs) != 1 || parked[0].PRs[0].State != "" {
			t.Fatalf("parked = %+v, want one PR of unknown state", parked)
		}
		if ws := g.wakes(t); len(ws) != 0 {
			t.Fatalf("wakes = %+v, want none", ws)
		}
	})
}

// TestServerUnblockSourceSurfacesLiveBlockedRuns pins that a live client's
// blocked run is surfaced as Parked, enriched from the tracker and preferred
// over the same bead's drained entry, while exhausted runs are unchanged.
func TestServerUnblockSourceSurfacesLiveBlockedRuns(t *testing.T) {
	g := newParkedRig(t, []string{"tevel-p"},
		beads.Record{
			ID: "tevel-p", Status: beads.StatusBlocked, Labels: []string{"claim-replication-halted"},
			Notes: "see https://github.com/tehomio/tevel/pull/3553 and https://github.com/other/tevel/pull/7; othertevel#8",
			Dependencies: []beads.Dependency{
				{ID: "tevel-done", DependencyType: beads.BlockingDependency, Status: beads.StatusClosed},
				{ID: "tevel-wip", DependencyType: beads.BlockingDependency, Status: beads.StatusInProgress},
			},
		},
		beads.Record{ID: "tevel-done", Status: beads.StatusClosed},
		beads.Record{ID: "tevel-wip", Status: beads.StatusInProgress},
	)
	workerID, sess := g.reg.RegisterDispatched(&hubpb.RegisterRequest{
		MachineId: "m1", Host: "h1", RepoKey: "rk1", StateDir: "/tmp/s1", RepoName: "tehomio/tevel",
	}, repoID)
	if err := g.reg.SetState(workerID, sess, &hubpb.RepoState{Board: &hubpb.BoardView{Fleet: &hubpb.FleetView{
		Attention: []*hubpb.RunView{
			{Kind: webview.KindExhausted, Run: "run-x", Bead: "tevel-x", Reason: "timeout"},
			{Kind: webview.KindBlocked, Run: "run-p", Bead: "tevel-p", Reason: "waiting on PR #99"},
		},
	}}}); err != nil {
		t.Fatal(err)
	}

	clients := g.clients(t)
	want := map[string][]supervisorflows.UnblockParked{workerID: {{
		RunID: "run-p", Bead: "tevel-p", Reason: "waiting on PR #99", Labels: []string{"claim-replication-halted"},
		OpenBlockers: []string{"tevel-wip"}, ClosedBlockers: []string{"tevel-done"},
		PRs: []supervisorflows.UnblockPRRef{
			{Number: 99, State: supervisorflows.PRRefOpen},
			{Number: 3553, State: supervisorflows.PRRefGone},
		},
	}}}
	if got := parkedOf(clients); !reflect.DeepEqual(got, want) {
		t.Fatalf("parked = %+v, want %+v", got, want)
	}
	for _, c := range clients {
		if c.ClientID == workerID && (len(c.Exhausted) != 1 || c.Exhausted[0].RunID != "run-x") {
			t.Fatalf("exhausted = %+v, want run-x", c.Exhausted)
		}
	}
}

// TestServerUnblockSourceReportsAStandaloneDrainedBlockerAsAdmitted pins
// that a standalone client whose drain lists an outside blocker reports it
// admitted, with labels unknown, so the flow can remember a person drained it.
func TestServerUnblockSourceReportsAStandaloneDrainedBlockerAsAdmitted(t *testing.T) {
	g := newParkedRig(t, nil)
	workerID, sess := g.reg.Register(&hubpb.RegisterRequest{
		MachineId: "m2", Host: "h2", RepoKey: "rk2", StateDir: "/tmp/s2", RepoName: "tehomio/tevel",
	})
	if err := g.reg.SetState(workerID, sess, &hubpb.RepoState{Board: &hubpb.BoardView{Drains: []*hubpb.DrainView{
		{Id: "tevel-a", Blocked: []string{"tevel-a"}, Outside: []*hubpb.DrainBlocker{{Id: "up-1", Status: beads.StatusOpen}}},
		{Id: "up-1"},
	}}}); err != nil {
		t.Fatal(err)
	}
	for _, c := range g.clients(t) {
		if c.ClientID != workerID {
			continue
		}
		if len(c.Blocked) != 1 || c.Blocked[0].Blocker != "up-1" || !c.Blocked[0].BlockerAdmitted || c.Blocked[0].BlockerLabelsKnown {
			t.Fatalf("blocked = %+v, want up-1 admitted with labels unknown", c.Blocked)
		}
		return
	}
	t.Fatalf("no client %s", workerID)
}

// registerBlocked registers a live client on repoID whose board shows the
// given beads as blocked runs.
func (g *parkedRig) registerBlocked(t *testing.T, beadIDs ...string) string {
	t.Helper()
	workerID, sess := g.reg.RegisterDispatched(&hubpb.RegisterRequest{
		MachineId: "m1", Host: "h1", RepoKey: "rk1", StateDir: "/tmp/s1", RepoName: "tehomio/tevel",
	}, repoID)
	var att []*hubpb.RunView
	for _, id := range beadIDs {
		att = append(att, &hubpb.RunView{Kind: webview.KindBlocked, Run: "run-" + id, Bead: id})
	}
	if err := g.reg.SetState(workerID, sess, &hubpb.RepoState{Board: &hubpb.BoardView{Fleet: &hubpb.FleetView{Attention: att}}}); err != nil {
		t.Fatal(err)
	}
	return workerID
}

// TestServerUnblockSourceLiveParkedAcrossRepos pins that a live client is
// enriched when an earlier hub repo surfaced its own drained client first.
func TestServerUnblockSourceLiveParkedAcrossRepos(t *testing.T) {
	done := []beads.Dependency{{ID: "tevel-done", DependencyType: beads.BlockingDependency, Status: beads.StatusClosed}}
	g := newParkedRig(t, nil,
		beads.Record{ID: "tevel-p", Status: beads.StatusBlocked, Dependencies: done},
		beads.Record{ID: "tevel-y", Status: beads.StatusBlocked, Dependencies: done},
		beads.Record{ID: "tevel-done", Status: beads.StatusClosed},
	)
	ctx := context.Background()
	// "r0" sorts before repoID, so its hub client is appended first.
	if err := g.st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: "r0", RepoName: "tehomio/other", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	if err := g.st.PutDrain(ctx, hubstore.Drain{HubRepoID: "r0", BeadID: "tevel-y", Kind: string(drains.KindBead), SetAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	workerID := g.registerBlocked(t, "tevel-p")

	parked := parkedOf(g.clients(t))
	if got := parked[workerID]; len(got) != 1 || !reflect.DeepEqual(got[0].ClosedBlockers, []string{"tevel-done"}) {
		t.Fatalf("live parked = %+v, want tevel-p enriched", got)
	}
	if got := parked["hub:r0"]; len(got) != 1 || got[0].Bead != "tevel-y" {
		t.Fatalf("hub:r0 parked = %+v, want tevel-y", got)
	}
}

// TestServerUnblockSourceLiveParkedNoLongerParked pins that a live blocked
// run whose bead the tracker shows closed or released never wakes
// park-resolved (the unblock verb would refuse it), while a blocked status
// matches case-insensitively.
func TestServerUnblockSourceLiveParkedNoLongerParked(t *testing.T) {
	done := []beads.Dependency{{ID: "tevel-done", DependencyType: beads.BlockingDependency, Status: beads.StatusClosed}}
	g := newParkedRig(t, nil,
		beads.Record{ID: "tevel-closed", Status: beads.StatusClosed, Labels: []string{"needs-human"}, Dependencies: done},
		beads.Record{ID: "tevel-open", Status: beads.StatusOpen, Dependencies: done},
		beads.Record{ID: "tevel-upper", Status: "BLOCKED", Dependencies: done},
	)
	g.registerBlocked(t, "tevel-closed", "tevel-open", "tevel-upper")

	ws := g.wakes(t)
	if len(ws) != 1 || ws[0].Kind != supervisorflows.WakeParkResolved || ws[0].Target != "tevel-upper" {
		t.Fatalf("wakes = %+v, want one park-resolved for tevel-upper", ws)
	}
}

// TestServerUnblockSourceUnreadablePRsMarkRepoUnobserved pins that a failed
// open-PR list names the repo in the partial-list error.
func TestServerUnblockSourceUnreadablePRsMarkRepoUnobserved(t *testing.T) {
	g := newParkedRig(t, []string{"tevel-held"},
		beads.Record{ID: "tevel-held", Status: beads.StatusBlocked, Notes: "waiting on PR #7"})
	g.forge.Err = errors.New("forge down")

	clients, err := g.source().Clients(context.Background())
	var partial *supervisorflows.UnblockListError
	if !errors.As(err, &partial) || !reflect.DeepEqual(partial.Repos, []string{repoID}) {
		t.Fatalf("err = %v, want UnblockListError for %s", err, repoID)
	}
	parked := parkedOf(clients)["hub:"+repoID]
	if len(parked) != 1 || len(parked[0].PRs) != 1 || parked[0].PRs[0].State != "" {
		t.Fatalf("parked = %+v, want one PR of unknown state", parked)
	}
}

// TestHubActionRelayAppendsAutoAdmittedBlockerAfterExistingDrains pins that
// auto-admitting a blocker via HubActionRelay.DrainAdd assigns NextDrainRank
// rather than defaulting to rank 0 ahead of operator-ordered drains.
func TestHubActionRelayAppendsAutoAdmittedBlockerAfterExistingDrains(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/tevel", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	for _, d := range []hubstore.Drain{
		{HubRepoID: repoID, BeadID: "tevel-epic", Kind: string(drains.KindEpic), Rank: 1, SetBy: "operator", SetAt: now},
		{HubRepoID: repoID, BeadID: "tevel-task", Kind: string(drains.KindBead), Rank: 4, SetBy: "operator", SetAt: now},
	} {
		if err := st.PutDrain(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	tracker := newFakeDoltTracker("tevel",
		beads.Record{ID: "tevel-blocker-1", Title: "First upstream blocker"},
		beads.Record{ID: "tevel-blocker-2", Title: "Second upstream blocker"},
	)
	relay := &hubsupervisor.HubActionRelay{
		Store:    st,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		Now:      func() time.Time { return now },
	}

	if err := relay.DrainAdd(ctx, "hub:"+repoID, "tevel-blocker-1", "auto-admit blocker 1"); err != nil {
		t.Fatalf("DrainAdd blocker-1: %v", err)
	}
	if err := relay.DrainAdd(ctx, "hub:"+repoID, "tevel-blocker-2", "auto-admit blocker 2"); err != nil {
		t.Fatalf("DrainAdd blocker-2: %v", err)
	}

	got, err := st.ListDrains(ctx, repoID)
	if err != nil {
		t.Fatalf("ListDrains: %v", err)
	}
	type orderEntry struct {
		bead string
		rank int
	}
	var gotOrder []orderEntry
	for _, d := range got {
		gotOrder = append(gotOrder, orderEntry{bead: d.BeadID, rank: d.Rank})
	}
	wantOrder := []orderEntry{
		{bead: "tevel-epic", rank: 1},
		{bead: "tevel-task", rank: 4},
		{bead: "tevel-blocker-1", rank: 5},
		{bead: "tevel-blocker-2", rank: 6},
	}
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("drain order = %+v, want %+v", gotOrder, wantOrder)
	}
}

func TestHubActionRelayRefusesSuppressedAndHeldDrainsAndPrunesClosed(t *testing.T) {
	ctx := context.Background()
	st := newStore(t)
	if err := st.UpsertRepo(ctx, hubstore.Repo{HubRepoID: repoID, RepoName: "tehomio/tevel", DefaultBranch: "main"}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

	// Record operator-removal suppression for an open epic and an already-closed epic.
	if err := hubsupervisor.RecordUnblockSuppression(ctx, st, repoID, "tevel-suppressed", "alice", now); err != nil {
		t.Fatalf("RecordUnblockSuppression suppressed: %v", err)
	}
	if err := hubsupervisor.RecordUnblockSuppression(ctx, st, repoID, "tevel-closed", "alice", now); err != nil {
		t.Fatalf("RecordUnblockSuppression closed: %v", err)
	}
	// Seed a held drain.
	if err := st.PutDrain(ctx, hubstore.Drain{
		HubRepoID:    repoID,
		BeadID:       "tevel-held",
		Kind:         string(drains.KindEpic),
		Rank:         0,
		SetBy:        "alice",
		SetAt:        now,
		HoldCloseout: true,
		HoldReason:   "waiting for hardware",
		HeldBy:       "alice",
	}); err != nil {
		t.Fatalf("PutDrain held: %v", err)
	}

	tracker := newFakeDoltTracker("tevel",
		beads.Record{ID: "tevel-suppressed", IssueType: "epic", Status: beads.StatusOpen},
		beads.Record{ID: "tevel-closed", IssueType: "epic", Status: beads.StatusClosed},
		beads.Record{ID: "tevel-held", IssueType: "epic", Status: beads.StatusOpen},
		beads.Record{ID: "tevel-ok", IssueType: "task", Status: beads.StatusOpen},
	)
	relay := &hubsupervisor.HubActionRelay{
		Store:    st,
		Trackers: func(hubstore.Repo) (beads.Client, error) { return tracker, nil },
		Now:      func() time.Time { return now },
	}

	// 1. Operator-suppressed epic is refused and audited as denied; closed entry is pruned.
	err := relay.DrainAdd(ctx, "hub:"+repoID, "tevel-suppressed", "auto-admit")
	if !errors.Is(err, supervisorflows.ErrRelayRefused) || !strings.Contains(err.Error(), "operator-suppressed") {
		t.Fatalf("DrainAdd suppressed err = %v, want ErrRelayRefused operator-suppressed", err)
	}
	supMap, err := hubsupervisor.LoadUnblockSuppressions(ctx, st, repoID)
	if err != nil {
		t.Fatalf("LoadUnblockSuppressions: %v", err)
	}
	if _, ok := supMap["tevel-closed"]; ok {
		t.Fatalf("expected closed bead tevel-closed to be pruned from unblock-suppress, got %+v", supMap)
	}
	if _, ok := supMap["tevel-suppressed"]; !ok {
		t.Fatalf("expected open bead tevel-suppressed to remain in unblock-suppress, got %+v", supMap)
	}

	// 2. Currently held drain is refused and its hold metadata remains intact.
	err = relay.DrainAdd(ctx, "hub:"+repoID, "tevel-held", "auto-admit")
	if !errors.Is(err, supervisorflows.ErrRelayRefused) || !strings.Contains(err.Error(), "operator-suppressed") {
		t.Fatalf("DrainAdd held err = %v, want ErrRelayRefused operator-suppressed", err)
	}
	gotDrains, err := st.ListDrains(ctx, repoID)
	if err != nil {
		t.Fatalf("ListDrains: %v", err)
	}
	if len(gotDrains) != 1 || gotDrains[0].BeadID != "tevel-held" || !gotDrains[0].HoldCloseout || gotDrains[0].HeldBy != "alice" {
		t.Fatalf("drains after refusals = %+v, want intact held drain only", gotDrains)
	}

	// 3. Clearing suppression allows admission, appended at NextDrainRank (> 0).
	if err := hubsupervisor.ClearUnblockSuppression(ctx, st, repoID, "tevel-suppressed", now); err != nil {
		t.Fatalf("ClearUnblockSuppression: %v", err)
	}
	if err := relay.DrainAdd(ctx, "hub:"+repoID, "tevel-suppressed", "re-admit"); err != nil {
		t.Fatalf("DrainAdd after ClearUnblockSuppression: %v", err)
	}
	gotDrains, err = st.ListDrains(ctx, repoID)
	if err != nil {
		t.Fatalf("ListDrains after clear: %v", err)
	}
	if len(gotDrains) != 2 || gotDrains[1].BeadID != "tevel-suppressed" || gotDrains[1].Rank != 1 {
		t.Fatalf("drains after clear = %+v, want tevel-suppressed at rank 1", gotDrains)
	}

	audits, err := st.ListAudit(ctx, hubstore.AuditFilter{HubRepoID: repoID, Action: "drain.add"})
	if err != nil {
		t.Fatalf("ListAudit: %v", err)
	}
	denied := 0
	for _, a := range audits {
		if a.Outcome == hubstore.AuditDenied {
			denied++
		}
	}
	if denied != 2 {
		t.Fatalf("denied drain.add audit count = %d, want 2", denied)
	}
}
