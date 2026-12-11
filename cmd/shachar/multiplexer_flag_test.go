package main

import (
	"bytes"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/headless"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/tmux"
)

// bogusBackendRefusal is multiplexer.Parse's refusal of --multiplexer bogus.
// A command that threads opts.multiplexer into buildMultiplexer surfaces it;
// one that drops the flag (passing "") silently falls back to auto-detection.
const bogusBackendRefusal = `multiplexer backend must be one of auto, zellij, herdr, herdr-core, tmux, headless, not "bogus"`

// lifecycleRecordingClient installs a newLifecycleMux that records the
// (flag, session) it is called with.
func lifecycleRecordingClient(t *testing.T, client lifecycleMux) *[][2]string {
	t.Helper()
	old := newLifecycleMux
	var calls [][2]string
	newLifecycleMux = func(_ config.Config, flag, session string) (lifecycleMux, error) {
		calls = append(calls, [2]string{flag, session})
		return client, nil
	}
	t.Cleanup(func() { newLifecycleMux = old })
	return &calls
}

func requireHerdrFlagOnce(t *testing.T, calls *[][2]string) {
	t.Helper()
	if len(*calls) != 1 || (*calls)[0][0] != "herdr" {
		t.Fatalf("newLifecycleMux calls (flag, session) = %q, want exactly one with flag %q", *calls, "herdr")
	}
}

func TestAdoptForwardsMultiplexerFlagToLifecycleClient(t *testing.T) {
	opts, _ := lifecycleOptions(t)
	opts.multiplexer = "herdr"
	client := &lifecycleFakeZellij{snapshot: multiplexer.Snapshot{Panes: []multiplexer.PaneInfo{{PaneID: "terminal_1", Title: "tevel-a1 work", TabID: "1"}}}}
	calls := lifecycleRecordingClient(t, client)
	var out, errOut bytes.Buffer
	if got := runAdoptSubcommand([]string{"--pane", "terminal_1"}, opts, &out, &errOut); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, errOut.String())
	}
	requireHerdrFlagOnce(t, calls)
}

func TestBriefForwardsMultiplexerFlagToLifecycleClient(t *testing.T) {
	opts, state := lifecycleOptions(t)
	opts.multiplexer = "herdr"
	lifecycleRecord(t, state, "tevel-a1", events.RunAdopted, map[string]any{"pane_id": "terminal_1", "tab_id": 1})
	lifecycleRecord(t, state, "tevel-a1", events.WorkerStarted, map[string]any{})
	calls := lifecycleRecordingClient(t, &lifecycleFakeZellij{snapshot: lifecycleWorkerSnapshot("terminal_1")})
	var out, errOut bytes.Buffer
	if got := runBriefSubcommand([]string{"--run", "tevel-a1", "instruction"}, opts, &out, &errOut); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, errOut.String())
	}
	requireHerdrFlagOnce(t, calls)
}

func TestReleaseForwardsMultiplexerFlagToLifecycleClient(t *testing.T) {
	opts, state := lifecycleOptions(t)
	opts.multiplexer = "herdr"
	const runID = "tevel-release"
	lifecycleRecord(t, state, runID, events.RunSpawned, map[string]any{"pane_id": "terminal_9", "spawn": "spawn-9"})
	lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{"pid": 4242, "spawn": "spawn-9"})
	calls := lifecycleRecordingClient(t, &lifecycleFakeZellij{})
	var out, errOut bytes.Buffer
	if got := runReleaseSubcommand([]string{"--run", runID, "--keep-bead"}, opts, &out, &errOut); got != exitOK {
		t.Fatalf("exit=%d stdout=%q stderr=%q", got, out.String(), errOut.String())
	}
	requireHerdrFlagOnce(t, calls)
}

func TestCompactRefusesABogusMultiplexerFlag(t *testing.T) {
	isolateEnvironment(t)
	repo := writeTempRepo(t, "[compact]\nenabled = true\n")
	previous := compactorFor
	compactorFor = func(config.Config, multiplexer.Client, *store.Store, string, string, map[string]string) (compactResetter, error) {
		t.Fatal("compactorFor reached: --multiplexer never got to buildMultiplexer")
		return nil, nil
	}
	t.Cleanup(func() { compactorFor = previous })
	var stdout, stderr bytes.Buffer
	if got := runCompactSubcommand(nil, "", options{repo: repo, multiplexer: "bogus"}, &stdout, &stderr); got != exitError ||
		!strings.Contains(stderr.String(), bogusBackendRefusal) {
		t.Fatalf("exit=%d stderr=%q, want %d and %q", got, stderr.String(), exitError, bogusBackendRefusal)
	}
}

func TestUnregisteredTickRefusesABogusMultiplexerFlag(t *testing.T) {
	isolateEnvironment(t)
	conductRemoveZellijEnv(t)
	var errBuf bytes.Buffer
	oldErr := emitErr
	emitErr = &errBuf
	t.Cleanup(func() { emitErr = oldErr })
	var stdout, stderr bytes.Buffer
	opts := options{repo: t.TempDir(), stateDir: t.TempDir(), multiplexer: "bogus"}
	if got := runTickSubcommand(nil, opts, "", &stdout, &stderr); got != exitError ||
		!strings.Contains(errBuf.String()+stderr.String(), bogusBackendRefusal) {
		t.Fatalf("exit=%d emitErr=%q stderr=%q, want %d and %q", got, errBuf.String(), stderr.String(), exitError, bogusBackendRefusal)
	}
}

// The flag must reach BOTH constructors buildSeams calls (ambient and bound).
// A bogus flag alone would be masked by whichever site still got it, so the
// flag is valid ("herdr") and the configured backend is the bogus one: a site
// that drops the flag falls back to the config and surfaces the refusal.
func TestBuildSeamsThreadTheMultiplexerFlagToBothConstructors(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = t.TempDir()
	cfg.Multiplexer.Backend = "bogus"
	herdrRunner = refusingRunner{t}
	t.Cleanup(func() { herdrRunner = nil })
	seams := buildSeams(cfg, store.New(cfg, nil), options{multiplexer: "herdr"}, "", false, nil)
	if sched, err := seams.MakeScheduler(cfg, nil, nil); err != nil || sched == nil {
		t.Fatalf("MakeScheduler = %v, %v; want a scheduler (flag dropped?)", sched, err)
	}
	if compactor, err := seams.MakeCompactor(cfg, nil, "", ""); err != nil || compactor == nil {
		t.Fatalf("MakeCompactor = %v, %v; want a compactor (flag dropped?)", compactor, err)
	}
}

// And with nothing overriding it, a bogus flag is refused by both closures.
func TestBuildSeamsRefuseABogusMultiplexerFlag(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = t.TempDir()
	seams := buildSeams(cfg, store.New(cfg, nil), options{multiplexer: "bogus"}, "", false, nil)
	if _, err := seams.MakeScheduler(cfg, nil, nil); err == nil || !strings.Contains(err.Error(), bogusBackendRefusal) {
		t.Fatalf("MakeScheduler err = %v, want %q", err, bogusBackendRefusal)
	}
	if _, err := seams.MakeCompactor(cfg, nil, "", ""); err == nil || !strings.Contains(err.Error(), bogusBackendRefusal) {
		t.Fatalf("MakeCompactor err = %v, want %q", err, bogusBackendRefusal)
	}
}

// refusingRunner fails the test if anything tries to run a herdr command.
type refusingRunner struct{ t *testing.T }

func (r refusingRunner) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	r.t.Helper()
	r.t.Fatalf("herdr command attempted: %q", argv)
	return process.CommandResult{}, nil
}

// installTmux makes every tmux client this package builds drive a scripted
// runner, and refuses any herdr, herdr-core or zellij invocation.
func installTmux(t *testing.T) *process.RecordingRunner {
	t.Helper()
	runner := &process.RecordingRunner{}
	tmuxRunner = runner
	herdrRunner = refusingBackendRunner{t: t, backend: "herdr"}
	herdrCoreRunner = refusingBackendRunner{t: t, backend: "herdr-core"}
	zellijRunner = refusingBackendRunner{t: t, backend: "zellij"}
	t.Cleanup(func() {
		tmuxRunner = nil
		herdrRunner = nil
		herdrCoreRunner = nil
		zellijRunner = nil
	})
	return runner
}

func tmuxEnv() map[string]string {
	return map[string]string{multiplexer.EnvTmuxInside: "/tmp/tmux-1000/default,77,0", tmux.EnvPane: "%1"}
}

func TestTmuxIsSelectedByFlagConfigAndEnvironment(t *testing.T) {
	cases := []struct {
		name             string
		flag, configured string
		env              map[string]string
	}{
		{name: "flag", flag: "tmux"},
		{name: "config", configured: "tmux"},
		{name: "auto with $TMUX", flag: "auto", env: tmuxEnv()},
		{name: "no flag, auto config, $TMUX", env: tmuxEnv()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			runner := installTmux(t)
			runner.Register([]string{tmux.Bin, "list-panes", "-a"}, "%1\x1f@1\x1fhome\x1f0\x1f1\x1f$1\x1fmain\x1f\x1f\x1fh\n", 0)
			cfg := herdrCoreCfg(t)
			cfg.Multiplexer.Backend = "auto"
			if tc.configured != "" {
				cfg.Multiplexer.Backend = tc.configured
			}
			env := tc.env
			if env == nil {
				env = map[string]string{}
			}
			mux, err := buildMultiplexer(cfg, tc.flag, "", env)
			if err != nil {
				t.Fatalf("buildMultiplexer: %v", err)
			}
			if _, ok := mux.(*tmux.CLI); !ok {
				t.Fatalf("buildMultiplexer = %T, want *tmux.CLI", mux)
			}
			if _, err := mux.Snapshot(); err != nil {
				t.Fatal(err)
			}
			if len(runner.CallsMatching(tmux.Bin, "list-panes")) != 1 {
				t.Errorf("Snapshot ran %q, want one tmux list-panes", runner.Calls)
			}
		})
	}
}

func TestTmuxClientUsesPanesPerTabAndTheBoundSession(t *testing.T) {
	runner := installTmux(t)
	cfg := herdrCoreCfg(t)
	cfg.Multiplexer.PanesPerTab = 3
	runner.Register([]string{tmux.Bin, "new-window"}, "@5 %9\n", 0)
	mux := constructMultiplexer(cfg, multiplexer.BackendTmux, "fleet-b", tmuxEnv())
	if got := mux.Layout().WorkersPerTab; got != 3 {
		t.Errorf("Layout().WorkersPerTab = %d, want [multiplexer] panes_per_tab 3", got)
	}
	if _, err := mux.NewTab("", "w-slaves-1", ""); err != nil {
		t.Fatal(err)
	}
	if calls := runner.CallsMatching(tmux.Bin, "new-window"); len(calls) != 1 || !slices.Contains(calls[0], "=fleet-b:") {
		t.Errorf("new-window = %q, want the --session as the target", calls)
	}
}

func TestHeadlessNeedsNoMultiplexerAndKeepsItsStateUnderTheStateDir(t *testing.T) {
	installTmux(t) // any multiplexer command would fail the test
	cfg := herdrCoreCfg(t)
	for _, tc := range []struct{ flag, configured string }{{flag: "headless"}, {configured: "headless"}} {
		cfg.Multiplexer.Backend = "auto"
		if tc.configured != "" {
			cfg.Multiplexer.Backend = tc.configured
		}
		mux, err := buildMultiplexer(cfg, tc.flag, "", map[string]string{multiplexer.EnvTmuxInside: "x"})
		if err != nil {
			t.Fatalf("buildMultiplexer(%+v): %v", tc, err)
		}
		if _, ok := mux.(*headless.Client); !ok {
			t.Fatalf("buildMultiplexer(%+v) = %T, want *headless.Client", tc, mux)
		}
		if !mux.Inside() || mux.RequireInside() != nil {
			t.Error("a headless client is not inside")
		}
		tab, err := mux.NewTab("", "fleet-slaves", "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := mux.NewPane(tab, "bead-1", []string{"sleep", "30"}, "", true); err != nil {
			t.Fatal(err)
		}
		// A client built later, as by another command, sees the same pane.
		other, err := buildMultiplexer(cfg, tc.flag, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		snap, err := other.Snapshot()
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.PanesInTab(tab)) != 1 {
			t.Errorf("a second headless client sees %+v, want the pane the first started", snap.Panes)
		}
		for _, p := range snap.PanesInTab(tab) {
			if err := other.ClosePane(p.PaneID, ""); err != nil {
				t.Error(err)
			}
		}
	}
}

func TestDescribeMultiplexerNamesTmuxAndHeadless(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = "/state"
	got, ok := describeMultiplexer(cfg, "", "", tmuxEnv())
	if !ok || !strings.Contains(got, "multiplexer tmux (auto: TMUX is set)") || !strings.Contains(got, "/tmp/tmux-1000/default") {
		t.Errorf("tmux line = %q, %v", got, ok)
	}
	got, ok = describeMultiplexer(cfg, "headless", "", nil)
	if !ok || !strings.Contains(got, "multiplexer headless (--multiplexer)") || !strings.Contains(got, "/state/headless") {
		t.Errorf("headless line = %q, %v", got, ok)
	}
}

func TestTmuxAndHeadlessEndpoints(t *testing.T) {
	if got, want := muxEndpoint(multiplexer.BackendTmux, "ignored", tmuxEnv()), tmux.Endpoint(tmuxEnv()); got != want {
		t.Errorf("tmux endpoint = %q, want %q", got, want)
	}
	if got := muxEndpoint(multiplexer.BackendHeadless, "", nil); got != headlessEndpoint {
		t.Errorf("headless endpoint = %q", got)
	}
}
