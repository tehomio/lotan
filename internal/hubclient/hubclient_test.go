package hubclient

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/net/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/hcrpc"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/prompts"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/webview"
)

var fixedNow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

type fixture struct {
	t     *testing.T
	cfg   config.Config
	st    *store.Store
	beads *beads.Fake
	hc    *hcrpc.FakeHC
	warns *lines
}

type lines struct {
	mu sync.Mutex
	l  []string
}

func (w *lines) add(s string) { w.mu.Lock(); w.l = append(w.l, s); w.mu.Unlock() }

func (w *lines) all() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.l...)
}

func (f *fixture) record(run, event string, data map[string]any, actor string) {
	f.t.Helper()
	if _, err := f.st.Record(run, event, data, actor); err != nil {
		f.t.Fatal(err)
	}
}

// newFixture is a state dir with fleet alpha registered and run-1 asking
// q-1, a fake hc core, and a real hub on a loopback port.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{t: t, warns: &lines{}}
	f.cfg = config.DefaultConfig(t.TempDir())
	f.cfg.StateDir = t.TempDir()
	f.cfg.Selection.Mode = config.SelectionModeDrains
	f.st = store.New(f.cfg, func() time.Time { return fixedNow })
	f.beads = beads.NewFake()
	if _, err := fleets.Register(f.cfg.StateDir, fleets.Registration{
		Domain: "alpha", TabBase: "alpha-tab", Source: fleets.SourceConfig,
		RegisteredAt: events.FormatTS(fixedNow), UpdatedAt: events.FormatTS(fixedNow),
	}); err != nil {
		t.Fatal(err)
	}
	f.record("run-1", events.RunClaimed, map[string]any{"bead": "t-1", "title": "title of t-1", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-1", events.InputRequested, map[string]any{"question_id": "q-1", "question": "which way?"}, events.ActorWorker)
	dir, err := os.MkdirTemp("", "hc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if f.hc, err = hcrpc.NewFakeHC(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(f.hc.Close)
	return f
}

// startHub serves an unauthenticated hub (the relay behavior under test does
// not depend on auth) and returns its address.
func startHub(t *testing.T) string {
	t.Helper()
	return startHubWith(t, hubserver.Options{AllowUnauthenticated: true})
}

func startHubWith(t *testing.T, opts hubserver.Options) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	opts.ServerVersion, opts.StaleAfter, opts.RelayTimeout = "dev", 30*time.Second, 5*time.Second
	srv := hubserver.New(opts)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = srv.Serve(ctx, l); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	return l.Addr().String()
}

// run starts the client against address and stops it when the test ends.
func (f *fixture) run(address string, mutate func(*Options)) {
	hc := hcrpc.New(f.hc.Path)
	src := &StateSource{Store: f.st, Beads: f.beads, Config: f.cfg, HC: hc, Clock: func() time.Time { return fixedNow }}
	o := Options{
		Address: address,
		Identity: &hubpb.RegisterRequest{MachineId: "m1", RepoKey: "repo-key", RepoRoot: f.cfg.RepoRoot,
			StateDir: f.cfg.StateDir, Host: "box", ClientVersion: "dev"},
		State:           src.Compose,
		RefreshInterval: 100 * time.Millisecond,
		Actions:         &Actions{Store: f.st, Beads: f.beads, Config: f.cfg, Clock: func() time.Time { return fixedNow }},
		HC:              hc,
		Warn:            f.warns.add,
		backoffMin:      20 * time.Millisecond,
		backoffMax:      50 * time.Millisecond,
	}
	if mutate != nil {
		mutate(&o)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { Run(ctx, o); close(done) }()
	f.t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			f.t.Error("Run did not return after cancel")
		}
	})
}

func call(t *testing.T, method, url, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 5s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// connected waits until the hub holds this client's state and returns its id.
func (f *fixture) connected(base string) string {
	f.t.Helper()
	var id string
	waitFor(f.t, "client state on the hub", func() bool {
		_, body := call(f.t, "GET", base+"/api/v1/clients", "")
		var list hubpb.ClientList
		if protojson.Unmarshal([]byte(body), &list) != nil || len(list.GetClients()) != 1 {
			return false
		}
		id = list.GetClients()[0].GetClientId()
		code, _ := call(f.t, "GET", base+"/api/v1/clients/"+id+"/state", "")
		return code == http.StatusOK
	})
	return id
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Requesting Research from the console
func TestClientPushesStateAndAnswersHubRequests(t *testing.T) {
	f := newFixture(t)
	addr := startHub(t)
	base := "http://" + addr
	f.hc.AddTerminal(hcrpc.Terminal{Address: "t3", Labels: map[string]string{hcrpc.LabelFleet: "alpha", hcrpc.LabelBead: "t-1"}})
	// Seed the bead fake before f.run: the client reads it from its own
	// goroutine, and the fake's maps are not synchronized.
	rec := beads.Bead("t-9", "title of t-9", beads.WithPriority(2), beads.WithLabels([]string{"needs-spec"}))
	f.beads.Records[rec.ID] = rec
	f.beads.Records["t-nospec"] = beads.Bead("t-nospec", "plain", beads.WithPriority(2))
	f.beads.ChildrenByParent[""] = []beads.Record{rec, f.beads.Records["t-nospec"]}
	f.run(addr, nil)
	id := f.connected(base)
	api := base + "/api/v1/clients/" + id

	_, state := call(t, "GET", api+"/state", "")
	var st hubpb.RepoState
	if err := protojson.Unmarshal([]byte(state), &st); err != nil {
		t.Fatal(err)
	}
	if q := st.GetBoard().GetFleet().GetQuestions(); len(q) != 1 || q[0].GetQuestionId() != "q-1" || st.GetBoard().GetFleet().GetTabBase() != "alpha-tab" {
		t.Fatalf("pushed board = %v", st.GetBoard())
	}

	// Answer: a question that is pending is journalled once, then refused.
	if code, body := call(t, "POST", api+"/answers", `{"run":"run-1","questionId":"q-1","text":"left"}`); code != http.StatusNoContent {
		t.Fatalf("answer = %d %s", code, body)
	}
	run1, _ := os.ReadFile(f.st.JournalPath("run-1"))
	if !strings.Contains(string(run1), `"answer":"left"`) || !strings.Contains(string(run1), events.InputAnswered) {
		t.Fatalf("run-1 journal lacks the answer: %s", run1)
	}
	if code, body := call(t, "POST", api+"/answers", `{"run":"run-1","questionId":"q-1","text":"left"}`); code != http.StatusConflict || !strings.Contains(body, "question is not pending") {
		t.Fatalf("second answer = %d %s", code, body)
	}
	if code, _ := call(t, "POST", api+"/answers", `{"run":"run-ghost","questionId":"q-1","text":"x"}`); code != http.StatusNotFound {
		t.Fatalf("unknown run = %d", code)
	}

	// Research: an eligible bead is journalled; a bad id and a veto write nothing.
	if code, body := call(t, "POST", api+"/research", `{"bead":"t-9"}`); code != http.StatusNoContent {
		t.Fatalf("research = %d %s", code, body)
	}
	sched, _ := os.ReadFile(f.st.JournalPath(config.SchedulerRunID))
	if !strings.Contains(string(sched), events.ResearchRequested) || !strings.Contains(string(sched), `"requested_by":"web"`) {
		t.Fatalf("scheduler journal = %s", sched)
	}
	if code, _ := call(t, "POST", api+"/research", `{"bead":".."}`); code != http.StatusNotFound {
		t.Fatalf("bad bead id = %d", code)
	}
	if code, body := call(t, "POST", api+"/research", `{"bead":"t-nospec"}`); code != http.StatusConflict || !strings.Contains(body, "does not carry needs-spec") {
		t.Fatalf("vetoed bead = %d %s", code, body)
	}
	if after, _ := os.ReadFile(f.st.JournalPath(config.SchedulerRunID)); string(after) != string(sched) {
		t.Fatal("a refused research request wrote the journal")
	}

	// Backlog search over the unfinished beads.
	if code, body := call(t, "GET", api+"/backlog?q=title+t-9", ""); code != http.StatusOK || !strings.Contains(body, `"t-9"`) || strings.Contains(body, "t-nospec") {
		t.Fatalf("backlog = %d %s", code, body)
	}

	// Terminals: list, start, kill, remove, and refusals.
	code, body := call(t, "GET", api+"/terminals", "")
	if code != http.StatusOK || !strings.Contains(body, `"fleet":"alpha"`) || !strings.Contains(body, `"local":true`) {
		t.Fatalf("terminal list = %d %s", code, body)
	}
	code, body = call(t, "POST", api+"/terminals", `{"machine":"local","cwd":"/src","name":"shell"}`)
	if code != http.StatusCreated || !strings.Contains(body, `"id":"t1"`) {
		t.Fatalf("terminal start = %d %s", code, body)
	}
	if code, body := call(t, "POST", api+"/terminals/remove", `{"machine":"local","terminal":"t1"}`); code != http.StatusConflict {
		t.Fatalf("remove live = %d %s", code, body)
	}
	if code, _ := call(t, "POST", api+"/terminals/kill", `{"machine":"local","terminal":"t1"}`); code != http.StatusNoContent {
		t.Fatalf("kill = %d", code)
	}
	if code, _ := call(t, "POST", api+"/terminals/remove", `{"machine":"local","terminal":"t1"}`); code != http.StatusNoContent {
		t.Fatalf("remove = %d", code)
	}
	if code, _ := call(t, "POST", api+"/terminals/kill", `{"machine":"rohan","terminal":"t1"}`); code != http.StatusNotFound {
		t.Fatalf("kill on an unknown machine = %d", code)
	}
}

// TestClientRelaysSupervisorActions drives ClearExhausted, DrainAdd and
// KillPane end to end through a real hub: each applies once and each guardrail
// refusal writes nothing.
// @spec-ref: openspec/specs/lotan/web/spec.md#Authenticated Hub gRPC relay for remote-host supervisor actions
func TestClientRelaysSupervisorActions(t *testing.T) {
	f := newFixture(t)
	// The governed action routes audit and budget in the hub store.
	store, err := hubstore.Open(context.Background(), hubstore.Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	addr := startHubWith(t, hubserver.Options{AllowUnauthenticated: true, Store: store})
	base := "http://" + addr
	worker := map[string]string{hcrpc.LabelFleet: "alpha", hcrpc.LabelBead: "t"}
	f.hc.AddTerminal(hcrpc.Terminal{Address: "t3", Labels: worker})
	f.hc.AddTerminal(hcrpc.Terminal{Address: "t4", Labels: worker})
	f.hc.AddTerminal(hcrpc.Terminal{Address: "t5"}) // a foreign terminal
	f.record("run-2", events.RunClaimed, map[string]any{"bead": "t-2", "title": "t-2", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-2", events.RunSpawned, map[string]any{"pane_id": "t3", "spawn": "s-2"}, events.ActorScheduler)
	f.record("run-2", events.RunExhausted, map[string]any{"reason": "rate limited"}, events.ActorWorker)
	f.record("run-3", events.RunClaimed, map[string]any{"bead": "t-3", "title": "t-3", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-3", events.RunSpawned, map[string]any{"pane_id": "t5", "spawn": "s-3"}, events.ActorScheduler)
	// Seed the DrainAdd beads before f.run: the client reads the fake from its
	// own goroutine, and the fake's maps are not synchronized.
	for id, labels := range map[string][]string{"t-ns": {"needs-spec"}, "t-nh": {"needs-human"}, "t-nu": {"secrets"}} {
		f.beads.Records[id] = beads.Bead(id, id, beads.WithPriority(2), beads.WithLabels(labels))
	}
	f.beads.Records["t-ok"] = beads.Bead("t-ok", "t-ok", beads.WithPriority(2))
	f.run(addr, nil)
	api := base + "/api/v1/clients/" + f.connected(base)

	// ClearExhausted: a live run that is not exhausted, a stranger and a bad
	// id are refused; the exhausted run is resumed once, by the supervisor.
	for body, want := range map[string]int{
		`{"runId":"run-1"}`: http.StatusConflict, `{"runId":"run-ghost"}`: http.StatusNotFound, `{"runId":".."}`: http.StatusBadRequest,
	} {
		if code, out := call(t, "POST", api+"/clear-exhausted", body); code != want {
			t.Fatalf("clear-exhausted %s = %d %s, want %d", body, code, out, want)
		}
	}
	if code, body := call(t, "POST", api+"/clear-exhausted", `{"runId":"run-2","reason":"transient"}`); code != http.StatusOK || !strings.Contains(body, `"cleared":true`) {
		t.Fatalf("clear-exhausted = %d %s", code, body)
	}
	journal, _ := os.ReadFile(f.st.JournalPath("run-2"))
	if !strings.Contains(string(journal), events.RunResumed) || !strings.Contains(string(journal), `"actor":"supervisor"`) {
		t.Fatalf("run-2 journal lacks the supervisor's resume: %s", journal)
	}
	if code, _ := call(t, "POST", api+"/clear-exhausted", `{"runId":"run-2"}`); code != http.StatusConflict {
		t.Fatalf("second clear-exhausted = %d, want 409", code)
	}

	// DrainAdd: the guardrail labels are refused without a write.
	sched, _ := os.ReadFile(f.st.JournalPath(config.SchedulerRunID))
	for _, id := range []string{"t-ns", "t-nh", "t-nu"} {
		if code, out := call(t, "POST", api+"/drain-add", `{"beadId":"`+id+`"}`); code != http.StatusConflict || !strings.Contains(out, "drain refused") {
			t.Fatalf("drain-add %s = %d %s", id, code, out)
		}
	}
	if after, _ := os.ReadFile(f.st.JournalPath(config.SchedulerRunID)); string(after) != string(sched) {
		t.Fatal("a refused drain-add wrote the journal")
	}
	if code, body := call(t, "POST", api+"/drain-add", `{"beadId":"t-ok","reason":"upstream blocker"}`); code != http.StatusOK || !strings.Contains(body, `"admitted":true`) {
		t.Fatalf("drain-add = %d %s", code, body)
	}
	board, err := f.st.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	if len(board.Focuses) != 1 || board.Focuses[0].Epic != "t-ok" || !board.Focuses[0].Bead || board.Focuses[0].SetBy != "supervisor" {
		t.Fatalf("drains = %+v", board.Focuses)
	}
	if code, _ := call(t, "POST", api+"/drain-add", `{"beadId":"t-ok"}`); code != http.StatusConflict {
		t.Fatalf("duplicate drain-add = %d, want 409", code)
	}

	// KillPane only ever kills the pane the live run owns.
	for body, want := range map[string]int{
		`{"runId":"run-1"}`:               http.StatusConflict, // holds no pane
		`{"runId":"run-2","paneId":"t4"}`: http.StatusConflict, // not its pane
		`{"runId":"run-3"}`:               http.StatusConflict, // not a fleet worker
		`{"runId":"run-ghost"}`:           http.StatusNotFound,
		`{"runId":".."}`:                  http.StatusBadRequest,
	} {
		if code, out := call(t, "POST", api+"/kill-pane", body); code != want {
			t.Fatalf("kill-pane %s = %d %s, want %d", body, code, out, want)
		}
	}
	for _, addr := range []string{"t3", "t4", "t5"} {
		if term, _ := f.hc.Terminal(addr); term.State != "live" {
			t.Fatalf("a refused kill-pane ended %s", addr)
		}
	}
	if code, body := call(t, "POST", api+"/kill-pane", `{"runId":"run-2","paneId":"t3","reason":"stalled"}`); code != http.StatusOK || !strings.Contains(body, `"killed":true`) {
		t.Fatalf("kill-pane = %d %s", code, body)
	}
	if term, _ := f.hc.Terminal("t3"); term.State == "live" {
		t.Fatal("kill-pane left the run's pane live")
	}
	if term, _ := f.hc.Terminal("t4"); term.State != "live" {
		t.Fatal("kill-pane ended a pane the run does not own")
	}
}

// TestClientRelaysPaneDigest drives PaneDigest end to end over gRPC and HTTP:
// each active run's pane screen arrives as its exact SHA-256 with the run's
// pending-question flag, and the raw screen text never leaves the client.
func TestClientRelaysPaneDigest(t *testing.T) {
	const secret = "token=hunter2-SECRET"
	f := newFixture(t)
	f.record("run-2", events.RunClaimed, map[string]any{"bead": "t-2", "title": "t-2", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-2", events.RunSpawned, map[string]any{"pane_id": "t3", "spawn": "s-2"}, events.ActorScheduler)
	f.record("run-3", events.RunClaimed, map[string]any{"bead": "t-3", "title": "t-3", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-3", events.RunSpawned, map[string]any{"pane_id": "t4", "spawn": "s-3"}, events.ActorScheduler)
	screens := map[string]string{"t3": "building...\n" + secret + "\n", "t4": ""}
	addr := startHub(t)
	base := "http://" + addr
	f.run(addr, func(o *Options) {
		o.Actions.ScreenReader = func(_ context.Context, pane string) (string, error) { return screens[pane], nil }
	})
	id := f.connected(base)
	sum := sha256.Sum256([]byte(screens["t3"]))
	want := []*hubpb.PaneScreenDigest{
		{RunId: "run-1", PendingQuestion: true}, // no pane: still reported for its question
		{RunId: "run-2", PaneId: "t3", Sha256: hex.EncodeToString(sum[:])},
		{RunId: "run-3", PaneId: "t4"}, // empty screen: no digest
	}

	cc, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	res, err := hubpb.NewHubServiceClient(cc).PaneDigest(context.Background(), &hubpb.PaneDigestRequest{ClientId: id})
	if err != nil {
		t.Fatal(err)
	}
	if !proto.Equal(res, &hubpb.PaneDigestResponse{Panes: want}) {
		t.Fatalf("gRPC PaneDigest = %v, want %v", res, want)
	}
	if wire, _ := proto.Marshal(res); strings.Contains(string(wire), "hunter2") {
		t.Fatal("the serialized PaneDigestResponse carries raw screen text")
	}

	code, body := call(t, "GET", base+"/api/v1/clients/"+id+"/pane-digests?run_id=run-2&run_id=run-1", "")
	var got hubpb.PaneDigestResponse
	if code != http.StatusOK || protojson.Unmarshal([]byte(body), &got) != nil {
		t.Fatalf("pane-digests = %d %s", code, body)
	}
	if !proto.Equal(&got, &hubpb.PaneDigestResponse{Panes: want[:2]}) {
		t.Fatalf("pane-digests = %s, want %v", body, want[:2])
	}
	if strings.Contains(body, "hunter2") {
		t.Fatalf("the HTTP response carries raw screen text: %s", body)
	}
}

// TestClientKillPaneWithoutHCIs503: a loop without an hc core cannot kill a pane.
func TestClientKillPaneWithoutHCIs503(t *testing.T) {
	f := newFixture(t)
	f.record("run-2", events.RunSpawned, map[string]any{"pane_id": "t3", "spawn": "s-2"}, events.ActorScheduler)
	// A hub store keeps the hub's own fail-closed 503 out of the way, so the
	// refusal comes from the client.
	store, err := hubstore.Open(context.Background(), hubstore.Config{DSN: filepath.Join(t.TempDir(), "hub.sqlite")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	addr := startHubWith(t, hubserver.Options{AllowUnauthenticated: true, Store: store})
	f.run(addr, func(o *Options) { o.HC = nil })
	api := "http://" + addr + "/api/v1/clients/" + f.connected("http://"+addr)
	code, body := call(t, "POST", api+"/kill-pane", `{"runId":"run-2"}`)
	if code != http.StatusServiceUnavailable || !strings.Contains(body, "no hc core is configured") {
		t.Fatalf("kill-pane without hc = %d %s, want 503 for the missing hc core", code, body)
	}
}

func TestClientAnnouncesTerminalChanges(t *testing.T) {
	f := newFixture(t)
	addr := startHub(t)
	f.run(addr, nil)
	f.connected("http://" + addr)
	resp, err := http.Get("http://" + addr + "/api/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	got := make(chan struct{}, 16)
	go func() {
		sc := bufio.NewScanner(resp.Body)
		for sc.Scan() {
			if sc.Text() == "event: terminals" {
				got <- struct{}{}
			}
		}
	}()
	// Let the connect-time announcement pass, then change hc's terminal set.
	time.Sleep(1500 * time.Millisecond)
	for len(got) > 0 {
		<-got
	}
	f.hc.AddTerminal(hcrpc.Terminal{Address: "t8"})
	select {
	case <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("no terminals event after an hc terminal appeared")
	}
}

func TestClientRelaysTerminalAttach(t *testing.T) {
	f := newFixture(t)
	addr := startHub(t)
	f.hc.AddTerminal(hcrpc.Terminal{Address: "t3"})
	f.run(addr, nil)
	id := f.connected("http://" + addr)
	url := "ws://" + addr + "/api/v1/clients/" + id + "/terminals/attach?machine=local&terminal=t3&cols=80&rows=24"
	ws, err := websocket.Dial(url, "", "http://"+addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ws.Close() }()
	_ = ws.SetDeadline(time.Now().Add(5 * time.Second))
	big := strings.Repeat("x", 40*1024) // more than one 32 KiB chunk each way
	if err := websocket.Message.Send(ws, []byte(big)); err != nil {
		t.Fatal(err)
	}
	var echoed strings.Builder
	for echoed.Len() < len(big) {
		var b []byte
		if err := websocket.Message.Receive(ws, &b); err != nil {
			t.Fatalf("receive after %d bytes: %v", echoed.Len(), err)
		}
		echoed.Write(b)
	}
	if echoed.String() != big {
		t.Fatal("echoed bytes differ")
	}
	if err := websocket.Message.Send(ws, `{"type":"resize","cols":100,"rows":30}`); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "resize reaching hc", func() bool {
		r := f.hc.Resizes()
		return len(r) > 0 && r[len(r)-1] == "t3 100x30"
	})
	f.hc.Exit("t3", 7)
	for {
		var msg string
		if err := websocket.Message.Receive(ws, &msg); err != nil {
			t.Fatalf("no closed message: %v", err)
		}
		if strings.Contains(msg, `"type":"closed"`) {
			var c struct {
				Reason   string `json:"reason"`
				ExitCode int    `json:"exitCode"`
			}
			_ = json.Unmarshal([]byte(msg), &c)
			if c.Reason != "exited" || c.ExitCode != 7 {
				t.Fatalf("closed = %s", msg)
			}
			return
		}
	}
}

func TestBrowserCloseDetachesWithoutKilling(t *testing.T) {
	f := newFixture(t)
	addr := startHub(t)
	f.hc.AddTerminal(hcrpc.Terminal{Address: "t3"})
	f.run(addr, nil)
	id := f.connected("http://" + addr)
	ws, err := websocket.Dial("ws://"+addr+"/api/v1/clients/"+id+"/terminals/attach?machine=local&terminal=t3&cols=80&rows=24", "", "http://"+addr)
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "hc attach", func() bool { return f.hc.Attached("t3") })
	_ = ws.Close()
	waitFor(t, "hc detach", func() bool { return !f.hc.Attached("t3") })
	if term, _ := f.hc.Terminal("t3"); term.State != "live" {
		t.Fatalf("terminal state = %s, want live", term.State)
	}
}

func TestUnreachableHubWarnsOnceAndTriesAutoStart(t *testing.T) {
	f := newFixture(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close() // nothing listens here
	var mu sync.Mutex
	attempts := 0
	f.run(addr, func(o *Options) {
		o.OnUnreachable = func(context.Context) { mu.Lock(); attempts++; mu.Unlock() }
	})
	waitFor(t, "several retries", func() bool { mu.Lock(); defer mu.Unlock(); return attempts >= 3 })
	if w := f.warns.all(); len(w) != 1 || !strings.Contains(w[0], "unreachable") {
		t.Fatalf("warnings = %q, want one unreachable warning", w)
	}
}

// TestHubClientSendsTheBearerTokenOnceItAppears pins the auth wiring: the
// token is asked for on every call, so a client that starts before an
// auto-started hub writes its token warns once about credentials and then
// registers as soon as the token is readable.
func TestHubClientSendsTheBearerTokenOnceItAppears(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	f := newFixture(t)
	addr := startHubWith(t, hubserver.Options{AuthToken: token})
	var mu sync.Mutex
	calls := 0
	f.run(addr, func(o *Options) {
		o.Token = func() string {
			mu.Lock()
			defer mu.Unlock()
			calls++
			if calls <= 2 {
				return "" // the hub has not written its token yet
			}
			return token
		}
	})
	waitFor(t, "a registration with the bearer token", func() bool {
		req, _ := http.NewRequest(http.MethodGet, "http://"+addr+"/api/v1/clients", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return false
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		var list hubpb.ClientList
		return protojson.Unmarshal(b, &list) == nil && len(list.GetClients()) == 1
	})
	var creds int
	for _, w := range f.warns.all() {
		if strings.Contains(w, "credentials") {
			creds++
		}
		if strings.Contains(w, "unreachable") {
			t.Errorf("an auth refusal was reported as unreachable: %q", w)
		}
	}
	if creds != 1 {
		t.Fatalf("warnings = %q, want exactly one credentials warning", f.warns.all())
	}
}

func TestBoardViewMapsEveryViewField(t *testing.T) {
	var view webview.View
	fill(reflect.ValueOf(&view).Elem())
	// Strict decoding fails on any view JSON field the proto lacks, so a
	// field added to webview without a hubpb counterpart fails here.
	board, err := boardView(view, protojson.UnmarshalOptions{})
	if err != nil {
		t.Fatalf("a webview field has no hubpb.BoardView counterpart: %v", err)
	}
	run := board.GetFleet().GetInProgress()[0]
	if run.GetRun() != "s" || run.GetTerminal().GetMachine() != "s" || board.GetDrains()[0].GetMaxPriority() != 1 || !board.GetFleet().GetQuestions()[0].GetAdminOnly() {
		t.Fatalf("values not carried: %v", board)
	}
}

// fill gives every leaf a value: strings "s", numbers 1, bools true, one
// element per slice and a value behind every pointer.
func fill(v reflect.Value) {
	switch v.Kind() {
	case reflect.String:
		v.SetString("s")
	case reflect.Int, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Float64:
		v.SetFloat(1)
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0))
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() {
				fill(v.Field(i))
			}
		}
	}
}

// archiveRun writes archive/<name>/summary.json as the scheduler leaves it.
func (f *fixture) archiveRun(name, bead, lifecycle, stage string, lastEvent time.Time) {
	f.t.Helper()
	dir := filepath.Join(f.cfg.ArchiveDir(), name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		f.t.Fatal(err)
	}
	body := fmt.Sprintf(`{"bead_id":%q,"lifecycle":%q,"stage":%q,"last_event_ts":%q}`, bead, lifecycle, stage, lastEvent.Format(time.RFC3339))
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), []byte(body), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) closedList(src *StateSource) string {
	f.t.Helper()
	st, err := src.Compose(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	return strings.Join(st.GetClosedThisSession(), ",")
}

func TestClosedLast24hReadsArchiveAndActiveRunsAcrossRestarts(t *testing.T) {
	f := newFixture(t)
	newSrc := func() *StateSource {
		return &StateSource{Store: f.st, Beads: f.beads, Config: f.cfg, Clock: func() time.Time { return fixedNow }}
	}
	if got := f.closedList(newSrc()); got != "" {
		t.Fatalf("no archive dir, no closed runs: closed = %q", got)
	}
	f.archiveRun("a", "t-old", "reaped", "reaped", fixedNow.Add(-25*time.Hour))
	f.archiveRun("b", "t-released", "released", "released", fixedNow.Add(-time.Hour))
	f.archiveRun("c", "t-reaped", "reaped", "reaped", fixedNow.Add(-3*time.Hour))
	f.archiveRun("d", "t-done", "archived", "done", fixedNow.Add(-time.Hour))
	f.archiveRun("e", "t-dup", "reaped", "reaped", fixedNow.Add(-5*time.Hour))
	f.archiveRun("f", "t-dup", "reaped", "reaped", fixedNow.Add(-2*time.Hour))
	if err := os.MkdirAll(filepath.Join(f.cfg.ArchiveDir(), "corrupt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.cfg.ArchiveDir(), "corrupt", "summary.json"), []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.record("run-1", events.RunBeadClosed, map[string]any{}, events.ActorScheduler) // active, held on the board
	// A fresh StateSource (a loop restart) reports the same list: newest first.
	for range 2 {
		if got := f.closedList(newSrc()); got != "t-1,t-done,t-dup,t-reaped" {
			t.Fatalf("closed = %q; want t-1,t-done,t-dup,t-reaped", got)
		}
	}
}

func TestBacklogSearchEpicsOnlyKeepsTopLevelNonMoleculeEpics(t *testing.T) {
	f := newFixture(t)
	f.beads.ChildrenByParent = map[string][]beads.Record{
		"": {
			{ID: "t-epic", Title: "top epic", IssueType: "epic", Status: "open"},
			{ID: "t-task", Title: "top task", IssueType: "task", Status: "open"},
			{ID: "t-linked", Title: "epic with parent-child dep", IssueType: "epic", Status: "open",
				Dependencies: []beads.Dependency{{DependsOnID: "t-epic", Type: "parent-child"}}},
			{ID: "t-mol-abc", Title: "molecule root", IssueType: "epic", Status: "open"},
			{ID: "t-other", Title: "other epic", IssueType: "epic", Status: "open"},
		},
		"t-epic": {{ID: "t-child", Title: "child epic", IssueType: "epic", Status: "open"}},
	}
	a := &Actions{Store: f.st, Beads: f.beads, Config: f.cfg, Clock: func() time.Time { return fixedNow }}
	ids := func(query string, epicsOnly bool) string {
		res, err := a.BacklogSearch(query, 50, epicsOnly)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, b := range res.GetBeads() {
			out = append(out, b.GetId())
		}
		return strings.Join(out, ",")
	}
	if got := ids("", true); got != "t-epic,t-other" {
		t.Fatalf("epics only = %q; want t-epic,t-other", got)
	}
	if got := ids("other", true); got != "t-other" {
		t.Fatalf("epics only with query = %q; want t-other", got)
	}
	if got := ids("", false); !strings.Contains(got, "t-task") || !strings.Contains(got, "t-child") {
		t.Fatalf("full backlog = %q; want tasks and child epics too", got)
	}
}

func TestRepoNameFromGitRemote(t *testing.T) {
	for url, want := range map[string]string{
		"git@github.com:tehomio/tevel.git":       "tehomio/tevel",
		"ssh://git@github.com/tehomio/tevel.git": "tehomio/tevel",
		"https://github.com/tehomio/tevel.git":   "tehomio/tevel",
		"https://github.com/tehomio/tevel/":      "tehomio/tevel",
		"https://host/group/sub/proj":            "sub/proj",
		"https://github.com/tevel":               "",
		"/srv/git/bare.git":                      "",
		"":                                       "",
	} {
		if got := ParseRemoteURL(url); got != want {
			t.Errorf("ParseRemoteURL(%q) = %q, want %q", url, got, want)
		}
	}
	git := func(dir string, args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	repo := t.TempDir()
	if got := RepoName(context.Background(), repo); got != "" {
		t.Fatalf("not a git repo: RepoName = %q, want empty", got)
	}
	git(repo, "init", "-q")
	if got := RepoName(context.Background(), repo); got != "" {
		t.Fatalf("no remote: RepoName = %q, want empty", got)
	}
	git(repo, "remote", "add", "upstream", "https://github.com/acme/widgets.git")
	if got := RepoName(context.Background(), repo); got != "acme/widgets" {
		t.Fatalf("first-remote fallback: RepoName = %q, want acme/widgets", got)
	}
	git(repo, "remote", "add", "origin", "git@github.com:tehomio/tevel.git")
	if got := RepoName(context.Background(), repo); got != "tehomio/tevel" {
		t.Fatalf("origin: RepoName = %q, want tehomio/tevel", got)
	}
}

// TestComposeCarriesTheSupervisorSkillFingerprint: the composed state names the
// supervisor skill surface's digest as prompts.Resolve computes it, and is empty
// when there are no skill files.
// @spec-ref: openspec/specs/lotan/web/spec.md#Hub `RepoState` and SSE stream propagate `supervisor_skill_fingerprint`
func TestComposeCarriesTheSupervisorSkillFingerprint(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv(config.ConfigPathEnv, "")
	f := newFixture(t)
	src := &StateSource{Store: f.st, Beads: f.beads, Config: f.cfg, Clock: func() time.Time { return fixedNow }}
	compose := func() *hubpb.RepoState {
		t.Helper()
		st, err := src.Compose(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return st
	}

	if got := compose().GetSupervisorSkillFingerprint(); got != "" {
		t.Fatalf("no skill files: fingerprint = %q, want empty", got)
	}

	skill := filepath.Join(prompts.CoreRoot(f.cfg), ".lotan", "skills", "lotan-supervisor.md")
	if err := os.MkdirAll(filepath.Dir(skill), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skill, []byte("one"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := prompts.Resolve(f.cfg).SupervisorSkill
	got := compose().GetSupervisorSkillFingerprint()
	if got == "" || got != want {
		t.Fatalf("fingerprint = %q, want the non-empty resolved %q", got, want)
	}
}

// TestComposeOmitsLocalDrainsInWorkerMode: a hub-worker client uses shared
// hub_drains on lotan-server, so stale pre-hub local journal drains are never
// serialized into board.drains (even when the tracker read fails), while
// standalone mode keeps reporting them.
func TestComposeOmitsLocalDrainsInWorkerMode(t *testing.T) {
	f := newFixture(t)
	f.record(config.SchedulerRunID, events.FocusSet, map[string]any{"epic": "stale-bead", "drain_kind": "bead", "set_by": "human"}, "human")

	standalone := &StateSource{Store: f.st, Beads: f.beads, Config: f.cfg, Clock: func() time.Time { return fixedNow }}
	st, err := standalone.Compose(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(st.GetBoard().GetDrains()) != 1 || st.GetBoard().GetDrains()[0].GetId() != "stale-bead" {
		t.Fatalf("standalone drains = %v, want [stale-bead]", st.GetBoard().GetDrains())
	}

	workerCfg := f.cfg
	workerCfg.Server.Mode = config.ServerModeWorker
	worker := &StateSource{Store: f.st, Beads: f.beads, Config: workerCfg, Clock: func() time.Time { return fixedNow }}
	wst, err := worker.Compose(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := wst.GetBoard().GetDrains(); len(got) != 0 {
		t.Fatalf("worker-mode drains = %v, want empty", got)
	}

	// Even on a tracker failure, worker mode must not fall back to local journal drains.
	f.beads.UnfinishedErr = errors.New("dolt unreachable")
	wstErr, err := worker.Compose(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := wstErr.GetBoard().GetDrains(); len(got) != 0 {
		t.Fatalf("worker-mode drains on tracker error = %v, want empty", got)
	}
}

// TestSessionRelaysResetBranch drives a ResetBranch request through the
// session's dispatcher against a real repository: a clean branch is reset to
// the base ref and answers its head; the default branch, a dirty worktree and
// an unknown ref are refused and move nothing.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Remote `ResetBranch` relay with server-side reset counters
func TestSessionRelaysResetBranch(t *testing.T) {
	repo := t.TempDir()
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git(repo, "init", "-q", "-b", "main")
	git(repo, "commit", "-q", "--allow-empty", "-m", "base")
	base := git(repo, "rev-parse", "HEAD")
	git(repo, "branch", "work")
	git(repo, "branch", "epic")
	git(repo, "commit", "-q", "--allow-empty", "-m", "ahead")
	git(repo, "branch", "-f", "work", "HEAD")
	git(repo, "branch", "-f", "epic", "HEAD")
	git(repo, "reset", "-q", "--hard", base)
	// Record a prior checkout so "@{-1}" resolves to a branch name under
	// `check-ref-format --branch`: only the ref-format check refuses it.
	git(repo, "checkout", "-q", "work")
	git(repo, "checkout", "-q", "main")
	wt := filepath.Join(t.TempDir(), "epic-wt")
	git(repo, "worktree", "add", "-q", wt, "epic")

	cfg := config.DefaultConfig(repo)
	s := &session{c: &client{o: Options{Actions: &Actions{Config: cfg}}}}
	reset := func(branch, ref string) *hubpb.Reply {
		return s.handle(context.Background(), &hubpb.Request{Kind: &hubpb.Request_ResetBranch{
			ResetBranch: &hubpb.ResetBranch{Branch: branch, BaseRef: ref, Reason: "test"},
		}})
	}
	refused := func(r *hubpb.Reply, code hubpb.ErrorCode) {
		t.Helper()
		if r.GetError().GetCode() != code {
			t.Fatalf("reply = %v, want error %v", r, code)
		}
	}
	head := func(ref string) string { return git(repo, "rev-parse", ref) }

	// The default branch is never reset.
	refused(reset("main", "work"), hubpb.ErrorCode_ERROR_CODE_REFUSED)
	if head("main") != base {
		t.Fatal("a refused reset moved the default branch")
	}
	refused(reset("work", "no-such-ref"), hubpb.ErrorCode_ERROR_CODE_NOT_FOUND)
	// A case variant of the default branch is refused, and one of another
	// branch is not that branch (on a case-insensitive filesystem a plain
	// ref lookup would resolve it); "@{-1}" is no branch name.
	refused(reset("Main", "work"), hubpb.ErrorCode_ERROR_CODE_REFUSED)
	refused(reset("Work", "main"), hubpb.ErrorCode_ERROR_CODE_NOT_FOUND)
	refused(reset("@{-1}", "main"), hubpb.ErrorCode_ERROR_CODE_INVALID)

	// A dirty worktree blocks the reset; a clean one is reset to the base.
	epicHead := head("epic")
	if err := os.WriteFile(filepath.Join(wt, "scratch.txt"), []byte("wip"), 0o600); err != nil {
		t.Fatal(err)
	}
	refused(reset("epic", "main"), hubpb.ErrorCode_ERROR_CODE_REFUSED)
	if head("epic") != epicHead {
		t.Fatal("a dirty-worktree refusal moved the branch")
	}
	if err := os.Remove(filepath.Join(wt, "scratch.txt")); err != nil {
		t.Fatal(err)
	}
	if got := reset("epic", "main").GetResetBranch(); !got.GetReset_() || got.GetHeadSha() != base || head("epic") != base {
		t.Fatalf("epic reset = %v, head %s, want %s", got, head("epic"), base)
	}

	// A branch no worktree has checked out is moved by its ref alone.
	if got := reset("work", "main").GetResetBranch(); !got.GetReset_() || got.GetHeadSha() != base || head("work") != base {
		t.Fatalf("work reset = %v, head %s, want %s", got, head("work"), base)
	}
}

// telemetrySession is a session whose Actions serve f's store, with screens
// as the pane screens, and a helper that dispatches one Request.
func (f *fixture) telemetrySession(screens map[string]string) func(*hubpb.Request) *hubpb.Reply {
	a := &Actions{Store: f.st, Beads: f.beads, Config: f.cfg, Clock: func() time.Time { return fixedNow }}
	a.ScreenReader = func(_ context.Context, pane string) (string, error) {
		s, ok := screens[pane]
		if !ok {
			return "", errors.New("pane is gone")
		}
		return s, nil
	}
	s := &session{c: &client{o: Options{Actions: a}}}
	return func(req *hubpb.Request) *hubpb.Reply { return s.handle(context.Background(), req) }
}

func paneTail(run string, lines int32) *hubpb.Request {
	return &hubpb.Request{Kind: &hubpb.Request_PaneTail{PaneTail: &hubpb.PaneTailRequest{RunId: run, Lines: lines}}}
}

func runEvents(run string, limit int32) *hubpb.Request {
	return &hubpb.Request{Kind: &hubpb.Request_RunEvents{RunEvents: &hubpb.RunEventsRequest{RunId: run, Limit: limit}}}
}

func wantReplyError(t *testing.T, r *hubpb.Reply, code hubpb.ErrorCode) {
	t.Helper()
	if r.GetError().GetCode() != code {
		t.Fatalf("reply = %v, want error %v", r, code)
	}
}

const pemKey = "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASC\n-----END PRIVATE KEY-----"

// TestSessionRelaysPaneTail: PaneTail answers the scrubbed tail of the pane an
// active run owns, bounded by lines and 32 KiB, and refuses what it cannot
// serve with the code the hub maps to an HTTP status.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Bounded worker pane-tail and run-events telemetry relay
func TestSessionRelaysPaneTail(t *testing.T) {
	f := newFixture(t)
	f.record("run-2", events.RunClaimed, map[string]any{"bead": "t-2", "title": "t-2", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-2", events.RunSpawned, map[string]any{"pane_id": "t3", "spawn": "s-2"}, events.ActorScheduler)
	f.record("run-3", events.RunClaimed, map[string]any{"bead": "t-3", "title": "t-3", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-3", events.RunSpawned, map[string]any{"pane_id": "t4", "spawn": "s-3"}, events.ActorScheduler)
	f.record("run-w", events.RunClaimed, map[string]any{"bead": "t-w", "title": "t-w", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-w", events.RunSpawned, map[string]any{"pane_id": "w1", "spawn": "s-w"}, events.ActorScheduler)
	f.record("run-s", events.RunClaimed, map[string]any{"bead": "t-s", "title": "t-s", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-s", events.RunSpawned, map[string]any{"pane_id": "s1", "spawn": "s-s"}, events.ActorScheduler)
	f.record("run-b", events.RunClaimed, map[string]any{"bead": "t-b", "title": "t-b", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-b", events.RunSpawned, map[string]any{"pane_id": "b1", "spawn": "s-b"}, events.ActorScheduler)

	var numbered strings.Builder
	for i := 1; i <= 130; i++ {
		fmt.Fprintf(&numbered, "line %d\n", i)
	}
	// 40000 two-byte runes: over the byte cap, and cut on a rune boundary.
	// The "a" prefix makes the naive cut land mid-rune.
	wide := "a" + strings.Repeat("é", 40000)
	var short strings.Builder
	for i := 1; i <= 600; i++ {
		fmt.Fprintf(&short, "s%d\n", i)
	}
	secrets := "Authorization: Bearer abc123def\nvault hvs.CAESIabcdefgh12345\nkey sk-abcdefgh12345678\n" +
		"clone https://user:pass@example.com/r.git\n" + pemKey + "\nok \x1b[31mred\x1b[0m\x07\n"
	run := f.telemetrySession(map[string]string{"t3": secrets, "t4": numbered.String(), "w1": wide, "s1": short.String(), "b1": "ok \xff\xfe bad\n"})

	got := run(paneTail("run-2", 0)).GetPaneTail()
	if got.GetRunId() != "run-2" || got.GetPaneId() != "t3" || got.GetTruncated() {
		t.Fatalf("PaneTail = %v", got)
	}
	for _, leak := range []string{"abc123def", "CAESIabcdefgh", "sk-abcdefgh", "user:pass", "MIIEvQIB", "\x1b", "\x07"} {
		if strings.Contains(got.GetText(), leak) {
			t.Errorf("PaneTail text leaks %q: %q", leak, got.GetText())
		}
	}
	for _, kept := range []string{"Bearer [REDACTED]", "https://[REDACTED]@example.com", "ok [31mred"} {
		if !strings.Contains(got.GetText(), kept) {
			t.Errorf("PaneTail text lost %q: %q", kept, got.GetText())
		}
	}

	// The default is 120 lines, an explicit count wins and one over 500 is
	// clamped; a cut sets Truncated.
	if got := run(paneTail("run-3", 0)).GetPaneTail(); !got.GetTruncated() ||
		!strings.HasPrefix(got.GetText(), "line 11\n") || !strings.HasSuffix(got.GetText(), "line 130") {
		t.Fatalf("default tail = %q (truncated %v)", got.GetText(), got.GetTruncated())
	}
	if got := run(paneTail("run-3", 2)).GetPaneTail(); got.GetText() != "line 129\nline 130" || !got.GetTruncated() {
		t.Fatalf("2-line tail = %q (truncated %v)", got.GetText(), got.GetTruncated())
	}
	if got := run(paneTail("run-3", 100000)).GetPaneTail(); got.GetTruncated() || !strings.HasPrefix(got.GetText(), "line 1\n") {
		t.Fatalf("clamped tail = %q (truncated %v)", got.GetText(), got.GetTruncated())
	}
	// A request over 500 lines is clamped to 500 of 600 and says so.
	if got := run(paneTail("run-s", 100000)).GetPaneTail(); !got.GetTruncated() ||
		len(strings.Split(got.GetText(), "\n")) != 500 || !strings.HasPrefix(got.GetText(), "s101\n") {
		t.Fatalf("500-line clamp: %d lines, truncated %v", len(strings.Split(got.GetText(), "\n")), got.GetTruncated())
	}

	// Invalid UTF-8 from the multiplexer must not make the reply unmarshalable.
	bad := run(paneTail("run-b", 0))
	if _, err := proto.Marshal(bad); err != nil || !strings.Contains(bad.GetPaneTail().GetText(), "ok \uFFFD") {
		t.Fatalf("invalid UTF-8 reply = %v (marshal err %v)", bad, err)
	}

	capped := run(paneTail("run-w", 500)).GetPaneTail()
	if !capped.GetTruncated() || len(capped.GetText()) > 32*1024 || len(capped.GetText()) < 32*1024-1 || !utf8.ValidString(capped.GetText()) {
		t.Fatalf("byte-capped tail: %d bytes, truncated %v, valid UTF-8 %v",
			len(capped.GetText()), capped.GetTruncated(), utf8.ValidString(capped.GetText()))
	}

	wantReplyError(t, run(paneTail("../x", 0)), hubpb.ErrorCode_ERROR_CODE_NOT_FOUND)
	wantReplyError(t, run(paneTail("run-9", 0)), hubpb.ErrorCode_ERROR_CODE_NOT_FOUND)
	wantReplyError(t, run(paneTail("run-1", 0)), hubpb.ErrorCode_ERROR_CODE_REFUSED) // asking, no pane
	f.record("run-3", events.RunSpawned, map[string]any{"pane_id": "gone", "spawn": "s-4"}, events.ActorScheduler)
	wantReplyError(t, run(paneTail("run-3", 0)), hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE) // unreadable screen
}

// TestSessionRelaysRunEvents: RunEvents answers the scrubbed tail of a run's
// journal, oldest first, bounded by limit and 64 KiB, and a run with no
// journal is NOT_FOUND.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Bounded worker pane-tail and run-events telemetry relay
func TestSessionRelaysRunEvents(t *testing.T) {
	f := newFixture(t)
	f.record("run-1", events.RunRecord, map[string]any{
		"text": "Authorization: Bearer abc123def", "token": "plain-value-1",
		"nested": map[string]any{"url": "https://user:pass@example.com/r.git", "key": "sk-abcdefgh12345678", "n": 7},
		"pem":    pemKey, "vault": "hvs.CAESIabcdefgh12345",
		"password": "raw-secret-123 https://u:p@host", "api_key": "raw-prefix-sk-abcdefgh12345678",
	}, "actor-sk-abcdefgh12345678")
	run := f.telemetrySession(nil)

	got := run(runEvents("run-1", 0)).GetRunEvents()
	if got.GetRunId() != "run-1" || got.GetTruncated() || len(got.GetEvents()) != 3 {
		t.Fatalf("RunEvents = %v", got)
	}
	if first := got.GetEvents()[0]; first.GetEvent() != events.RunClaimed || first.GetSeq() != 1 || first.GetActor() != events.ActorScheduler || first.GetTs() == "" {
		t.Fatalf("first event = %v", first)
	}
	note := got.GetEvents()[2]
	var data map[string]any
	if err := json.Unmarshal([]byte(note.GetDataJson()), &data); err != nil {
		t.Fatalf("data_json is not JSON: %v: %s", err, note.GetDataJson())
	}
	for _, leak := range []string{"abc123def", "plain-value-1", "user:pass", "sk-abcdefgh", "MIIEvQIB", "CAESIabcdefgh", "raw-secret-123", "raw-prefix"} {
		if strings.Contains(note.GetDataJson(), leak) || strings.Contains(note.GetActor(), leak) {
			t.Errorf("event leaks %q: %s / %s", leak, note.GetDataJson(), note.GetActor())
		}
	}
	if data["token"] != "[REDACTED]" || data["password"] != "[REDACTED]" || data["api_key"] != "[REDACTED]" || data["text"] != "Authorization: Bearer [REDACTED]" || data["nested"].(map[string]any)["n"] != float64(7) {
		t.Errorf("scrubbed data = %v", data)
	}

	if got := run(runEvents("run-1", 1)).GetRunEvents(); len(got.GetEvents()) != 1 || got.GetEvents()[0].GetEvent() != events.RunRecord || got.GetTruncated() {
		t.Fatalf("limit 1 = %v", got)
	}

	// Past 64 KiB the oldest events are dropped and the newest kept.
	for i := range 40 {
		f.record("run-1", events.RunRecord, map[string]any{"text": strings.Repeat("x", 4096), "i": i}, events.ActorWorker)
	}
	got = run(runEvents("run-1", 200)).GetRunEvents()
	if !got.GetTruncated() || len(got.GetEvents()) >= 43 || proto.Size(got) > 64*1024 ||
		!strings.Contains(got.GetEvents()[len(got.GetEvents())-1].GetDataJson(), `"i":39`) {
		t.Fatalf("byte-capped events: %d kept, %d bytes, truncated %v", len(got.GetEvents()), proto.Size(got), got.GetTruncated())
	}

	wantReplyError(t, run(runEvents("run-9", 0)), hubpb.ErrorCode_ERROR_CODE_NOT_FOUND)
	wantReplyError(t, run(runEvents("a/b", 0)), hubpb.ErrorCode_ERROR_CODE_NOT_FOUND)
}

// TestSessionTelemetryWithoutActionsIsUnavailable: a loop that serves no
// repository answers PaneTail and RunEvents UNAVAILABLE, and a pane with no
// screen reader is UNAVAILABLE too.
func TestSessionTelemetryWithoutActionsIsUnavailable(t *testing.T) {
	s := &session{c: &client{}}
	wantReplyError(t, s.handle(context.Background(), paneTail("run-1", 0)), hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE)
	wantReplyError(t, s.handle(context.Background(), runEvents("run-1", 0)), hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE)

	f := newFixture(t)
	f.record("run-2", events.RunClaimed, map[string]any{"bead": "t-2", "title": "t-2", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-2", events.RunSpawned, map[string]any{"pane_id": "t3", "spawn": "s-2"}, events.ActorScheduler)
	s = &session{c: &client{o: Options{Actions: &Actions{Store: f.st, Config: f.cfg}}}}
	wantReplyError(t, s.handle(context.Background(), paneTail("run-2", 0)), hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE)
}

// showCounter is a tracker that counts its Show calls.
type showCounter struct {
	*beads.Fake
	shows int
}

func (c *showCounter) Show(id string) (beads.Record, error) {
	c.shows++
	return c.Fake.Show(id)
}

// answerAs is a relayed AnswerQuestion from actor with role.
func answerAs(run, question, text, actor, role string) *hubpb.Request {
	return &hubpb.Request{Kind: &hubpb.Request_AnswerQuestion{AnswerQuestion: &hubpb.AnswerQuestion{
		Run: run, QuestionId: question, Text: text, Actor: actor, Role: role,
	}}}
}

// TestSessionAnswerNamesTheAnswererAndKeepsDeployRunsForAdmins pins that a
// relayed answer journals who answered, which the board folds onto the
// question, and that a non-admin cannot answer a question from a run working
// a deploy bead: it is refused (UNAVAILABLE when the tracker cannot say),
// writes nothing and leaves the question pending for an admin, whose answer,
// like one with no role, needs no tracker read.
func TestSessionAnswerNamesTheAnswererAndKeepsDeployRunsForAdmins(t *testing.T) {
	f := newFixture(t)
	f.record("run-d", events.RunClaimed, map[string]any{"bead": "t-d", "title": "ship it", "domain": "alpha"}, events.ActorScheduler)
	for _, q := range []string{"q-d", "q-e"} {
		f.record("run-d", events.InputRequested, map[string]any{"question_id": q, "question": "Approve this deploy?", "options": []any{"yes", "no"}}, events.ActorWorker)
	}
	f.beads.Records["t-d"] = beads.Bead("t-d", "ship it", beads.WithLabels([]string{"deploy"}))
	tracker := &showCounter{Fake: f.beads}
	a := &Actions{Store: f.st, Beads: tracker, Config: f.cfg, Clock: func() time.Time { return fixedNow }}
	s := &session{c: &client{o: Options{Actions: a}}}
	handle := func(req *hubpb.Request) *hubpb.Reply { return s.handle(context.Background(), req) }
	question := func(run, id string) model.Question {
		t.Helper()
		board, err := f.st.LoadBoard()
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range board.Runs[run].Questions {
			if q.ID == id {
				return q
			}
		}
		t.Fatalf("%s has no question %s", run, id)
		return model.Question{}
	}

	if r := handle(answerAs("run-1", "q-1", "left", "oidc:ada", "operator")); r.GetError() != nil {
		t.Fatalf("operator answer on a non-deploy run = %v, want it journaled", r)
	}
	if q := question("run-1", "q-1"); q.Pending() || *q.Answer != "left" || q.AnsweredBy != "oidc:ada" || q.AnsweredRole != "operator" {
		t.Fatalf("answered question = %+v, want answer left by oidc:ada as operator", q)
	}

	journal := func() string { b, _ := os.ReadFile(f.st.JournalPath("run-d")); return string(b) }
	before := journal()
	wantReplyError(t, handle(answerAs("run-d", "q-d", "yes", "oidc:ada", "operator")), hubpb.ErrorCode_ERROR_CODE_REFUSED)
	f.beads.ShowErrors = map[string]error{"t-d": errors.New("bd is down")}
	wantReplyError(t, handle(answerAs("run-d", "q-d", "yes", "oidc:ada", "operator")), hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE)
	a.Beads = nil
	wantReplyError(t, handle(answerAs("run-d", "q-d", "yes", "oidc:ada", "operator")), hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE)
	if journal() != before || !question("run-d", "q-d").Pending() {
		t.Fatal("a refused operator answer on a deploy run wrote the journal")
	}

	a.Beads = tracker
	shows := tracker.shows
	if r := handle(answerAs("run-d", "q-d", "yes", "oidc:boss", " Admin ")); r.GetError() != nil {
		t.Fatalf("admin answer on a deploy run = %v, want it journaled", r)
	}
	if r := handle(answerAs("run-d", "q-e", "yes", "", "")); r.GetError() != nil {
		t.Fatalf("answer with no role on a deploy run = %v, want it journaled", r)
	}
	if q := question("run-d", "q-d"); q.Pending() || q.AnsweredBy != "oidc:boss" {
		t.Fatalf("admin-answered question = %+v, want answered by oidc:boss", q)
	}
	if tracker.shows != shows {
		t.Fatalf("admin and role-less answers read the tracker %d times, want none", tracker.shows-shows)
	}
}

// TestSessionAnswerKeepsAdminOnlyQuestionsForAdmins pins that a non-admin
// answer to an admin-only question (the deploy approval gate) is refused even
// when the run's bead is not a deploy bead, writing nothing, while an admin's
// answer is journaled.
func TestSessionAnswerKeepsAdminOnlyQuestionsForAdmins(t *testing.T) {
	f := newFixture(t)
	f.record("run-n", events.RunClaimed, map[string]any{"bead": "t-n", "title": "build it", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-n", events.InputRequested, map[string]any{
		"question_id": "q-a", "question": "Approve this deploy?", "options": []any{"yes", "no"},
		events.InputRequestedAdminOnlyKey: true,
	}, events.ActorWorker)
	f.beads.Records["t-n"] = beads.Bead("t-n", "build it")
	a := &Actions{Store: f.st, Beads: f.beads, Config: f.cfg, Clock: func() time.Time { return fixedNow }}
	s := &session{c: &client{o: Options{Actions: a}}}
	handle := func(req *hubpb.Request) *hubpb.Reply { return s.handle(context.Background(), req) }
	journal := func() string { b, _ := os.ReadFile(f.st.JournalPath("run-n")); return string(b) }

	before := journal()
	wantReplyError(t, handle(answerAs("run-n", "q-a", "yes", "oidc:ada", "operator")), hubpb.ErrorCode_ERROR_CODE_REFUSED)
	if journal() != before {
		t.Fatal("a refused operator answer to an admin-only question wrote the journal")
	}
	if r := handle(answerAs("run-n", "q-a", "yes", "oidc:boss", "admin")); r.GetError() != nil {
		t.Fatalf("admin answer to an admin-only question = %v, want it journaled", r)
	}
	board, err := f.st.LoadBoard()
	if err != nil {
		t.Fatal(err)
	}
	if q := board.Runs["run-n"].Questions[0]; q.Pending() || q.AnsweredBy != "oidc:boss" {
		t.Fatalf("admin-only question = %+v, want answered by oidc:boss", q)
	}
}

// TestActionsAnswerSupervisorRoleTiers pins the three answer-role tiers on
// Actions.Answer: supervisor answers routine questions without a tracker read
// (including on deploy-bead runs and while bd is down or nil), is refused on
// admin-only questions without writing, while operator remains subject to the
// deploy-bead and tracker-availability guards.
// @spec-ref: openspec/specs/lotan/web/spec.md#Human roles are denied by default
func TestActionsAnswerSupervisorRoleTiers(t *testing.T) {
	f := newFixture(t)
	f.record("run-d", events.RunClaimed, map[string]any{"bead": "t-d", "title": "ship it", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-d", events.InputRequested, map[string]any{"question_id": "q-r1", "question": "Which region?"}, events.ActorWorker)
	f.record("run-d", events.InputRequested, map[string]any{"question_id": "q-r2", "question": "Retry build?"}, events.ActorWorker)
	f.record("run-d", events.InputRequested, map[string]any{"question_id": "q-r3", "question": "Use cache?"}, events.ActorWorker)
	f.record("run-d", events.InputRequested, map[string]any{
		"question_id": "q-admin", "question": "Approve this deploy?",
		events.InputRequestedAdminOnlyKey: true,
	}, events.ActorWorker)
	f.record("run-o", events.RunClaimed, map[string]any{"bead": "t-o", "title": "normal work", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-o", events.InputRequested, map[string]any{"question_id": "q-o1", "question": "Continue?"}, events.ActorWorker)
	f.record("run-o", events.InputRequested, map[string]any{"question_id": "q-o2", "question": "Proceed?"}, events.ActorWorker)
	f.record("run-o", events.InputRequested, map[string]any{"question_id": "q-o3", "question": "Ship docs?"}, events.ActorWorker)

	f.beads.Records["t-d"] = beads.Bead("t-d", "ship it", beads.WithLabels([]string{"deploy"}))
	f.beads.Records["t-o"] = beads.Bead("t-o", "normal work")
	tracker := &showCounter{Fake: f.beads}
	a := &Actions{Store: f.st, Beads: tracker, Config: f.cfg, Clock: func() time.Time { return fixedNow }}

	wantCode := func(err error, want hubpb.ErrorCode) {
		t.Helper()
		if err == nil {
			t.Fatalf("err = nil, want %v", want)
		}
		got, ok := ErrorCodeOf(err)
		if !ok || got != want {
			t.Fatalf("ErrorCodeOf(%v) = (%v, %v), want (%v, true)", err, got, ok, want)
		}
	}
	question := func(run, id string) model.Question {
		t.Helper()
		board, err := f.st.LoadBoard()
		if err != nil {
			t.Fatal(err)
		}
		for _, q := range board.Runs[run].Questions {
			if q.ID == id {
				return q
			}
		}
		t.Fatalf("%s has no question %s", run, id)
		return model.Question{}
	}

	// 1. Supervisor (exact and mixed-case with whitespace) answers routine
	// questions on a deploy-bead run without calling Beads.Show.
	showsBefore := tracker.shows
	if err := a.Answer("run-d", "q-r1", "us-east", "supervisor/main", "supervisor"); err != nil {
		t.Fatalf("supervisor routine answer on deploy run = %v, want nil", err)
	}
	if err := a.Answer("run-d", "q-r2", "yes", "supervisor/main", " Supervisor "); err != nil {
		t.Fatalf("mixed-case supervisor routine answer on deploy run = %v, want nil", err)
	}
	if tracker.shows != showsBefore {
		t.Fatalf("supervisor routine answers called Beads.Show %d times, want 0", tracker.shows-showsBefore)
	}
	if q := question("run-d", "q-r1"); q.Pending() || *q.Answer != "us-east" || q.AnsweredBy != "supervisor/main" || q.AnsweredRole != "supervisor" {
		t.Fatalf("q-r1 = %+v, want answered us-east by supervisor/main as supervisor", q)
	}
	if q := question("run-d", "q-r2"); q.Pending() || *q.Answer != "yes" || q.AnsweredBy != "supervisor/main" || q.AnsweredRole != " Supervisor " {
		t.Fatalf("q-r2 = %+v, want answered yes by supervisor/main", q)
	}

	// 2. Supervisor answers routine questions on an ordinary run even while
	// Beads.Show errors or a.Beads is nil.
	f.beads.ShowErrors = map[string]error{"t-o": errors.New("bd is down")}
	if err := a.Answer("run-o", "q-o1", "go", "supervisor/main", "supervisor"); err != nil {
		t.Fatalf("supervisor answer while bd is down = %v, want nil", err)
	}
	a.Beads = nil
	if err := a.Answer("run-o", "q-o2", "go", "supervisor/main", "supervisor"); err != nil {
		t.Fatalf("supervisor answer with nil Beads = %v, want nil", err)
	}

	// 3. Supervisor is refused on an AdminOnly question and writes nothing.
	a.Beads = tracker
	f.beads.ShowErrors = nil
	beforeAdmin, _ := os.ReadFile(f.st.JournalPath("run-d"))
	wantCode(a.Answer("run-d", "q-admin", "yes", "supervisor/main", "supervisor"), hubpb.ErrorCode_ERROR_CODE_REFUSED)
	if afterAdmin, _ := os.ReadFile(f.st.JournalPath("run-d")); string(afterAdmin) != string(beforeAdmin) || !question("run-d", "q-admin").Pending() {
		t.Fatal("refused supervisor answer on admin-only question wrote the journal")
	}

	// 4. Operator continues getting REFUSED on deploy-bead runs and
	// UNAVAILABLE when bd is down.
	wantCode(a.Answer("run-d", "q-r3", "yes", "oidc:ada", "operator"), hubpb.ErrorCode_ERROR_CODE_REFUSED)
	f.beads.ShowErrors = map[string]error{"t-o": errors.New("bd is down")}
	wantCode(a.Answer("run-o", "q-o3", "yes", "oidc:ada", "operator"), hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE)
}
