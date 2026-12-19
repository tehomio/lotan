package supervisorrun

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

type logBuf struct {
	mu    sync.Mutex
	lines []string
}

func (l *logBuf) logf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
}

func (l *logBuf) text() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Join(l.lines, "\n")
}

type bridgeRig struct {
	feed *Feed
	sink *fakeSink
	logs *logBuf
	b    *HubBridge
}

func startBridge(t *testing.T, hub *fakeHub, token string) *bridgeRig {
	t.Helper()
	return startBridgeWithStore(t, hub, token, nil)
}

func startBridgeWithStore(t *testing.T, hub *fakeHub, token string, store *Store) *bridgeRig {
	t.Helper()
	r := &bridgeRig{feed: NewFeed(), sink: newFakeSink(), logs: &logBuf{}}
	b, err := NewHubBridge(HubBridgeConfig{
		Address: hub.addr, Token: func() string { return token }, SupervisorID: "sup-1", Host: "box-a",
		Feed: r.feed, Dispatcher: &Dispatcher{Sink: r.sink, Feed: r.feed, Store: store}, Logf: r.logs.logf,
		BackoffMin: 10 * time.Millisecond, BackoffMax: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	r.b = b
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	})
	return r
}

func nextBody[T comparable](t *testing.T, hub *fakeHub, pick func(*hubpb.SupervisorConnectRequest) T, what string) T {
	var zero T
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case m := <-hub.in:
			if v := pick(m); v != zero {
				return v
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

func TestBridgeConnectsWithBearerTokenAndPushesStateAndEvents(t *testing.T) {
	hub := startFakeHub(t, "s3cret", false)
	r := startBridge(t, hub, "s3cret")
	r.feed.Observe(RuntimeState{SupervisorID: "sup-1", SessionGeneration: 3, Context: ContextMeter{EstimatedTokens: 52400, TrimHighTokens: 70000}})

	hello := nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetHello, "hello")
	if hello.GetSupervisorId() != "sup-1" || hello.GetHost() != "box-a" {
		t.Fatalf("hello = %v", hello)
	}
	st := nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetState, "state")
	if st.GetSessionGeneration() != 3 || st.GetContext().GetEstimatedTokens() != 52400 {
		t.Fatalf("state = %v", st)
	}

	r.feed.OnWake(Wake{Source: "tmp", Summary: "disk high"})
	ev := nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetEvent, "event")
	if ev.GetKind() != hubpb.SupervisorEventKind_SUPERVISOR_EVENT_KIND_WAKE || ev.GetWakeReason() != "[tmp] disk high" {
		t.Fatalf("event = %v", ev)
	}

	hbf := r.b.Heartbeat()
	if err := hbf(context.Background(), time.Now()); err != nil {
		t.Fatal(err)
	}
	nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetHeartbeat, "heartbeat")
}

func TestBridgeRelaysHubCommandsAndReplies(t *testing.T) {
	hub := startFakeHub(t, "", false)
	r := startBridge(t, hub, "")
	nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetHello, "hello")

	command := func(id string, c *hubpb.SupervisorCommand) *hubpb.SupervisorReply {
		c.RequestId = id
		hub.out <- &hubpb.SupervisorConnectResponse{Body: &hubpb.SupervisorConnectResponse_Command{Command: c}}
		return nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetReply, "reply to "+id)
	}
	rep := command("m1", &hubpb.SupervisorCommand{Kind: &hubpb.SupervisorCommand_Message{Message: &hubpb.SupervisorMessage{Text: "hello"}}})
	if rep.GetRequestId() != "m1" || rep.GetAck() == nil {
		t.Fatalf("message reply = %v", rep)
	}
	if in := mustReceive(t, r.sink.got, "message input"); in.Kind != InputMessage || in.Text != "hello" || !in.Steer {
		t.Fatalf("message input = %+v", in)
	}

	rep = command("c1", &hubpb.SupervisorCommand{Kind: &hubpb.SupervisorCommand_Control{Control: &hubpb.SupervisorControl{
		Action: hubpb.SupervisorControlAction_SUPERVISOR_CONTROL_ACTION_RECYCLE}}})
	if rep.GetAck() == nil {
		t.Fatalf("control reply = %v", rep)
	}
	if in := mustReceive(t, r.sink.got, "control input"); in.Kind != InputControl || in.Action != "recycle" {
		t.Fatalf("control input = %+v", in)
	}

	rep = command("c2", &hubpb.SupervisorCommand{Kind: &hubpb.SupervisorCommand_Control{Control: &hubpb.SupervisorControl{}}})
	if rep.GetError().GetCode() != hubpb.ErrorCode_ERROR_CODE_INVALID {
		t.Fatalf("unspecified control reply = %v, want INVALID", rep)
	}
}

func TestBridgeSurvivesHubWithoutSupervisorConnectAndBadToken(t *testing.T) {
	for name, tc := range map[string]struct {
		hub  *fakeHub
		want string
	}{
		"old hub":   {startFakeHub(t, "", true), "does not support managed supervisors"},
		"bad token": {startFakeHub(t, "right", false), "refused the supervisor's credentials"},
	} {
		t.Run(name, func(t *testing.T) {
			r := startBridge(t, tc.hub, "wrong-token-value")
			deadline := time.Now().Add(5 * time.Second)
			for tc.hub.attemptCount() < 2 && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if tc.hub.attemptCount() < 2 {
				t.Fatalf("bridge did not retry: %d attempts", tc.hub.attemptCount())
			}
			logs := r.logs.text()
			if strings.Count(logs, tc.want) != 1 {
				t.Errorf("want %q logged once, logs:\n%s", tc.want, logs)
			}
			if strings.Contains(logs, "wrong-token-value") {
				t.Errorf("token leaked into logs:\n%s", logs)
			}
			// the runner-facing heartbeat sink stays quiet while disconnected
			if err := r.b.Heartbeat()(context.Background(), time.Now()); err != nil {
				t.Errorf("heartbeat while disconnected = %v, want nil", err)
			}
		})
	}
}

func TestRuntimeStateProtoCarriesEscalations(t *testing.T) {
	at := time.Date(2026, 5, 1, 12, 30, 0, 0, time.UTC)
	st := RuntimeState{Escalations: []EscalationRecord{{
		ID: "esc-1", DedupKey: "k", Flow: "unblock", Kind: "non-transient-exhaustion", Repo: "o/r", Target: "run-9",
		Summary: "stuck", Diagnosis: "d", Recommendation: "r", SuggestedAction: "clear-exhausted",
		ClientID: "c1", RunID: "run-9", BeadID: "b-1", Tracked: true, CreatedAt: at, UpdatedAt: at.Add(time.Minute),
	}}}
	got := RuntimeStateProto(st, false).GetEscalations()
	if len(got) != 1 {
		t.Fatalf("escalations = %v", got)
	}
	e := got[0]
	if e.GetId() != "esc-1" || e.GetDedupKey() != "k" || e.GetFlow() != "unblock" || e.GetKind() != "non-transient-exhaustion" ||
		e.GetRepo() != "o/r" || e.GetTarget() != "run-9" || e.GetSummary() != "stuck" || e.GetDiagnosis() != "d" ||
		e.GetRecommendation() != "r" || e.GetSuggestedAction() != "clear-exhausted" || e.GetClientId() != "c1" ||
		e.GetRunId() != "run-9" || e.GetBeadId() != "b-1" {
		t.Fatalf("escalation = %v", e)
	}
	if e.GetCreatedAt() != "2026-05-01T12:30:00Z" || e.GetUpdatedAt() != "2026-05-01T12:31:00Z" {
		t.Fatalf("times = %q %q", e.GetCreatedAt(), e.GetUpdatedAt())
	}
}

func TestBridgeResolvesEscalationCommands(t *testing.T) {
	hub := startFakeHub(t, "", false)
	store := NewStore(testHome(t))
	rec, _, err := NewEscalationStore(store, nil).Record(context.Background(), EscalationFields{Kind: "k", Summary: "s"})
	if err != nil {
		t.Fatal(err)
	}
	r := startBridgeWithStore(t, hub, "", store)
	nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetHello, "hello")

	command := func(id, escalationID string) *hubpb.SupervisorReply {
		hub.out <- &hubpb.SupervisorConnectResponse{Body: &hubpb.SupervisorConnectResponse_Command{Command: &hubpb.SupervisorCommand{
			RequestId: id, Kind: &hubpb.SupervisorCommand_Escalation{Escalation: &hubpb.SupervisorEscalationResolve{EscalationId: escalationID}},
		}}}
		return nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetReply, "reply to "+id)
	}
	if rep := command("e1", rec.ID); rep.GetRequestId() != "e1" || rep.GetAck() == nil {
		t.Fatalf("resolve reply = %v, want ack", rep)
	}
	if open, err := NewEscalationStore(store, nil).List(context.Background()); err != nil || len(open) != 0 {
		t.Fatalf("open after resolve = %v, %v", open, err)
	}
	if rep := command("e2", rec.ID); rep.GetError().GetCode() != hubpb.ErrorCode_ERROR_CODE_NOT_FOUND {
		t.Fatalf("unknown reply = %v, want NOT_FOUND", rep)
	}
	for _, id := range []string{"", "  "} {
		if rep := command("e3", id); rep.GetError().GetCode() != hubpb.ErrorCode_ERROR_CODE_INVALID {
			t.Fatalf("id %q reply = %v, want INVALID", id, rep)
		}
	}
	select {
	case in := <-r.sink.got:
		t.Fatalf("a dismissal sent the runner %+v, want no input", in)
	default:
	}
}

func TestBridgeDeliversServerWakesAsStructuredExceptions(t *testing.T) {
	hub := startFakeHub(t, "", false)
	r := startBridge(t, hub, "")
	nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetHello, "hello")

	for name, tc := range map[string]struct {
		wake *hubpb.SupervisorWake
		want supervisorflows.WakeException // Schema, Flow, Kind, Severity, Repo, Target, Summary, Facts
		code hubpb.ErrorCode
	}{
		"details carry severity and facts": {
			wake: &hubpb.SupervisorWake{
				Flow: "deploy", Kind: "reauth-required", HubRepoId: "hub-1", Target: "lotan-9", Summary: "token expired",
				DetailsJson: `{"severity":"approval","facts":{"adapter":"prod"},"summary":"ignored","kind":"ignored"}`,
			},
			want: supervisorflows.WakeException{
				Schema: supervisorflows.WakeSchema, Flow: "deploy", Kind: "reauth-required", Severity: supervisorflows.WakeApproval,
				Repo: "hub-1", Target: "lotan-9", Summary: "token expired", Facts: map[string]any{"adapter": "prod"},
			},
		},
		"flat details become facts merged under explicit facts": {
			wake: &hubpb.SupervisorWake{
				Flow: "approval", Kind: "approval-decided", Target: "ap-1", Summary: "decided",
				DetailsJson: `{"status":"approved","targetRef":"pr-12","decidedBy":"alice","facts":{"status":"explicit","n":1}}`,
			},
			want: supervisorflows.WakeException{
				Schema: supervisorflows.WakeSchema, Flow: "approval", Kind: "approval-decided", Severity: supervisorflows.WakeEscalate,
				Target: "ap-1", Summary: "decided",
				Facts: map[string]any{"status": "explicit", "n": float64(1), "targetRef": "pr-12", "decidedBy": "alice"},
			},
		},
		"unreadable details leave the typed fields": {
			wake: &hubpb.SupervisorWake{Flow: "release-train", Kind: "held", Summary: "s", DetailsJson: "{not json"},
			want: supervisorflows.WakeException{
				Schema: supervisorflows.WakeSchema, Flow: "release-train", Kind: "held", Severity: supervisorflows.WakeEscalate, Summary: "s",
			},
		},
		"no flow is invalid": {wake: &hubpb.SupervisorWake{Kind: "k"}, code: hubpb.ErrorCode_ERROR_CODE_INVALID},
	} {
		t.Run(name, func(t *testing.T) {
			hub.out <- &hubpb.SupervisorConnectResponse{Body: &hubpb.SupervisorConnectResponse_Command{Command: &hubpb.SupervisorCommand{
				RequestId: "w", Kind: &hubpb.SupervisorCommand_Wake{Wake: tc.wake},
			}}}
			rep := nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetReply, "wake reply")
			if tc.code != 0 {
				if rep.GetError().GetCode() != tc.code {
					t.Fatalf("reply = %v, want code %v", rep, tc.code)
				}
				return
			}
			if rep.GetAck() == nil {
				t.Fatalf("reply = %v, want ack", rep)
			}
			in := mustReceive(t, r.sink.got, "wake input")
			if in.Kind != InputWake || in.Exception == nil {
				t.Fatalf("input = %+v, want a wake with an exception", in)
			}
			got := *in.Exception
			got.DedupKey, got.CreatedAt = "", ""
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("exception = %+v, want %+v", got, tc.want)
			}
		})
	}
}
