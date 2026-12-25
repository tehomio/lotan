package supervisorrun

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

func TestBridgeHubLostDuringSoakEscalatesLocallyAfter10Minutes(t *testing.T) {
	hub := startFakeHub(t, "", false)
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
			DetailsJson: `{"run_id":"run-42","attempt":1,"trigger":"start","rollout_repo":"tehomio/tevel","rollout_pr":3598,"rollout_merge_sha":"abcdef1234567890","rollout_merge_method":"squash"}`,
		}},
	}}}
	if rep := nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetReply, "wake reply"); rep.GetAck() == nil {
		t.Fatalf("wake reply = %v, want ack", rep)
	}

	// Hub goes down after its rollout.
	hub.Stop()
	clk.waitForTimerExcept(hubHealthyAfter)

	// 9 minutes down: still below the 10-minute threshold, no local escalation.
	clk.Advance(9 * time.Minute)
	clk.waitForTimerExcept(hubHealthyAfter)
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
	clk.waitForTimerExcept(hubHealthyAfter)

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
	wantCmd := "git revert --no-edit abcdef1234567890 (in tehomio/tevel PR #3598)"
	if !strings.Contains(got.Recommendation, wantCmd) {
		t.Fatalf("recommendation = %q, want %q", got.Recommendation, wantCmd)
	}

	// Staying down for another 20 minutes must not spam logs or re-escalate.
	firstUpdated := got.UpdatedAt
	clk.Advance(20 * time.Minute)
	clk.waitForTimerExcept(hubHealthyAfter)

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
	// Real Run path: outage #1 escalates, hub recovers and stays healthy for
	// hubHealthyAfter, then outage #2 escalates after a fresh 10 minutes (not
	// immediately).
	hub := startFakeHub(t, "", false)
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
		BackoffMin:   time.Second,
		BackoffMax:   time.Second,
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

	nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetHello, "initial hello")
	hub.out <- &hubpb.SupervisorConnectResponse{Body: &hubpb.SupervisorConnectResponse_Command{Command: &hubpb.SupervisorCommand{
		RequestId: "w-rollout",
		Kind: &hubpb.SupervisorCommand_Wake{Wake: &hubpb.SupervisorWake{
			Flow:        supervisorflows.ReleaseRunFlowName,
			Kind:        wakeKindReleaseState,
			HubRepoId:   "tehomio/lotan",
			Target:      "run-99",
			Summary:     "Release run run-99 state: rolling_out",
			DetailsJson: `{"run_id":"run-99","state":"rolling_out","attempt":1,"rollout_repo":"tehomio/tevel","rollout_merge_sha":"1234567890abcdef"}`,
		}},
	}}}
	if rep := nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetReply, "state wake reply"); rep.GetAck() == nil {
		t.Fatalf("state wake reply = %v, want ack", rep)
	}
	// release-run-state wakes must never be forwarded to the dispatcher/LLM.
	select {
	case in := <-sink.got:
		t.Fatalf("unexpected dispatcher input for release-run-state wake: %+v", in)
	default:
	}

	// Outage #1: take hub down and advance 10m -> escalates once.
	hub.setDown(true)
	clk.waitForTimerExcept(hubHealthyAfter)
	clk.Advance(10 * time.Minute)
	clk.waitForTimerExcept(hubHealthyAfter)

	escStore := NewEscalationStore(store, clk)
	open, err := escStore.List(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("outage #1 at 10m: escalations = %+v, err=%v; want 1", open, err)
	}
	if _, err := escStore.Resolve(ctx, open[0].ID, "hub recovered", true); err != nil {
		t.Fatal(err)
	}

	// Hub comes back and stays healthy for hubHealthyAfter -> resets outage clock.
	beforeHealthy := clk.createdCount(hubHealthyAfter)
	hub.setDown(false)
	clk.Advance(time.Second)
	nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetHello, "reconnect hello")
	clk.waitForCount(hubHealthyAfter, beforeHealthy+2)
	clk.Advance(hubHealthyAfter)

	// Outage #2: take hub down again. At 9m59s must NOT escalate yet; at 10m must escalate.
	hub.setDown(true)
	clk.waitForTimerExcept(hubHealthyAfter)
	clk.Advance(10*time.Minute - time.Second)
	clk.waitForTimerExcept(hubHealthyAfter)
	if open, err := escStore.List(ctx); err != nil || len(open) != 0 {
		t.Fatalf("outage #2 at 9m59s: escalations = %+v, err=%v; want none", open, err)
	}
	clk.Advance(time.Second)
	clk.waitForTimerExcept(hubHealthyAfter)
	open, err = escStore.List(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("outage #2 at 10m: escalations = %+v, err=%v; want 1", open, err)
	}
	if n := strings.Count(logs.text(), EscalationKindHubLostDuringRollout); n != 2 {
		t.Fatalf("after second outage: log count = %d, want 2", n)
	}
}

func TestHubRolloutOutageIgnoresNonRolloutStates(t *testing.T) {
	cases := []struct {
		name      string
		snapshots []ReleaseRunSnapshot
	}{
		{
			name: "rolling_back",
			snapshots: []ReleaseRunSnapshot{
				{RunID: "run-1", Repo: "tehomio/lotan", State: string(releasecontrol.StateRollingBack)},
			},
		},
		{
			name: "rolling_out then released",
			snapshots: []ReleaseRunSnapshot{
				{RunID: "run-1", Repo: "tehomio/lotan", State: string(releasecontrol.StateRollingOut), RolloutRepo: "tehomio/tevel", RolloutMergeSHA: "abcdef1234567890"},
				{RunID: "run-1", Repo: "tehomio/lotan", State: string(releasecontrol.StateReleased)},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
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
			for _, snap := range tc.snapshots {
				b.ObserveReleaseRun(snap)
			}
			ctx := context.Background()
			b.onDisconnected(ctx)
			clk.Advance(15 * time.Minute)
			b.onDisconnected(ctx)
			if open, err := NewEscalationStore(store, clk).List(ctx); err != nil || len(open) != 0 {
				t.Fatalf("%s: escalations = %+v, err=%v; want none", tc.name, open, err)
			}
		})
	}
}

func TestHubRolloutOutageClearsOnSoakEndAndExpiresStaleSnapshots(t *testing.T) {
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
	ctx := context.Background()
	escStore := NewEscalationStore(store, clk)

	// Soak start followed by soak end clears the cached soaking run.
	b.observeReleaseWake(supervisorflows.WakeException{
		Flow:   supervisorflows.ReleaseRunFlowName,
		Kind:   wakeKindReleaseSoakCheck,
		Repo:   "tehomio/lotan",
		Target: "run-soak",
		Facts: map[string]any{
			"run_id":     "run-soak",
			"trigger":    "start",
			"max_end_at": clk.Now().Add(30 * time.Minute).Format(time.RFC3339),
		},
	})
	b.observeReleaseWake(supervisorflows.WakeException{
		Flow:   supervisorflows.ReleaseRunFlowName,
		Kind:   wakeKindReleaseSoakCheck,
		Repo:   "tehomio/lotan",
		Target: "run-soak",
		Facts: map[string]any{
			"run_id":  "run-soak",
			"trigger": "end",
		},
	})
	b.onDisconnected(ctx)
	clk.Advance(15 * time.Minute)
	b.onDisconnected(ctx)
	if open, err := escStore.List(ctx); err != nil || len(open) != 0 {
		t.Fatalf("after soak end: escalations = %+v, err=%v; want none", open, err)
	}
	b.onConnected()

	// A stale snapshot past its bounded expiry window never fires a false sev1.
	b.ObserveReleaseRun(ReleaseRunSnapshot{
		RunID:           "run-stale",
		Repo:            "tehomio/lotan",
		State:           string(releasecontrol.StateRollingOut),
		RolloutRepo:     "tehomio/tevel",
		RolloutMergeSHA: "abcdef1234567890",
	})
	clk.Advance(DefaultReleaseRunSnapshotTTL + time.Minute)
	b.onDisconnected(ctx)
	clk.Advance(15 * time.Minute)
	b.onDisconnected(ctx)
	if open, err := escStore.List(ctx); err != nil || len(open) != 0 {
		t.Fatalf("after snapshot expiry: escalations = %+v, err=%v; want none", open, err)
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

func TestHubRolloutOutageOnlyCountsUnavailableErrors(t *testing.T) {
	// Refused token (Unauthenticated) must NOT count as hub-lost outage.
	hub := startFakeHub(t, "good-token", false)
	store := NewStore(testHome(t))
	clk := newFakeClock()
	feed := NewFeed()
	sink := newFakeSink()
	b, err := NewHubBridge(HubBridgeConfig{
		Address:      hub.addr,
		Token:        func() string { return "wrong-token" },
		SupervisorID: "sup-1",
		Host:         "box-a",
		Feed:         feed,
		Dispatcher:   &Dispatcher{Sink: sink, Feed: feed, Store: store},
		Clock:        clk,
		BackoffMin:   2 * time.Minute,
		BackoffMax:   2 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	b.ObserveReleaseRun(ReleaseRunSnapshot{
		RunID:           "run-auth",
		Repo:            "tehomio/lotan",
		State:           string(releasecontrol.StateSoaking),
		RolloutRepo:     "tehomio/tevel",
		RolloutMergeSHA: "abcdef1234567890",
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	})

	for range 8 {
		clk.waitForTimerExcept(hubHealthyAfter)
		clk.Advance(2 * time.Minute)
	}
	clk.waitForTimerExcept(hubHealthyAfter)

	open, err := NewEscalationStore(store, clk).List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(open) != 0 {
		t.Fatalf("escalations on Unauthenticated errors = %+v, want 0", open)
	}
}

func TestHubRolloutOutageWordingLocalWakeAndResolveOnReconnect(t *testing.T) {
	hub := startFakeHub(t, "", false)
	store := NewStore(testHome(t))
	clk := newFakeClock()
	feed := NewFeed()
	sink := newFakeSink()
	b, err := NewHubBridge(HubBridgeConfig{
		Address:      hub.addr,
		SupervisorID: "sup-1",
		Host:         "box-a",
		Feed:         feed,
		Dispatcher:   &Dispatcher{Sink: sink, Feed: feed, Store: store},
		Clock:        clk,
		BackoffMin:   time.Second,
		BackoffMax:   time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	b.ObserveReleaseRun(ReleaseRunSnapshot{
		RunID:              "run-resolve",
		Repo:               "tehomio/lotan",
		State:              string(releasecontrol.StateSoaking),
		Attempt:            1,
		RolloutRepo:        "tehomio/tevel",
		RolloutPR:          400,
		RolloutMergeSHA:    "1122334455667788",
		RolloutMergeMethod: "squash",
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	})

	nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetHello, "initial hello")
	hub.setDown(true)
	clk.waitForTimerExcept(hubHealthyAfter)
	clk.Advance(10 * time.Minute)
	clk.waitForTimerExcept(hubHealthyAfter)

	escStore := NewEscalationStore(store, clk)
	open, err := escStore.List(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("escalations at 10m = %+v, err=%v; want 1", open, err)
	}
	got := open[0]
	for name, text := range map[string]string{
		"Summary":   got.Summary,
		"Diagnosis": got.Diagnosis,
		"Impact":    got.Impact,
	} {
		if !strings.Contains(strings.ToLower(text), "unreachable from this host") {
			t.Errorf("%s = %q, want wording 'unreachable from this host'", name, text)
		}
	}

	// P2-h: must also send a local wake to Dispatcher.Sink.
	select {
	case in := <-sink.got:
		if in.Kind != InputWake || in.Exception == nil || in.Exception.Kind != EscalationKindHubLostDuringRollout {
			t.Fatalf("local wake input = %+v, want InputWake(%s)", in, EscalationKindHubLostDuringRollout)
		}
	default:
		t.Fatal("expected local wake on Dispatcher.Sink when hub-lost escalation fired")
	}

	// P2-f: reconnecting and staying healthy must automatically resolve the escalation.
	beforeHealthy := clk.createdCount(hubHealthyAfter)
	hub.setDown(false)
	clk.Advance(time.Second)
	nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetHello, "reconnect hello")
	clk.waitForCount(hubHealthyAfter, beforeHealthy+2)
	clk.Advance(hubHealthyAfter)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		open, err = escStore.List(ctx)
		if err == nil && len(open) == 0 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(open) != 0 {
		t.Fatalf("after reconnect: open escalations = %+v, want 0 (resolved on reconnect)", open)
	}
}

func TestMergeReleaseRunCarriesFieldsOnlyForSameAttempt(t *testing.T) {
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

	const attempt1SHA = "aaaa1111bbbb2222"
	attempt1Expires := clk.Now().Add(time.Hour)
	b.ObserveReleaseRun(ReleaseRunSnapshot{
		RunID:              "run-1",
		Repo:               "tehomio/lotan",
		State:              string(releasecontrol.StateRollingOut),
		Attempt:            1,
		RolloutRepo:        "tehomio/tevel",
		RolloutPR:          101,
		RolloutMergeSHA:    attempt1SHA,
		RolloutMergeMethod: "squash",
		ExpiresAt:          attempt1Expires,
	})
	// Same attempt carries rollout fields into subsequent state updates.
	b.ObserveReleaseRun(ReleaseRunSnapshot{
		RunID:   "run-1",
		Repo:    "tehomio/lotan",
		State:   string(releasecontrol.StateSoaking),
		Attempt: 1,
	})
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := st.ReleaseRuns["tehomio/lotan"]; got.RolloutMergeSHA != attempt1SHA || got.RolloutPR != 101 || got.RolloutRepo != "tehomio/tevel" {
		t.Fatalf("same attempt persisted run = %+v, want attempt 1 rollout fields preserved", got)
	}

	// Attempt 2 before its merge must NOT carry attempt 1's SHA or rollout metadata.
	b.ObserveReleaseRun(ReleaseRunSnapshot{
		RunID:   "run-1",
		Repo:    "tehomio/lotan",
		State:   string(releasecontrol.StateRollingOut),
		Attempt: 2,
	})
	ctx := context.Background()
	b.onDisconnected(ctx)
	clk.Advance(10 * time.Minute)
	b.onDisconnected(ctx)

	open, err := NewEscalationStore(store, clk).List(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("escalations = %+v, err=%v; want 1", open, err)
	}
	if strings.Contains(open[0].Recommendation, attempt1SHA) {
		t.Fatalf("attempt 2 escalation recommendation leaked attempt 1 SHA: %q", open[0].Recommendation)
	}
	st, err = store.Load()
	if err != nil {
		t.Fatal(err)
	}
	for k, run := range st.ReleaseRuns {
		if run.RolloutMergeSHA != "" || run.RolloutPR != 0 || run.RolloutRepo != "" || run.RolloutMergeMethod != "" || run.ExpiresAt.Equal(attempt1Expires) {
			t.Fatalf("persisted run[%q] carried attempt 1 fields into attempt 2: %+v", k, run)
		}
	}
}

func TestHubRolloutOutageRetriesFailedEscalationWrite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores chmod 0500")
	}
	home := testHome(t)
	store := NewStore(home)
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
	b.ObserveReleaseRun(ReleaseRunSnapshot{
		RunID:           "run-retry-write",
		Repo:            "tehomio/lotan",
		State:           string(releasecontrol.StateSoaking),
		RolloutRepo:     "tehomio/tevel",
		RolloutMergeSHA: "deadbeef12345678",
	})

	// Make the supervisor state dir read-only so writing runtime-state.json fails.
	stateDir := filepath.Dir(config.SupervisorRuntimeStatePath(home))
	if err := os.Chmod(stateDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stateDir, 0o700) })

	ctx := context.Background()
	b.onDisconnected(ctx)
	clk.Advance(10 * time.Minute)
	b.onDisconnected(ctx)

	// Restore permissions and verify a subsequent check retries and writes the escalation.
	if err := os.Chmod(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	b.onDisconnected(ctx)

	open, err := NewEscalationStore(store, clk).List(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("after write retry: escalations = %+v, err=%v; want 1", open, err)
	}
}

func TestHubBridgeSilentStreamDoesNotCountAsHealthy(t *testing.T) {
	hub := startFakeHub(t, "", false)
	store := NewStore(testHome(t))
	clk := newFakeClock()
	feed := NewFeed()
	sink := newFakeSink()
	b, err := NewHubBridge(HubBridgeConfig{
		Address:      hub.addr,
		SupervisorID: "sup-1",
		Host:         "box-a",
		Feed:         feed,
		Dispatcher:   &Dispatcher{Sink: sink, Feed: feed, Store: store},
		Clock:        clk,
		BackoffMin:   time.Second,
		BackoffMax:   time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	b.ObserveReleaseRun(ReleaseRunSnapshot{
		RunID:              "run-silent",
		Repo:               "tehomio/lotan",
		State:              string(releasecontrol.StateSoaking),
		Attempt:            1,
		RolloutRepo:        "tehomio/tevel",
		RolloutPR:          401,
		RolloutMergeSHA:    "1122334455667788",
		RolloutMergeMethod: "squash",
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	})

	nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetHello, "initial hello")
	hub.setDown(true)
	clk.waitForTimerExcept(hubHealthyAfter)
	clk.Advance(10 * time.Minute)
	clk.waitForTimerExcept(hubHealthyAfter)

	escStore := NewEscalationStore(store, clk)
	open, err := escStore.List(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("escalations at 10m = %+v, err=%v; want 1", open, err)
	}

	// Reconnect to a hub that accepts the stream but never sends headers or messages.
	hub.setDown(false)
	hub.setSilent(true)
	clk.Advance(time.Second)
	nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetHello, "reconnect hello")
	clk.waitFor(hubHealthyAfter)
	clk.Advance(hubHealthyAfter + time.Second)
	// Deterministic sync: send a feed event through session()'s select loop and confirm the hub receives it.
	feed.Publish(FeedEvent{Kind: FeedWake, WakeReason: "sync-silent"})
	nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetEvent, "sync event on silent stream")

	open, err = escStore.List(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("after silent reconnect past hubHealthyAfter: open escalations = %+v, err=%v; want 1 (must stay open)", open, err)
	}
}

func TestHubBridgeSilentStreamEscalatesLostRollout(t *testing.T) {
	hub := startFakeHub(t, "", false)
	hub.setSilent(true)
	store := NewStore(testHome(t))
	clk := newFakeClock()
	feed := NewFeed()
	sink := newFakeSink()
	b, err := NewHubBridge(HubBridgeConfig{
		Address:      hub.addr,
		SupervisorID: "sup-1",
		Host:         "box-a",
		Feed:         feed,
		Dispatcher:   &Dispatcher{Sink: sink, Feed: feed, Store: store},
		Clock:        clk,
		BackoffMin:   time.Second,
		BackoffMax:   time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	b.ObserveReleaseRun(ReleaseRunSnapshot{
		RunID:              "run-silent-escalate",
		Repo:               "tehomio/lotan",
		State:              string(releasecontrol.StateRollingOut),
		Attempt:            1,
		RolloutRepo:        "tehomio/tevel",
		RolloutPR:          402,
		RolloutMergeSHA:    "feedface12345678",
		RolloutMergeMethod: "squash",
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	})

	nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetHello, "hello on silent stream")
	// After hubHealthyAfter with no headers, disconnectedSince starts and an outage timer is armed.
	clk.waitFor(hubHealthyAfter)
	clk.Advance(hubHealthyAfter)
	clk.waitFor(DefaultHubLostRolloutDelay)
	clk.Advance(DefaultHubLostRolloutDelay)

	select {
	case in := <-sink.got:
		if in.Kind != InputWake || in.Exception == nil || in.Exception.Kind != EscalationKindHubLostDuringRollout {
			t.Fatalf("local wake input = %+v, want InputWake(%s)", in, EscalationKindHubLostDuringRollout)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for local wake while silent stream was held")
	}

	open, err := NewEscalationStore(store, clk).List(ctx)
	if err != nil || len(open) != 1 {
		t.Fatalf("escalations on held silent stream = %+v, err=%v; want 1", open, err)
	}
	if !strings.Contains(open[0].Recommendation, "git revert --no-edit feedface12345678") {
		t.Fatalf("recommendation = %q, want squash revert command", open[0].Recommendation)
	}
	// The silent stream must NOT have been torn down.
	feed.Publish(FeedEvent{Kind: FeedWake, WakeReason: "still-open"})
	nextBody(t, hub, (*hubpb.SupervisorConnectRequest).GetEvent, "event on same silent stream")
	if got := hub.attemptCount(); got != 1 {
		t.Fatalf("connect attempts = %d, want 1 (silent stream must not be torn down)", got)
	}
}

// endingHub reads the hello and then ends the stream with codes.Unavailable,
// like a hub that is shutting down.
type endingHub struct {
	hubpb.UnimplementedHubServiceServer
}

func (endingHub) SupervisorConnect(stream grpc.BidiStreamingServer[hubpb.SupervisorConnectRequest, hubpb.SupervisorConnectResponse]) error {
	_, _ = stream.Recv()
	return status.Error(codes.Unavailable, "hub shutting down")
}

func TestHubRolloutOutageFailedSendSurfacesUnavailableNotHubAnswered(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer()
	hubpb.RegisterHubServiceServer(srv, endingHub{})
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(srv.Stop)

	store := NewStore(testHome(t))
	clk := newFakeClock()
	feed := NewFeed()
	// A large state push takes long enough to marshal that the hub has
	// already ended the stream when it is sent, so Send returns a bare io.EOF
	// instead of the hub's status.
	feed.Observe(RuntimeState{SupervisorID: "sup-1", RecycleReason: strings.Repeat("r", 8<<20)})
	b, err := NewHubBridge(HubBridgeConfig{
		Address:      l.Addr().String(),
		SupervisorID: "sup-1",
		Host:         "box-a",
		Feed:         feed,
		Dispatcher:   &Dispatcher{Sink: newFakeSink(), Feed: feed, Store: store},
		Clock:        clk,
		BackoffMin:   2 * time.Minute,
		BackoffMax:   2 * time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	b.ObserveReleaseRun(ReleaseRunSnapshot{
		RunID:           "run-eof",
		Repo:            "tehomio/lotan",
		State:           string(releasecontrol.StateRollingOut),
		RolloutRepo:     "tehomio/tevel",
		RolloutMergeSHA: "abcdef1234567890",
	})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- b.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v, want nil", err)
		}
	})

	escStore := NewEscalationStore(store, clk)
	for range 8 {
		clk.waitForTimerExcept(hubHealthyAfter)
		clk.Advance(2 * time.Minute)
	}
	clk.waitForTimerExcept(hubHealthyAfter)
	open, err := escStore.List(ctx)
	if err != nil || len(open) != 1 || open[0].Kind != EscalationKindHubLostDuringRollout {
		t.Fatalf("escalations after 16m of Unavailable endings = %+v, err=%v; want 1 hub-lost escalation", open, err)
	}

	// More Unavailable endings must keep the escalation open.
	for range 3 {
		clk.Advance(2 * time.Minute)
		clk.waitForTimerExcept(hubHealthyAfter)
	}
	if open, err = escStore.List(ctx); err != nil || len(open) != 1 {
		t.Fatalf("escalations after further Unavailable endings = %+v, err=%v; want still 1 open", open, err)
	}
}
