package hubclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/worker"
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// TestPaneDigestPrefersTheACPHeartbeatOfTheRunsSpawn: a run holding a pane
// whose ACP worker heartbeat names its spawn reports the heartbeat's state
// digest without its screen being read; a heartbeat of another spawn falls
// back to the screen; a run without a pane, or lost, has an empty digest
// even with a matching heartbeat.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
func TestPaneDigestPrefersTheACPHeartbeatOfTheRunsSpawn(t *testing.T) {
	f := newFixture(t)
	f.record("run-2", events.RunClaimed, map[string]any{"bead": "t-2", "title": "t-2", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-2", events.RunSpawned, map[string]any{"pane_id": "t3", "spawn": "s-2"}, events.ActorScheduler)
	f.record("run-3", events.RunClaimed, map[string]any{"bead": "t-3", "title": "t-3", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-3", events.RunSpawned, map[string]any{"pane_id": "t4", "spawn": "s-3"}, events.ActorScheduler)
	f.record("run-4", events.RunClaimed, map[string]any{"bead": "t-4", "title": "t-4", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-4", events.RunSpawned, map[string]any{"pane_id": "", "spawn": "s-4"}, events.ActorScheduler)
	f.record("run-5", events.RunClaimed, map[string]any{"bead": "t-5", "title": "t-5", "domain": "alpha"}, events.ActorScheduler)
	f.record("run-5", events.RunSpawned, map[string]any{"pane_id": "t5", "spawn": "s-5"}, events.ActorScheduler)
	f.record("run-5", events.RunLost, map[string]any{"reason": "pane no longer exists"}, events.ActorScheduler)

	heartbeat := func(run, spawn string, seq uint64) string {
		t.Helper()
		hb := worker.ACPHeartbeat{Spawn: spawn, EventSeq: seq, LastEventKind: "tool_call", TurnActive: true}
		if err := worker.WriteACPHeartbeat(f.cfg.RunDir(run), hb); err != nil {
			t.Fatal(err)
		}
		return hb.ComputeStateDigest()
	}
	run2 := heartbeat("run-2", "s-2", 7)
	heartbeat("run-3", "s-old", 3) // a previous wrapper's heartbeat
	heartbeat("run-4", "s-4", 1)
	heartbeat("run-5", "s-5", 2) // the final heartbeat a lost run left behind

	screens := map[string]string{"t3": "screen of t3", "t4": "screen of t4"}
	var mu sync.Mutex
	var read []string
	a := &Actions{Store: f.st, Beads: f.beads, Config: f.cfg, Clock: func() time.Time { return fixedNow }}
	a.ScreenReader = func(_ context.Context, pane string) (string, error) {
		mu.Lock()
		defer mu.Unlock()
		read = append(read, pane)
		return screens[pane], nil
	}

	res, err := a.PaneDigest(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	want := &hubpb.PaneDigestResponse{Panes: []*hubpb.PaneScreenDigest{
		{RunId: "run-1", PendingQuestion: true},
		{RunId: "run-2", PaneId: "t3", Sha256: sha256Hex(run2)},
		{RunId: "run-3", PaneId: "t4", Sha256: sha256Hex(screens["t4"])},
		{RunId: "run-4"},
		{RunId: "run-5"},
	}}
	if !proto.Equal(res, want) {
		t.Fatalf("PaneDigest = %v, want %v", res, want)
	}
	if !slices.Equal(read, []string{"t4"}) {
		t.Errorf("screens read = %v, want only t4's (the heartbeat stands in for t3's)", read)
	}

	advanced := heartbeat("run-2", "s-2", 8)
	res, err = a.PaneDigest(context.Background(), []string{"run-2"})
	if err != nil {
		t.Fatal(err)
	}
	if got := res.GetPanes(); len(got) != 1 || got[0].GetSha256() != sha256Hex(advanced) || advanced == run2 {
		t.Errorf("PaneDigest after the heartbeat advanced = %v, want the new state digest %s", got, sha256Hex(advanced))
	}
}
