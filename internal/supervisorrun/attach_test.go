package supervisorrun

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

// shortHome is a 0700 home whose attach socket path fits sockaddr_un, which
// t.TempDir paths under long test names may not.
func shortHome(t *testing.T) string {
	t.Helper()
	home, err := os.MkdirTemp("", "lsr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(home) })
	if home, err = filepath.EvalSymlinks(home); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home
}

type attachRig struct {
	home   string
	feed   *Feed
	sink   *fakeSink
	store  *Store
	server *AttachServer
	done   chan error
	cancel context.CancelFunc
}

func startAttach(t *testing.T, mutate func(*AttachServer)) *attachRig {
	t.Helper()
	home := shortHome(t)
	r := &attachRig{home: home, feed: NewFeed(), sink: newFakeSink(), store: NewStore(home), done: make(chan error, 1)}
	srv, err := NewAttachServer(AttachConfig{
		Home: home, SupervisorID: "sup", Feed: r.feed, Store: r.store, Logf: t.Logf,
		Dispatcher: &Dispatcher{Sink: r.sink, Store: r.store, Feed: r.feed},
	})
	if err != nil {
		t.Fatal(err)
	}
	if mutate != nil {
		mutate(srv)
	}
	r.server = srv
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	go func() { r.done <- srv.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-r.done:
			if err != nil {
				t.Errorf("Serve = %v, want nil", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("attach server did not stop")
		}
	})
	waitSocket(t, srv.SocketPath())
	return r
}

func waitSocket(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if fi, err := os.Lstat(path); err == nil && fi.Mode()&os.ModeSocket != 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("socket %s never appeared", path)
}

type attachClient struct {
	t    *testing.T
	conn net.Conn
	sc   *bufio.Scanner
}

func dialAttach(t *testing.T, path string) *attachClient {
	t.Helper()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &attachClient{t: t, conn: c, sc: bufio.NewScanner(c)}
}

func (c *attachClient) next() ServerFrame {
	c.t.Helper()
	_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if !c.sc.Scan() {
		c.t.Fatalf("no frame: %v", c.sc.Err())
	}
	var f ServerFrame
	if err := json.Unmarshal(c.sc.Bytes(), &f); err != nil {
		c.t.Fatalf("bad frame %q: %v", c.sc.Text(), err)
	}
	return f
}

func (c *attachClient) send(f ClientFrame) {
	c.t.Helper()
	raw, _ := json.Marshal(f)
	if _, err := c.conn.Write(append(raw, '\n')); err != nil {
		c.t.Fatal(err)
	}
}

func TestAttachSocketIsPrivateAndServesSnapshotThenEvents(t *testing.T) {
	r := startAttach(t, nil)
	path := r.server.SocketPath()
	if got := mode(t, path); got != 0o600 {
		t.Errorf("socket mode = %v, want 0600", got)
	}
	if got := mode(t, filepath.Dir(path)); got != 0o700 {
		t.Errorf("socket dir mode = %v, want 0700", got)
	}
	if want := config.SupervisorAttachSocketPath(r.home, "sup"); path != want {
		t.Errorf("socket path = %s, want %s", path, want)
	}

	r.feed.OnDriverEvent(DriverEvent{Kind: EventMessageEnd, Text: "earlier"})
	c := dialAttach(t, path)
	snap := c.next()
	if snap.Type != "snapshot" || snap.State == nil || len(snap.Transcript) != 1 || snap.Transcript[0].Text != "earlier" {
		t.Fatalf("snapshot = %+v", snap)
	}

	r.feed.OnDriverEvent(DriverEvent{Kind: EventTextDelta, Text: "hi"})
	if ev := c.next(); ev.Type != "event" || ev.Event.Kind != FeedChatDelta || ev.Event.Text != "hi" {
		t.Fatalf("event frame = %+v", ev)
	}
}

func TestAttachCommandsReachRunnerAndErrorsAreReported(t *testing.T) {
	r := startAttach(t, nil)
	if _, err := r.store.Update(func(s *RuntimeState) {
		s.PendingApprovals = []ApprovalRecord{{ID: "apr-1", Summary: "deploy"}}
	}); err != nil {
		t.Fatal(err)
	}
	c := dialAttach(t, r.server.SocketPath())
	c.next() // snapshot

	c.send(ClientFrame{Type: "message", RequestID: "1", Text: "status?"})
	// The ack and the operator-message event travel on different goroutines.
	a, b := c.next(), c.next()
	if a.Type == "event" {
		a, b = b, a
	}
	if a.Type != "ack" || a.RequestID != "1" || b.Type != "event" || b.Event.Kind != FeedOperatorMessage {
		t.Fatalf("message replies = %+v, %+v", a, b)
	}
	if in := mustReceive(t, r.sink.got, "message input"); in.Kind != InputMessage || in.Text != "status?" || !in.Steer {
		t.Fatalf("message input = %+v", in)
	}

	c.send(ClientFrame{Type: "approval", RequestID: "2", ID: "apr-1", Decision: "approve", Note: "ok"})
	if f := c.next(); f.Type != "ack" {
		t.Fatalf("approval reply = %+v", f)
	}
	if in := mustReceive(t, r.sink.got, "approval input"); in.Kind != InputApproval || in.ApprovalID != "apr-1" || in.Decision != "approve" || in.Text != "ok" {
		t.Fatalf("approval input = %+v", in)
	}

	c.send(ClientFrame{Type: "approval", RequestID: "3", ID: "nope", Decision: "approve"})
	if f := c.next(); f.Type != "error" || f.RequestID != "3" || !strings.Contains(f.Error, "unknown approval") {
		t.Fatalf("unknown approval reply = %+v", f)
	}
	c.send(ClientFrame{Type: "control", RequestID: "4", Action: "explode"})
	if f := c.next(); f.Type != "error" {
		t.Fatalf("bad control reply = %+v", f)
	}
	c.send(ClientFrame{Type: "control", RequestID: "5", Action: "trim"})
	if f := c.next(); f.Type != "ack" {
		t.Fatalf("control reply = %+v", f)
	}
	if in := mustReceive(t, r.sink.got, "control input"); in.Kind != InputControl || in.Action != "trim" {
		t.Fatalf("control input = %+v", in)
	}
	if _, err := c.conn.Write([]byte("not json\n")); err != nil {
		t.Fatal(err)
	}
	if f := c.next(); f.Type != "error" || !strings.Contains(f.Error, "malformed") {
		t.Fatalf("malformed reply = %+v", f)
	}
}

func TestAttachRefusesForeignPeerUID(t *testing.T) {
	r := startAttach(t, func(s *AttachServer) { s.uid++ }) // the connecting test process is now "foreign"
	c := dialAttach(t, r.server.SocketPath())
	_ = c.conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if c.sc.Scan() {
		t.Fatalf("foreign peer received data: %s", c.sc.Text())
	}
}

func TestAttachReplacesStaleSocketButNotLiveOne(t *testing.T) {
	home := shortHome(t)
	feed := NewFeed()
	cfg := AttachConfig{Home: home, SupervisorID: "sup", Feed: feed, Dispatcher: &Dispatcher{Sink: newFakeSink()}}
	path := config.SupervisorAttachSocketPath(home, "sup")

	// A socket file whose listener is gone.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	dead, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	dead.SetUnlinkOnClose(false)
	_ = dead.Close()

	srv, err := NewAttachServer(cfg)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); _ = srv.Serve(ctx) }()
	defer func() { cancel(); wg.Wait() }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.Dial("unix", path)
		if err == nil {
			_ = c.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stale socket was not replaced: %v", err)
		}
		time.Sleep(5 * time.Millisecond)
	}

	second, _ := NewAttachServer(cfg)
	if err := second.Serve(context.Background()); err == nil || !strings.Contains(err.Error(), "already serves") {
		t.Fatalf("second Serve error = %v, want live-socket refusal", err)
	}
}

func TestAttachRefusesNonSocketAtPath(t *testing.T) {
	home := shortHome(t)
	path := config.SupervisorAttachSocketPath(home, "sup")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv, _ := NewAttachServer(AttachConfig{Home: home, SupervisorID: "sup", Feed: NewFeed(), Dispatcher: &Dispatcher{Sink: newFakeSink()}})
	if err := srv.Serve(context.Background()); err == nil || !strings.Contains(err.Error(), "not a socket") {
		t.Fatalf("Serve error = %v, want refusal of a non-socket", err)
	}
}

func kinds(t *testing.T, sub *Subscription, n int) []FeedKind {
	t.Helper()
	var out []FeedKind
	for range n {
		out = append(out, mustReceive(t, sub.C, "feed event").Kind)
	}
	return out
}

func TestFeedObserveDerivesApprovalRecycleAndStatusEvents(t *testing.T) {
	f := NewFeed()
	sub, _, _, _ := f.SubscribeWithHistory()
	defer sub.Cancel()

	f.Observe(RuntimeState{})
	if got := kinds(t, sub, 1); got[0] != FeedState {
		t.Fatalf("baseline published %v, want only state", got)
	}
	f.Observe(RuntimeState{
		PendingApprovals: []ApprovalRecord{{ID: "a"}}, RecyclePending: true, RecycleReason: "idle",
		LastStatusSnapshot: &StatusSnapshot{GeneratedAt: time.Unix(1, 0)},
	})
	got := kinds(t, sub, 4)
	want := []FeedKind{FeedApprovalCreated, FeedRecycleState, FeedStatusSnapshot, FeedState}
	if !slicesEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
	f.Observe(RuntimeState{LastStatusSnapshot: &StatusSnapshot{GeneratedAt: time.Unix(1, 0)}})
	got = kinds(t, sub, 3)
	want = []FeedKind{FeedApprovalResolved, FeedRecycleState, FeedState}
	if !slicesEqual(got, want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

func slicesEqual(a, b []FeedKind) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestFeedClosesSubscriberThatFallsBehind(t *testing.T) {
	f := NewFeed()
	sub, _, _, _ := f.SubscribeWithHistory()
	for range feedSubscriberBuffer + 1 {
		f.Publish(FeedEvent{Kind: FeedChatDelta})
	}
	n := 0
	for range sub.C { // drains the buffer, then sees the close
		n++
	}
	if n != feedSubscriberBuffer {
		t.Fatalf("drained %d events, want %d", n, feedSubscriberBuffer)
	}
	f.Publish(FeedEvent{Kind: FeedChatDelta}) // a dropped subscriber must not break publishing
}

func TestFeedTranscriptKeepsLast200ExcludingDeltas(t *testing.T) {
	f := NewFeed()
	for i := range TranscriptSize + 10 {
		f.Publish(FeedEvent{Kind: FeedMessageEnd, Text: string(rune('a' + i%26))})
		f.Publish(FeedEvent{Kind: FeedChatDelta, Text: "d"})
	}
	_, hist, _, _ := f.SubscribeWithHistory()
	if len(hist) != TranscriptSize {
		t.Fatalf("transcript has %d entries, want %d", len(hist), TranscriptSize)
	}
	for _, e := range hist {
		if e.Kind != FeedMessageEnd {
			t.Fatalf("transcript holds %s", e.Kind)
		}
	}
}

// TestDispatcherAnswerEscalationPersistsActorAndRole directly verifies that
// Dispatcher.AnswerEscalation persists AnsweredBy, AnswerRole, and
// AnswerInformationOnly onto both RuntimeState.Escalations and
// RuntimeState.Answers for operator, admin (including mixed case/spaces), and
// empty-role callers.
func TestDispatcherAnswerEscalationPersistsActorAndRole(t *testing.T) {
	ctx := context.Background()
	store := NewStore(testHome(t))
	escs := NewEscalationStore(store, newFakeClock())
	sink := newFakeSink()
	d := &Dispatcher{Sink: sink, Store: store, Feed: NewFeed()}

	cases := []struct {
		name     string
		target   string
		actor    string
		role     string
		wantBy   string
		wantRole string
		wantInfo bool
	}{
		{name: "operator", target: "#10", actor: "oidc:ada", role: "operator", wantBy: "oidc:ada", wantRole: "operator", wantInfo: true},
		{name: "admin-mixed-case", target: "#11", actor: "oidc:boss", role: " Admin ", wantBy: "oidc:boss", wantRole: "Admin", wantInfo: false},
		{name: "empty-role", target: "#12", actor: "", role: "", wantBy: "", wantRole: "", wantInfo: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec, _, err := escs.Record(ctx, EscalationFields{Kind: "k", Repo: "o/r", Target: tc.target, Summary: "s"})
			if err != nil {
				t.Fatal(err)
			}
			if err := d.AnswerEscalation(ctx, rec.ID, "reply text", tc.actor, tc.role); err != nil {
				t.Fatalf("AnswerEscalation = %v", err)
			}
			mustReceive(t, sink.got, "steering input")
			st, err := store.Load()
			if err != nil {
				t.Fatal(err)
			}
			i := slices.IndexFunc(st.Escalations, func(x EscalationRecord) bool { return x.ID == rec.ID })
			if i < 0 {
				t.Fatalf("escalation %s not found in %+v", rec.ID, st.Escalations)
			}
			got := st.Escalations[i]
			if !got.IsAnswered() || got.AnsweredBy != tc.wantBy || got.AnswerRole != tc.wantRole || got.AnswerInformationOnly != tc.wantInfo {
				t.Fatalf("escalation = %+v, want AnsweredBy=%q AnswerRole=%q AnswerInformationOnly=%v", got, tc.wantBy, tc.wantRole, tc.wantInfo)
			}
			mem, ok := st.Answers[rec.Subject]
			if !ok || mem.Actor != tc.wantBy || mem.Role != tc.wantRole {
				t.Fatalf("answer memory = %+v (ok=%v), want Actor=%q Role=%q", mem, ok, tc.wantBy, tc.wantRole)
			}
		})
	}
}

// TestDispatcherRefusesAdminOnlyQuestionEscalationAnswer pins that answering an
// escalation tied to a tracked admin-only worker question is refused with
// ErrEscalationRefused, writes nothing, and leaves the escalation needs_decision.
func TestDispatcherRefusesAdminOnlyQuestionEscalationAnswer(t *testing.T) {
	ctx := context.Background()
	store := NewStore(testHome(t))
	sink := newFakeSink()
	d := &Dispatcher{Sink: sink, Store: store, Feed: NewFeed()}

	now := newFakeClock().Now()
	q := PendingQuestion{
		RepoID: "c9", ClientID: "c9", RunID: "run-deploy", BeadID: "lotan-d1",
		QuestionID: "q-admin-1", Question: "Approve deploy?", AdminOnly: true,
	}
	var escID string
	if _, err := store.Update(func(s *RuntimeState) {
		escID = upsertQuestionEscalation(s, q, "needs admin", now)
		mergePromptRecord(s, PromptPaneRecord{
			Key: QuestionPromptKey(q.RepoID, q.RunID, q.QuestionID), Kind: promptKindQuestion,
			QuestionID: q.QuestionID, EscalationID: escID, AdminOnly: true,
		})
	}); err != nil {
		t.Fatal(err)
	}

	err := d.AnswerEscalation(ctx, escID, "yes", "oidc:boss", "admin")
	if !errors.Is(err, ErrEscalationRefused) {
		t.Fatalf("AnswerEscalation = %v, want ErrEscalationRefused", err)
	}
	select {
	case in := <-sink.got:
		t.Fatalf("refused answer sent runner input %+v, want none", in)
	default:
	}
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Escalations) != 1 || !st.Escalations[0].NeedsDecision() || st.Escalations[0].Answer != "" || len(st.Answers) != 0 {
		t.Fatalf("state after refusal = escalations %+v, answers %+v; want untouched needs_decision", st.Escalations, st.Answers)
	}
}
