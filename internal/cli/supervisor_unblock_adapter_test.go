package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

func sha(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func strp(s string) *string { return &s }

func unblockBoard(runs ...model.RunState) model.Board {
	b := model.Board{Runs: map[string]model.RunState{}}
	for _, r := range runs {
		b.Runs[r.RunID] = r
	}
	return b
}

// localUnblock is a source over one local repository whose board, tracker and
// screens are scripted.
func localUnblock(board model.Board, screens map[string]string, bd beads.Client) *prodUnblockSource {
	return &prodUnblockSource{
		Targets:   staticTargets{{RepoRoot: "/work/alpha", Local: true, Config: config.Config{Guardrails: config.Guardrails{NeverUnattended: []string{"Secrets"}}}}},
		LoadBoard: func(config.Config) (model.Board, error) { return board, nil },
		Beads:     func(config.Config) beads.Client { return bd },
		Screens: func(config.Config) func(context.Context, string) (string, error) {
			return func(_ context.Context, pane string) (string, error) {
				if s, ok := screens[pane]; ok {
					return s, nil
				}
				return "", fmt.Errorf("pane %s is gone", pane)
			}
		},
	}
}

func TestUnblockAdapterLocalPanesAreHashedLocally(t *testing.T) {
	asked := model.Question{ID: "q1", Text: "go?"}
	board := unblockBoard(
		model.RunState{RunID: "run-a", Lifecycle: model.LifecycleRunning, PaneID: strp("p1")},
		model.RunState{RunID: "run-b", Lifecycle: model.LifecycleRunning, PaneID: strp("p2"), Questions: []model.Question{asked}},
		model.RunState{RunID: "run-c", Lifecycle: model.LifecycleRunning, PaneID: strp("p3")}, // screen unreadable
		model.RunState{RunID: "run-d", Lifecycle: model.LifecycleRunning},                     // holds no pane
		model.RunState{RunID: "run-e", Lifecycle: model.LifecycleReaped, PaneID: strp("p5")},  // not active
	)
	src := localUnblock(board, map[string]string{"p1": "building…", "p2": "waiting", "p5": "x"}, &beads.Fake{})
	clients, err := src.Clients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(clients) != 1 {
		t.Fatalf("clients = %d, want 1", len(clients))
	}
	c := clients[0]
	if c.ClientID != "/work/alpha" || c.Repo != "/work/alpha" {
		t.Errorf("client = %q repo %q, want the checkout for both", c.ClientID, c.Repo)
	}
	want := []supervisorflows.UnblockPane{
		{RunID: "run-a", PaneID: "p1", ScreenSHA256: sha("building…")},
		{RunID: "run-b", PaneID: "p2", ScreenSHA256: sha("waiting"), PendingQuestion: true},
		{RunID: "run-c", PaneID: "p3"},
	}
	if fmt.Sprint(c.Panes) != fmt.Sprint(want) {
		t.Errorf("panes = %+v, want %+v", c.Panes, want)
	}
	for _, p := range c.Panes {
		if p.Screen != "" {
			t.Errorf("pane %s carries raw screen text %q", p.PaneID, p.Screen)
		}
	}
}

func TestUnblockAdapterLocalExhaustedAndBlockers(t *testing.T) {
	board := unblockBoard(
		model.RunState{RunID: "run-x", BeadID: "d-1", Lifecycle: model.LifecycleRunning, Exhausted: true,
			ExhaustedReason: "HTTP 429", PR: &model.PullRequest{State: model.PrMerged}},
		model.RunState{RunID: "run-y", BeadID: "d-9", Lifecycle: model.LifecycleRunning, Exhausted: true, ExhaustedReason: "boom"},
	)
	board.Focuses = []model.Focus{{Epic: "d-1", Bead: true}}
	bd := &beads.Fake{
		Statuses: map[string]string{"d-1": beads.StatusBlocked},
		Records:  map[string]beads.Record{"d-1": beads.Bead("d-1", "blocked work", beads.WithStatus(beads.StatusBlocked), beads.WithBlockedBy("up-1", "up-2"))},
		ChildrenByParent: map[string][]beads.Record{"root": {
			beads.Bead("d-1", "blocked work", beads.WithStatus(beads.StatusBlocked), beads.WithBlockedBy("up-1", "up-2")),
			beads.Bead("up-1", "upstream one", beads.WithLabels([]string{"needs-human"})),
			beads.Bead("up-2", "upstream two", beads.WithLabels([]string{"secrets"})),
		}},
	}
	src := localUnblock(board, nil, bd)
	clients, err := src.Clients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	c := clients[0]
	if len(c.Exhausted) != 2 || c.Exhausted[0].RunID != "run-x" || !c.Exhausted[0].PRMerged || c.Exhausted[0].Reason != "HTTP 429" || c.Exhausted[1].PRMerged {
		t.Errorf("exhausted = %+v", c.Exhausted)
	}
	got := map[string]supervisorflows.UnblockBlocked{}
	for _, b := range c.Blocked {
		got[b.Blocker] = b
	}
	if len(got) != 2 {
		t.Fatalf("blocked = %+v, want one entry per upstream blocker", c.Blocked)
	}
	one, two := got["up-1"], got["up-2"]
	if one.Bead != "d-1" || !one.BlockerOpen || one.BlockerAdmitted || one.BlockerNeverUnattended || !one.BlockerLabelsKnown || !slices.Equal(one.BlockerLabels, []string{"needs-human"}) {
		t.Errorf("up-1 = %+v", one)
	}
	if !two.BlockerNeverUnattended {
		t.Errorf("up-2 = %+v, want the never_unattended label noticed", two)
	}
}

func TestUnblockAdapterLocalOpenBeadBehindAnOutsideBlocker(t *testing.T) {
	board := unblockBoard()
	board.Focuses = []model.Focus{{Epic: "ep-1"}, {Epic: "d-2", Bead: true}}
	bd := &beads.Fake{
		Records: map[string]beads.Record{
			"ep-1": beads.Bead("ep-1", "epic", beads.WithField("issue_type", "epic")),
			"d-2":  beads.Bead("d-2", "solo", beads.WithBlockedBy("up-3")),
		},
		ChildrenByParent: map[string][]beads.Record{
			"ep-1": {
				// open, not "blocked": it waits on an outside blocker and an inside one
				beads.Bead("c-1", "child one", beads.WithBlockedBy("up-1", "c-2")),
				beads.Bead("c-2", "child two"),
			},
			"root": {
				beads.Bead("d-2", "solo", beads.WithBlockedBy("up-3")),
				beads.Bead("up-1", "upstream one"),
				beads.Bead("up-3", "upstream three"),
			},
		},
	}
	src := localUnblock(board, nil, bd)
	clients, err := src.Clients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, b := range clients[0].Blocked {
		if !b.BlockerOpen || b.BlockerAdmitted {
			t.Errorf("%+v, want an open, outside blocker", b)
		}
		got = append(got, b.Bead+"<-"+b.Blocker)
	}
	slices.Sort(got)
	if want := []string{"c-1<-up-1", "d-2<-up-3"}; !slices.Equal(got, want) {
		t.Errorf("blocked = %v, want %v (the in-epic c-2 is no candidate)", got, want)
	}
}

func TestUnblockAdapterLocalReportsABlockerAlreadyInTheDrainAsAdmitted(t *testing.T) {
	board := unblockBoard()
	board.Focuses = []model.Focus{{Epic: "d-2", Bead: true}, {Epic: "up-3", Bead: true}}
	bd := &beads.Fake{
		Records: map[string]beads.Record{
			"d-2":  beads.Bead("d-2", "solo", beads.WithBlockedBy("up-3")),
			"up-3": beads.Bead("up-3", "upstream three", beads.WithLabels([]string{"no-auto"})),
		},
		ChildrenByParent: map[string][]beads.Record{"root": {
			beads.Bead("d-2", "solo", beads.WithBlockedBy("up-3")),
			beads.Bead("up-3", "upstream three", beads.WithLabels([]string{"no-auto"})),
		}},
	}
	clients, err := localUnblock(board, nil, bd).Clients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, b := range clients[0].Blocked {
		if b.Bead != "d-2" || b.Blocker != "up-3" {
			continue
		}
		found = true
		if !b.BlockerAdmitted || !b.BlockerLabelsKnown || !slices.Equal(b.BlockerLabels, []string{"no-auto"}) {
			t.Errorf("%+v, want up-3 admitted (a person drained it) with its labels read", b)
		}
	}
	if !found {
		t.Fatalf("blocked = %+v, want d-2 held back by up-3", clients[0].Blocked)
	}
}

func TestUnblockAdapterLocalReportsAFinishedEpicBlockerStillInTheDrainAsAdmitted(t *testing.T) {
	board := unblockBoard()
	board.Focuses = []model.Focus{{Epic: "d-3", Bead: true}, {Epic: "up-4"}}
	bd := &beads.Fake{
		Statuses: map[string]string{"up-4.1": beads.StatusClosed},
		Records: map[string]beads.Record{
			"d-3":  beads.Bead("d-3", "solo", beads.WithBlockedBy("up-4")),
			"up-4": beads.Bead("up-4", "upstream epic"),
		},
		ChildrenByParent: map[string][]beads.Record{
			"root": {
				beads.Bead("d-3", "solo", beads.WithBlockedBy("up-4")),
				beads.Bead("up-4", "upstream epic"),
			},
			"up-4": {beads.Bead("up-4.1", "done child")},
		},
	}
	clients, err := localUnblock(board, nil, bd).Clients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, b := range clients[0].Blocked {
		if b.Bead != "d-3" || b.Blocker != "up-4" {
			continue
		}
		found = true
		if !b.BlockerAdmitted {
			t.Errorf("%+v, want up-4 admitted: its drain entry still exists though every child is closed", b)
		}
	}
	if !found {
		t.Fatalf("blocked = %+v, want d-3 held back by up-4", clients[0].Blocked)
	}
}

func TestUnblockAdapterUnreadableTrackerKeepsPanesAndExhaustions(t *testing.T) {
	board := unblockBoard(model.RunState{RunID: "run-x", Lifecycle: model.LifecycleRunning, Exhausted: true, PaneID: strp("p1")})
	board.Focuses = []model.Focus{{Epic: "e-1"}}
	src := localUnblock(board, map[string]string{"p1": "s"}, &beads.Fake{ReadError: fmt.Errorf("bd down")})
	var logged []string
	src.Logf = func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }
	clients, err := src.Clients(context.Background())
	var partial *supervisorflows.UnblockListError
	if !errors.As(err, &partial) || len(partial.Repos) != 1 || partial.Repos[0] != clients[0].Repo {
		t.Fatalf("err = %v, want an UnblockListError naming the unreadable repository", err)
	}
	if c := clients[0]; len(c.Exhausted) != 1 || len(c.Panes) != 1 || len(c.Blocked) != 0 {
		t.Errorf("client = %+v, want exhausted and panes kept, no blockers", c)
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "bd down") {
		t.Errorf("logged = %v", logged)
	}
}

func wedgedLocalFixture() (model.Board, *beads.Fake) {
	board := unblockBoard()
	board.Focuses = []model.Focus{{Epic: "ep-wedged"}, {Epic: "ep-active"}}
	bd := &beads.Fake{
		Statuses: map[string]string{"w-1": beads.StatusBlocked},
		Records: map[string]beads.Record{
			"ep-wedged": beads.Bead("ep-wedged", "Wedged epic", beads.WithField("issue_type", "epic")),
			"ep-active": beads.Bead("ep-active", "Active epic", beads.WithField("issue_type", "epic")),
		},
		ChildrenByParent: map[string][]beads.Record{
			"ep-wedged": {
				beads.Bead("w-1", "blocked pre-merge", beads.WithStatus(beads.StatusBlocked), beads.WithLabels([]string{"needs-human"})),
				beads.Bead("w-2", "withheld post-merge", beads.WithLabels([]string{"post-merge"})),
			},
			"ep-active": {
				beads.Bead("a-1", "workable child"),
			},
		},
	}
	return board, bd
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Supervisor `unblock` flow emits `epic-wedged` escalation wakes
func TestUnblockAdapterLocalWedgedEpics(t *testing.T) {
	board, bd := wedgedLocalFixture()
	src := localUnblock(board, nil, bd)
	clients, err := src.Clients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(clients) != 1 {
		t.Fatalf("clients = %d, want 1", len(clients))
	}
	wedged := clients[0].WedgedEpics
	if len(wedged) != 1 {
		t.Fatalf("wedged = %+v, want 1 wedged epic", wedged)
	}
	w := wedged[0]
	if w.Epic != "ep-wedged" || !slices.Equal(w.Blocked, []string{"w-1"}) || !slices.Equal(w.NeedsHuman, []string{"w-1"}) || w.Reason == "" {
		t.Errorf("wedged[0] = %+v, want ep-wedged with blocked=[w-1], needs_human=[w-1], and non-empty reason", w)
	}
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Supervisor `unblock` flow emits `epic-wedged` escalation wakes
func TestUnblockAdapterLocalDrainsSkippedInWorkerMode(t *testing.T) {
	board, bd := wedgedLocalFixture()
	workerCfg := config.Config{Server: config.Server{Enabled: true, Mode: config.ServerModeWorker}}
	workerSrc := &prodUnblockSource{
		Targets:   staticTargets{{RepoRoot: "/work/worker", Local: true, Config: workerCfg}},
		LoadBoard: func(config.Config) (model.Board, error) { return board, nil },
		Beads:     func(config.Config) beads.Client { return bd },
	}
	clients, err := workerSrc.Clients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(clients) != 1 {
		t.Fatalf("clients = %d, want 1", len(clients))
	}
	if len(clients[0].Blocked) != 0 || len(clients[0].WedgedEpics) != 0 {
		t.Errorf("worker mode emitted local drains: blocked=%+v wedged=%+v, want empty", clients[0].Blocked, clients[0].WedgedEpics)
	}
	if len(bd.ChildrenCalls) != 0 || len(bd.FocusTreeCalls) != 0 {
		t.Errorf("worker mode queried tracker: children=%v focus_tree=%v, want none", bd.ChildrenCalls, bd.FocusTreeCalls)
	}

	// Contrast with a non-worker config using the same fixture: local drains are measured.
	nonWorkerSrc := localUnblock(board, nil, bd)
	nonWorkerClients, err := nonWorkerSrc.Clients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(nonWorkerClients) != 1 || len(nonWorkerClients[0].WedgedEpics) != 1 || nonWorkerClients[0].WedgedEpics[0].Epic != "ep-wedged" {
		t.Errorf("non-worker wedged = %+v, want ep-wedged", nonWorkerClients)
	}
}

// @spec-ref: openspec/specs/lotan/cli/supervisor/spec.md#Supervisor `unblock` flow emits `epic-wedged` escalation wakes
func TestUnblockAdapterRemoteWedgedEpicsEvenWithoutOutsideBlockers(t *testing.T) {
	state := &hubpb.RepoState{Board: &hubpb.BoardView{
		Drains: []*hubpb.DrainView{
			{
				Id:           "ep-wedged",
				Blocked:      []string{"ep-wedged.1"},
				NeedsHuman:   []string{"ep-wedged.1"},
				Wedged:       true,
				WedgedReason: "1 blocked, 1 needs-human",
			},
			{
				Id:           "ep-done",
				Done:         true,
				Wedged:       true,
				WedgedReason: "already finished",
			},
		},
	}}
	src := &prodUnblockSource{
		Targets: staticTargets{{RepoRoot: "/remote/beta", ClientID: "c-remote", Host: "other"}},
		Hub:     remoteHub(t, state),
	}
	clients, err := src.Clients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(clients) != 1 {
		t.Fatalf("clients = %d, want 1", len(clients))
	}
	wedged := clients[0].WedgedEpics
	if len(wedged) != 1 {
		t.Fatalf("wedged = %+v, want 1 unfinished wedged epic", wedged)
	}
	w := wedged[0]
	if w.Epic != "ep-wedged" || w.Reason != "1 blocked, 1 needs-human" ||
		!slices.Equal(w.Blocked, []string{"ep-wedged.1"}) || !slices.Equal(w.NeedsHuman, []string{"ep-wedged.1"}) {
		t.Errorf("wedged[0] = %+v, want ep-wedged with reason, blocked, and needs-human", w)
	}
}

func remoteHub(t *testing.T, state *hubpb.RepoState) *hubAPIClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/clients/c-remote/state" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "no", http.StatusUnauthorized)
			return
		}
		raw, _ := protojson.Marshal(state)
		_, _ = w.Write(raw)
	}))
	t.Cleanup(srv.Close)
	return &hubAPIClient{base: srv.URL, token: func() string { return "tok" }, http: srv.Client()}
}

func remoteState() *hubpb.RepoState {
	return &hubpb.RepoState{Board: &hubpb.BoardView{
		Drains: []*hubpb.DrainView{
			{Id: "e-1", Blocked: []string{"b-1"}, Outside: []*hubpb.DrainBlocker{{Id: "up-1", Status: "open"}}},
			{Id: "e-2"}, // no outside blockers: nothing to admit
			{Id: "e-3", Outside: []*hubpb.DrainBlocker{{Id: "up-2", Status: "open"}}},                                       // open bead behind an outside blocker
			{Id: "e-4", Done: true, Blocked: []string{"b-4"}, Outside: []*hubpb.DrainBlocker{{Id: "up-4", Status: "open"}}}, // finished drain
		},
		Fleet: &hubpb.FleetView{Attention: []*hubpb.RunView{
			{Run: "run-1", Bead: "b-1", Kind: "exhausted", Reason: "rate limit"},
			{Run: "run-2", Bead: "b-2", Kind: "blocked", Reason: "waiting"},
		}},
	}}
}

func remoteUnblock(t *testing.T, dig paneDigester) *prodUnblockSource {
	return &prodUnblockSource{
		Targets: staticTargets{
			{RepoRoot: "/remote/beta", ClientID: "c-remote", Host: "other"},
			{RepoRoot: "/remote/offline"}, // no Hub client: not reachable, skipped
		},
		Hub:     remoteHub(t, remoteState()),
		Digests: dig,
	}
}

func TestUnblockAdapterRemoteClientReadsHubStateAndPaneDigests(t *testing.T) {
	dig := &fakePaneDigester{Resp: &hubpb.PaneDigestResponse{Panes: []*hubpb.PaneScreenDigest{
		{RunId: "run-1", PaneId: "p1", Sha256: sha("one"), PendingQuestion: true},
		{RunId: "run-2", PaneId: "p2", Sha256: "not-a-digest"},
		{RunId: "run-3"}, // holds no pane
	}}}
	src := remoteUnblock(t, dig)
	clients, err := src.Clients(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(clients) != 1 || clients[0].ClientID != "c-remote" || clients[0].Repo != "/remote/beta" {
		t.Fatalf("clients = %+v", clients)
	}
	c := clients[0]
	if len(c.Exhausted) != 1 || c.Exhausted[0].RunID != "run-1" || c.Exhausted[0].Bead != "b-1" || c.Exhausted[0].Reason != "rate limit" {
		t.Errorf("exhausted = %+v, want only the exhausted attention row", c.Exhausted)
	}
	if len(c.Blocked) != 2 || c.Blocked[0].Blocker != "up-1" || c.Blocked[0].Bead != "b-1" || !c.Blocked[0].BlockerOpen || c.Blocked[0].BlockerAdmitted || c.Blocked[0].BlockerLabelsKnown {
		t.Errorf("blocked = %+v, want an open blocker whose labels the board does not carry", c.Blocked)
	}
	if c.Blocked[1].Blocker != "up-2" || c.Blocked[1].Bead != "e-3" {
		t.Errorf("blocked[1] = %+v, want the drain's own id for an open bead behind up-2, and nothing for the done drain", c.Blocked[1])
	}
	want := []supervisorflows.UnblockPane{
		{RunID: "run-1", PaneID: "p1", ScreenSHA256: sha("one"), PendingQuestion: true},
		{RunID: "run-2", PaneID: "p2"}, // a malformed digest is no known screen
	}
	if fmt.Sprint(c.Panes) != fmt.Sprint(want) {
		t.Errorf("panes = %+v, want %+v", c.Panes, want)
	}
	if !slices.Equal(dig.Asked, []string{"c-remote"}) {
		t.Errorf("digests asked for %v, want only the remote client", dig.Asked)
	}
}

func TestUnblockAdapterRemoteUnimplementedSkipsStallChecksGracefully(t *testing.T) {
	dig := &fakePaneDigester{Err: status.Error(codes.Unimplemented, "unknown method PaneDigest")}
	src := remoteUnblock(t, dig)
	var logged []string
	src.Logf = func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }
	for range 3 {
		clients, err := src.Clients(context.Background())
		if err != nil {
			t.Fatalf("an Unimplemented PaneDigest failed the tick: %v", err)
		}
		c := clients[0]
		if len(c.Panes) != 0 {
			t.Errorf("panes = %+v, want none (stall checks skipped)", c.Panes)
		}
		if len(c.Exhausted) != 1 || len(c.Blocked) != 2 {
			t.Errorf("exhausted/blocked = %+v / %+v, want the other unblock actions kept", c.Exhausted, c.Blocked)
		}
	}
	if len(logged) != 1 || !strings.Contains(logged[0], "c-remote") {
		t.Errorf("logged = %q, want exactly one line naming the client", logged)
	}
}

func TestUnblockAdapterRemoteUnavailableHubFailsOnlyWhenNothingReadable(t *testing.T) {
	src := &prodUnblockSource{
		Targets: staticTargets{{RepoRoot: "/remote/beta", ClientID: "c-down"}},
		Hub:     remoteHub(t, remoteState()), // serves only c-remote
	}
	if _, err := src.Clients(context.Background()); err == nil {
		t.Fatal("want an error when the only client cannot be read")
	}
	src.Targets = staticTargets{{RepoRoot: "/remote/beta", ClientID: "c-down"}, {RepoRoot: "/remote/x", ClientID: "c-remote"}}
	clients, err := src.Clients(context.Background())
	var partial *supervisorflows.UnblockListError
	if !errors.As(err, &partial) || !slices.Equal(partial.Repos, []string{"/remote/beta"}) || len(clients) != 1 || clients[0].ClientID != "c-remote" {
		t.Errorf("clients = %+v, err = %v; want the readable client only and an UnblockListError naming /remote/beta", clients, err)
	}
}

func TestUnblockAdapterGRPCPaneDigestSendsBearerAndMapsUnimplemented(t *testing.T) {
	svc := &fakeHubService{Digest: func(req *hubpb.PaneDigestRequest) (*hubpb.PaneDigestResponse, error) {
		return &hubpb.PaneDigestResponse{Panes: []*hubpb.PaneScreenDigest{{RunId: "run-" + req.GetClientId(), PaneId: "p", Sha256: sha("s")}}}, nil
	}}
	h := &hubPaneDigests{address: serveFakeHub(t, svc), token: func() string { return "s3cret" }}
	defer func() { _ = h.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := h.PaneDigest(ctx, "c1")
	if err != nil {
		t.Fatal(err)
	}
	if got := resp.GetPanes(); len(got) != 1 || got[0].GetRunId() != "run-c1" {
		t.Errorf("panes = %v", got)
	}
	if !slices.Equal(svc.Auth, []string{"Bearer s3cret"}) {
		t.Errorf("authorization = %v, want the bearer token", svc.Auth)
	}

	old := &hubPaneDigests{address: serveFakeHub(t, &fakeHubService{}), token: func() string { return "" }}
	defer func() { _ = old.Close() }()
	_, err = old.PaneDigest(ctx, "c1")
	if status.Code(err) != codes.Unimplemented {
		t.Fatalf("err = %v, want codes.Unimplemented from a hub that predates PaneDigest", err)
	}
	// And the source treats that exactly like the scripted Unimplemented above.
	src := remoteUnblock(t, old)
	clients, err := src.Clients(context.Background())
	if err != nil || len(clients) != 1 || len(clients[0].Panes) != 0 {
		t.Errorf("clients = %+v, err = %v", clients, err)
	}
}

// resetFixture is a local repository with one active run on branch
// sched/feature in a real worktree directory.
func resetFixture(t *testing.T, mutate func(*model.RunState, *config.Config)) (*prodUnblockSource, *process.RecordingRunner, supervisorflows.UnblockClient) {
	t.Helper()
	wt := t.TempDir()
	run := model.RunState{RunID: "run-1", Lifecycle: model.LifecycleRunning, Branch: "sched/feature", Worktree: wt}
	cfg := config.Config{RepoRoot: "/work/alpha"}
	cfg.Worktree.BaseRef = "origin/main"
	if mutate != nil {
		mutate(&run, &cfg)
	}
	runner := &process.RecordingRunner{}
	runner.Register([]string{"git", "rev-parse"}, run.Branch+"\n", 0)
	src := &prodUnblockSource{
		Targets:   staticTargets{{RepoRoot: "/work/alpha", Local: true, Config: cfg}, {RepoRoot: "/remote/beta", ClientID: "c-remote"}},
		LoadBoard: func(config.Config) (model.Board, error) { return unblockBoard(run), nil },
		Runner:    runner,
	}
	return src, runner, supervisorflows.UnblockClient{ClientID: "/work/alpha", Repo: "/work/alpha"}
}

func gitVerbs(r *process.RecordingRunner) []string {
	var out []string
	for _, c := range r.Calls {
		out = append(out, strings.Join(c[1:], " "))
	}
	return out
}

func TestUnblockAdapterResetBranchResetsTheOwningWorktreeOnce(t *testing.T) {
	src, runner, c := resetFixture(t, nil)
	if err := src.ResetBranch(context.Background(), c, "sched/feature", "why"); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"rev-parse --abbrev-ref HEAD", "rebase --abort", "merge --abort",
		"fetch origin -- +refs/heads/sched/feature:refs/remotes/origin/sched/feature", "reset --hard origin/sched/feature", "clean -fd",
	}
	if got := gitVerbs(runner); !slices.Equal(got, want) {
		t.Errorf("git = %v, want %v", got, want)
	}
	board, _ := src.LoadBoard(config.Config{})
	worktree := board.Runs["run-1"].Worktree
	for i, o := range runner.CallOptions {
		if o.Cwd != worktree {
			t.Errorf("call %d ran in %q, want the worktree %q", i, o.Cwd, worktree)
		}
	}
}

func TestUnblockAdapterResetBranchRefusesDefaultAndBaseBranches(t *testing.T) {
	for _, tc := range []struct {
		name, branch string
		mutate       func(*model.RunState, *config.Config)
	}{
		{"main", "main", func(r *model.RunState, _ *config.Config) { r.Branch = "main" }},
		{"origin/main", "origin/main", func(r *model.RunState, _ *config.Config) { r.Branch = "main" }},
		{"refs/heads/master", "refs/heads/master", func(r *model.RunState, _ *config.Config) { r.Branch = "master" }},
		{"configured base", "release/1.x", func(r *model.RunState, c *config.Config) {
			r.Branch = "release/1.x"
			c.Worktree.BaseRef = "origin/release/1.x"
		}},
		{"run base ref", "sched/base", func(r *model.RunState, _ *config.Config) { r.Branch = "sched/base"; r.BaseRef = "origin/sched/base" }},
		{"run target branch", "epic/x", func(r *model.RunState, _ *config.Config) { r.Branch = "epic/x"; r.TargetBranch = "epic/x" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src, runner, c := resetFixture(t, tc.mutate)
			err := src.ResetBranch(context.Background(), c, tc.branch, "why")
			if err == nil || !strings.Contains(err.Error(), "default or base branch") {
				t.Fatalf("err = %v, want a refusal", err)
			}
			if len(runner.Calls) != 0 {
				t.Errorf("git ran: %v", gitVerbs(runner))
			}
		})
	}
}

func TestUnblockAdapterResetBranchRefusesRemoteClientsAndOddInput(t *testing.T) {
	src, runner, _ := resetFixture(t, nil)
	remote := supervisorflows.UnblockClient{ClientID: "c-remote", Repo: "/remote/beta"}
	err := src.ResetBranch(context.Background(), remote, "sched/feature", "why")
	if err == nil || !strings.Contains(err.Error(), "local-only") {
		t.Errorf("remote reset err = %v, want a local-only refusal", err)
	}
	unknown := supervisorflows.UnblockClient{ClientID: "c-elsewhere"}
	if err := src.ResetBranch(context.Background(), unknown, "sched/feature", "why"); err == nil {
		t.Error("a client matching no local repository was reset")
	}
	local := supervisorflows.UnblockClient{ClientID: "/work/alpha", Repo: "/work/alpha"}
	for _, branch := range []string{"", "-f", "a..b", "x y", "sched/feature.lock"} {
		if err := src.ResetBranch(context.Background(), local, branch, "why"); err == nil {
			t.Errorf("branch %q was reset", branch)
		}
	}
	if len(runner.Calls) != 0 {
		t.Errorf("git ran: %v", gitVerbs(runner))
	}
}

func TestUnblockAdapterResetBranchAbortsAStuckRebaseOnItsOwnBranch(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	root := t.TempDir()
	origin, wt := filepath.Join(root, "origin.git"), filepath.Join(root, "wt")
	gitIn(t, root, "init", "--bare", "--initial-branch=main", origin)
	gitIn(t, root, "clone", origin, wt)
	write := func(content string) {
		if err := os.WriteFile(filepath.Join(wt, "a.txt"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("base\n")
	gitIn(t, wt, "add", "a.txt")
	gitIn(t, wt, "commit", "-m", "base")
	gitIn(t, wt, "push", "origin", "HEAD:main")
	gitIn(t, wt, "checkout", "-b", "sched/feature")
	write("feature\n")
	gitIn(t, wt, "commit", "-am", "feature")
	gitIn(t, wt, "push", "origin", "sched/feature")
	pushed := gitIn(t, wt, "rev-parse", "HEAD")
	// main moves on conflicting with the feature, then a rebase onto it sticks.
	gitIn(t, wt, "checkout", "main")
	write("main\n")
	gitIn(t, wt, "commit", "-am", "main moves")
	gitIn(t, wt, "checkout", "sched/feature")
	write("local only\n")
	gitIn(t, wt, "commit", "-am", "local")
	cmd := exec.Command("git", "-c", "user.name=t", "-c", "user.email=t@example.com", "rebase", "main")
	cmd.Dir = wt
	if err := cmd.Run(); err == nil {
		t.Fatal("the rebase was expected to stop on a conflict")
	}
	if got := gitIn(t, wt, "rev-parse", "--abbrev-ref", "HEAD"); got != "HEAD" {
		t.Fatalf("HEAD = %q, want detached mid-rebase", got)
	}

	src, _, c := resetFixture(t, func(r *model.RunState, _ *config.Config) { r.Worktree = wt })
	src.Runner = nil // real git
	if err := src.ResetBranch(context.Background(), c, "sched/feature", "why"); err != nil {
		t.Fatalf("a rebase stuck on the branch itself was not reset: %v", err)
	}
	if got := gitIn(t, wt, "rev-parse", "--abbrev-ref", "HEAD"); got != "sched/feature" {
		t.Errorf("HEAD = %q, want sched/feature", got)
	}
	if got := gitIn(t, wt, "rev-parse", "HEAD"); got != pushed {
		t.Errorf("HEAD = %s, want the pushed %s", got, pushed)
	}
	if out := gitIn(t, wt, "status", "--porcelain=v2", "--branch"); strings.Contains(out, "rebase") {
		t.Errorf("status still mid-rebase: %s", out)
	}
}

func TestUnblockAdapterResetBranchRefusesADetachedHeadOutsideItsRebase(t *testing.T) {
	src, runner, c := resetFixture(t, nil)
	runner.Register([]string{"git", "rev-parse"}, "HEAD\n", 0)
	if err := src.ResetBranch(context.Background(), c, "sched/feature", "why"); err == nil {
		t.Fatal("want a refusal for a detached HEAD with no rebase of the branch")
	}
	for _, v := range gitVerbs(runner) {
		if strings.HasPrefix(v, "rebase") || strings.HasPrefix(v, "reset") || strings.HasPrefix(v, "clean") {
			t.Errorf("git %s ran against a detached worktree", v)
		}
	}
}

func TestUnblockAdapterResetBranchRefusesAWorktreeOnAnotherBranch(t *testing.T) {
	src, runner, c := resetFixture(t, nil)
	runner.Register([]string{"git", "rev-parse"}, "sched/other\n", 0)
	if err := src.ResetBranch(context.Background(), c, "sched/feature", "why"); err == nil {
		t.Fatal("want a refusal when the worktree has a different branch checked out")
	}
	if got := gitVerbs(runner); len(got) != 1 {
		t.Errorf("git = %v, want only the HEAD check", got)
	}
}

func TestUnblockAdapterResetBranchWithoutOwnerOrWorktree(t *testing.T) {
	src, _, c := resetFixture(t, func(r *model.RunState, _ *config.Config) { r.Worktree = "/nonexistent/worktree" })
	if err := src.ResetBranch(context.Background(), c, "sched/feature", "why"); err == nil || !strings.Contains(err.Error(), "missing") {
		t.Errorf("err = %v, want a missing-worktree refusal", err)
	}
	if err := src.ResetBranch(context.Background(), c, "sched/nobody", "why"); err == nil || !strings.Contains(err.Error(), "no active run") {
		t.Errorf("err = %v, want no owning run", err)
	}
}

func TestUnblockAdapterHubPaneDigestsFollowTheServerTable(t *testing.T) {
	if h := newHubPaneDigests(config.Server{Enabled: false, Address: "127.0.0.1:1"}, nil); h != nil {
		t.Errorf("digester = %v, want none when [server] is not enabled", h)
	}
	svc := &fakeHubService{Digest: func(*hubpb.PaneDigestRequest) (*hubpb.PaneDigestResponse, error) {
		return &hubpb.PaneDigestResponse{}, nil
	}}
	h := newHubPaneDigests(config.Server{Enabled: true, Address: serveFakeHub(t, svc), TokenFile: t.TempDir() + "/missing-token"}, nil)
	if h == nil {
		t.Fatal("no digester for an enabled [server]")
	}
	defer func() { _ = h.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := h.PaneDigest(ctx, "c1"); err != nil {
		t.Fatalf("a missing token file must send no credentials, not fail: %v", err)
	}
	if len(svc.Auth) != 0 {
		t.Errorf("authorization = %v, want none", svc.Auth)
	}
}
