package cli

import (
	"context"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisor"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

// scriptedHarness is a HarnessDriver that records what the supervisor runtime
// asks of it, standing in for `pi --mode rpc`.
type scriptedHarness struct {
	mu     sync.Mutex
	events chan supervisorrun.DriverEvent
	seen   []string
	closed bool
}

func newScriptedHarness() *scriptedHarness {
	return &scriptedHarness{events: make(chan supervisorrun.DriverEvent, 16)}
}

func (h *scriptedHarness) record(s string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seen = append(h.seen, s)
	return nil
}

func (h *scriptedHarness) sawContaining(sub string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.ContainsFunc(h.seen, func(s string) bool { return strings.Contains(s, sub) })
}

func (h *scriptedHarness) isClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

func (h *scriptedHarness) Start(context.Context, []string) error { return h.record("start") }
func (h *scriptedHarness) Prompt(_ context.Context, t string) error {
	return h.record("prompt: " + t)
}
func (h *scriptedHarness) Steer(_ context.Context, t string) error { return h.record("steer: " + t) }
func (h *scriptedHarness) Abort(context.Context) error             { return h.record("abort") }
func (h *scriptedHarness) NewSession(context.Context, string) error {
	return h.record("new_session")
}
func (h *scriptedHarness) TrimContext(context.Context) error { return h.record("trim") }
func (h *scriptedHarness) Events() <-chan supervisorrun.DriverEvent {
	return h.events
}
func (h *scriptedHarness) Close(context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed {
		h.closed = true
		close(h.events)
	}
	return nil
}

// supervisorFixture runs `lotan supervisor run` in the background under a
// scripted harness and a context the test ends in place of SIGTERM.
type supervisorFixture struct {
	home    string
	harness *scriptedHarness
	stop    context.CancelFunc
	done    chan struct{} // closed once run returned, with its code in code
	code    int
	stdout  *lockedBuffer
	stderr  *lockedBuffer
}

func startSupervisor(t *testing.T, id string) *supervisorFixture {
	t.Helper()
	return startSupervisorWithConfig(t, id, "")
}

// startSupervisorWithConfig is startSupervisor with localConfig written as the
// user-global config before the runner starts, which is when it reads its flow
// settings.
func startSupervisorWithConfig(t *testing.T, id, localConfig string) *supervisorFixture {
	t.Helper()
	isolateSupervisorMux(t)
	repo, home := homeGitRepo(t)
	if localConfig != "" {
		writeUserGlobalConfig(t, home, localConfig)
	}
	f := &supervisorFixture{home: home, harness: newScriptedHarness(), done: make(chan struct{}), stdout: &lockedBuffer{}, stderr: &lockedBuffer{}}

	ctx, cancel := context.WithCancel(context.Background())
	f.stop = cancel
	prevHarness, prevCtx := supervisorHarness, supervisorSignalContext
	supervisorHarness = func(config.SupervisorRuntime, string) supervisorrun.HarnessDriver { return f.harness }
	supervisorSignalContext = func() (context.Context, context.CancelFunc) { return context.WithCancel(ctx) }
	t.Cleanup(func() {
		cancel()
		select {
		case <-f.done:
		case <-time.After(10 * time.Second):
		}
		supervisorHarness, supervisorSignalContext = prevHarness, prevCtx
	})

	go func() {
		f.code = run([]string{"--repo", repo, "supervisor", "run", "--id", id}, f.stdout, f.stderr)
		close(f.done)
	}()
	socket := config.SupervisorAttachSocketPath(home, id)
	waitSupervisor(t, "the attach socket", func() bool { _, err := os.Lstat(socket); return err == nil })
	return f
}

func waitSupervisor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestSupervisorRunAttachRoundTrip(t *testing.T) {
	const id = "sup-1"
	f := startSupervisor(t, id)

	// The supervisor registered itself locally while running.
	live, err := supervisor.LoadLiveLocal(f.home, time.Now())
	if err != nil || len(live) != 1 || live[0].SupervisorID != id {
		t.Fatalf("live registry = %+v, %v; want just %s", live, err, id)
	}

	// A second runner for the same id is refused and leaves the first untouched.
	if code, _, errOut := runCapture(t, "supervisor", "run", "--id", id); code != exitError || !strings.Contains(errOut, "already running") {
		t.Fatalf("second run = %d stderr %q, want exit %d saying it is already running", code, errOut, exitError)
	}
	if live, err := supervisor.LoadLiveLocal(f.home, time.Now()); err != nil || len(live) != 1 {
		t.Fatalf("live registry after the refused second run = %+v, %v; want the first runner", live, err)
	}

	store := supervisorrun.NewStore(f.home)
	if _, err := store.Update(func(s *supervisorrun.RuntimeState) {
		s.PendingApprovals = append(s.PendingApprovals, supervisorrun.ApprovalRecord{
			ID: "apr-1", Kind: "deploy", Repo: "/r", Summary: "Deploy service X", CreatedAt: time.Now().UTC(),
		})
	}); err != nil {
		t.Fatal(err)
	}

	input, inputW := io.Pipe()
	supervisorAttachInput = input
	t.Cleanup(func() { supervisorAttachInput = nil })
	var out, errb lockedBuffer
	attached := make(chan int, 1)
	go func() { attached <- run([]string{"supervisor", "attach", "--id", id}, &out, &errb) }()

	// The operator sees the pending approval, then decides it and uses the controls.
	waitSupervisor(t, "the approval in the TUI", func() bool { return strings.Contains(out.String(), "apr-1") })
	// With one approval pending, a stale id is refused and decides nothing.
	if _, err := io.WriteString(inputW, "/approve other-id\n"); err != nil {
		t.Fatal(err)
	}
	waitSupervisor(t, "the refusal of the unknown id", func() bool { return strings.Contains(out.String(), "! ") })
	if st, err := store.Load(); err != nil || len(st.PendingApprovals) != 1 || st.PendingApprovals[0].ID != "apr-1" {
		t.Fatalf("pending approvals after /approve other-id = %+v, %v; want apr-1 still pending", st.PendingApprovals, err)
	}
	if f.harness.sawContaining("Approval other-id") || f.harness.sawContaining("Approval apr-1") {
		t.Fatal("a stale id reached the harness as an approval decision")
	}
	for _, line := range []string{"status check please", "/approve apr-1 ship it", "/trim", "/self-release", "/bogus", "/quit"} {
		if _, err := io.WriteString(inputW, line+"\n"); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case code := <-attached:
		if code != exitOK {
			t.Fatalf("attach = %d, stderr %q", code, errb.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("attach did not return after /quit")
	}
	if got := out.String(); !strings.Contains(got, "supervisor "+id) || !strings.Contains(got, "unknown command /bogus") {
		t.Fatalf("attach output lacks the header or the unknown-command note:\n%s", got)
	}

	// The commands reached the harness and the state.
	waitSupervisor(t, "the harness to receive the commands", func() bool {
		return f.harness.sawContaining("status check please") && f.harness.sawContaining("Approval apr-1: approve (ship it)") && f.harness.sawContaining("trim")
	})
	st, err := store.Load()
	if err != nil || len(st.PendingApprovals) != 0 {
		t.Fatalf("pending approvals after /approve = %+v, %v; want none", st.PendingApprovals, err)
	}
	if d := st.ResolvedApprovals["apr-1"]; d.Decision != "approved" || d.Kind != "deploy" || d.DecidedBy != "operator" {
		t.Fatalf("resolved approval = %+v, want apr-1 recorded as approved by the operator", d)
	}

	// /self-release reached the runner as an explicit flow run; the flow is off
	// by default, so the run is recorded as a failed explicit trigger.
	waitSupervisor(t, "the explicit self_release run", func() bool {
		s, err := store.Load()
		return err == nil && s.Flows["self_release"].Runs == 1
	})
	if fl := supervisorStateFlow(t, store, "self_release"); fl.LastTrigger != "explicit" || fl.LastError == "" {
		t.Fatalf("self_release flow status = %+v, want one explicit run that failed as disabled", fl)
	}
	// The approved deploy card must not resume a disabled deploy flow.
	if fl := supervisorStateFlow(t, store, "deploy"); fl.Runs != 0 {
		t.Fatalf("deploy flow status = %+v, want no run for a disabled flow", fl)
	}

	// SIGTERM-equivalent: the harness stops, the socket goes, the registry is cleared, exit 0.
	f.stop()
	select {
	case <-f.done:
		if f.code != exitOK {
			t.Fatalf("run = %d, stderr %q", f.code, f.stderr.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("run did not return after its context ended")
	}
	if !f.harness.isClosed() {
		t.Error("the harness was not stopped")
	}
	requireAbsent(t, config.SupervisorAttachSocketPath(f.home, id))
	live, err = supervisor.LoadLiveLocal(f.home, time.Now())
	if err != nil || len(live) != 0 {
		t.Fatalf("registry after shutdown = %+v, %v; want empty", live, err)
	}
}

func TestSupervisorAttachWithoutRunnerFails(t *testing.T) {
	_, _ = homeGitRepo(t)
	code, _, errOut := runCapture(t, "supervisor", "attach", "--id", "nobody")
	if code == exitOK || !strings.Contains(errOut, "no running supervisor") {
		t.Fatalf("attach = %d stderr %q, want a non-zero exit saying no supervisor runs", code, errOut)
	}
}

func supervisorStateFlow(t *testing.T, store *supervisorrun.Store, name string) supervisorrun.FlowStatus {
	t.Helper()
	s, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	return s.Flows[name]
}
