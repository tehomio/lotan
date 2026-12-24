package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/worker"
)

// TestQAProbeCLIHelper is re-executed as a subprocess by
// TestQAProbeLauncherIsolatesParentRunLeaseJournalAndGoCache so the real
// .lotan/scripts/qa_probe.py launcher drives the real cli.run entrypoint
// without needing to compile cmd/lotan during unit tests.
func TestQAProbeCLIHelper(t *testing.T) {
	if os.Getenv("QA_PROBE_CLI_HELPER") != "1" {
		return
	}
	var args []string
	for i, arg := range os.Args {
		if arg == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	os.Exit(run(args, os.Stdout, os.Stderr))
}

func TestProbeGuardRefusesMutatingCommands(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	t.Setenv("PATH", t.TempDir())
	t.Setenv(repoEnv, t.TempDir())
	t.Setenv(envQAProbe, "1")
	t.Setenv(worker.EnvRun, "tevel-live")
	t.Setenv(config.StateDirEnv, t.TempDir())

	mutating := [][]string{
		{"security", "record", "--source", "ci", "--format", "generic", "x.json"},
		{"security", "audit"},
		{"security", "audit", "--list=false"},
		{"security", "rotate", "--rule", "r"},
		{"security", "rotate", "--rule", "--list"},
		{"security", "rotate", "--rule", "r", "--", "--list"},
		{"security", "rotate", "--list=bogus"},
		{"security", "bogus"},
		{"release"},
		{"blocked", "--reason", "probe"},
		{"ask", "--no-wait", "--question", "probe?"},
		{"drain", "add", "tevel-epic"},
		{"update"},
		{"done"},
		{"exhausted", "--reason", "probe"},
		{"archive", "--run", "tevel-live"},
		{"disk", "gc", "--apply"},
		{"fallback", "on"},
		{"devops", "record", "--push"},
		{"devops", "record", "--format", "junit", "--store"},
		{"supervisor", "start"},
		{"devops", "status", "--local", "--refresh"},
		{"devops", "report", "-refresh=true"},
		{"devops", "record", "--format", "go-test-json", "--suite", "s", "--input", "in.json", "--workflow", "--", "--store"},
		{"devops", "report", "--local", "--hub-repo", "--", "--refresh"},
	}
	for _, argv := range mutating {
		t.Run(strings.Join(argv, " "), func(t *testing.T) {
			var out, errb bytes.Buffer
			got := run(argv, &out, &errb)
			if got != exitError {
				t.Fatalf("run(%v) = %d, want %d; stdout=%q stderr=%q", argv, got, exitError, out.String(), errb.String())
			}
			if !strings.Contains(errb.String(), envQAProbe) {
				t.Fatalf("stderr = %q, want mention of %s", errb.String(), envQAProbe)
			}
		})
	}

	t.Run("whitespace LOTAN_QA_PROBE still refuses", func(t *testing.T) {
		t.Setenv(envQAProbe, "   ")
		var out, errb bytes.Buffer
		if got := run([]string{"baseline", "build"}, &out, &errb); got != exitError {
			t.Fatalf("run(baseline build) = %d, want %d; stdout=%q stderr=%q", got, exitError, out.String(), errb.String())
		}
	})

	t.Run("read-only devops and supervisor verbs are allowed under probe marker", func(t *testing.T) {
		for _, argv := range [][]string{
			{"devops", "check", "--local"},
			{"devops", "status", "--local"},
			{"devops", "report", "--local"},
			{"devops", "record", "--format", "generic"},
			{"devops", "report", "--local", "--refresh=false"},
			{"supervisor", "devops", "--json"},
			{"supervisor", "plugins", "--json"},
			{"security"},
			{"security", "--help"},
			{"security", "status"},
			{"security", "list", "--json"},
			{"security", "show", "id"},
			{"security", "audit", "--list"},
			{"security", "audit", "--list=1"},
			{"security", "audit", "--help"},
			{"security", "rotate", "--list"},
			{"security", "rotate", "--list=t", "--rotation-status", "failed"},
			{"security", "rotate", "--rule", "r", "--list"},
		} {
			if probeGuardRefuses(argv[0], argv[1:]) {
				t.Errorf("probeGuardRefuses(%v) = true, want false", argv)
			}
		}
		var out, errb bytes.Buffer
		if got := run([]string{"supervisor", "plugins", "--json"}, &out, &errb); got != exitOK {
			t.Fatalf("run(supervisor plugins --json) = %d, want %d; stdout=%q stderr=%q", got, exitOK, out.String(), errb.String())
		}
		if strings.Contains(errb.String(), envQAProbe) {
			t.Fatalf("stderr = %q, must not mention %s", errb.String(), envQAProbe)
		}
		out.Reset()
		errb.Reset()
		if got := run([]string{"supervisor", "security", "--json"}, &out, &errb); got != exitOK {
			t.Fatalf("run(supervisor security --json) = %d, want %d; stdout=%q stderr=%q", got, exitOK, out.String(), errb.String())
		}
	})

	t.Run("read-only status is allowed under probe marker", func(t *testing.T) {
		var out, errb bytes.Buffer
		if got := run([]string{"status"}, &out, &errb); got != exitOK {
			t.Fatalf("run(status) = %d, want %d; stdout=%q stderr=%q", got, exitOK, out.String(), errb.String())
		}
		if strings.Contains(errb.String(), envQAProbe) {
			t.Fatalf("stderr = %q, must not mention %s", errb.String(), envQAProbe)
		}
	})
}

// TestProbeGuardRefusedSecurityRecordWritesNothing proves a refused
// `security record` never opens the standalone security store: unguarded, the
// same invocation creates $HOME/.lotan/repos/<key>/security.sqlite.
func TestProbeGuardRefusedSecurityRecordWritesNothing(t *testing.T) {
	home := daemonHome(t)
	repo := gitRepoAt(t, t.TempDir(), "app", "https://github.com/Acme/App.git")
	stateDir := t.TempDir()
	t.Setenv(config.StateDirEnv, stateDir)
	t.Setenv(envQAProbe, "1")
	report := writeSecurityReport(t, securityGenericReport)

	var out, errb bytes.Buffer
	argv := []string{"--repo", repo, "security", "record", "--source", "ci", "--format", "generic", report}
	if got := run(argv, &out, &errb); got != exitError {
		t.Fatalf("run(%v) = %d, want %d; stdout=%q stderr=%q", argv, got, exitError, out.String(), errb.String())
	}
	if !strings.Contains(errb.String(), envQAProbe) {
		t.Fatalf("stderr = %q, want mention of %s", errb.String(), envQAProbe)
	}
	if entries, err := os.ReadDir(stateDir); err != nil || len(entries) != 0 {
		t.Fatalf("state dir = %v (err %v), want empty", entries, err)
	}
	if _, err := os.Stat(filepath.Join(home, ".lotan")); !os.IsNotExist(err) {
		t.Fatalf("stat $HOME/.lotan err = %v, want not-exist", err)
	}
}

func TestReleaseWithoutRunFlagRefusesLiveAgentUnlessTerminalStep(t *testing.T) {
	seedLiveRun := func(t *testing.T, phase string, spawnEnv, completed, exited bool) (options, string, string) {
		t.Helper()
		opts, state := lifecycleOptions(t)
		const runID = "tevel-live"
		t.Setenv(envQAProbe, "")
		t.Setenv(worker.EnvRun, runID)
		lifecycleRecord(t, state, runID, events.RunSpawned, map[string]any{
			"pane_id":   "",
			"spawn":     "spawn-42",
			"spawn_env": spawnEnv,
		})
		lifecycleRecord(t, state, runID, events.WorkerStarted, map[string]any{
			"pid":   4242,
			"spawn": "spawn-42",
		})
		if phase != "" {
			lifecycleRecord(t, state, runID, events.WorkerPhase, map[string]any{"phase": phase})
		}
		if completed {
			lifecycleRecord(t, state, runID, events.WorkerCompleted, map[string]any{"spawn": "spawn-42"})
		}
		if exited {
			cfg := config.DefaultConfig(t.TempDir())
			cfg.StateDir = state
			if _, err := store.New(cfg, func() time.Time { return time.Unix(2, 0) }).Record(
				runID, events.WorkerFinished, map[string]any{"exit_code": 0, "spawn": "spawn-42"}, events.ActorWorker,
			); err != nil {
				t.Fatal(err)
			}
		}
		fakeBeads := new(lifecycleFakeBeads)
		oldBeads := newLifecycleBeads
		newLifecycleBeads = func(string) lifecycleBeads { return fakeBeads }
		t.Cleanup(func() { newLifecycleBeads = oldBeads })
		return opts, state, runID
	}

	stubAlive := func(t *testing.T, alive bool) {
		t.Helper()
		oldOpen := lifecycleOpenProcess
		lifecycleOpenProcess = terminate.KillOpener(func(_ int, _ syscall.Signal) error {
			if alive {
				return nil
			}
			return syscall.ESRCH
		})
		t.Cleanup(func() { lifecycleOpenProcess = oldOpen })
	}

	t.Run("refuses live non-terminal run without --run and leaves journal intact", func(t *testing.T) {
		opts, state, runID := seedLiveRun(t, "build-direct.qa-verify", true, false, false)
		t.Setenv(worker.EnvSpawn, "spawn-42")
		stubAlive(t, true)

		journalPath := filepath.Join(state, "runs", runID, journal.JournalFilename)
		before, err := os.ReadFile(journalPath)
		if err != nil {
			t.Fatalf("read journal before: %v", err)
		}

		var out, errb bytes.Buffer
		if got := runReleaseSubcommand([]string{"--keep-bead"}, opts, &out, &errb); got != exitError {
			t.Fatalf("exit = %d, want %d; stdout=%q stderr=%q", got, exitError, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "still alive") {
			t.Fatalf("stderr = %q, want live-agent refusal", errb.String())
		}
		after, err := os.ReadFile(journalPath)
		if err != nil {
			t.Fatalf("read journal after: %v", err)
		}
		if !bytes.Equal(before, after) {
			t.Fatalf("journal changed on refused release:\nbefore:\n%s\nafter:\n%s", before, after)
		}
	})

	t.Run("allows live run at its own .end terminal step with matching spawn token", func(t *testing.T) {
		opts, _, _ := seedLiveRun(t, "build-direct.end", true, false, false)
		t.Setenv(worker.EnvSpawn, "spawn-42")
		stubAlive(t, true)

		var out, errb bytes.Buffer
		if got := runReleaseSubcommand([]string{"--keep-bead"}, opts, &out, &errb); got != exitOK {
			t.Fatalf("exit = %d, want %d; stdout=%q stderr=%q", got, exitOK, out.String(), errb.String())
		}
	})

	t.Run("allows live run after worker.completed with matching spawn token", func(t *testing.T) {
		opts, _, _ := seedLiveRun(t, "build-direct.deploy-close", true, true, false)
		t.Setenv(worker.EnvSpawn, "spawn-42")
		stubAlive(t, true)

		var out, errb bytes.Buffer
		if got := runReleaseSubcommand([]string{"--keep-bead"}, opts, &out, &errb); got != exitOK {
			t.Fatalf("exit = %d, want %d; stdout=%q stderr=%q", got, exitOK, out.String(), errb.String())
		}
	})

	t.Run("refuses terminal step when LOTAN_SPAWN does not match SpawnToken", func(t *testing.T) {
		opts, _, _ := seedLiveRun(t, "build-direct.end", true, false, false)
		t.Setenv(worker.EnvSpawn, "wrong-spawn")
		stubAlive(t, true)

		var out, errb bytes.Buffer
		if got := runReleaseSubcommand([]string{"--keep-bead"}, opts, &out, &errb); got != exitError {
			t.Fatalf("exit = %d, want %d; stdout=%q stderr=%q", got, exitError, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "still alive") {
			t.Fatalf("stderr = %q, want live-agent refusal", errb.String())
		}
	})

	t.Run("refuses non-terminal run when pid returns ESRCH but LOTAN_SPAWN matches", func(t *testing.T) {
		opts, _, _ := seedLiveRun(t, "build-direct.qa-verify", true, false, false)
		t.Setenv(worker.EnvSpawn, "spawn-42")
		stubAlive(t, false)

		var out, errb bytes.Buffer
		if got := runReleaseSubcommand([]string{"--keep-bead"}, opts, &out, &errb); got != exitError {
			t.Fatalf("exit = %d, want %d; stdout=%q stderr=%q", got, exitError, out.String(), errb.String())
		}
		if !strings.Contains(errb.String(), "still alive") {
			t.Fatalf("stderr = %q, want live-agent refusal", errb.String())
		}
	})

	t.Run("allows release without --run when worker pid is dead", func(t *testing.T) {
		opts, _, _ := seedLiveRun(t, "build-direct.qa-verify", true, false, false)
		t.Setenv(worker.EnvSpawn, "")
		stubAlive(t, false)

		var out, errb bytes.Buffer
		if got := runReleaseSubcommand([]string{"--keep-bead"}, opts, &out, &errb); got != exitOK {
			t.Fatalf("exit = %d, want %d; stdout=%q stderr=%q", got, exitOK, out.String(), errb.String())
		}
	})

	t.Run("allows release without --run when worker has exited", func(t *testing.T) {
		opts, _, _ := seedLiveRun(t, "build-direct.qa-verify", true, false, true)
		t.Setenv(worker.EnvSpawn, "spawn-42")
		stubAlive(t, true)

		var out, errb bytes.Buffer
		if got := runReleaseSubcommand([]string{"--keep-bead"}, opts, &out, &errb); got != exitOK {
			t.Fatalf("exit = %d, want %d; stdout=%q stderr=%q", got, exitOK, out.String(), errb.String())
		}
	})

	t.Run("allows explicit --run even while worker pid is alive", func(t *testing.T) {
		opts, _, runID := seedLiveRun(t, "build-direct.qa-verify", true, false, false)
		t.Setenv(worker.EnvSpawn, "spawn-42")
		stubAlive(t, true)

		var out, errb bytes.Buffer
		if got := runReleaseSubcommand([]string{"--run", runID, "--keep-bead"}, opts, &out, &errb); got != exitOK {
			t.Fatalf("exit = %d, want %d; stdout=%q stderr=%q", got, exitOK, out.String(), errb.String())
		}
	})
}

func TestQAProbeLauncherIsolatesParentRunLeaseJournalAndGoCache(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not on PATH")
	}
	repoRoot, err := filepath.Abs("../..")
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	script := filepath.Join(repoRoot, ".lotan", "scripts", "qa_probe.py")

	// Seed a realistic live parent run with a hub lease and live journal.
	opts, parentState := lifecycleOptions(t)
	const runID = "lotan-parent-live"
	const leaseID = "lease-parent-42"
	lifecycleRecord(t, parentState, runID, events.RunClaimed, map[string]any{
		events.RunClaimedLeaseIDKey:      leaseID,
		events.RunClaimedFencingTokenKey: 7,
	})
	lifecycleRecord(t, parentState, runID, events.RunSpawned, map[string]any{
		"pane_id":   "",
		"spawn":     "spawn-parent-1",
		"spawn_env": true,
	})
	lifecycleRecord(t, parentState, runID, events.WorkerStarted, map[string]any{
		"pid":   os.Getpid(),
		"spawn": "spawn-parent-1",
	})
	lifecycleRecord(t, parentState, runID, events.WorkerPhase, map[string]any{
		"phase": "build-direct.qa-verify",
	})

	parentJournal := filepath.Join(parentState, "runs", runID, journal.JournalFilename)
	beforeJournal, err := os.ReadFile(parentJournal)
	if err != nil {
		t.Fatalf("read parent journal: %v", err)
	}

	parentHome := t.TempDir()
	parentGoCache := t.TempDir()
	parentGoBin := t.TempDir()
	parentXDGData := t.TempDir()
	parentXDGRuntime := t.TempDir()
	sentinelPath := filepath.Join(parentGoCache, "sentinel.a")
	if err := os.WriteFile(sentinelPath, []byte("keep-host-cache"), 0o600); err != nil {
		t.Fatalf("write parent GOCACHE sentinel: %v", err)
	}

	parentEnv := []string{
		"PATH=" + filepath.Dir(python),
		"HOME=" + parentHome,
		"GOCACHE=" + parentGoCache,
		"GOBIN=" + parentGoBin,
		"XDG_DATA_HOME=" + parentXDGData,
		"XDG_RUNTIME_DIR=" + parentXDGRuntime,
		"LOTAN_RUN=" + runID,
		"LOTAN_HUB_LEASE=" + leaseID,
		"LOTAN_STATE_DIR=" + parentState,
		"LOTAN_JOURNAL=" + parentJournal,
		"LOTAN_REPO=" + opts.repo,
		"LOTAN_SPAWN=spawn-parent-1",
		"BEADS_ACTOR=lotan-hub",
		"BEADS_DIR=" + filepath.Join(parentHome, ".beads"),
		"DOLT_ROOT_PATH=" + filepath.Join(parentHome, ".dolt"),
		"QA_PROBE_CLI_HELPER=1",
	}

	// 1. Verify the launcher scrubs LOTAN_*, BEADS_*, and DOLT_*, isolates
	//    HOME/XDG/state/GOCACHE/GOBIN, disables GOTELEMETRY, sets LOTAN_QA_PROBE=1,
	//    and wiping probe GOCACHE leaves parent GOCACHE intact.
	inspectCode := `import json, os, shutil
gocache = os.environ["GOCACHE"]
with open(os.path.join(gocache, "probe.a"), "w") as f:
    f.write("ephemeral")
shutil.rmtree(gocache)
print(json.dumps({
    "home": os.environ.get("HOME", ""),
    "state": os.environ.get("LOTAN_STATE_DIR", ""),
    "gocache": gocache,
    "gobin": os.environ.get("GOBIN", ""),
    "gotelemetry": os.environ.get("GOTELEMETRY", ""),
    "xdg_data": os.environ.get("XDG_DATA_HOME", ""),
    "xdg_runtime": os.environ.get("XDG_RUNTIME_DIR", ""),
    "probe_marker": os.environ.get("LOTAN_QA_PROBE", ""),
    "lotan_keys": sorted(k for k in os.environ if k.startswith("LOTAN_")),
    "beads_keys": sorted(k for k in os.environ if k.startswith("BEADS_")),
    "dolt_keys": sorted(k for k in os.environ if k.startswith("DOLT_")),
}))`
	cmd := exec.Command(python, script, "--", python, "-c", inspectCode)
	cmd.Env = parentEnv
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("qa_probe env inspection failed: %v\noutput: %s", err, out)
	}
	var inspected struct {
		Home        string   `json:"home"`
		State       string   `json:"state"`
		GoCache     string   `json:"gocache"`
		GoBin       string   `json:"gobin"`
		GoTelemetry string   `json:"gotelemetry"`
		XDGData     string   `json:"xdg_data"`
		XDGRuntime  string   `json:"xdg_runtime"`
		ProbeMarker string   `json:"probe_marker"`
		LotanKeys   []string `json:"lotan_keys"`
		BeadsKeys   []string `json:"beads_keys"`
		DoltKeys    []string `json:"dolt_keys"`
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &inspected); err != nil {
		t.Fatalf("unmarshal inspection JSON %q: %v", out, err)
	}
	if inspected.Home == "" || inspected.Home == parentHome {
		t.Fatalf("probe HOME = %q, want scratch dir distinct from %q", inspected.Home, parentHome)
	}
	if inspected.State == "" || inspected.State == parentState {
		t.Fatalf("probe LOTAN_STATE_DIR = %q, want scratch dir distinct from %q", inspected.State, parentState)
	}
	if inspected.GoCache == "" || inspected.GoCache == parentGoCache {
		t.Fatalf("probe GOCACHE = %q, want scratch dir distinct from %q", inspected.GoCache, parentGoCache)
	}
	if inspected.GoBin == "" || inspected.GoBin == parentGoBin {
		t.Fatalf("probe GOBIN = %q, want scratch dir distinct from %q", inspected.GoBin, parentGoBin)
	}
	if inspected.GoTelemetry != "off" {
		t.Fatalf("probe GOTELEMETRY = %q, want off", inspected.GoTelemetry)
	}
	if inspected.XDGData == "" || inspected.XDGData == parentXDGData {
		t.Fatalf("probe XDG_DATA_HOME = %q, want scratch dir distinct from %q", inspected.XDGData, parentXDGData)
	}
	if inspected.XDGRuntime == "" || inspected.XDGRuntime == parentXDGRuntime {
		t.Fatalf("probe XDG_RUNTIME_DIR = %q, want scratch dir distinct from %q", inspected.XDGRuntime, parentXDGRuntime)
	}
	if inspected.ProbeMarker != "1" {
		t.Fatalf("probe LOTAN_QA_PROBE = %q, want 1", inspected.ProbeMarker)
	}
	if len(inspected.BeadsKeys) != 0 {
		t.Fatalf("probe inherited BEADS_* keys: %v", inspected.BeadsKeys)
	}
	if len(inspected.DoltKeys) != 0 {
		t.Fatalf("probe inherited DOLT_* keys: %v", inspected.DoltKeys)
	}
	for _, k := range inspected.LotanKeys {
		if k != envQAProbe && k != config.StateDirEnv {
			t.Fatalf("probe inherited unexpected LOTAN_* key %q (all: %v)", k, inspected.LotanKeys)
		}
	}
	if data, err := os.ReadFile(sentinelPath); err != nil || string(data) != "keep-host-cache" {
		t.Fatalf("parent GOCACHE sentinel was modified or removed: data=%q err=%v", data, err)
	}

	// 2. Verify a probe invoking `lotan release` (both bare and explicitly targeting
	//    the parent state dir and run id) is refused and leaves the parent run, its
	//    lease, and its journal completely unchanged.
	cases := [][]string{
		{"release"},
		{"--repo", opts.repo, "--state-dir", parentState, "release", "--run", runID},
	}
	for _, cliArgs := range cases {
		probeArgv := append([]string{script, "--", os.Args[0], "-test.run=^TestQAProbeCLIHelper$", "--"}, cliArgs...)
		probeCmd := exec.Command(python, probeArgv...)
		probeCmd.Env = parentEnv
		probeOut, runErr := probeCmd.CombinedOutput()
		if runErr == nil {
			t.Fatalf("probe `lotan %v` unexpectedly succeeded; output=%s", cliArgs, probeOut)
		}
		if !strings.Contains(string(probeOut), envQAProbe) {
			t.Fatalf("probe `lotan %v` output = %q, want %s refusal", cliArgs, probeOut, envQAProbe)
		}
	}

	afterJournal, err := os.ReadFile(parentJournal)
	if err != nil {
		t.Fatalf("parent journal missing after probe: %v", err)
	}
	if !bytes.Equal(beforeJournal, afterJournal) {
		t.Fatalf("parent journal changed after probe:\nbefore:\n%s\nafter:\n%s", beforeJournal, afterJournal)
	}

	// Confirm the parent run and its lease record remain active and unarchived.
	cfg, err := buildConfig(opts)
	if err != nil {
		t.Fatalf("buildConfig: %v", err)
	}
	st := store.New(cfg, lifecycleClock)
	board, err := st.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	liveRun, ok := board.Runs[runID]
	if !ok || !liveRun.Active() {
		t.Fatalf("parent run %s active=%v ok=%v, want active run unchanged", runID, liveRun.Active(), ok)
	}
	records, err := journal.Read(parentJournal)
	if err != nil {
		t.Fatalf("read parent journal records: %v", err)
	}
	var sawLease bool
	for _, r := range records {
		if r.Event == events.RunClaimed && r.Data[events.RunClaimedLeaseIDKey] == leaseID {
			sawLease = true
		}
		if r.Event == events.RunReleased || r.Event == events.RunArchived {
			t.Fatalf("unexpected %s event in parent journal", r.Event)
		}
	}
	if !sawLease {
		t.Fatalf("parent run lease %q missing from journal", leaseID)
	}
	if entries, err := os.ReadDir(filepath.Join(parentState, "archive")); err == nil && len(entries) != 0 {
		t.Fatalf("parent archive directory not empty after probe: %v", entries)
	}
	if entries, err := os.ReadDir(filepath.Join(parentState, "runs")); err != nil || len(entries) != 1 || entries[0].Name() != runID {
		t.Fatalf("parent runs directory changed: entries=%v err=%v", entries, err)
	}
}
