package supervisorrun

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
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
	r := &bridgeRig{feed: NewFeed(), sink: newFakeSink(), logs: &logBuf{}}
	b, err := NewHubBridge(HubBridgeConfig{
		Address: hub.addr, Token: func() string { return token }, SupervisorID: "sup-1", Host: "box-a",
		Feed: r.feed, Dispatcher: &Dispatcher{Sink: r.sink, Feed: r.feed}, Logf: r.logs.logf,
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
