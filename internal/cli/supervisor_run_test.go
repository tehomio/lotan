package cli

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/supervisor"
	"github.com/tehomio/lotan/internal/supervisorflows"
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

	mu      sync.Mutex
	runtime config.SupervisorRuntime // what the harness was built from
}

func (f *supervisorFixture) harnessRuntime() config.SupervisorRuntime {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.runtime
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
	return startSupervisorLayered(t, id, localConfig, "")
}

// startSupervisorLayered is startSupervisorWithConfig with repoConfig written
// as the repository's own local config, layered over the user-global one.
func startSupervisorLayered(t *testing.T, id, localConfig, repoConfig string) *supervisorFixture {
	t.Helper()
	isolateSupervisorMux(t)
	repo, home := homeGitRepo(t)
	// The nested `lotan supervisor ...` invocations in these tests carry no
	// --repo; run them from the throwaway repo so git never probes an
	// unowned checkout (exit 128 in containers).
	t.Chdir(repo)
	if localConfig != "" {
		writeUserGlobalConfig(t, home, localConfig)
	}
	if repoConfig != "" {
		writeHomeLocal(t, homeLayoutOf(t, repo), repoConfig)
	}
	f := &supervisorFixture{home: home, harness: newScriptedHarness(), done: make(chan struct{}), stdout: &lockedBuffer{}, stderr: &lockedBuffer{}}

	ctx, cancel := context.WithCancel(context.Background())
	f.stop = cancel
	prevHarness, prevCtx := supervisorHarness, supervisorSignalContext
	supervisorHarness = func(rt config.SupervisorRuntime, _, _ string) supervisorrun.HarnessDriver {
		f.mu.Lock()
		f.runtime = rt
		f.mu.Unlock()
		return f.harness
	}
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
	waitSupervisor(t, "the attach socket", func() bool {
		_, err := os.Lstat(socket)
		if err != nil {
			select {
			case <-f.done:
				t.Fatalf("run ended early: code %d stderr %q", f.code, f.stderr.String())
			default:
			}
		}
		return err == nil
	})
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

// TestSupervisorAttachCommandsReachTheRunner pins the attach TUI's command
// handling against an in-process runner: a second runner for the id is
// refused, a stale approval id decides nothing, and chat, /approve, /trim,
// /self-release and an unknown command each land where they should. The full
// run → attach → SIGTERM lifecycle through the compiled binaries is
// IT-SUP-04 (internal/itest).
func TestSupervisorAttachCommandsReachTheRunner(t *testing.T) {
	const id = "sup-1"
	f := startSupervisor(t, id)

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
}

func TestSupervisorAttachWithoutRunnerFails(t *testing.T) {
	repo, _ := homeGitRepo(t)
	t.Chdir(repo)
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

// TestSupervisorRunLayersPerRepoRuntime pins that a repository's own
// [supervisor.runtime] overrides the user-global one in `supervisor run`.
func TestSupervisorRunLayersPerRepoRuntime(t *testing.T) {
	f := startSupervisorLayered(t, "sup-layers",
		"[supervisor.runtime]\nstatus_interval_sec = 120\nidle_recycle_minutes = 10\n",
		"[supervisor.runtime]\nstatus_interval_sec = 300\n")
	rt := f.harnessRuntime()
	if rt.StatusIntervalSec != 300 || rt.IdleRecycleMinutes != 10 {
		t.Fatalf("runtime = status %ds idle %dm, want the repo's 300s over the user-global 120s and the inherited 10m",
			rt.StatusIntervalSec, rt.IdleRecycleMinutes)
	}
}

// TestSupervisorRunRefusesStaticDefectsBeforeStarting pins the startup
// invariant: a config or wiring defect that can never self-heal ends the start
// with exit 2 before the harness or the attach socket exist.
func TestSupervisorRunRefusesStaticDefectsBeforeStarting(t *testing.T) {
	for _, tc := range []struct {
		name, config, want string
	}{
		{"missing custom plugin skill file", "[supervisor.plugins.mine]\nenabled = true\nskill = \"/nonexistent/mine.md\"\n", "supervisor.plugins.mine.skill"},
		{"vault enabled with no address", "[supervisor.vault]\nenabled = true\n", "vault address is not set"},
		{"hub follow with auto update", "[update]\nfollow = \"hub\"\nauto_update = true\n", "cannot both be set"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateSupervisorMux(t)
			repo, home := homeGitRepo(t)
			t.Setenv("VAULT_ADDR", "")
			writeUserGlobalConfig(t, home, tc.config)
			harness := newScriptedHarness()
			prev := supervisorHarness
			supervisorHarness = func(config.SupervisorRuntime, string, string) supervisorrun.HarnessDriver { return harness }
			t.Cleanup(func() { supervisorHarness = prev })

			code, _, errOut := runCapture(t, "--repo", repo, "supervisor", "run", "--id", "sup-static")
			if code != exitError || !strings.Contains(errOut, tc.want) {
				t.Fatalf("run = %d stderr %q, want exit %d mentioning %q", code, errOut, exitError, tc.want)
			}
			if harness.sawContaining("start") {
				t.Error("the harness was started")
			}
			requireAbsent(t, config.SupervisorAttachSocketPath(home, "sup-static"))
		})
	}
}

// TestSupervisorRunWithHubVaultDown pins that a transient
// outage never prevents the start: with the Hub and Vault both refusing
// connections, the runner still comes up and serves its attach socket.
func TestSupervisorRunWithHubVaultDown(t *testing.T) {
	f := startSupervisorWithConfig(t, "sup-outage", `[server]
enabled = true
address = "127.0.0.1:1"
[supervisor.vault]
enabled = true
address = "http://127.0.0.1:1"
renew_interval_minutes = 1
[supervisor.deploy]
enabled = true
`)
	select {
	case <-f.done:
		t.Fatalf("run ended with %d, stderr %q", f.code, f.stderr.String())
	case <-time.After(500 * time.Millisecond):
	}
}

// TestSupervisorRunnerConfigWiresPromptPanes pins the prompt-pane wiring of
// the production runner: the launcher comes from the seam, built inside a
// multiplexer only while [supervisor.runtime] interactive_prompt_enabled is
// on, with the configured agent command and a pending-question source, and
// building it dials nothing. The status loop wakes for a question only when
// neither a pane nor the headless question triage handles it.
func TestSupervisorRunnerConfigWiresPromptPanes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		config      string
		wantOn      bool
		wantAnomaly bool
	}{
		{"enabled by default", "[supervisor.runtime]\ninteractive_prompt_command = [\"my-agent\", \"--flag\"]\n", true, false},
		{"disabled", "[supervisor.runtime]\ninteractive_prompt_enabled = false\ninteractive_prompt_command = [\"my-agent\", \"--flag\"]\n", false, false},
		{"disabled without question triage", "[supervisor.runtime]\ninteractive_prompt_enabled = false\nquestion_triage_timeout_seconds = -1\ninteractive_prompt_command = [\"my-agent\", \"--flag\"]\n", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateSupervisorMux(t)
			repo, home := homeGitRepo(t)
			writeUserGlobalConfig(t, home, tc.config)
			runner := installTmux(t)
			supervisorPromptLauncher = func(cfg config.Config, home, id string, logf func(string, ...any)) supervisorrun.PromptLauncher {
				return buildPromptLauncher(cfg, home, id, tmuxEnv(), logf)
			}
			opts := options{repo: repo}
			cfg, err := supervisorFlowConfig(opts, home)
			if err != nil {
				t.Fatal(err)
			}
			rc, err := buildSupervisorRunnerConfig(supervisorRunnerInputs{
				Opts: opts, Home: home, ID: "prompts", Config: cfg,
				Driver: newScriptedHarness(), Logf: func(string, ...any) {},
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := rc.Prompts.Launcher != nil; got != tc.wantOn {
				t.Fatalf("prompt launcher built = %v, want %v", got, tc.wantOn)
			}
			if want := []string{"my-agent", "--flag"}; !slices.Equal(rc.Prompts.Command, want) {
				t.Errorf("prompt command = %q, want %q", rc.Prompts.Command, want)
			}
			if rc.Prompts.Questions == nil {
				t.Error("no pending-question source")
			}
			sc, ok := rc.Status.(*prodStatusCollector)
			if !ok {
				t.Fatalf("rc.Status = %T, want *prodStatusCollector", rc.Status)
			}
			st := healthyState()
			st.Board.Fleet.Questions = []*hubpb.QuestionView{{Run: "run-7", QuestionId: "q-1", Question: "which db?"}}
			sc.targets = staticTargets{{RepoRoot: "/work/alpha", Local: true}}
			sc.localState = func(context.Context, supervisorTarget) (*hubpb.RepoState, error) { return st, nil }
			sc.localParks = func(supervisorTarget) ([]scheduler.HumanGatedPark, error) { return nil, nil }
			rep, err := sc.Collect(context.Background())
			if err != nil {
				t.Fatalf("status collect: %v", err)
			}
			hasQ := slices.Contains(anomalyKeys(rep), "status:question:alpha:run-7:q-1")
			if hasQ != tc.wantAnomaly {
				t.Errorf("status:question anomaly present = %v, want %v", hasQ, tc.wantAnomaly)
			}
			if len(runner.Calls) != 0 {
				t.Errorf("building the runner config ran %q", runner.Calls)
			}
		})
	}
}

// TestThinSupervisorWakes pins the thin
// server-backed mode: with [server] enabled and nothing on this host (no git
// repository, no bd, gh or git on PATH, no Vault token, deterministic plugins
// enabled in the config), `supervisor run` still starts, takes a SupervisorWake
// from the hub as a structured prompt for the LLM, and runs no local flow.
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/spec.md#Thin laptop supervisor cutover and server-backed CLI
func TestThinSupervisorWakes(t *testing.T) {
	isolateSupervisorMux(t)
	hub := hubserver.New(hubserver.Options{ServerVersion: "dev", AuthToken: supervisorTestToken})
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	hubCtx, stopHub := context.WithCancel(context.Background())
	hubDone := make(chan error, 1)
	go func() { hubDone <- hub.Serve(hubCtx, l) }()
	t.Cleanup(func() {
		stopHub()
		if err := <-hubDone; err != nil {
			t.Errorf("hub: %v", err)
		}
	})
	home := writeHubConfig(t, l.Addr().String(), true)
	writeUserGlobalConfig(t, home, "[server]\nenabled = true\naddress = \""+l.Addr().String()+"\"\n"+
		"[supervisor.closeout]\nenabled = true\n[supervisor.deploy]\nenabled = true\n[supervisor.self_release]\nenabled = true\nsource_repo = \"/srv/lotan-src\"\n"+
		"[supervisor.vault]\nenabled = true\naddress = \"http://127.0.0.1:1\"\n")
	t.Chdir(t.TempDir()) // not a git repository
	t.Setenv("PATH", t.TempDir())
	t.Setenv("VAULT_ADDR", "")
	t.Setenv("VAULT_TOKEN", "")

	harness := newScriptedHarness()
	ctx, cancel := context.WithCancel(context.Background())
	prevHarness, prevCtx := supervisorHarness, supervisorSignalContext
	supervisorHarness = func(config.SupervisorRuntime, string, string) supervisorrun.HarnessDriver { return harness }
	supervisorSignalContext = func() (context.Context, context.CancelFunc) { return context.WithCancel(ctx) }
	done := make(chan int, 1)
	exited := make(chan struct{})
	var stderr lockedBuffer
	t.Cleanup(func() {
		cancel()
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
		}
		supervisorHarness, supervisorSignalContext = prevHarness, prevCtx
	})
	go func() {
		defer close(exited)
		done <- run([]string{"supervisor", "run", "--id", "sup-thin"}, io.Discard, &stderr)
	}()

	waitSupervisor(t, "the supervisor to connect to the hub", func() bool {
		for _, s := range hub.Registry().Supervisors().GetSupervisors() {
			if s.GetSupervisorId() == "sup-thin" {
				return true
			}
		}
		select {
		case code := <-done:
			t.Fatalf("run ended with %d, stderr %q", code, stderr.String())
		default:
		}
		return false
	})
	// The bootstrap turn is active until the harness says it ended; wakes wait for that.
	harness.events <- supervisorrun.DriverEvent{Kind: supervisorrun.EventAgentEnd}
	wake := &hubpb.SupervisorWake{
		Flow: "deploy", Kind: "reauth-required", Target: "lotan-9", Summary: "vault token expired",
		DetailsJson: `{"severity":"escalate","facts":{"adapter":"prod"}}`,
	}
	waitSupervisor(t, "the wake to reach the harness", func() bool {
		// A wake sent before the stream registers is refused as offline; keep
		// sending until the runner takes one.
		_, _ = hub.SendSupervisorWake(context.Background(), wake)
		return harness.sawContaining("reauth-required exception (escalate)")
	})
	if !harness.sawContaining("vault token expired") || !harness.sawContaining("<untrusted-flow-data>") {
		t.Errorf("the wake prompt lacks the framed summary: %q", harness.seen)
	}

	st, err := supervisorrun.NewStore(home).Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Flows) != 0 {
		t.Errorf("a thin supervisor ran local flows: %+v", st.Flows)
	}
	if len(st.PendingApprovals) != 0 || len(st.ResolvedApprovals) != 0 {
		t.Errorf("a thin supervisor holds local approvals: %+v %+v", st.PendingApprovals, st.ResolvedApprovals)
	}
	cancel()
	select {
	case code := <-done:
		if code != exitOK {
			t.Fatalf("run = %d, stderr %q", code, stderr.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatal("run did not return after its context ended")
	}
}

// TestManagedSupervisorIgnoresCompact: a repository with [compact] enabled, a
// one-token threshold and a token probe still runs a managed `lotan supervisor
// run` on its own context policy. Context telemetry far past the [compact]
// threshold lands in the runner's state, yet no compactor is built, the token
// probe never runs and no reset line reaches the session.
// @spec-ref: openspec/specs/lotan/configuration/spec.md#`[compact]` remains scoped to legacy single-repo scheduler panes
func TestManagedSupervisorIgnoresCompact(t *testing.T) {
	probed := filepath.Join(t.TempDir(), "probed")
	probe := filepath.Join(t.TempDir(), "tokens.sh")
	if err := os.WriteFile(probe, []byte("#!/bin/sh\ntouch '"+probed+"'\necho 999999\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	prevCompactor := compactorFor
	t.Cleanup(func() { compactorFor = prevCompactor })
	compactorFor = func(config.Config, multiplexer.Client, *store.Store, string, string, map[string]string) (compactResetter, error) {
		t.Error("a managed supervisor built a [compact] compactor")
		return nil, os.ErrInvalid
	}
	const resetLine = "/compact-reset-sentinel"
	f := startSupervisorLayered(t, "sup-compact", "",
		"[compact]\nenabled = true\non_bead_closed = true\ntoken_threshold = 1\nreset_line = \""+resetLine+"\"\ntokens_command = [\""+probe+"\"]\n")

	f.harness.events <- supervisorrun.DriverEvent{Kind: supervisorrun.EventAgentEnd}
	f.harness.events <- supervisorrun.DriverEvent{Kind: supervisorrun.EventContextStats,
		Context: &supervisorrun.ContextMeter{EstimatedTokens: 500000, TrimHighTokens: 900000}}
	state := supervisorrun.NewStore(f.home)
	waitSupervisor(t, "the context telemetry in the runtime state", func() bool {
		s, err := state.Load()
		return err == nil && s.Context.EstimatedTokens == 500000
	})

	if _, err := os.Stat(probed); err == nil {
		t.Error("the [compact] tokens_command ran under a managed supervisor")
	}
	if f.harness.sawContaining(resetLine) {
		t.Errorf("the [compact] reset line reached the managed session: %q", f.harness.seen)
	}
}

// TestSupervisorHarnessDispatchesOnRuntimeHarness: [supervisor.runtime]
// harness picks the driver; "agy" gets the ACP driver, "pi" the RPC driver.
func TestSupervisorHarnessDispatchesOnRuntimeHarness(t *testing.T) {
	home := t.TempDir()
	for _, tc := range []struct {
		harness string
		want    func(supervisorrun.HarnessDriver) bool
	}{
		{config.SupervisorHarnessAgy, func(d supervisorrun.HarnessDriver) bool { _, ok := d.(*supervisorrun.AgyACPDriver); return ok }},
		{config.SupervisorHarnessPi, func(d supervisorrun.HarnessDriver) bool { _, ok := d.(*supervisorrun.PiRPCDriver); return ok }},
	} {
		t.Run(tc.harness, func(t *testing.T) {
			rt := config.SupervisorRuntime{Harness: tc.harness, Command: config.DefaultSupervisorCommandFor(tc.harness)}
			if d := supervisorHarness(rt, home, ""); !tc.want(d) {
				t.Fatalf("supervisorHarness(%q) = %T", tc.harness, d)
			}
		})
	}
}

// TestSupervisorSkillAppendNamesTheResolvedSkill: an agy supervisor session
// follows the skill below the core root: the user core
// (~/.lotan/user-assets) for a consumer — never the consumer checkout's own
// copy — else the legacy home-root install, else the user core's path even
// before it exists.
func TestSupervisorSkillAppendNamesTheResolvedSkill(t *testing.T) {
	write := func(t *testing.T, path string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("skill"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	userCore := func(home string) string { return filepath.Join(home, ".lotan", "user-assets", supervisorSkillRel) }
	for _, tc := range []struct {
		name  string
		files func(home, repo string) []string
		want  func(home, repo string) string
	}{
		{"none present falls back to the user core",
			func(string, string) []string { return nil },
			func(home, _ string) string { return userCore(home) }},
		{"legacy home-root install",
			func(home, _ string) []string { return []string{filepath.Join(home, supervisorSkillRel)} },
			func(home, _ string) string { return filepath.Join(home, supervisorSkillRel) }},
		{"user core beats the legacy install",
			func(home, _ string) []string {
				return []string{filepath.Join(home, supervisorSkillRel), userCore(home)}
			},
			func(home, _ string) string { return userCore(home) }},
		{"a consumer checkout's copy is never read",
			func(home, repo string) []string {
				return []string{filepath.Join(repo, supervisorSkillRel), userCore(home)}
			},
			func(home, _ string) string { return userCore(home) }},
		{"a consumer checkout's lone copy is not a fallback",
			func(_, repo string) []string { return []string{filepath.Join(repo, supervisorSkillRel)} },
			func(home, _ string) string { return userCore(home) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := adapterHome(t)
			repo := t.TempDir()
			for _, f := range tc.files(home, repo) {
				write(t, f)
			}
			got := supervisorSkillAppend(home, repo)
			if want := tc.want(home, repo); !strings.Contains(got, want) {
				t.Errorf("append = %q, want it to name %q", got, want)
			}
			if !strings.Contains(got, "supervisor plugins --json") {
				t.Errorf("append = %q, want the plugin gate command", got)
			}
		})
	}
}

// TestBuildSupervisorRunnerConfigThreadsHarnessToPrompts: the prompt panes
// learn the runtime harness so they pick its question tool.
// @spec-ref: openspec/specs/lotan/cli/spec.md#Harness-aware interactive prompt panes and legacy start hint
func TestBuildSupervisorRunnerConfigThreadsHarnessToPrompts(t *testing.T) {
	for _, h := range []string{config.SupervisorHarnessAgy, config.SupervisorHarnessPi} {
		t.Run(h, func(t *testing.T) {
			isolateSupervisorMux(t)
			repo, home := homeGitRepo(t)
			writeUserGlobalConfig(t, home, "[supervisor.runtime]\nharness = \""+h+"\"\ninteractive_prompt_enabled = false\n")
			opts := options{repo: repo}
			cfg, err := supervisorFlowConfig(opts, home)
			if err != nil {
				t.Fatal(err)
			}
			rc, err := buildSupervisorRunnerConfig(supervisorRunnerInputs{
				Opts: opts, Home: home, ID: "harness", Config: cfg,
				Driver: newScriptedHarness(), Logf: func(string, ...any) {},
			})
			if err != nil {
				t.Fatal(err)
			}
			if rc.Prompts.Harness != h {
				t.Errorf("Prompts.Harness = %q, want %q", rc.Prompts.Harness, h)
			}
		})
	}
}

// TestReconcileStartupAlertMCPServersRaisesNothingFromConfig: an MCP server
// absent from [supervisor.runtime.mcp_servers] no longer raises
// alert-source-unavailable at startup (agy may have it from its own
// configuration); only a failed poll does, and that record is sev1. Startup
// still resolves legacy keys and the records older startups raised, and keeps
// one the LLM raised.
func TestReconcileStartupAlertMCPServersRaisesNothingFromConfig(t *testing.T) {
	ctx := context.Background()
	home := fitHome(t)
	t.Setenv("HOME", home)
	store := supervisorrun.NewStore(home)
	esc := supervisorrun.NewEscalationStore(store, nil)
	discard := func(string, ...any) {}

	agy := config.DefaultSupervisor()
	agy.Runtime.Harness = config.SupervisorHarnessAgy
	agy.Alerts.Enabled = true
	agy.Alerts.Sources = map[string]config.AlertSource{
		"discord": {Enabled: true, Provider: "discord", Transport: "mcp", Server: "zaphon"},
	}
	reconcileStartupAlertMCPServers(ctx, store, agy, discard)
	if recs, err := esc.List(ctx); err != nil || len(recs) != 0 {
		t.Fatalf("after agy startup with the server only in the harness config: %+v, %v; want no escalation", recs, err)
	}

	// The LLM's poll really failed: its record is sev1.
	code, out, errOut := runCapture(t, "supervisor", "escalation", "record", "--flow", "alerts", "--kind", supervisorflows.AlertsWakeSourceDown,
		"--target", "discord|mcp-server-missing", "--summary", "MCP server zaphon missing in this session", "--json")
	if code != exitOK {
		t.Fatalf("record = %d stderr=%q", code, errOut)
	}
	var doc struct {
		Escalation supervisorrun.EscalationRecord
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Escalation.Severity != supervisorflows.Sev1 || doc.Escalation.Impact == "" {
		t.Fatalf("unreadable alerts escalation = %+v, want sev1 with an impact", doc.Escalation)
	}

	// Under pi it stays open (only a failed poll raised it); a legacy
	// three-segment key is pruned.
	if _, err := store.Update(func(s *supervisorrun.RuntimeState) {
		s.Escalations = append(s.Escalations, supervisorrun.EscalationRecord{
			ID: "esc-legacy", DedupKey: "alerts|alert-source-unavailable|norepo",
			Flow: supervisorflows.AlertsFlowName, Kind: supervisorflows.AlertsWakeSourceDown,
			Target: "norepo", Summary: "legacy pre-upgrade source down",
		})
	}); err != nil {
		t.Fatal(err)
	}
	pi := agy
	pi.Runtime.Harness = config.SupervisorHarnessPi
	reconcileStartupAlertMCPServers(ctx, store, pi, discard)
	recs, err := esc.List(ctx)
	if err != nil || len(recs) != 1 || recs[0].ID != doc.Escalation.ID {
		t.Fatalf("after pi startup = %+v, %v; want only the LLM's record", recs, err)
	}

	// Under agy too the LLM's record stays; the one an older startup raised
	// from configuration alone is resolved, as is any once the server is
	// configured.
	if _, err := store.Update(func(s *supervisorrun.RuntimeState) {
		s.Escalations = append(s.Escalations, supervisorrun.EscalationRecord{
			ID: "esc-old-startup", DedupKey: "alerts|alert-source-unavailable||other|mcp-server-missing",
			Flow: supervisorflows.AlertsFlowName, Kind: supervisorflows.AlertsWakeSourceDown, Target: "other|mcp-server-missing",
			Summary:        "Alert source other requires MCP server zaphon, which is absent from supervisor.runtime.mcp_servers",
			Recommendation: `Add [[supervisor.runtime.mcp_servers]] with name = "zaphon" to ~/.lotan/config.toml and restart supervisor run.`,
		})
	}); err != nil {
		t.Fatal(err)
	}
	agy.Alerts.Sources["other"] = agy.Alerts.Sources["discord"]
	reconcileStartupAlertMCPServers(ctx, store, agy, discard)
	if recs, err := esc.List(ctx); err != nil || len(recs) != 1 || recs[0].ID != doc.Escalation.ID {
		t.Fatalf("after agy startup = %+v, %v; want only the LLM's record", recs, err)
	}
	agy.Runtime.MCPServers = []config.SupervisorMCPServer{{Name: "zaphon", Type: "stdio", Command: "mcp-zaphon"}}
	reconcileStartupAlertMCPServers(ctx, store, agy, discard)
	if recs, err := esc.List(ctx); err != nil || len(recs) != 0 {
		t.Fatalf("after agy startup with the server configured = %+v, %v; want none", recs, err)
	}
}

func TestHubModeVaultLocalRenewOptIn(t *testing.T) {
	home := t.TempDir()
	srv := config.Server{Enabled: true, Address: "127.0.0.1:8080"}
	baseVault := config.SupervisorVault{
		Enabled:                 true,
		Address:                 "http://127.0.0.1:8200",
		RenewIntervalMinutes:    10,
		EscalateInteractiveAuth: true,
	}

	// Default (local_renew_in_hub_mode = false): zero local Vault renewer wired, startup passes.
	cfgDefault := config.Config{Supervisor: config.DefaultSupervisor()}
	cfgDefault.Supervisor.Vault = baseVault
	rcDefault, err := buildSupervisorRunnerConfig(supervisorRunnerInputs{
		Home: home, ID: "sup-hub", Server: srv, Config: cfgDefault,
		Driver: newScriptedHarness(), Logf: func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("default hub mode buildSupervisorRunnerConfig: %v", err)
	}
	if rcDefault.Vault != nil || rcDefault.VaultConfig.Enabled {
		t.Fatalf("default hub mode wired local Vault renewer: Vault=%v Enabled=%v, want nil/false", rcDefault.Vault, rcDefault.VaultConfig.Enabled)
	}
	if err := validateSupervisorStartup(rcDefault, cfgDefault, true); err != nil {
		t.Fatalf("default hub mode validateSupervisorStartup: %v", err)
	}

	// Explicit opt-in (local_renew_in_hub_mode = true): local Vault renewer wired and validated.
	cfgOptIn := config.Config{Supervisor: config.DefaultSupervisor()}
	cfgOptIn.Supervisor.Vault = baseVault
	cfgOptIn.Supervisor.Vault.LocalRenewInHubMode = true
	rcOptIn, err := buildSupervisorRunnerConfig(supervisorRunnerInputs{
		Home: home, ID: "sup-hub", Server: srv, Config: cfgOptIn,
		Driver: newScriptedHarness(), Logf: func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("opt-in hub mode buildSupervisorRunnerConfig: %v", err)
	}
	if rcOptIn.Vault == nil || !rcOptIn.VaultConfig.Enabled {
		t.Fatalf("opt-in hub mode did not wire local Vault renewer: Vault=%v Enabled=%v", rcOptIn.Vault, rcOptIn.VaultConfig.Enabled)
	}
	if err := validateSupervisorStartup(rcOptIn, cfgOptIn, true); err != nil {
		t.Fatalf("opt-in hub mode validateSupervisorStartup: %v", err)
	}
	// Dropping rc.Vault when opted in must fail startup validation.
	rcOptIn.Vault = nil
	if err := validateSupervisorStartup(rcOptIn, cfgOptIn, true); err == nil || !strings.Contains(err.Error(), `"vault"`) {
		t.Fatalf("opt-in hub mode without Vault renewer = %v, want vault wiring refusal", err)
	}
}

func TestStandaloneAlertMCPRoutingValidation(t *testing.T) {
	isolateSupervisorMux(t)
	repo, home := homeGitRepo(t)
	writeUserGlobalConfig(t, home, `[supervisor.alerts]
enabled = true
[supervisor.alerts.sources.homelab]
enabled = true
provider = "discord"
transport = "mcp"
server = "zaphon"
channel_patterns = ["alerts-*"]
`)

	// Repo-less config with --repo passes startup validation (inherits --repo).
	repoOpts := options{repo: repo}
	repoCfg, err := supervisorFlowConfig(repoOpts, home)
	if err != nil {
		t.Fatalf("supervisorFlowConfig(--repo): %v", err)
	}
	repoRC, err := buildSupervisorRunnerConfig(supervisorRunnerInputs{
		Opts: repoOpts, Home: home, ID: "sup-repo", Config: repoCfg,
		Driver: newScriptedHarness(), Logf: func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("buildSupervisorRunnerConfig(--repo): %v", err)
	}
	if err := validateSupervisorStartup(repoRC, repoCfg, false); err != nil {
		t.Fatalf("repo-less config with --repo failed validation: %v", err)
	}

	// Standalone user-scope (no repo) without target_repo or channel_repos fails closed naming the source.
	t.Chdir(t.TempDir())
	userCfg, err := supervisorFlowConfig(options{}, home)
	if err != nil {
		t.Fatalf("supervisorFlowConfig(user): %v", err)
	}
	userRC, err := buildSupervisorRunnerConfig(supervisorRunnerInputs{
		Home: home, ID: "sup-user", Config: userCfg,
		Driver: newScriptedHarness(), Logf: func(string, ...any) {},
	})
	if err != nil {
		t.Fatalf("buildSupervisorRunnerConfig(user): %v", err)
	}
	if err := validateSupervisorStartup(userRC, userCfg, false); err == nil || !strings.Contains(err.Error(), "supervisor.alerts.sources.homelab") {
		t.Fatalf("standalone user-scope mcp alert without routing = %v, want refusal naming supervisor.alerts.sources.homelab", err)
	}

	// Setting target_repo or channel_repos allows standalone user-scope startup.
	src := userCfg.Supervisor.Alerts.Sources["homelab"]
	src.TargetRepo = repo
	userCfg.Supervisor.Alerts.Sources["homelab"] = src
	if err := validateSupervisorStartup(userRC, userCfg, false); err != nil {
		t.Fatalf("standalone user-scope mcp alert with target_repo = %v, want nil", err)
	}
}
