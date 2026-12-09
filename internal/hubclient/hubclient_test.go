package hubclient

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"
	"google.golang.org/protobuf/encoding/protojson"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/hcrpc"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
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

func startHub(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := hubserver.New(hubserver.Options{ServerVersion: "dev", StaleAfter: 30 * time.Second, RelayTimeout: 5 * time.Second})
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

func TestClientPushesStateAndAnswersHubRequests(t *testing.T) {
	f := newFixture(t)
	addr := startHub(t)
	base := "http://" + addr
	f.hc.AddTerminal(hcrpc.Terminal{Address: "t3", Labels: map[string]string{hcrpc.LabelFleet: "alpha", hcrpc.LabelBead: "t-1"}})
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
	rec := beads.Bead("t-9", "title of t-9", beads.WithPriority(2), beads.WithLabels([]string{"needs-spec"}))
	f.beads.Records[rec.ID] = rec
	f.beads.Records["t-nospec"] = beads.Bead("t-nospec", "plain", beads.WithPriority(2))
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
	f.beads.ChildrenByParent[""] = []beads.Record{rec, f.beads.Records["t-nospec"]}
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
	if run.GetRun() != "s" || run.GetTerminal().GetMachine() != "s" || board.GetDrains()[0].GetMaxPriority() != 1 {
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

func TestClosedThisSessionStartsAtTheFirstCompose(t *testing.T) {
	f := newFixture(t)
	f.record("run-0", events.RunClaimed, map[string]any{"bead": "t-0", "title": "x", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-0", events.RunBeadClosed, map[string]any{}, events.ActorScheduler)
	src := &StateSource{Store: f.st, Beads: f.beads, Config: f.cfg, Clock: func() time.Time { return fixedNow }}
	st, err := src.Compose(context.Background())
	if err != nil || len(st.GetClosedThisSession()) != 0 {
		t.Fatalf("first compose = %v, %v; want no closes (run-0 closed before the session)", st.GetClosedThisSession(), err)
	}
	f.record("run-1", events.RunBeadClosed, map[string]any{}, events.ActorScheduler)
	st, err = src.Compose(context.Background())
	if err != nil || strings.Join(st.GetClosedThisSession(), ",") != "t-1" {
		t.Fatalf("closed = %v, %v; want [t-1]", st.GetClosedThisSession(), err)
	}
}
