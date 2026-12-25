package hubserver

import (
	"bufio"
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
)

// fakeSupervisor is a managed supervisor runtime stand-in: it opens
// SupervisorConnect, sends hello and answers each hub command with handle.
type fakeSupervisor struct {
	t        *testing.T
	stream   grpc.BidiStreamingClient[hubpb.SupervisorConnectRequest, hubpb.SupervisorConnectResponse]
	cancel   context.CancelFunc
	sendMu   sync.Mutex
	commands chan *hubpb.SupervisorCommand
	ended    chan error
}

// ackAll answers every command with an ack.
func ackAll(*hubpb.SupervisorCommand) *hubpb.SupervisorReply {
	return &hubpb.SupervisorReply{Result: &hubpb.SupervisorReply_Ack{Ack: &hubpb.SupervisorAck{}}}
}

func newFakeSupervisor(t *testing.T, srv *Server, hub hubpb.HubServiceClient, hello *hubpb.SupervisorHello, handle func(*hubpb.SupervisorCommand) *hubpb.SupervisorReply) *fakeSupervisor {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stream, err := hub.SupervisorConnect(ctx)
	if err != nil {
		cancel()
		t.Fatalf("SupervisorConnect: %v", err)
	}
	f := &fakeSupervisor{t: t, stream: stream, cancel: cancel, commands: make(chan *hubpb.SupervisorCommand, 16), ended: make(chan error, 1)}
	t.Cleanup(f.Close)
	f.send(&hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_Hello{Hello: hello}})
	go func() {
		for {
			msg, err := stream.Recv()
			if err != nil {
				f.ended <- err
				return
			}
			cmd := msg.GetCommand()
			f.commands <- cmd
			if reply := handle(cmd); reply != nil {
				reply.RequestId = cmd.GetRequestId()
				f.send(&hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_Reply{Reply: reply}})
			}
		}
	}()
	waitFor(t, func() bool { return srv.svc.supervisorConnected(hello.GetSupervisorId()) })
	return f
}

func (f *fakeSupervisor) send(m *hubpb.SupervisorConnectRequest) {
	f.sendMu.Lock()
	defer f.sendMu.Unlock()
	if err := f.stream.Send(m); err != nil {
		f.t.Logf("fake supervisor send: %v", err)
	}
}

func (f *fakeSupervisor) pushState(st *hubpb.SupervisorRuntimeState) {
	f.send(&hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_State{State: st}})
}

func (f *fakeSupervisor) pushEvent(ev *hubpb.SupervisorEvent) {
	f.send(&hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_Event{Event: ev}})
}

func (f *fakeSupervisor) Close() { f.cancel() }

func supHello(id string) *hubpb.SupervisorHello {
	return &hubpb.SupervisorHello{SupervisorId: id, Host: "box-a"}
}

func runtimeState(tokens int32) *hubpb.SupervisorRuntimeState {
	return &hubpb.SupervisorRuntimeState{
		Context:          &hubpb.SupervisorContextMeter{EstimatedTokens: tokens, TrimHighTokens: 70000},
		PendingApprovals: []*hubpb.SupervisorApproval{{Id: "apr-1", Kind: "deploy"}},
		InFlightSubagents: []*hubpb.SupervisorSubagent{
			{Id: "sub-1"}, {Id: "sub-2"},
		},
	}
}

func TestSupervisorConnectRegistersManagedRuntime(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true})
	hub := dial(t, base)
	sup := newFakeSupervisor(t, srv, hub, supHello("sup-1"), ackAll)

	// Connected, but no state pushed yet.
	if code, _, body := get(t, base+"/api/v1/supervisors/sup-1/runtime"); code != http.StatusNotFound || field(t, body, "error") != "no-state" {
		t.Fatalf("runtime before state = %d %s, want 404 no-state", code, body)
	}
	if code, _, body := get(t, base+"/api/v1/supervisors"); code != http.StatusOK ||
		field(t, body, "supervisors", 0, "supervisorId") != "sup-1" ||
		field(t, body, "supervisors", 0, "managedRuntime") != true ||
		field(t, body, "supervisors", 0, "status") != "SUPERVISOR_STATUS_LIVE" {
		t.Fatalf("supervisors = %d %s, want live managed sup-1", code, body)
	}

	sup.pushState(runtimeState(52400))
	waitFor(t, func() bool { _, err := srv.reg.SupervisorRuntime("sup-1"); return err == nil })
	code, _, body := get(t, base+"/api/v1/supervisors/sup-1/runtime")
	if code != http.StatusOK || field(t, body, "supervisorId") != "sup-1" || field(t, body, "context", "estimatedTokens") != float64(52400) {
		t.Fatalf("runtime = %d %s", code, body)
	}
	_, _, body = get(t, base+"/api/v1/supervisors")
	if field(t, body, "supervisors", 0, "contextTokens") != float64(52400) ||
		field(t, body, "supervisors", 0, "contextHighTokens") != float64(70000) ||
		field(t, body, "supervisors", 0, "pendingApprovals") != float64(1) ||
		field(t, body, "supervisors", 0, "inFlightSubagents") != float64(2) {
		t.Fatalf("summary counts = %s", body)
	}

	// Dropping the stream makes the supervisor offline; its state is kept.
	sup.Close()
	waitFor(t, func() bool { return !srv.svc.supervisorConnected("sup-1") })
	if code, _, body := get(t, base+"/api/v1/supervisors/sup-1/runtime"); code != http.StatusConflict || field(t, body, "error") != "supervisor-offline" {
		t.Fatalf("runtime offline = %d %s, want 409 supervisor-offline", code, body)
	}
	if _, _, body := get(t, base+"/api/v1/supervisors"); field(t, body, "supervisors", 0, "managedRuntime") != false {
		t.Fatalf("supervisors after disconnect = %s, want managedRuntime false", body)
	}
	if code, _, body := get(t, base+"/api/v1/supervisors/nope/runtime"); code != http.StatusNotFound || field(t, body, "error") != "supervisor-not-found" {
		t.Fatalf("unknown runtime = %d %s", code, body)
	}
}

func TestSupervisorConnectRejectsBadHello(t *testing.T) {
	_, base := startServer(t, Options{AllowUnauthenticated: true})
	hub := dial(t, base)
	for name, first := range map[string]*hubpb.SupervisorConnectRequest{
		"heartbeat first": {Body: &hubpb.SupervisorConnectRequest_Heartbeat{Heartbeat: &hubpb.Heartbeat{}}},
		"no supervisor":   {Body: &hubpb.SupervisorConnectRequest_Hello{Hello: &hubpb.SupervisorHello{Host: "box-a"}}},
		"unknown session": {Body: &hubpb.SupervisorConnectRequest_Hello{Hello: &hubpb.SupervisorHello{SupervisorId: "s", ClientId: "x", SessionId: "y"}}},
	} {
		stream, err := hub.SupervisorConnect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if err := stream.Send(first); err != nil {
			t.Fatal(err)
		}
		_, err = stream.Recv()
		if c := status.Code(err); c != codes.InvalidArgument && c != codes.NotFound {
			t.Fatalf("%s: Recv err = %v, want InvalidArgument or NotFound", name, err)
		}
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Hub self-release control action and deploy blast-radius approval cards
func TestSupervisorRoutesRelayCommands(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true})
	hub := dial(t, base)
	sup := newFakeSupervisor(t, srv, hub, supHello("sup-1"), func(cmd *hubpb.SupervisorCommand) *hubpb.SupervisorReply {
		if cmd.GetControl().GetAction() == hubpb.SupervisorControlAction_SUPERVISOR_CONTROL_ACTION_RECYCLE {
			return &hubpb.SupervisorReply{Result: &hubpb.SupervisorReply_Error{Error: &hubpb.ReplyError{Code: hubpb.ErrorCode_ERROR_CODE_REFUSED, Message: "recycle deferred"}}}
		}
		return ackAll(cmd)
	})

	if code, body := post(t, base+"/api/v1/supervisors/sup-1/messages", `{"text":"status please"}`); code != http.StatusNoContent {
		t.Fatalf("messages = %d %s, want 204", code, body)
	}
	if got := recv(t, sup.commands).GetMessage().GetText(); got != "status please" {
		t.Fatalf("relayed message = %q", got)
	}

	if code, body := post(t, base+"/api/v1/supervisors/sup-1/approvals/apr-1", `{"verdict":"SUPERVISOR_APPROVAL_VERDICT_APPROVED","note":"go"}`); code != http.StatusNoContent {
		t.Fatalf("approvals = %d %s, want 204", code, body)
	}
	ap := recv(t, sup.commands).GetApproval()
	if ap.GetApprovalId() != "apr-1" || ap.GetVerdict() != hubpb.SupervisorApprovalVerdict_SUPERVISOR_APPROVAL_VERDICT_APPROVED || ap.GetNote() != "go" {
		t.Fatalf("relayed approval = %v", ap)
	}

	for body, want := range map[string]hubpb.SupervisorControlAction{
		`{"action":"trim"}`:                           hubpb.SupervisorControlAction_SUPERVISOR_CONTROL_ACTION_TRIM,
		`{"action":"SUPERVISOR_CONTROL_ACTION_WAKE"}`: hubpb.SupervisorControlAction_SUPERVISOR_CONTROL_ACTION_WAKE,
		`{"action":"self_release"}`:                   hubpb.SupervisorControlAction_SUPERVISOR_CONTROL_ACTION_SELF_RELEASE,
	} {
		if code, resp := post(t, base+"/api/v1/supervisors/sup-1/control", body); code != http.StatusNoContent {
			t.Fatalf("control %s = %d %s, want 204", body, code, resp)
		}
		if got := recv(t, sup.commands).GetControl().GetAction(); got != want {
			t.Fatalf("control %s relayed %v, want %v", body, got, want)
		}
	}

	// A runtime refusal maps one to one.
	if code, body := post(t, base+"/api/v1/supervisors/sup-1/control", `{"action":"recycle"}`); code != http.StatusConflict || field(t, body, "error") != "refused" || field(t, body, "message") != "recycle deferred" {
		t.Fatalf("refused control = %d %s, want 409 refused", code, body)
	}
	<-sup.commands

	// Validation happens before relaying.
	for _, c := range []struct{ path, body string }{
		{"messages", `{"text":"  "}`},
		{"approvals/apr-1", `{}`},
		{"control", `{"action":"explode"}`},
		{"control", `{"action":"SUPERVISOR_CONTROL_ACTION_UNSPECIFIED"}`},
	} {
		if code, body := post(t, base+"/api/v1/supervisors/sup-1/"+c.path, c.body); code != http.StatusBadRequest {
			t.Fatalf("POST %s %s = %d %s, want 400", c.path, c.body, code, body)
		}
	}
}

func TestSupervisorRoutesMapOfflineUnknownAndTimeout(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true, RelayTimeout: 100 * time.Millisecond})
	hub := dial(t, base)

	if code, body := post(t, base+"/api/v1/supervisors/ghost/messages", `{"text":"hi"}`); code != http.StatusNotFound || field(t, body, "error") != "supervisor-not-found" {
		t.Fatalf("unknown supervisor = %d %s, want 404 supervisor-not-found", code, body)
	}

	// Known through a legacy heartbeat but never connected: offline.
	if code, body := post(t, base+"/api/v1/supervisors/heartbeat", `{"supervisorId":"legacy","host":"box-b"}`); code != http.StatusOK {
		t.Fatalf("legacy heartbeat = %d %s", code, body)
	}
	if code, body := post(t, base+"/api/v1/supervisors/legacy/messages", `{"text":"hi"}`); code != http.StatusConflict || field(t, body, "error") != "supervisor-offline" {
		t.Fatalf("legacy supervisor = %d %s, want 409 supervisor-offline", code, body)
	}
	if _, _, body := get(t, base+"/api/v1/supervisors"); field(t, body, "supervisors", 0, "managedRuntime") != false {
		t.Fatalf("legacy supervisor reported managed: %s", body)
	}

	// A connected supervisor that never replies times out.
	newFakeSupervisor(t, srv, hub, supHello("mute"), func(*hubpb.SupervisorCommand) *hubpb.SupervisorReply { return nil })
	if code, body := post(t, base+"/api/v1/supervisors/mute/messages", `{"text":"hi"}`); code != http.StatusGatewayTimeout || field(t, body, "error") != "client-timeout" {
		t.Fatalf("mute supervisor = %d %s, want 504", code, body)
	}
}

func TestSupervisorEventsStream(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true})
	hub := dial(t, base)
	if code, _, body := get(t, base+"/api/v1/supervisors/sup-1/events"); code != http.StatusNotFound || field(t, body, "error") != "supervisor-not-found" {
		t.Fatalf("events for unknown supervisor = %d %s, want 404", code, body)
	}
	sup := newFakeSupervisor(t, srv, hub, supHello("sup-1"), ackAll)
	sup.pushState(runtimeState(100))
	waitFor(t, func() bool { _, err := srv.reg.SupervisorRuntime("sup-1"); return err == nil })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+"/api/v1/supervisors/sup-1/events", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if ct := resp.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("Content-Type = %q", ct)
	}
	events := sseReader{bufio.NewScanner(resp.Body)}
	if ev, data := events.next(t); ev != "snapshot" || field(t, data, "context", "estimatedTokens") != float64(100) {
		t.Fatalf("first event = %s %s, want snapshot", ev, data)
	}

	sup.pushEvent(&hubpb.SupervisorEvent{Kind: hubpb.SupervisorEventKind_SUPERVISOR_EVENT_KIND_CHAT_DELTA, Text: "hello"})
	if ev, data := events.next(t); ev != "event" || field(t, data, "kind") != "SUPERVISOR_EVENT_KIND_CHAT_DELTA" || field(t, data, "text") != "hello" {
		t.Fatalf("live event = %s %s", ev, data)
	}
	sup.pushState(runtimeState(200))
	if ev, data := events.next(t); ev != "snapshot" || field(t, data, "context", "estimatedTokens") != float64(200) {
		t.Fatalf("state push = %s %s, want snapshot", ev, data)
	}

	// Forgetting the supervisor ends the stream.
	if err := srv.reg.RemoveSupervisor("sup-1"); err != nil {
		t.Fatal(err)
	}
	if events.sc.Scan() {
		t.Fatalf("stream still open after supervisor removal: %q", events.sc.Text())
	}
}

func TestSupervisorReconnectReplacesStream(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true})
	hub := dial(t, base)
	first := newFakeSupervisor(t, srv, hub, supHello("sup-1"), ackAll)
	second := newFakeSupervisor(t, srv, hub, supHello("sup-1"), ackAll)
	if err := recv(t, first.ended); status.Code(err) != codes.Aborted {
		t.Fatalf("old stream ended with %v, want Aborted", err)
	}
	// The replaced stream's teardown must not mark the new one offline.
	if code, body := post(t, base+"/api/v1/supervisors/sup-1/messages", `{"text":"hi"}`); code != http.StatusNoContent {
		t.Fatalf("message after reconnect = %d %s, want 204", code, body)
	}
	recv(t, second.commands)
}

func TestSupervisorConnectEnforcesBearerAuth(t *testing.T) {
	srv, base := startServer(t, Options{AuthToken: testToken})
	cc, err := grpc.NewClient(base[len("http://"):], grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cc.Close() })
	hub := hubpb.NewHubServiceClient(cc)

	// No bearer is refused; the bearer admits the stream.
	stream, err := hub.SupervisorConnect(context.Background())
	if err == nil {
		_ = stream.Send(&hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_Hello{Hello: supHello("sup-1")}})
		_, err = stream.Recv()
	}
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("SupervisorConnect without bearer = %v, want Unauthenticated", err)
	}
	ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+testToken)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stream, err = hub.SupervisorConnect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&hubpb.SupervisorConnectRequest{Body: &hubpb.SupervisorConnectRequest_Hello{Hello: supHello("sup-1")}}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return srv.svc.supervisorConnected("sup-1") })
}

func TestLegacySupervisorHeartbeatKeepsManagedFlag(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true})
	hub := dial(t, base)
	newFakeSupervisor(t, srv, hub, supHello("sup-1"), ackAll)
	code, body := post(t, base+"/api/v1/supervisors/heartbeat", `{"supervisorId":"sup-1","host":"box-a","statusText":"hb"}`)
	if code != http.StatusOK || field(t, body, "statusText") != "hb" || field(t, body, "managedRuntime") != true {
		t.Fatalf("legacy heartbeat on managed supervisor = %d %s", code, body)
	}
	if !strings.Contains(body, "SUPERVISOR_STATUS_LIVE") {
		t.Fatalf("heartbeat body = %s", body)
	}
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Hub UI excludes `triaging` escalations from operator attention badges
func TestSupervisorEscalationsCountAndResolveRoute(t *testing.T) {
	srv, base := startServer(t, Options{AllowUnauthenticated: true})
	hub := dial(t, base)
	sup := newFakeSupervisor(t, srv, hub, supHello("sup-1"), func(cmd *hubpb.SupervisorCommand) *hubpb.SupervisorReply {
		if cmd.GetEscalation().GetEscalationId() == "esc-gone" ||
			cmd.GetEscalationAnswer().GetEscalationId() == "esc-gone" ||
			cmd.GetEscalationPark().GetEscalationId() == "esc-gone" ||
			cmd.GetEscalationUnpark().GetEscalationId() == "esc-gone" {
			return &hubpb.SupervisorReply{Result: &hubpb.SupervisorReply_Error{Error: &hubpb.ReplyError{Code: hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, Message: "unknown escalation"}}}
		}
		return ackAll(cmd)
	})

	st := runtimeState(1000)
	st.Escalations = []*hubpb.SupervisorEscalation{
		{Id: "esc-a", DedupKey: "k1", Flow: "unblock", Kind: "non-transient-exhaustion", Summary: "one", SuggestedAction: "clear-exhausted", ClientId: "c1", RunId: "r1", CreatedAt: "2026-05-01T12:00:00Z", Disposition: "needs_decision"},
		{Id: "esc-b", DedupKey: "k2", Kind: "scope-fork", Summary: "two"}, // legacy empty disposition counts as active
		{Id: "esc-p", DedupKey: "k3", Kind: "waiting", Summary: "deferred", Disposition: "parked", ParkedReason: "waiting on vendor", ResumeCondition: "vendor ticket closed", ParkedAt: "2026-05-01T13:00:00Z"},
		{Id: "esc-t", DedupKey: "k4", Kind: "epic-wedged", Summary: "being verified", Disposition: "triaging"}, // hidden from the operator count
	}
	sup.pushState(st)
	waitFor(t, func() bool { _, err := srv.reg.SupervisorRuntime("sup-1"); return err == nil })

	if _, _, body := get(t, base+"/api/v1/supervisors"); field(t, body, "supervisors", 0, "openEscalations") != float64(2) ||
		field(t, body, "supervisors", 0, "parkedEscalations") != float64(1) || field(t, body, "supervisors", 0, "triagingEscalations") != float64(1) {
		t.Fatalf("supervisors = %s, want openEscalations 2, parkedEscalations 1 and triagingEscalations 1", body)
	}
	url := base + "/api/v1/supervisors/sup-1/escalations/"
	if code, body := post(t, url+"esc-a/resolve", ``); code != http.StatusNoContent {
		t.Fatalf("resolve = %d %s, want 204", code, body)
	}
	if got := recv(t, sup.commands).GetEscalation().GetEscalationId(); got != "esc-a" {
		t.Fatalf("relayed escalation id = %q", got)
	}
	if code, body := post(t, url+"esc-gone/resolve", ``); code != http.StatusNotFound || field(t, body, "error") != "not-found" {
		t.Fatalf("unknown escalation = %d %s, want 404", code, body)
	}
	<-sup.commands
	for _, id := range []string{"%20%20", strings.Repeat("x", 129)} {
		if code, body := post(t, url+id+"/resolve", ``); code != http.StatusBadRequest {
			t.Fatalf("resolve id %q = %d %s, want 400", id, code, body)
		}
	}

	// Park with JSON body.
	if code, body := post(t, url+"esc-a/park", `{"reason":"blocked upstream","resumeCondition":"PR #42 merged"}`); code != http.StatusNoContent {
		t.Fatalf("park with body = %d %s, want 204", code, body)
	}
	pk := recv(t, sup.commands).GetEscalationPark()
	if pk.GetEscalationId() != "esc-a" || pk.GetReason() != "blocked upstream" || pk.GetResumeCondition() != "PR #42 merged" {
		t.Fatalf("relayed park = %v", pk)
	}

	// Park with empty body.
	if code, body := post(t, url+"esc-b/park", ``); code != http.StatusNoContent {
		t.Fatalf("park empty body = %d %s, want 204", code, body)
	}
	pk = recv(t, sup.commands).GetEscalationPark()
	if pk.GetEscalationId() != "esc-b" || pk.GetReason() != "" || pk.GetResumeCondition() != "" {
		t.Fatalf("relayed empty park = %v", pk)
	}

	// Park 404, 400 (bad id / bad JSON), 413 (oversized reason / resumeCondition).
	if code, body := post(t, url+"esc-gone/park", `{"reason":"later"}`); code != http.StatusNotFound || field(t, body, "error") != "not-found" {
		t.Fatalf("park unknown = %d %s, want 404", code, body)
	}
	<-sup.commands
	for _, id := range []string{"%20%20", strings.Repeat("x", 129)} {
		if code, body := post(t, url+id+"/park", ``); code != http.StatusBadRequest {
			t.Fatalf("park id %q = %d %s, want 400", id, code, body)
		}
	}
	if code, body := post(t, url+"esc-a/park", `{not-json`); code != http.StatusBadRequest || field(t, body, "error") != "bad-request" {
		t.Fatalf("park bad JSON = %d %s, want 400", code, body)
	}
	oversized := strings.Repeat("a", maxSupervisorTextBytes+1)
	if code, body := post(t, url+"esc-a/park", `{"reason":"`+oversized+`"}`); code != http.StatusRequestEntityTooLarge || field(t, body, "error") != "too-large" {
		t.Fatalf("park oversized reason = %d %s, want 413 too-large", code, body)
	}
	if code, body := post(t, url+"esc-a/park", `{"resumeCondition":"`+oversized+`"}`); code != http.StatusRequestEntityTooLarge || field(t, body, "error") != "too-large" {
		t.Fatalf("park oversized resumeCondition = %d %s, want 413 too-large", code, body)
	}

	// Answer 204 relays the text; 404, 400 (bad id, blank text, bad JSON),
	// 413 (oversized text).
	if code, body := post(t, url+"esc-a/answer", `{"text":"I reboot it myself"}`); code != http.StatusNoContent {
		t.Fatalf("answer = %d %s, want 204", code, body)
	}
	if an := recv(t, sup.commands).GetEscalationAnswer(); an.GetEscalationId() != "esc-a" || an.GetText() != "I reboot it myself" {
		t.Fatalf("relayed answer = %v", an)
	}
	if code, body := post(t, url+"esc-gone/answer", `{"text":"later"}`); code != http.StatusNotFound || field(t, body, "error") != "not-found" {
		t.Fatalf("answer unknown = %d %s, want 404", code, body)
	}
	<-sup.commands
	for _, tc := range []struct{ id, body string }{
		{"%20%20", `{"text":"x"}`}, {strings.Repeat("x", 129), `{"text":"x"}`}, {"esc-a", `{"text":"  "}`}, {"esc-a", ``}, {"esc-a", `{not-json`},
	} {
		if code, body := post(t, url+tc.id+"/answer", tc.body); code != http.StatusBadRequest {
			t.Fatalf("answer %q %q = %d %s, want 400", tc.id, tc.body, code, body)
		}
	}
	if code, body := post(t, url+"esc-a/answer", `{"text":"`+strings.Repeat("a", maxEscalationAnswerBytes+1)+`"}`); code != http.StatusRequestEntityTooLarge || field(t, body, "error") != "too-large" {
		t.Fatalf("answer oversized = %d %s, want 413 too-large", code, body)
	}

	// Unpark 204, 404, 400.
	if code, body := post(t, url+"esc-p/unpark", ``); code != http.StatusNoContent {
		t.Fatalf("unpark = %d %s, want 204", code, body)
	}
	if got := recv(t, sup.commands).GetEscalationUnpark().GetEscalationId(); got != "esc-p" {
		t.Fatalf("relayed unpark id = %q", got)
	}
	if code, body := post(t, url+"esc-gone/unpark", ``); code != http.StatusNotFound || field(t, body, "error") != "not-found" {
		t.Fatalf("unpark unknown = %d %s, want 404", code, body)
	}
	<-sup.commands
	for _, id := range []string{"%20%20", strings.Repeat("x", 129)} {
		if code, body := post(t, url+id+"/unpark", ``); code != http.StatusBadRequest {
			t.Fatalf("unpark id %q = %d %s, want 400", id, code, body)
		}
	}
}

func TestSupervisorConnectTriggersOnSupervisorConnect(t *testing.T) {
	connected := make(chan struct{}, 1)
	srv, base := startServer(t, Options{AllowUnauthenticated: true, OnSupervisorConnect: func(context.Context) {
		connected <- struct{}{}
	}})
	hub := dial(t, base)
	newFakeSupervisor(t, srv, hub, supHello("sup-replay"), ackAll)
	select {
	case <-connected:
	case <-time.After(5 * time.Second):
		t.Fatal("OnSupervisorConnect not called after SupervisorConnect")
	}
}

// TestNewWorkerQuestionPushesARepoScopedWake: a question that newly appears
// in a worker's state is pushed at once as an actionable worker-question wake
// to the supervisors whose token covers the worker's repository, once per
// question, with its text secret-scrubbed.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Immediate worker question push and two-phase `triaging` lifecycle
func TestNewWorkerQuestionPushesARepoScopedWake(t *testing.T) {
	st := openTestStore(t)
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st})
	connect := func(tok string) hubpb.HubServiceClient {
		hub, closeHub, err := dialAs(base, tok)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeHub)
		return hub
	}
	noReply := func(*hubpb.SupervisorCommand) *hubpb.SupervisorReply { return nil }
	supA := newFakeSupervisor(t, srv, connect(mint(t, st, "sup-a", RoleSupervisor, "org/repo-a")), supHello("sup-a"), noReply)
	newFakeSupervisor(t, srv, connect(mint(t, st, "sup-b", RoleSupervisor, "org/repo-b")), supHello("sup-b"), noReply)
	worker := newFakeClient(t, srv, connect(testToken), registerFor("org/repo-a"), func(*hubpb.Request) *hubpb.Reply { return nil })

	q1 := &hubpb.QuestionView{Run: "r1", QuestionId: "q1", Question: "Is token=hvs.ABCDEFGHIJKLMN still valid?", AskedBy: "worker", Options: []string{"yes", "no"}}
	fleet := &hubpb.FleetView{InProgress: []*hubpb.RunView{{Run: "r1", Bead: "b1"}}, Questions: []*hubpb.QuestionView{q1}}
	worker.pushState(&hubpb.RepoState{Board: &hubpb.BoardView{Fleet: fleet}})
	wake := recv(t, supA.commands).GetWake()
	if wake.GetFlow() != "question" || wake.GetKind() != "worker-question" || wake.GetTarget() != "q1" ||
		field(t, wake.GetDetailsJson(), "severity") != "actionable" || field(t, wake.GetDetailsJson(), "bead") != "b1" ||
		field(t, wake.GetDetailsJson(), "client_id") != worker.id() || field(t, wake.GetDetailsJson(), "repo_name") != "org/repo-a" ||
		field(t, wake.GetDetailsJson(), "admin_only") != false {
		t.Fatalf("pushed wake = %v, want an actionable worker-question for q1 of run r1 (bead b1, admin_only=false)", wake)
	}
	if strings.Contains(wake.GetSummary()+wake.GetDetailsJson(), "hvs.ABCDEFGHIJKLMN") {
		t.Fatalf("pushed wake leaks the token: %v", wake)
	}

	// A re-pushed question is not pushed again; only the new one is (including admin_only).
	fleet.Questions = append(fleet.Questions, &hubpb.QuestionView{Run: "r1", QuestionId: "q2", Question: "Proceed?", AdminOnly: true})
	worker.pushState(&hubpb.RepoState{Board: &hubpb.BoardView{Fleet: fleet}})
	wake2 := recv(t, supA.commands).GetWake()
	if wake2.GetTarget() != "q2" || field(t, wake2.GetDetailsJson(), "admin_only") != true {
		t.Fatalf("second push woke %v, want q2 with admin_only=true", wake2)
	}

	// The repo-scoped helper reaches only the supervisor covering the
	// repository, and an unknown repository no repo-scoped supervisor.
	ctx := context.Background()
	if n, err := srv.SendSupervisorWakeForRepo(ctx, "org/repo-b", &hubpb.SupervisorWake{Flow: "question"}); err != nil || n != 1 {
		t.Fatalf("wake for org/repo-b reached %d (%v), want 1 (sup-b only)", n, err)
	}
	if n, err := srv.SendSupervisorWakeForRepo(ctx, "", &hubpb.SupervisorWake{Flow: "question"}); err == nil {
		t.Fatalf("wake for an unknown repository reached %d repo-scoped supervisors, want none", n)
	}
}

func TestSupervisorConnectFlushesHeadersBeforeAnyMessage(t *testing.T) {
	st := openTestStore(t)
	_, base := startServer(t, Options{AuthToken: testToken, Store: st})
	hub, closeHub, err := dialAs(base, testToken)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeHub)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	stream, err := hub.SupervisorConnect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := stream.Send(&hubpb.SupervisorConnectRequest{
		Body: &hubpb.SupervisorConnectRequest_Hello{Hello: supHello("sup-header-check")},
	}); err != nil {
		t.Fatal(err)
	}
	md, err := stream.Header()
	if err != nil || md == nil || ctx.Err() != nil {
		t.Fatalf("stream.Header() before any server message = (%v, %v), ctx.Err() = %v; want non-nil metadata and nil error", md, err, ctx.Err())
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestNewWorkerQuestionRepoNameFallbackAndWarnLog(t *testing.T) {
	st := openTestStore(t)
	if err := st.UpsertRepo(context.Background(), hubstore.Repo{
		HubRepoID: "repo-key-a", RepoName: "org/repo-a", DefaultBranch: "main",
	}); err != nil {
		t.Fatal(err)
	}
	var warnBuf syncBuffer
	log := slog.New(slog.NewTextHandler(&warnBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))
	srv, base := startServer(t, Options{AuthToken: testToken, Store: st, Log: log})
	connect := func(tok string) hubpb.HubServiceClient {
		hub, closeHub, err := dialAs(base, tok)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(closeHub)
		return hub
	}
	noReply := func(*hubpb.SupervisorCommand) *hubpb.SupervisorReply { return nil }
	supA := newFakeSupervisor(t, srv, connect(mint(t, st, "sup-a", RoleSupervisor, "org/repo-a")), supHello("sup-a"), noReply)
	newFakeSupervisor(t, srv, connect(mint(t, st, "sup-b", RoleSupervisor, "org/repo-b")), supHello("sup-b"), noReply)

	// Worker registers with empty RepoName; its RepoKey resolves to org/repo-a via Store.
	regA := registerFor("")
	regA.RepoKey = "repo-key-a"
	workerA := newFakeClient(t, srv, connect(testToken), regA, func(*hubpb.Request) *hubpb.Reply { return nil })
	fleetA := &hubpb.FleetView{
		InProgress: []*hubpb.RunView{{Run: "r1", Bead: "b1"}},
		Questions:  []*hubpb.QuestionView{{Run: "r1", QuestionId: "q-fallback", Question: "Proceed with release?"}},
	}
	workerA.pushState(&hubpb.RepoState{Board: &hubpb.BoardView{Fleet: fleetA}})
	wake := recv(t, supA.commands).GetWake()
	if wake.GetTarget() != "q-fallback" || field(t, wake.GetDetailsJson(), "repo_name") != "org/repo-a" {
		t.Fatalf("pushed wake = %v, want q-fallback with resolved repo_name org/repo-a", wake)
	}

	// A question for a repository with zero matching supervisors is logged at Warn.
	workerC := newFakeClient(t, srv, connect(testToken), registerFor("org/repo-unwatched"), func(*hubpb.Request) *hubpb.Reply { return nil })
	fleetC := &hubpb.FleetView{
		InProgress: []*hubpb.RunView{{Run: "r2", Bead: "b2"}},
		Questions:  []*hubpb.QuestionView{{Run: "r2", QuestionId: "q-dropped", Question: "Anyone listening?"}},
	}
	workerC.pushState(&hubpb.RepoState{Board: &hubpb.BoardView{Fleet: fleetC}})
	waitFor(t, func() bool {
		s := warnBuf.String()
		return strings.Contains(s, "worker question wake not delivered") && strings.Contains(s, "q-dropped")
	})
}
