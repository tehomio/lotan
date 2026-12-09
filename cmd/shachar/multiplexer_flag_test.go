package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
)

// bogusBackendRefusal is multiplexer.Parse's refusal of --multiplexer bogus.
// A command that threads opts.multiplexer into buildMultiplexer surfaces it;
// one that drops the flag (passing "") silently falls back to auto-detection.
const bogusBackendRefusal = `multiplexer backend must be one of auto, zellij, herdr, herdr-core, not "bogus"`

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
