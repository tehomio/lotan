package hubclient

import (
	"sync"

	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/update"
)

// FleetTarget is the host's form of the hub's fleet version target.
func FleetTarget(t *hubpb.FleetTarget) update.FleetTarget {
	out := update.FleetTarget{
		Version:    t.GetVersion(),
		Rollback:   t.GetDirection() == hubpb.FleetTargetDirection_FLEET_TARGET_DIRECTION_ROLLBACK,
		Generation: t.GetGeneration(),
		Early:      t.GetEarly(),
	}
	for _, s := range t.GetSettings() {
		out.Settings = append(out.Settings, update.HostSetting{
			Key: s.GetKey(), Value: s.GetValue(), Repo: s.GetRepo(), MinVersion: s.GetMinVersion(),
		})
	}
	return out
}

// Drain is the fleet-update work gate of a hub-followed loop
// (update.DrainGate). While it drains, a worker advertises no free slot, with
// the drain's reason as its hold, so the hub sends it no new lease; it is
// drained once the worker holds no lease. A loop without a worker (nil) is
// drained as soon as it drains.
//
// A new Drain starts draining (DrainStarting) until the follower's first
// step sets it: a loop that restarts, onto a target the host has not settled
// or on a host whose rollback failed, must not advertise a free slot before
// its follower has read the host's state.
type Drain struct {
	worker  Worker
	mu      sync.Mutex
	reason  string
	changed chan struct{}
}

// DrainStarting is a new Drain's reason until its first SetDraining.
const DrainStarting = "hub follow: starting; waiting for the first follow step"

// NewDrain returns a gate over w that drains, for DrainStarting, until its
// first SetDraining.
func NewDrain(w Worker) *Drain {
	return &Drain{worker: w, reason: DrainStarting, changed: make(chan struct{}, 1)}
}

// SetDraining implements update.DrainGate: reason stops new work, "" resumes.
func (d *Drain) SetDraining(reason string) {
	d.mu.Lock()
	same := d.reason == reason
	d.reason = reason
	d.mu.Unlock()
	if !same {
		select {
		case d.changed <- struct{}{}:
		default:
		}
	}
}

// Drained implements update.DrainGate.
func (d *Drain) Drained() bool {
	if d.currentReason() == "" {
		return false
	}
	return d.worker == nil || len(d.worker.Capacity().GetActiveLeases()) == 0
}

func (d *Drain) currentReason() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.reason
}

// capacity is c as a draining worker advertises it: no free slot, held for
// the drain's reason.
func (d *Drain) capacity(c *hubpb.WorkerCapacity) *hubpb.WorkerCapacity {
	if d == nil {
		return c
	}
	reason := d.currentReason()
	if reason == "" {
		return c
	}
	c = proto.CloneOf(c)
	c.FreeSlots, c.HoldReason = 0, reason
	return c
}

// changes fires when the drain starts or ends; nil never fires.
func (d *Drain) changes() <-chan struct{} {
	if d == nil {
		return nil
	}
	return d.changed
}
