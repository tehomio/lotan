package supervisorrun

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

type rig struct {
	t      *testing.T
	clock  *fakeClock
	drv    *fakeDriver
	store  *Store
	runner *Runner
	done   chan error
	n      int
}

// newRig runs a Runner on a fake clock and fake driver. All optional loops
// start disabled; mutate enables the ones a test exercises.
func newRig(t *testing.T, mutate func(*RunnerConfig)) *rig {
	t.Helper()
	rt := config.DefaultSupervisorRuntime()
	rt.TmpCleanupEnabled = false
	g := &rig{t: t, clock: newFakeClock(), drv: newFakeDriver(), store: NewStore(testHome(t)), done: make(chan error, 1)}
	cfg := RunnerConfig{SupervisorID: "host:default", Runtime: rt, Driver: g.drv, Store: g.store, Clock: g.clock}
	if mutate != nil {
		mutate(&cfg)
	}
	var err error
	if g.runner, err = NewRunner(cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { g.done <- g.runner.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := mustReceive(t, g.done, "runner exit"); err != nil {
			t.Errorf("Run = %v, want nil on shutdown", err)
		}
		g.drv.mu.Lock()
		defer g.drv.mu.Unlock()
		if !g.drv.closed {
			t.Error("runner did not close the driver")
		}
	})
	return g
}

func (g *rig) prompt() string { return mustReceive(g.t, g.drv.prompts, "a prompt") }

// noPrompt fails if a prompt is queued. Callers synchronize first (see sync).
func (g *rig) noPrompt() {
	g.t.Helper()
	select {
	case p := <-g.drv.prompts:
		g.t.Fatalf("unexpected prompt: %q", p)
	default:
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		runtime.Gosched()
	}
}

// sync returns once the orchestrator has handled every event emitted before
// it, by round-tripping a context-stats event through the state file.
func (g *rig) sync() {
	g.t.Helper()
	g.n++
	want := 1000 + g.n
	g.drv.events <- DriverEvent{Kind: EventContextStats, Context: &ContextMeter{EstimatedTokens: want}}
	eventually(g.t, "orchestrator to catch up", func() bool {
		s, _ := g.store.Load()
		return s.Context.EstimatedTokens == want
	})
}

// settle ends the active turn and waits for the orchestrator to see it.
func (g *rig) settle() {
	g.t.Helper()
	g.drv.emit(EventAgentEnd)
	g.sync()
}

// state loads the state file, treating a load error as "not yet" while the
// runner is writing; it fails only if the error persists.
func (g *rig) state() RuntimeState {
	g.t.Helper()
	var s RuntimeState
	var err error
	eventually(g.t, "a readable state file", func() bool {
		s, err = g.store.Load()
		return err == nil
	})
	return s
}

func TestQuietLoopsRunWithoutWakingTheLLM(t *testing.T) {
	vault := &fakeVault{calls: make(chan struct{}, 8)}
	tmp := &fakeTmp{used: []float64{30}, prunes: make(chan time.Time, 8)}
	status := &fakeStatus{calls: make(chan struct{}, 8)}
	var hub, local atomic.Int32
	hubSeen, localSeen := make(chan struct{}, 1), make(chan struct{}, 1)
	g := newRig(t, func(c *RunnerConfig) {
		c.Runtime.VaultRenewEnabled = true
		c.Runtime.TmpCleanupEnabled = true
		c.Vault, c.Tmp, c.Status = vault, tmp, status
		c.HubHeartbeat = func(context.Context, time.Time) error {
			hub.Add(1)
			select {
			case hubSeen <- struct{}{}:
			default:
			}
			return nil
		}
		c.LocalHeartbeat = func(context.Context, time.Time) error {
			local.Add(1)
			select {
			case localSeen <- struct{}{}:
			default:
			}
			return nil
		}
	})
	g.prompt() // session bootstrap
	g.settle()

	for _, d := range []time.Duration{HubHeartbeatInterval, LocalHeartbeatInterval, VaultRenewInterval, TmpCleanupInterval, 10 * time.Minute} {
		g.clock.waitFor(d)
	}
	g.clock.Advance(10 * time.Minute)
	mustReceive(t, vault.calls, "vault renew")
	mustReceive(t, status.calls, "status collect")
	mustReceive(t, hubSeen, "hub heartbeat")
	mustReceive(t, localSeen, "local heartbeat")
	eventually(t, "tmp measured", func() bool { tmp.mu.Lock(); defer tmp.mu.Unlock(); return tmp.n > 0 })

	g.sync()
	g.noPrompt()
	if len(tmp.prunes) != 0 {
		t.Error("/tmp pruned at 30% usage")
	}
	snap := g.state().LastStatusSnapshot
	if snap == nil || snap.SummaryText != "all quiet" || !snap.GeneratedAt.Equal(g.clock.Now()) {
		t.Fatalf("status snapshot = %+v, want the collected one stamped now", snap)
	}
}

func TestAnomaliesWakeTheLLMOnceAndCoalesce(t *testing.T) {
	vault := &fakeVault{err: errBoom, calls: make(chan struct{}, 8)}
	status := &fakeStatus{calls: make(chan struct{}, 8)}
	status.set(Anomaly{Key: "run:1", Summary: "run 1 is parked"})
	g := newRig(t, func(c *RunnerConfig) {
		c.Runtime.VaultRenewEnabled = true
		c.Vault, c.Status = vault, status
	})
	g.prompt() // bootstrap; its turn stays active, so wakes must wait for it
	g.clock.waitFor(VaultRenewInterval)

	g.clock.Advance(10 * time.Minute)
	mustReceive(t, vault.calls, "vault renew")
	mustReceive(t, status.calls, "status collect")
	g.sync()
	g.noPrompt()

	g.settle()
	wake := g.prompt()
	for _, want := range []string{"[vault]", "renewal failed", "[status]", "run 1 is parked"} {
		if !strings.Contains(wake, want) {
			t.Errorf("wake %q missing %q", wake, want)
		}
	}
	g.settle()

	// The same anomalies persisting do not wake again; a cleared one wakes
	// again when it returns.
	g.clock.Advance(10 * time.Minute)
	mustReceive(t, vault.calls, "vault renew")
	mustReceive(t, status.calls, "status collect")
	g.sync()
	g.noPrompt()

	status.set()
	g.clock.Advance(10 * time.Minute)
	mustReceive(t, status.calls, "status collect")
	mustReceive(t, vault.calls, "vault renew")
	g.sync()
	status.set(Anomaly{Key: "run:1", Summary: "run 1 is parked"})
	g.clock.Advance(10 * time.Minute)
	mustReceive(t, status.calls, "status collect")
	mustReceive(t, vault.calls, "vault renew")
	g.sync()
	if !strings.Contains(g.prompt(), "run 1 is parked") {
		t.Error("a returning anomaly did not wake the LLM")
	}
}

func TestVaultFailureWakeCarriesNoErrorText(t *testing.T) {
	const secret = "s.SEKRET-123"
	for _, tc := range []struct {
		name    string
		err     error
		wantSub string
	}{
		{"reauth", fmt.Errorf("token %s: %w", secret, ErrVaultReauth), "re-authentication"},
		{"other", fmt.Errorf("renew with token %s failed", secret), "renewal failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vault := &fakeVault{err: tc.err, calls: make(chan struct{}, 8)}
			g := newRig(t, func(c *RunnerConfig) {
				c.Runtime.VaultRenewEnabled = true
				c.Vault = vault
			})
			g.prompt()
			g.settle()
			g.clock.waitFor(VaultRenewInterval)
			g.clock.Advance(VaultRenewInterval)
			wake := g.prompt()
			if !strings.Contains(wake, tc.wantSub) {
				t.Errorf("wake = %q, want it to contain %q", wake, tc.wantSub)
			}
			if strings.Contains(wake, secret) {
				t.Errorf("wake = %q leaks the renewer's error text", wake)
			}
		})
	}
}

func TestTmpCleanupPrunesAboveSeventyAndWakesAboveEighty(t *testing.T) {
	for _, tc := range []struct {
		name     string
		used     []float64 // before prune, after prune
		wantWake bool
	}{
		{"recovers", []float64{75, 60}, false},
		{"stays full", []float64{90, 85}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tmp := &fakeTmp{used: tc.used, prunes: make(chan time.Time, 8)}
			g := newRig(t, func(c *RunnerConfig) {
				c.Runtime.TmpCleanupEnabled = true
				c.Tmp = tmp
			})
			g.prompt()
			g.settle()
			g.clock.waitFor(TmpCleanupInterval)
			g.clock.Advance(TmpCleanupInterval)

			cutoff := mustReceive(t, tmp.prunes, "prune")
			if want := g.clock.Now().Add(-TmpPruneAge); !cutoff.Equal(want) {
				t.Errorf("prune cutoff = %v, want %v", cutoff, want)
			}
			if tc.wantWake {
				if wake := g.prompt(); !strings.Contains(wake, "/tmp") || !strings.Contains(wake, "85%") {
					t.Errorf("wake = %q", wake)
				}
				return
			}
			g.sync()
			g.noPrompt()
		})
	}
}

func TestTmpFSPrunesOnlyDeadOwnedTempDirs(t *testing.T) {
	root := t.TempDir()
	old := time.Now().Add(-5 * time.Hour)
	mk := func(name string, mod time.Time) {
		dir := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, "sub", "f")
		if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{file, filepath.Join(dir, "sub"), dir} {
			if err := os.Chtimes(p, mod, mod); err != nil {
				t.Fatal(err)
			}
		}
	}
	mk("pytest-of-agent", old)
	mk("tmp-old", old)
	mk("tmp-fresh", time.Now())
	mk("keep-old", old) // not a temp-dir pattern
	// An old tree with one recently touched file deep inside is live.
	mk("pytest-live", old)
	if err := os.Chtimes(filepath.Join(root, "pytest-live", "sub", "f"), time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}

	n, err := TmpFS{Root: root}.Prune(context.Background(), time.Now().Add(-2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("pruned %d dirs, want 2", n)
	}
	for name, want := range map[string]bool{"pytest-of-agent": false, "tmp-old": false, "tmp-fresh": true, "keep-old": true, "pytest-live": true} {
		_, err := os.Stat(filepath.Join(root, name))
		if exists := err == nil; exists != want {
			t.Errorf("%s exists = %v, want %v", name, exists, want)
		}
	}
}

func TestHumanInputAlwaysReachesTheLLM(t *testing.T) {
	g := newRig(t, nil)
	g.prompt()
	// A turn is active: messages queue as follow-ups, none is dropped.
	for _, text := range []string{"first", "second"} {
		if err := g.runner.Send(context.Background(), Input{Kind: InputMessage, Text: text}); err != nil {
			t.Fatal(err)
		}
		if got := g.prompt(); got != text {
			t.Errorf("prompt = %q, want %q", got, text)
		}
	}
	// An operator wake is an anomaly-style wake and waits for the turn to end.
	if err := g.runner.Send(context.Background(), Input{Kind: InputControl, Action: "wake"}); err != nil {
		t.Fatal(err)
	}
	g.sync()
	g.noPrompt()
	g.settle()
	if !strings.Contains(g.prompt(), "operator") {
		t.Error("operator wake did not reach the LLM")
	}
}

func TestRecycleWaitsForTurnSubagentsAndApprovalsToDrain(t *testing.T) {
	g := newRig(t, func(c *RunnerConfig) { c.Runtime.IdleRecycleMinutes = 45 })
	ctx := context.Background()
	g.prompt() // bootstrap turn is active

	if err := g.runner.Send(ctx, Input{Kind: InputControl, Action: "recycle"}); err != nil {
		t.Fatal(err)
	}
	g.drv.events <- DriverEvent{Kind: EventSubagentState, SubagentID: "sub-1", SubagentInfo: &SubagentRecord{ID: "sub-1", Status: "running"}}
	if err := g.runner.Send(ctx, Input{Kind: InputApprovalRequest, Approval: &ApprovalRecord{ID: "apr-1", Summary: "deploy x"}}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "approval recorded", func() bool { return len(g.state().PendingApprovals) == 1 })
	g.sync()
	if s := g.state(); !s.RecyclePending || s.RecycleReason != "operator request" || len(s.InFlightSubagents) != 1 {
		t.Fatalf("state = %+v, want recycle pending behind a subagent and an approval", s)
	}

	assertNoRecycle := func(why string) {
		t.Helper()
		g.sync()
		select {
		case <-g.drv.newSessions:
			t.Fatalf("recycled while %s", why)
		default:
		}
	}
	assertNoRecycle("a turn was active")

	g.settle()
	assertNoRecycle("a subagent and an approval were outstanding")

	g.drv.events <- DriverEvent{Kind: EventSubagentState, SubagentID: "sub-1", SubagentInfo: &SubagentRecord{ID: "sub-1", Status: "completed"}}
	assertNoRecycle("an approval was outstanding")

	// The decision itself prompts the LLM; the recycle waits for that turn.
	if err := g.runner.Send(ctx, Input{Kind: InputApproval, ApprovalID: "apr-1", Decision: "approve"}); err != nil {
		t.Fatal(err)
	}
	if got := g.prompt(); !strings.Contains(got, "apr-1") || !strings.Contains(got, "approve") {
		t.Errorf("decision prompt = %q", got)
	}
	assertNoRecycle("the decision turn was active")

	g.settle()
	boot := mustReceive(t, g.drv.newSessions, "the drained recycle")
	if !strings.Contains(boot, "session 1") {
		t.Errorf("bootstrap = %q, want the new generation", boot)
	}
	eventually(t, "recycle recorded", func() bool {
		s := g.state()
		return s.SessionGeneration == 1 && !s.RecyclePending
	})
}

func TestIdleRecycleRunsOnceTheHarnessIsIdle(t *testing.T) {
	g := newRig(t, func(c *RunnerConfig) { c.Runtime.IdleRecycleMinutes = 45 })
	g.prompt()
	g.settle()
	g.clock.waitFor(45 * time.Minute)
	g.clock.Advance(45 * time.Minute)
	if boot := mustReceive(t, g.drv.newSessions, "idle recycle"); !strings.Contains(boot, "idle for 45 minutes") {
		t.Errorf("bootstrap = %q", boot)
	}
}

func TestFingerprintChangeRecyclesAndRecordsTheNewFingerprint(t *testing.T) {
	plugins := &fakePlugins{fp: "fp-1"}
	g := newRig(t, func(c *RunnerConfig) { c.Plugins = plugins })
	g.prompt()
	g.settle()
	if got := g.state().PluginFingerprint; got != "fp-1" {
		t.Fatalf("fingerprint = %q at start", got)
	}

	plugins.set("fp-2")
	g.clock.waitFor(PluginPollInterval)
	g.clock.Advance(PluginPollInterval)
	mustReceive(t, g.drv.newSessions, "fingerprint recycle")
	eventually(t, "fingerprint recorded", func() bool {
		s := g.state()
		return s.PluginFingerprint == "fp-2" && !s.RecyclePending && s.SessionGeneration == 1
	})
}

func TestLivePluginChangeRecyclesAndRecordsActivePlugins(t *testing.T) {
	var mu sync.Mutex
	cfg := config.Config{RepoRoot: t.TempDir()}
	load := func(context.Context) (config.Config, error) {
		mu.Lock()
		defer mu.Unlock()
		return cfg, nil
	}
	g := newRig(t, func(c *RunnerConfig) { c.Plugins = NewLivePluginRegistry(load) })
	g.prompt()
	g.settle()
	before := g.state()
	if len(before.ActiveSkills) != 0 || before.PluginFingerprint == "" {
		t.Fatalf("initial state = %+v", before)
	}

	mu.Lock()
	cfg.Supervisor.Closeout.Enabled = true
	mu.Unlock()
	g.clock.waitFor(PluginPollInterval)
	g.clock.Advance(PluginPollInterval)
	mustReceive(t, g.drv.newSessions, "plugin recycle")
	eventually(t, "plugin change recorded", func() bool {
		s := g.state()
		return s.PluginFingerprint != before.PluginFingerprint && !s.RecyclePending &&
			slices.Contains(s.ActiveSkills, "lotan-supervisor-closeout") &&
			slices.ContainsFunc(s.ActivePlugins, func(p ActivePlugin) bool { return p.Name == "closeout" && p.Enabled })
	})
}

func TestCrashedDriverRestartsWithBackoffAndRehydrates(t *testing.T) {
	g := newRig(t, func(c *RunnerConfig) {
		c.Driver.(*fakeDriver).failStart(3, errBoom) // the second restart attempt fails
		if _, err := c.Store.Update(func(s *RuntimeState) {
			s.InFlightSubagents = []SubagentRecord{{ID: "sub-9", Kind: "deploy", Target: "epic-9", Status: "running"}}
		}); err != nil {
			t.Fatal(err)
		}
	})
	if boot := g.prompt(); !strings.Contains(boot, "sub-9") {
		t.Errorf("initial prompt = %q, want the persisted subagent re-hydrated", boot)
	}
	g.settle()
	if n := len(g.state().InFlightSubagents); n != 0 {
		t.Errorf("%d stale subagents in flight after the re-hydrating prompt", n)
	}
	g.drv.events <- DriverEvent{Kind: EventSubagentState, SubagentID: "sub-10", SubagentInfo: &SubagentRecord{ID: "sub-10", Kind: "deploy", Status: "running"}}
	g.sync()
	crash := func() {
		g.drv.events <- DriverEvent{Kind: EventProcessExit, Err: "exit status 3"}
	}
	restartAfter := func(d time.Duration, starts int) {
		t.Helper()
		g.clock.waitFor(d)
		g.clock.Advance(d - time.Millisecond)
		g.sync()
		if got := g.drv.startCount(); got != starts-1 {
			t.Fatalf("started %d times before the %v backoff elapsed, want %d", got, d, starts-1)
		}
		g.clock.Advance(time.Millisecond)
		eventually(t, "restart", func() bool { return g.drv.startCount() == starts })
	}

	crash()
	restartAfter(time.Second, 2)
	if boot := g.prompt(); !strings.Contains(boot, "sub-10") {
		t.Errorf("restart prompt = %q, want the in-flight subagent re-hydrated", boot)
	}
	g.settle()
	if n := len(g.state().InFlightSubagents); n != 0 {
		t.Errorf("%d dead subagents still block a recycle after the restart", n)
	}

	crash()
	restartAfter(2*time.Second, 3) // start #3 fails
	restartAfter(4*time.Second, 4)
	g.prompt()

	// A harness that stayed up for a minute starts over at the minimum.
	g.clock.Advance(time.Minute)
	crash()
	restartAfter(time.Second, 5)
}
