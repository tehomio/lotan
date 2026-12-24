package hubclient

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
)

// A hub-followed worker hears the fleet target from Register and from the
// stream, and while its drain gate drains it advertises no free slot, held
// for the drain's reason; it is drained once it holds no lease. A new gate
// drains until the follower first sets it, so a restarted loop takes no
// lease before its follower read the host's state.
func TestWorkerFollowsFleetTargetAndDrains(t *testing.T) {
	resp := hubDispatchResponse()
	resp.FleetTarget = &hubpb.FleetTarget{Version: "1.3.0", Generation: 1}
	hub := newFakeDispatchHub(resp)
	addr := serveFakeHub(t, hub, "")
	w := newFakeWorker()
	w.capacity.ActiveLeases = []*hubpb.ActiveLeaseStatus{{LeaseId: "lease-1"}}
	drain := NewDrain(w)

	var mu sync.Mutex
	var targets []*hubpb.FleetTarget
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		Run(ctx, Options{
			Address:  addr,
			Identity: &hubpb.RegisterRequest{MachineId: "m1", RepoKey: "k", StateDir: t.TempDir(), Mode: ModeWorker},
			Worker:   w,
			Drain:    drain,
			OnFleetTarget: func(ft *hubpb.FleetTarget) {
				mu.Lock()
				targets = append(targets, ft)
				mu.Unlock()
			},
			backoffMin: 20 * time.Millisecond, backoffMax: 50 * time.Millisecond,
		})
		close(done)
	}()
	t.Cleanup(func() { cancel(); <-done })

	waitFor(t, "a first capacity", func() bool {
		for _, m := range hub.messages() {
			if m.GetCapacity() != nil {
				return true
			}
		}
		return false
	})
	for _, m := range hub.messages() {
		if c := m.GetCapacity(); c != nil && (c.GetFreeSlots() != 0 || c.GetHoldReason() != DrainStarting) {
			t.Fatalf("advertised %v before the follower's first step", c)
		}
	}

	hub.out <- &hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_FleetTarget{FleetTarget: &hubpb.FleetTarget{
		Version: "1.2.0", Generation: 2, Direction: hubpb.FleetTargetDirection_FLEET_TARGET_DIRECTION_ROLLBACK,
	}}}
	waitFor(t, "both fleet targets", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(targets) == 2 && targets[0].GetGeneration() == 1 && targets[1].GetGeneration() == 2
	})
	mu.Lock()
	if got := FleetTarget(targets[1]); !got.Rollback || got.Version != "1.2.0" {
		t.Errorf("converted target = %+v, want a rollback to 1.2.0", got)
	}
	mu.Unlock()

	drain.SetDraining("fleet update to lotan 1.3.0")
	waitFor(t, "a held capacity with no free slot", func() bool {
		for _, m := range hub.messages() {
			if c := m.GetCapacity(); c != nil && c.GetFreeSlots() == 0 && c.GetHoldReason() == "fleet update to lotan 1.3.0" {
				return true
			}
		}
		return false
	})
	if drain.Drained() {
		t.Error("drained while the worker still holds a lease")
	}
	w.mu.Lock()
	w.capacity = &hubpb.WorkerCapacity{FreeSlots: 2}
	w.mu.Unlock()
	if !drain.Drained() {
		t.Error("not drained once the worker holds no lease")
	}

	drain.SetDraining("")
	waitFor(t, "free slots once the drain ends", func() bool {
		for _, m := range hub.messages() {
			if c := m.GetCapacity(); c != nil && c.GetFreeSlots() == 2 && c.GetHoldReason() == "" {
				return true
			}
		}
		return false
	})
}
