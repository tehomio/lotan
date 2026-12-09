package hubserver

import (
	"errors"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
)

type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time { return c.t }

func drain(ch <-chan Change) []Change {
	var out []Change
	for {
		select {
		case ev := <-ch:
			out = append(out, ev)
		default:
			return out
		}
	}
}

func TestRegistryLifecycle(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)}
	reg := NewRegistry(30*time.Second, time.Hour, clock.now)
	events, cancel := reg.Subscribe()
	defer cancel()

	id, oldSession := reg.Register(registerRequest("tevel"))
	oldDone, err := reg.Session(id, oldSession)
	if err != nil {
		t.Fatal(err)
	}
	id2, session := reg.Register(registerRequest("tevel"))
	if id2 != id {
		t.Fatalf("re-register changed the id: %s -> %s", id, id2)
	}
	if other, _ := reg.Register(registerRequest("other")); other == id {
		t.Fatal("a different repo key got the same client id")
	}
	select {
	case <-oldDone:
	default:
		t.Fatal("superseded session's done channel is still open")
	}
	if err := reg.Touch(id, oldSession); !errors.Is(err, ErrSupersededSession) {
		t.Fatalf("Touch(old session) = %v, want ErrSupersededSession", err)
	}
	if err := reg.Forget(id); !errors.Is(err, ErrClientLive) {
		t.Fatalf("Forget(live) = %v, want ErrClientLive", err)
	}
	if _, err := reg.State(id); !errors.Is(err, ErrNoState) {
		t.Fatalf("State before push = %v, want ErrNoState", err)
	}
	if err := reg.SetState(id, session, &hubpb.RepoState{ComposedAt: "2026-12-07T10:00:00Z"}); err != nil {
		t.Fatal(err)
	}
	drain(events)

	// Silence past staleAfter: stale, published once, state kept.
	clock.t = clock.t.Add(31 * time.Second)
	reg.Sweep()
	reg.Sweep()
	if got := drain(events); len(got) != 1 || got[0].Kind != ChangeClients {
		t.Fatalf("sweep events = %v, want one clients change", got)
	}
	if st := reg.List().GetClients()[1]; st.GetClientId() != id || st.GetStatus() != hubpb.ClientStatus_CLIENT_STATUS_STALE {
		t.Fatalf("client after silence = %v, want stale", st)
	}
	if st, err := reg.State(id); err != nil || st.GetComposedAt() != "2026-12-07T10:00:00Z" {
		t.Fatalf("State while stale = %v, %v", st, err)
	}

	// A heartbeat revives it; then a stale client can be forgotten.
	if err := reg.Touch(id, session); err != nil {
		t.Fatal(err)
	}
	if live, _ := reg.Live(id); !live {
		t.Fatal("heartbeat did not make the client live again")
	}
	clock.t = clock.t.Add(31 * time.Second)
	if err := reg.Forget(id); err != nil {
		t.Fatalf("Forget(stale) = %v", err)
	}
	if _, err := reg.State(id); !errors.Is(err, ErrClientNotFound) {
		t.Fatalf("State after Forget = %v, want ErrClientNotFound", err)
	}

	// forgetAfter drops the remaining silent client.
	clock.t = clock.t.Add(2 * time.Hour)
	reg.Sweep()
	if n := len(reg.List().GetClients()); n != 0 {
		t.Fatalf("%d clients left after forgetAfter, want 0", n)
	}
}

func TestSlowSubscriberGetsResyncWithoutBlocking(t *testing.T) {
	reg := NewRegistry(time.Minute, 0, nil)
	events, cancel := reg.Subscribe()
	defer cancel()
	for range subscriberBuffer + 10 {
		reg.Register(registerRequest("tevel"))
	}
	got := drain(events)
	if len(got) == 0 || got[0].Kind != ChangeResync {
		t.Fatalf("slow subscriber events %v, want a resync in place of the dropped changes", got)
	}
}

func TestRegistrySupervisorLifecycle(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
	reg := NewRegistry(30*time.Second, time.Hour, clock.now)
	reg.SetSupervisorTimeouts(5*time.Minute, 30*time.Minute)
	events, cancel := reg.Subscribe()
	defer cancel()

	info := reg.HeartbeatSupervisor(&hubpb.SupervisorHeartbeat{
		SupervisorId:     "host-1:term-1",
		Host:             "host-1",
		StatusText:       "watching 2 repos",
		TerminalClientId: "client-1",
		TerminalId:       "term-1",
		ManagedRepos:     []string{"tehomio/tevel"},
	})
	if info.GetStatus() != hubpb.SupervisorStatus_SUPERVISOR_STATUS_LIVE || info.GetTerminalMachine() != "local" {
		t.Fatalf("HeartbeatSupervisor = %v, want live with default machine local", info)
	}
	if got := drain(events); len(got) != 1 || got[0].Kind != ChangeSupervisors {
		t.Fatalf("heartbeat events = %v, want one supervisors change", got)
	}

	// Silence past stale threshold: stale, published once.
	clock.t = clock.t.Add(6 * time.Minute)
	reg.Sweep()
	reg.Sweep()
	if got := drain(events); len(got) != 1 || got[0].Kind != ChangeSupervisors {
		t.Fatalf("stale sweep events = %v, want one supervisors change", got)
	}
	list := reg.Supervisors().GetSupervisors()
	if len(list) != 1 || list[0].GetStatus() != hubpb.SupervisorStatus_SUPERVISOR_STATUS_STALE {
		t.Fatalf("Supervisors after silence = %v, want stale", list)
	}

	// Silence past forget threshold: dropped.
	clock.t = clock.t.Add(30 * time.Minute)
	reg.Sweep()
	if got := drain(events); len(got) != 1 || got[0].Kind != ChangeSupervisors {
		t.Fatalf("forget sweep events = %v, want one supervisors change", got)
	}
	if got := reg.Supervisors().GetSupervisors(); len(got) != 0 {
		t.Fatalf("Supervisors after forget = %v, want empty", got)
	}

	// Explicit removal of unknown supervisor returns ErrSupervisorNotFound.
	if err := reg.RemoveSupervisor("missing"); !errors.Is(err, ErrSupervisorNotFound) {
		t.Fatalf("RemoveSupervisor(missing) = %v, want ErrSupervisorNotFound", err)
	}
}
