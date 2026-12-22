package cli

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/disk"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

func healthyState() *hubpb.RepoState {
	return &hubpb.RepoState{Board: &hubpb.BoardView{
		Scheduler: &hubpb.SchedulerView{},
		Drains:    []*hubpb.DrainView{{Id: "d-1", Kind: "epic", Title: "ship it", Total: 3, Closed: 1}},
		Fleet: &hubpb.FleetView{
			InProgress: []*hubpb.RunView{{Run: "run-1", Bead: "d-2"}},
		},
	}}
}

func anomalyKeys(rep supervisorrun.StatusReport) []string {
	var keys []string
	for _, a := range rep.Anomalies {
		keys = append(keys, a.Key)
	}
	return keys
}

func localCollector(targets []supervisorTarget, states map[string]*hubpb.RepoState, parks map[string][]scheduler.HumanGatedPark) *prodStatusCollector {
	return &prodStatusCollector{
		targets: staticTargets(targets),
		localState: func(_ context.Context, t supervisorTarget) (*hubpb.RepoState, error) {
			if st, ok := states[t.RepoRoot]; ok {
				return st, nil
			}
			return nil, errors.New("no board")
		},
		localParks: func(t supervisorTarget) ([]scheduler.HumanGatedPark, error) { return parks[t.RepoRoot], nil },
	}
}

func TestStatusCollectorHealthyFleetHasNoAnomalies(t *testing.T) {
	c := localCollector(
		[]supervisorTarget{{RepoRoot: "/work/alpha", Local: true}},
		map[string]*hubpb.RepoState{"/work/alpha": healthyState()}, nil)
	rep, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Anomalies) != 0 {
		t.Errorf("anomalies = %v, want none for a healthy fleet", rep.Anomalies)
	}
	if want := "alpha: 1 drains, 1 running, 0 attention, 0 questions"; rep.SummaryText != want {
		t.Errorf("SummaryText = %q, want %q", rep.SummaryText, want)
	}
	if len(rep.Instances) != 1 {
		t.Fatalf("instances = %d, want 1", len(rep.Instances))
	}
	var d hubpb.DrainView
	if err := protojson.Unmarshal(rep.Instances[0], &d); err != nil {
		t.Fatalf("instance is not a DrainView document: %v", err)
	}
	if d.GetId() != "d-1" || d.GetTotal() != 3 || d.GetClosed() != 1 {
		t.Errorf("decoded drain = %v, want the d-1 drain with 1/3 closed", &d)
	}
}

func TestStatusCollectorKeysAnomaliesPerCondition(t *testing.T) {
	st := healthyState()
	st.Board.Scheduler = &hubpb.SchedulerView{Failing: true, FailingSince: "2026-01-01T00:00:00Z", Error: "dolt is down\x1b[31m"}
	st.Board.Fleet.Questions = []*hubpb.QuestionView{{Run: "run-7", QuestionId: "q-1", Question: "which db?"}}
	st.Board.Drains[0].Closeout = &hubpb.DrainCloseout{Stage: "release-failed", Detail: "release workflow failed"}
	st.Board.Drains = append(st.Board.Drains, &hubpb.DrainView{Id: "d-9", Closeout: &hubpb.DrainCloseout{Stage: "pr-open"}})
	parks := map[string][]scheduler.HumanGatedPark{"/work/alpha": {{RunID: "run-3", BeadID: "d-5", Kind: "approval", Action: "merge the PR"}}}
	c := localCollector(
		[]supervisorTarget{{RepoRoot: "/work/alpha", Local: true}},
		map[string]*hubpb.RepoState{"/work/alpha": st}, parks)
	rep, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"status:closeout:alpha:d-1",
		"status:parked:alpha:run-3",
		"status:question:alpha:run-7:q-1",
		"status:sched:alpha",
	}
	if got := anomalyKeys(rep); !slices.Equal(got, want) {
		t.Fatalf("anomaly keys = %v, want %v (a closeout that is merely pr-open is not one)", got, want)
	}
	for _, a := range rep.Anomalies {
		if strings.ContainsRune(a.Summary, 0x1b) {
			t.Errorf("anomaly %s carries a terminal control sequence: %q", a.Key, a.Summary)
		}
	}
	// A second identical pass yields the identical keys, so the runner wakes once.
	again, err := c.Collect(context.Background())
	if err != nil || !slices.Equal(anomalyKeys(again), want) {
		t.Errorf("second pass keys = %v (err %v), want the same %v", anomalyKeys(again), err, want)
	}

	// When prompt panes own first-line question triage, status:question:* wakes
	// are suppressed while other anomalies and the question count stay intact.
	c.skipQuestionAnomalies = true
	triaged, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	wantWithoutQ := []string{
		"status:closeout:alpha:d-1",
		"status:parked:alpha:run-3",
		"status:sched:alpha",
	}
	if got := anomalyKeys(triaged); !slices.Equal(got, wantWithoutQ) {
		t.Fatalf("triaged anomaly keys = %v, want %v", got, wantWithoutQ)
	}
	if !strings.Contains(triaged.SummaryText, "1 questions") {
		t.Errorf("SummaryText = %q, want question count preserved", triaged.SummaryText)
	}
}

func TestStatusCollectorRaisesOneDiskAnomalyPerHardHoldEpisode(t *testing.T) {
	held, clear := t.TempDir(), t.TempDir()
	if err := disk.SaveState(held, disk.State{HoldActive: true, HoldReason: "repo: 9.0 GiB free < 15.0 GiB hard floor\x1b[31m", Tier: disk.TierHard}); err != nil {
		t.Fatal(err)
	}
	if err := disk.SaveState(clear, disk.State{Tier: disk.TierSoft, SoftPressure: true}); err != nil {
		t.Fatal(err)
	}
	cfgOf := func(stateDir string) config.Config {
		cfg := config.DefaultConfig("/work/x")
		cfg.StateDir = stateDir
		return cfg
	}
	c := localCollector(
		[]supervisorTarget{
			{RepoRoot: "/work/alpha", Local: true, Config: cfgOf(held)},
			{RepoRoot: "/work/beta", Local: true, Config: cfgOf(clear)},
			{RepoRoot: "/work/gamma", Local: true, Config: cfgOf(t.TempDir())},
		},
		map[string]*hubpb.RepoState{"/work/alpha": healthyState(), "/work/beta": healthyState(), "/work/gamma": healthyState()}, nil)

	rep, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := anomalyKeys(rep), []string{"status:disk:alpha"}; !slices.Equal(got, want) {
		t.Fatalf("anomaly keys = %v, want %v (a soft warning or no state file is not a hard hold)", got, want)
	}
	if s := rep.Anomalies[0].Summary; !strings.Contains(s, "9.0 GiB free < 15.0 GiB hard floor") || strings.ContainsRune(s, 0x1b) {
		t.Errorf("summary = %q, want the reason with no terminal control sequence", s)
	}
	// The key is stable while the hold lasts, so the runner wakes once; it
	// disappears when the hold clears, so a later hold wakes again.
	again, err := c.Collect(context.Background())
	if err != nil || !slices.Equal(anomalyKeys(again), anomalyKeys(rep)) {
		t.Errorf("second pass keys = %v (err %v), want %v", anomalyKeys(again), err, anomalyKeys(rep))
	}
	if err := disk.SaveState(held, disk.State{Tier: disk.TierOK}); err != nil {
		t.Fatal(err)
	}
	cleared, err := c.Collect(context.Background())
	if err != nil || len(cleared.Anomalies) != 0 {
		t.Errorf("after the hold cleared: anomalies %v (err %v), want none", anomalyKeys(cleared), err)
	}
}

func TestStatusCollectorReadsHubStateForClientsAndFallsBackLocally(t *testing.T) {
	hub := newFakeHub(t)
	failing := healthyState()
	failing.Board.Scheduler = &hubpb.SchedulerView{Failing: true, Error: "tick failed"}
	hub.states["far-1"] = failing
	hub.states["near-1"] = healthyState()
	// "near-2" has a client id the hub no longer knows: its checkout is here, so the board answers.
	c := localCollector([]supervisorTarget{
		{RepoRoot: "/srv/far", ClientID: "far-1"}, // remote: hub state only
		{RepoRoot: "/work/near", Local: true, ClientID: "near-1"},
		{RepoRoot: "/work/lost", Local: true, ClientID: "near-2"},
	}, map[string]*hubpb.RepoState{"/work/lost": healthyState()}, nil)
	c.hub = hub.client()
	rep, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := anomalyKeys(rep), []string{"status:sched:far"}; !slices.Equal(got, want) {
		t.Errorf("anomaly keys = %v, want %v", got, want)
	}
	for _, label := range []string{"far:", "near:", "lost:"} {
		if !strings.Contains(rep.SummaryText, label) {
			t.Errorf("SummaryText %q has no line for %s", rep.SummaryText, label)
		}
	}
	if len(rep.Instances) != 3 {
		t.Errorf("instances = %d, want one drain from each of the 3 repositories", len(rep.Instances))
	}
}

func TestStatusCollectorRemoteBlockedRunIsParked(t *testing.T) {
	hub := newFakeHub(t)
	st := healthyState()
	st.Board.Fleet.Attention = []*hubpb.RunView{
		{Run: "run-4", Bead: "d-4", Kind: "exhausted", Reason: "out of retries"},
		{Run: "run-5", Bead: "d-5", Kind: "stalled"},
	}
	hub.states["far-1"] = st
	c := &prodStatusCollector{targets: staticTargets{{RepoRoot: "/srv/far", ClientID: "far-1"}}, hub: hub.client()}
	rep, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := anomalyKeys(rep), []string{"status:parked:far:run-4"}; !slices.Equal(got, want) {
		t.Errorf("anomaly keys = %v, want %v (stalled runs are the unblock flow's, not a park)", got, want)
	}
}

func TestStatusCollectorSameBasenameReposGetDistinctKeys(t *testing.T) {
	bad := healthyState()
	bad.Board.Scheduler = &hubpb.SchedulerView{Failing: true}
	c := localCollector([]supervisorTarget{
		{RepoRoot: "/one/app", RepoKey: "aaaaaaaaaaaa", Local: true},
		{RepoRoot: "/two/app", RepoKey: "bbbbbbbbbbbb", Local: true},
	}, map[string]*hubpb.RepoState{"/one/app": healthyState(), "/two/app": bad}, nil)
	rep, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got, want := anomalyKeys(rep), []string{"status:sched:app@bbbbbbbb"}; !slices.Equal(got, want) {
		t.Errorf("anomaly keys = %v, want %v", got, want)
	}
}

func TestStatusCollectorEveryRepoFailingIsAnError(t *testing.T) {
	c := localCollector([]supervisorTarget{{RepoRoot: "/work/alpha", Local: true}}, nil, nil)
	if _, err := c.Collect(context.Background()); err == nil {
		t.Fatal("Collect succeeded though no repository could be read, want an error for the runner's status:collect anomaly")
	}
	empty := &prodStatusCollector{targets: staticTargets{}}
	rep, err := empty.Collect(context.Background())
	if err != nil || len(rep.Anomalies) != 0 || rep.SummaryText == "" {
		t.Errorf("no repositories: report %+v, err %v, want a quiet non-empty summary", rep, err)
	}
}

func TestStatusCollectorWedgedDrainAnomaly(t *testing.T) {
	st := healthyState()
	st.Board.Drains = []*hubpb.DrainView{
		{
			Id:           "d-1",
			Kind:         "epic",
			PostMerge:    []string{"d-1.3"},
			Wedged:       true,
			WedgedReason: "1 blocked, 1 needs-human\x1b[31m",
		},
		{
			Id:     "d-2",
			Kind:   "epic",
			Wedged: true,
		},
		{
			Id:           "d-done",
			Kind:         "epic",
			Done:         true,
			Wedged:       true,
			WedgedReason: "should be ignored",
		},
	}
	c := localCollector(
		[]supervisorTarget{{RepoRoot: "/work/alpha", Local: true}},
		map[string]*hubpb.RepoState{"/work/alpha": st}, nil)

	rep, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"status:wedged:alpha:d-1", "status:wedged:alpha:d-2"}
	if got := anomalyKeys(rep); !slices.Equal(got, want) {
		t.Fatalf("anomaly keys = %v, want %v", got, want)
	}
	if s := rep.Anomalies[0].Summary; strings.ContainsRune(s, 0x1b) || !strings.Contains(s, "epic drain d-1 is wedged: 1 blocked, 1 needs-human") {
		t.Errorf("d-1 summary = %q, want scrubbed wedged summary with reason", s)
	}
	if s := rep.Anomalies[1].Summary; s != "alpha: epic drain d-2 is wedged" {
		t.Errorf("d-2 summary = %q, want reason omitted when empty", s)
	}
	// Verify protojson instances carry postMerge, wedged, and wedgedReason.
	var decoded hubpb.DrainView
	if err := protojson.Unmarshal(rep.Instances[0], &decoded); err != nil {
		t.Fatalf("unmarshal instance[0]: %v", err)
	}
	if !decoded.GetWedged() || !slices.Equal(decoded.GetPostMerge(), []string{"d-1.3"}) || decoded.GetWedgedReason() == "" {
		t.Errorf("decoded instance[0] = %+v, want postMerge, wedged, wedgedReason preserved", &decoded)
	}

	// Clearing wedged or marking done removes the anomalies.
	st.Board.Drains[0].Wedged = false
	st.Board.Drains[1].Done = true
	cleared, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(cleared.Anomalies) != 0 {
		t.Errorf("after clearing wedged/done: anomalies = %v, want none", cleared.Anomalies)
	}
}
