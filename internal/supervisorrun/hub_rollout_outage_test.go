package supervisorrun

import (
	"context"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

func startStoppableFakeHub(t *testing.T) (*fakeHub, func()) {
	t.Helper()
	h := &fakeHub{
		in:  make(chan *hubpb.SupervisorConnectRequest, 64),
		out: make(chan *hubpb.SupervisorConnectResponse, 16),
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	h.addr = l.Addr().String()
	srv := grpc.NewServer()
	hubpb.RegisterHubServiceServer(srv, h)
	go func() { _ = srv.Serve(l) }()
	stop := func() {
		srv.Stop()
		_ = l.Close()
	}
	t.Cleanup(stop)
	return h, stop
}

// waitForBackoffTimer blocks until clk has a live timer whose duration is not
// hubHealthyAfter, ensuring HubBridge.session has returned, called
// onDisconnected, and entered sleepBackoff.
func waitForBackoffTimer(clk *fakeClock) {
	clk.mu.Lock()
	defer clk.mu.Unlock()
	for {
		for _, tm := range clk.timers {
			if !tm.done && tm.d != hubHealthyAfter {
				return
			}
		}
		clk.cond.Wait()
	}
}

func TestBridgeHubLostDuringSoakEscalatesLocallyAfter10Minutes(t *testing.T) {
	hub, stopHub := startStoppableFakeHub(t)
	store := NewStore(testHome(t))
	clk := newFakeClock()
	feed := NewFeed()
	sink := newFakeSink()
	logs := &logBuf{}

	b, err := NewHubBridge(HubBridgeConfig{
		Address:      hub.addr,
		SupervisorID: "sup-1",
		Host:         "box-a",
		Feed:         feed,
		Dispatcher:   &Dispatcher{Sink: sink, Feed: feed, Store: store},
		Logf:         logs.logf,
		Clock:        clk,
		BackoffMin:   2 * time.Minute,
		BackoffMax:   2 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	})

	nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetHello, "hello")

	// Hub sends a release-soak-check wake over the stream; bridge caches the
	// soaking run locally (both in memory and in runtime-state.json).
	hub.out <- &hubpb.SupervisorConnectResponse{Body: &hubpb.SupervisorConnectResponse_Command{Command: &hubpb.SupervisorCommand{
		RequestId: "w-soak",
		Kind: &hubpb.SupervisorCommand_Wake{Wake: &hubpb.SupervisorWake{
			Flow:        supervisorflows.ReleaseRunFlowName,
			Kind:        wakeKindReleaseSoakCheck,
			HubRepoId:   "tehomio/lotan",
			Target:      "run-42",
			Summary:     "Release run run-42 soak (start)",
			DetailsJson: `{"run_id":"run-42","attempt":1,"trigger":"start","rollout_repo":"tehomio/tevel","rollout_merge_sha":"abcdef1234567890"}`,
		}},
	}}}
	if rep := nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetReply, "wake reply"); rep.GetAck() == nil {
		t.Fatalf("wake reply = %v, want ack", rep)
	}

	// Hub goes down after its rollout.
	stopHub()
	waitForBackoffTimer(clk)

	// 9 minutes down: still below the 10-minute threshold, no local escalation.
	clk.Advance(9 * time.Minute)
	waitForBackoffTimer(clk)
	escStore := NewEscalationStore(store, clk)
	open, err := escStore.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("escalations at 9m = %+v, want none before 10m", open)
	}

	// Cross 10 minutes: local sev1 escalation with exact git revert command.
	clk.Advance(2 * time.Minute)
	waitForBackoffTimer(clk)

	open, err = escStore.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 {
		t.Fatalf("escalations at 11m = %+v, want 1 local escalation", open)
	}
	got := open[0]
	if got.Flow != supervisorflows.ReleaseRunFlowName || got.Kind != EscalationKindHubLostDuringRollout {
		t.Fatalf("escalation flow/kind = %q/%q, want %q/%q", got.Flow, got.Kind, supervisorflows.ReleaseRunFlowName, EscalationKindHubLostDuringRollout)
	}
	if got.Repo != "tehomio/lotan" || got.Target != "run-42" || got.RunID != "run-42" {
		t.Fatalf("escalation target/repo/run = %q/%q/%q", got.Target, got.Repo, got.RunID)
	}
	if got.Severity != supervisorflows.Sev1 || got.EffectiveDisposition() != EscalationDispositionNeedsDecision {
		t.Fatalf("escalation severity/disposition = %q/%q, want sev1/needs_decision", got.Severity, got.EffectiveDisposition())
	}
	wantCmd := "git revert --no-edit -m 1 abcdef1234567890"
	if !strings.Contains(got.Recommendation, wantCmd) || !strings.Contains(got.Recommendation, "tehomio/tevel") {
		t.Fatalf("recommendation = %q, want %q and tehomio/tevel", got.Recommendation, wantCmd)
	}

	// Staying down for another 20 minutes must not spam logs or re-escalate.
	firstUpdated := got.UpdatedAt
	clk.Advance(20 * time.Minute)
	waitForBackoffTimer(clk)

	open, err = escStore.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 1 || !open[0].UpdatedAt.Equal(firstUpdated) {
		t.Fatalf("after 20m more outage: escalations = %+v (firstUpdated=%v), want no repeat escalation", open, firstUpdated)
	}
	if n := strings.Count(logs.text(), EscalationKindHubLostDuringRollout); n != 1 {
		t.Fatalf("log occurrences of %s = %d, want 1; logs:\n%s", EscalationKindHubLostDuringRollout, n, logs.text())
	}
}

func TestHubRolloutOutageOncePerOutageAndResetOnReconnect(t *testing.T) {
	store := NewStore(testHome(t))
	clk := newFakeClock()
	feed := NewFeed()
	logs := &logBuf{}
	b, err := NewHubBridge(HubBridgeConfig{
		Address:      "127.0.0.1:9443",
		SupervisorID: "sup-1",
		Feed:         feed,
		Dispatcher:   &Dispatcher{Sink: newFakeSink(), Feed: feed, Store: store},
		Logf:         logs.logf,
		Clock:        clk,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	b.ObserveReleaseRun(ReleaseRunSnapshot{
		RunID:           "run-99",
		Repo:            "tehomio/lotan",
		State:           string(releasecontrol.StateRollingOut),
		Attempt:         1,
		RolloutRepo:     "tehomio/tevel",
		RolloutMergeSHA: "1234567890abcdef",
	})

	// Brief outage (< 10m) followed by reconnect must not escalate and must reset the timer.
	b.onDisconnected(ctx)
	clk.Advance(8 * time.Minute)
	b.onDisconnected(ctx)
	b.onConnected()

	escStore := NewEscalationStore(store, clk)
	if open, err := escStore.List(ctx); err != nil || len(open) != 0 {
		t.Fatalf("after 8m outage + reconnect: escalations = %+v, err=%v; want none", open, err)
	}

	// Outage #1: 9m59s -> none; 10m -> escalates once; 25m -> still once.
	b.onDisconnected(ctx)
	clk.Advance(10*time.Minute - time.Second)
	b.onDisconnected(ctx)
	if open, err := escStore.List(ctx); err != nil || len(open) != 0 {
		t.Fatalf("at 9m59s: escalations = %+v, err=%v; want none", open, err)
	}

	clk.Advance(time.Second)
	b.onDisconnected(ctx)
	open, err := escStore.List(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("at 10m: escalations = %+v, err=%v; want 1", open, err)
	}
	if !strings.Contains(open[0].Recommendation, "git revert --no-edit -m 1 1234567890abcdef") {
		t.Fatalf("recommendation = %q, want git revert command", open[0].Recommendation)
	}

	clk.Advance(15 * time.Minute)
	b.onDisconnected(ctx)
	if n := strings.Count(logs.text(), EscalationKindHubLostDuringRollout); n != 1 {
		t.Fatalf("during same outage: log count = %d, want 1", n)
	}

	// Operator resolves the escalation after hub reconnects.
	b.onConnected()
	if _, err := escStore.Resolve(ctx, open[0].ID, "hub recovered", true); err != nil {
		t.Fatal(err)
	}

	// Outage #2 after reconnect: 10m later must escalate again.
	b.onDisconnected(ctx)
	clk.Advance(10 * time.Minute)
	b.onDisconnected(ctx)
	open, err = escStore.List(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("second outage at 10m: escalations = %+v, err=%v; want 1", open, err)
	}
	if n := strings.Count(logs.text(), EscalationKindHubLostDuringRollout); n != 2 {
		t.Fatalf("after second outage: log count = %d, want 2", n)
	}
}

func TestHubRolloutOutageIgnoresNonRolloutStates(t *testing.T) {
	states := []string{
		"",
		string(releasecontrol.StatePreparing),
		string(releasecontrol.StateMerging),
		string(releasecontrol.StateQualifying),
		string(releasecontrol.StateNeedsHuman),
		string(releasecontrol.StateRollingBack),
		string(releasecontrol.StateReleased),
		string(releasecontrol.StateCancelled),
	}
	for _, state := range states {
		t.Run("state="+state, func(t *testing.T) {
			store := NewStore(testHome(t))
			clk := newFakeClock()
			feed := NewFeed()
			b, err := NewHubBridge(HubBridgeConfig{
				Address:      "127.0.0.1:9443",
				SupervisorID: "sup-1",
				Feed:         feed,
				Dispatcher:   &Dispatcher{Sink: newFakeSink(), Feed: feed, Store: store},
				Clock:        clk,
			})
			if err != nil {
				t.Fatal(err)
			}
			if state != "" {
				b.ObserveReleaseRun(ReleaseRunSnapshot{RunID: "run-1", Repo: "tehomio/lotan", State: state})
			}
			ctx := context.Background()
			b.onDisconnected(ctx)
			clk.Advance(15 * time.Minute)
			b.onDisconnected(ctx)
			if open, err := NewEscalationStore(store, clk).List(ctx); err != nil || len(open) != 0 {
				t.Fatalf("state %q: escalations = %+v, err=%v; want none", state, open, err)
			}
		})
	}
}

func TestHubRolloutOutagePersistsReleaseRunAcrossRestart(t *testing.T) {
	store := NewStore(testHome(t))
	clk := newFakeClock()
	feed := NewFeed()
	b1, err := NewHubBridge(HubBridgeConfig{
		Address:      "127.0.0.1:9443",
		SupervisorID: "sup-1",
		Feed:         feed,
		Dispatcher:   &Dispatcher{Sink: newFakeSink(), Feed: feed, Store: store},
		Clock:        clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	b1.ObserveReleaseRun(ReleaseRunSnapshot{
		RunID:           "run-persist",
		Repo:            "tehomio/lotan",
		State:           string(releasecontrol.StateRollingOut),
		RolloutRepo:     "tehomio/tevel",
		RolloutMergeSHA: "deadbeef12345678",
	})

	// Simulate supervisor restart while the hub is already down: a fresh
	// HubBridge loads the cached release run from runtime-state.json.
	b2, err := NewHubBridge(HubBridgeConfig{
		Address:      "127.0.0.1:9443",
		SupervisorID: "sup-1",
		Feed:         NewFeed(),
		Dispatcher:   &Dispatcher{Sink: newFakeSink(), Feed: NewFeed(), Store: store},
		Clock:        clk,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	b2.onDisconnected(ctx)
	clk.Advance(10 * time.Minute)
	b2.onDisconnected(ctx)

	open, err := NewEscalationStore(store, clk).List(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("after restart: escalations = %+v, err=%v; want 1", open, err)
	}
	if !strings.Contains(open[0].Recommendation, "git revert --no-edit -m 1 deadbeef12345678") {
		t.Fatalf("recommendation = %q, want persisted SHA revert command", open[0].Recommendation)
	}
}
