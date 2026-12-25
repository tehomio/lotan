package hubsupervisor_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

// replayClock is the hub's settable clock.
type replayClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *replayClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

// replayRuntimeClock is the supervisor runtime's Clock: Now follows the
// hub's replayClock, tickers and timers run in real time.
type replayRuntimeClock struct {
	supervisorrun.SystemClock
	now func() time.Time
}

// Now implements supervisorrun.Clock.
func (c replayRuntimeClock) Now() time.Time { return c.now() }

func (c *replayClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// replaySupervisor is a managed supervisor made of the real runtime pieces: a
// supervisorrun Store in a temp dir, a Runner over a fake harness (which
// seeds escalations from the wakes the hub delivers) and the Dispatcher that
// applies the hub's escalation commands. It is the hub's EscalationRelay and
// WakeSink, and pushes its runtime state into the real hubserver.Registry as
// the hub bridge does.
type replaySupervisor struct {
	t     *testing.T
	id    string
	store *supervisorrun.Store
	esc   *supervisorrun.EscalationStore
	d     *supervisorrun.Dispatcher
	reg   *hubserver.Registry
	now   func() time.Time

	// barrier receives the operator wake settle sends after the hub's wakes.
	barrier chan struct{}

	mu    sync.Mutex
	wakes []*hubpb.SupervisorWake
}

var (
	_ hubsupervisor.EscalationRelay = (*replaySupervisor)(nil)
	_ hubsupervisor.WakeSink        = (*replaySupervisor)(nil)
)

func newReplaySupervisor(t *testing.T, reg *hubserver.Registry, now func() time.Time) *replaySupervisor {
	t.Helper()
	s := &replaySupervisor{t: t, id: "arinn-desktop", reg: reg, now: now, barrier: make(chan struct{}, 16)}
	home := t.TempDir()
	t.Setenv("HOME", home) // the runtime keeps its state under the private home
	s.store = supervisorrun.NewStore(home)
	// The runtime reads the hub's clock, so escalation times and the runs the
	// hub reports share one timeline; its timers stay real.
	clk := replayRuntimeClock{now: now}
	s.esc = supervisorrun.NewEscalationStore(s.store, clk)
	r, err := supervisorrun.NewRunner(supervisorrun.RunnerConfig{
		SupervisorID: s.id, Clock: clk, Runtime: config.DefaultSupervisorRuntime(), Driver: newFakeHarness(), Store: s.store,
		Prompts: supervisorrun.PromptConfig{TriageTimeout: -1},
		OnWake: func(w supervisorrun.Wake) {
			if w.Source == "operator" {
				s.barrier <- struct{}{}
			}
		},
		Logf: func(string, ...any) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.d = &supervisorrun.Dispatcher{Sink: r, Store: s.store}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Errorf("runner: %v", err)
		}
	})
	if _, ok := reg.ConnectSupervisorAs(s.id, "arinn", hubserver.RoleSupervisor, []string{"*"}, nil); !ok {
		t.Fatal("connecting the supervisor")
	}
	return s
}

// SendSupervisorWake delivers a hub wake to the runner as the hub bridge
// does: the details_json carries the whole exception.
func (s *replaySupervisor) SendSupervisorWake(ctx context.Context, w *hubpb.SupervisorWake) (int, error) {
	s.mu.Lock()
	s.wakes = append(s.wakes, w)
	s.mu.Unlock()
	var e supervisorflows.WakeException
	if err := json.Unmarshal([]byte(w.GetDetailsJson()), &e); err != nil {
		return 0, err
	}
	e.Kind, e.Repo, e.Target, e.Summary = w.GetKind(), w.GetHubRepoId(), w.GetTarget(), w.GetSummary()
	if _, err := s.d.Wake(ctx, e.Normalize(w.GetFlow(), s.now())); err != nil {
		return 0, err
	}
	return 1, nil
}

// settle waits until the runner handled every wake delivered so far: inputs
// are handled in order, so the operator wake sent last is handled after them.
func (s *replaySupervisor) settle() {
	s.t.Helper()
	if err := s.d.Control(context.Background(), "wake"); err != nil {
		s.t.Fatal(err)
	}
	select {
	case <-s.barrier:
	case <-time.After(10 * time.Second):
		s.t.Fatal("the runner did not handle the delivered wakes")
	}
}

// push sends the runtime state to the Registry, as the hub bridge does on
// every change.
func (s *replaySupervisor) push() {
	s.t.Helper()
	st, err := s.store.Load()
	if err != nil {
		s.t.Fatal(err)
	}
	if err := s.reg.SetSupervisorRuntime(s.id, supervisorrun.RuntimeStateProto(st, false)); err != nil {
		s.t.Fatal(err)
	}
}

// OpenEscalations implements hubsupervisor.EscalationRelay from the state the
// Registry holds (after a push), as *hubserver.Server does.
func (s *replaySupervisor) OpenEscalations() []hubserver.SupervisorEscalations {
	s.push()
	st, err := s.reg.SupervisorRuntime(s.id)
	if err != nil || len(st.GetEscalations()) == 0 {
		return nil
	}
	return []hubserver.SupervisorEscalations{{SupervisorID: s.id, Escalations: st.GetEscalations()}}
}

// SupervisorCall implements hubsupervisor.EscalationRelay through the real
// Dispatcher, as the hub bridge answers the hub's commands.
func (s *replaySupervisor) SupervisorCall(ctx context.Context, supervisorID string, cmd *hubpb.SupervisorCommand) (*hubpb.SupervisorReply, error) {
	if supervisorID != s.id {
		return nil, fmt.Errorf("unknown supervisor %s", supervisorID)
	}
	var err error
	switch k := cmd.GetKind().(type) {
	case *hubpb.SupervisorCommand_Escalation:
		err = s.d.ResolveEscalation(ctx, k.Escalation.GetEscalationId(), k.Escalation.GetReason(), k.Escalation.GetCauseGone())
	case *hubpb.SupervisorCommand_EscalationAnswer:
		err = s.d.AnswerEscalation(ctx, k.EscalationAnswer.GetEscalationId(), k.EscalationAnswer.GetText(), k.EscalationAnswer.GetActor(), k.EscalationAnswer.GetRole())
	case *hubpb.SupervisorCommand_EscalationPark:
		err = s.d.ParkEscalation(ctx, k.EscalationPark.GetEscalationId(), k.EscalationPark.GetReason(), k.EscalationPark.GetResumeCondition())
	case *hubpb.SupervisorCommand_EscalationUnpark:
		err = s.d.UnparkEscalation(ctx, k.EscalationUnpark.GetEscalationId())
	default:
		err = fmt.Errorf("unexpected command %T", k)
	}
	if err != nil {
		return nil, err
	}
	s.push()
	return &hubpb.SupervisorReply{Result: &hubpb.SupervisorReply_Ack{Ack: &hubpb.SupervisorAck{}}}, nil
}

// answer is the operator's answer through the hub's relay.
func (s *replaySupervisor) answer(id, text string) {
	s.t.Helper()
	if _, err := s.SupervisorCall(context.Background(), s.id, &hubpb.SupervisorCommand{Kind: &hubpb.SupervisorCommand_EscalationAnswer{
		EscalationAnswer: &hubpb.SupervisorEscalationAnswer{EscalationId: id, Text: text},
	}}); err != nil {
		s.t.Fatal(err)
	}
}

// record is the supervisor LLM's `lotan supervisor escalation record`.
func (s *replaySupervisor) record(f supervisorrun.EscalationFields) supervisorrun.EscalationRecord {
	s.t.Helper()
	rec, _, err := s.esc.Record(context.Background(), f)
	if err != nil {
		s.t.Fatal(err)
	}
	return rec
}

func (s *replaySupervisor) state() supervisorrun.RuntimeState {
	s.t.Helper()
	st, err := s.store.Load()
	if err != nil {
		s.t.Fatal(err)
	}
	return st
}

// served is the escalations the Registry serves, stamped, by id.
func (s *replaySupervisor) served() map[string]*hubpb.SupervisorEscalation {
	s.t.Helper()
	st, err := s.reg.SupervisorRuntime(s.id)
	if err != nil {
		s.t.Fatal(err)
	}
	out := map[string]*hubpb.SupervisorEscalation{}
	for _, e := range st.GetEscalations() {
		out[e.GetId()] = e
	}
	return out
}

// info is the supervisor's SupervisorInfo, with its counts.
func (s *replaySupervisor) info() *hubpb.SupervisorInfo {
	s.t.Helper()
	for _, sv := range s.reg.Supervisors().GetSupervisors() {
		if sv.GetSupervisorId() == s.id {
			return sv
		}
	}
	s.t.Fatal("supervisor not listed")
	return nil
}

func (s *replaySupervisor) wakesOf(flow string) []*hubpb.SupervisorWake {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []*hubpb.SupervisorWake
	for _, w := range s.wakes {
		if w.GetFlow() == flow {
			out = append(out, w)
		}
	}
	return out
}

// wakeFact is fact key of the latest delivered wake whose summary contains sub.
func (s *replaySupervisor) wakeFact(sub, key string) string {
	s.t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := len(s.wakes) - 1; i >= 0; i-- {
		if !strings.Contains(s.wakes[i].GetSummary(), sub) {
			continue
		}
		var e supervisorflows.WakeException
		if err := json.Unmarshal([]byte(s.wakes[i].GetDetailsJson()), &e); err != nil {
			s.t.Fatal(err)
		}
		v, _ := e.Facts[key].(string)
		return v
	}
	s.t.Fatalf("no wake about %q", sub)
	return ""
}

func ptr[T any](v T) *T { return &v }
