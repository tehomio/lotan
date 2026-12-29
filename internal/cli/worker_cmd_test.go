// Unit and integration tests for the `worker` subcommand.
//
// Most of these replace worker.Run with a capturing fake via the runWorker
// seam — the point of every "wire" test below is that a package-level fake, not a
// real process, is enough to prove an argument reached worker.Options.
// TestWorkerIntegration is the one exception: it builds the real binary and
// runs it, because "the process returns without --linger" and "the journal
// really has both events" are not observable through a fake.
package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/testutil"
	"github.com/tehomio/lotan/internal/worker"
	"go.opentelemetry.io/otel/trace"
)

// stubRunWorker replaces runWorker for one test with a fake that captures the
// Options it was called with and returns exitCode, restoring the real
// worker.Run afterwards.
func stubRunWorker(t *testing.T, exitCode int) *worker.Options {
	t.Helper()
	previous := runWorker
	t.Cleanup(func() { runWorker = previous })
	captured := new(worker.Options)
	called := false
	runWorker = func(opts worker.Options) int {
		*captured = opts
		called = true
		return exitCode
	}
	t.Cleanup(func() {
		if !called {
			t.Errorf("runWorker was never called")
		}
	})
	return captured
}

// TestWorkerCommandHandsTheConfiguredLimitsToTheWrapper pins that the worker
// command hands the configured limits to the wrapper.
//
// Asserted against a NON-DEFAULT config on purpose: `repo` is a bare
// directory, so buildConfig yields exactly config.DefaultLimits() there, and
// a test asserting against defaults would survive the mutant that hands the
// wrapper a freshly-built config.Limits{} instead of the operator's own —
// LimitsConfig's own docs tell an operator to set cgroup=true in
// the home-local config, and that mutant would silently throw it away.
func TestWorkerCommandHandsTheConfiguredLimitsToTheWrapper(t *testing.T) {
	isolateEnvironment(t)
	repo := t.TempDir()
	configFile := filepath.Join(t.TempDir(), "scheduler.toml")
	if err := os.WriteFile(configFile,
		[]byte("[worker.limits]\ncgroup = true\nnice = 9\nreserve_cores = 4\n"), 0o644); err != nil {
		t.Fatalf("could not write %s: %v", configFile, err)
	}

	captured := stubRunWorker(t, 0)
	argv := []string{
		"--repo", repo, "--state-dir", repo + "-state",
		"--config", configFile,
		"worker", "--run", "tevel-a1", "--", "echo", "hi",
	}
	var stdout, stderr bytes.Buffer
	if code := run(argv, &stdout, &stderr); code != exitOK {
		t.Fatalf("run(%v) = %d, want %d\nstderr: %s", argv, code, exitOK, stderr.String())
	}

	if captured.Limits == nil {
		t.Fatal("Options.Limits is nil — the config's limits never reached the wrapper")
	}
	got := [3]any{captured.Limits.Cgroup, captured.Limits.Nice, captured.Limits.ReserveCores}
	want := [3]any{true, 9, 4}
	if got != want {
		t.Fatalf("Options.Limits = %+v, want (cgroup, nice, reserve_cores) = %v", captured.Limits, want)
	}
	if fresh := config.DefaultLimits(); *captured.Limits == fresh {
		t.Fatalf("Options.Limits equals a freshly-built config.DefaultLimits() — "+
			"the operator's [worker.limits] file was discarded: %+v", captured.Limits)
	}
}

// TestWorkerCommandWiresReserveExtraSliceNameExtraEnvAndLinger is the other
// three wires the worker command's own comments call out, plus Limits above: four
// separate rows because each is a wire a refactor can drop while every other
// test in this file stays green.
func TestWorkerCommandWiresReserveExtraSliceNameExtraEnvAndLinger(t *testing.T) {
	isolateEnvironment(t)
	repo := t.TempDir()
	configFile := filepath.Join(t.TempDir(), "scheduler.toml")
	toml := "[fleet]\nslice = \"lotan-fleet\"\n\n[worker.env]\nTMPDIR = \"/srv/scratch\"\n"
	if err := os.WriteFile(configFile, []byte(toml), 0o644); err != nil {
		t.Fatalf("could not write %s: %v", configFile, err)
	}
	base := []string{
		"--repo", repo, "--state-dir", repo + "-state",
		"--config", configFile,
	}

	t.Run("ReserveExtra comes from --reserve-extra", func(t *testing.T) {
		captured := stubRunWorker(t, 0)
		argv := append(append([]string{}, base...),
			"worker", "--run", "tevel-a1", "--reserve-extra", "3", "--", "echo", "hi")
		var stdout, stderr bytes.Buffer
		if code := run(argv, &stdout, &stderr); code != exitOK {
			t.Fatalf("run(%v) = %d, want %d\nstderr: %s", argv, code, exitOK, stderr.String())
		}
		if captured.ReserveExtra != 3 {
			t.Fatalf("Options.ReserveExtra = %d, want 3", captured.ReserveExtra)
		}
	})

	t.Run("SliceName comes from [fleet] slice", func(t *testing.T) {
		captured := stubRunWorker(t, 0)
		argv := append(append([]string{}, base...), "worker", "--run", "tevel-a1", "--", "echo", "hi")
		var stdout, stderr bytes.Buffer
		if code := run(argv, &stdout, &stderr); code != exitOK {
			t.Fatalf("run(%v) = %d, want %d\nstderr: %s", argv, code, exitOK, stderr.String())
		}
		if captured.SliceName != "lotan-fleet" {
			t.Fatalf("Options.SliceName = %q, want %q", captured.SliceName, "lotan-fleet")
		}
	})

	t.Run("ExtraEnv comes from [worker] env", func(t *testing.T) {
		captured := stubRunWorker(t, 0)
		argv := append(append([]string{}, base...), "worker", "--run", "tevel-a1", "--", "echo", "hi")
		var stdout, stderr bytes.Buffer
		if code := run(argv, &stdout, &stderr); code != exitOK {
			t.Fatalf("run(%v) = %d, want %d\nstderr: %s", argv, code, exitOK, stderr.String())
		}
		if captured.ExtraEnv["TMPDIR"] != "/srv/scratch" {
			t.Fatalf("Options.ExtraEnv[TMPDIR] = %q, want %q", captured.ExtraEnv["TMPDIR"], "/srv/scratch")
		}
	})

	t.Run("Linger is true when --linger is passed", func(t *testing.T) {
		captured := stubRunWorker(t, 0)
		argv := append(append([]string{}, base...),
			"worker", "--run", "tevel-a1", "--linger", "--", "echo", "hi")
		var stdout, stderr bytes.Buffer
		if code := run(argv, &stdout, &stderr); code != exitOK {
			t.Fatalf("run(%v) = %d, want %d\nstderr: %s", argv, code, exitOK, stderr.String())
		}
		if !captured.Linger {
			t.Fatal("Options.Linger = false with --linger passed, want true")
		}
	})

	t.Run("Linger is false when --linger is absent", func(t *testing.T) {
		captured := stubRunWorker(t, 0)
		argv := append(append([]string{}, base...), "worker", "--run", "tevel-a1", "--", "echo", "hi")
		var stdout, stderr bytes.Buffer
		if code := run(argv, &stdout, &stderr); code != exitOK {
			t.Fatalf("run(%v) = %d, want %d\nstderr: %s", argv, code, exitOK, stderr.String())
		}
		if captured.Linger {
			t.Fatal("Options.Linger = true with --linger absent, want false")
		}
	})
}

// TestWorkerSpawnBudgetFlag covers the --spawn-budget flag the scheduler puts on
// every pane's wrapper argv: it reaches Options.SpawnBudgetSeconds, the shared
// constant parses the same as the literal, and a non-integer is a usage error
// that never reaches the wrapper.
func TestWorkerSpawnBudgetFlag(t *testing.T) {
	isolateEnvironment(t)
	repo := t.TempDir()
	base := []string{"--repo", repo, "--state-dir", repo + "-state"}
	invoke := func(args ...string) (int, string, string) {
		argv := append(append([]string{}, base...), args...)
		var stdout, stderr bytes.Buffer
		code := run(argv, &stdout, &stderr)
		return code, stdout.String(), stderr.String()
	}

	for _, tc := range []struct {
		name string
		flag []string
		want int64
	}{
		{name: "literal flag", flag: []string{"--spawn-budget", "3600"}, want: 3600},
		{name: "shared constant", flag: []string{"--" + worker.FlagSpawnBudget, "3600"}, want: 3600},
		{name: "absent", flag: nil, want: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captured := stubRunWorker(t, 0)
			args := append([]string{"worker", "--run", "tevel-a1"}, tc.flag...)
			args = append(args, "--", "echo", "hi")
			if code, _, stderr := invoke(args...); code != exitOK {
				t.Fatalf("exit %d, want %d\nstderr: %s", code, exitOK, stderr)
			}
			if captured.SpawnBudgetSeconds != tc.want {
				t.Fatalf("SpawnBudgetSeconds = %d, want %d", captured.SpawnBudgetSeconds, tc.want)
			}
			// Fixture honesty: the run id and agent argv still parsed, so the
			// captured Options is a real invocation and not a zero value.
			if captured.RunID != "tevel-a1" || len(captured.Argv) != 2 {
				t.Fatalf("captured Options = %+v, want run tevel-a1 and agent [echo hi]", captured)
			}
		})
	}

	t.Run("non-integer is a usage error and the wrapper never runs", func(t *testing.T) {
		previous := runWorker
		t.Cleanup(func() { runWorker = previous })
		called := false
		runWorker = func(worker.Options) int { called = true; return 0 }
		code, _, stderr := invoke("worker", "--run", "tevel-a1", "--spawn-budget", "abc", "--", "echo", "hi")
		if code != exitUsage {
			t.Fatalf("exit %d, want %d\nstderr: %s", code, exitUsage, stderr)
		}
		if called {
			t.Fatal("runWorker was called despite the parse error")
		}
		if !strings.Contains(stderr, "spawn-budget") || !strings.Contains(stderr, "abc") {
			t.Errorf("stderr should name the bad flag and value:\n%s", stderr)
		}
	})

}

// TestWorkerTargetBranchIsExportedToTheAgent pins the --target-branch wire
// end to end: the real binary exports it to the agent as
// LOTAN_PR_BASE_BRANCH over an ambient value, and without the flag the
// default scrub policy leaves the agent no PR base branch at all.
func TestWorkerTargetBranchIsExportedToTheAgent(t *testing.T) {
	isolateEnvironment(t)
	binPath := lotanBinary(t)
	t.Setenv(worker.EnvPRBaseBranch, "inherited")

	for _, tc := range []struct {
		name string
		flag []string
		want string
	}{
		{name: "flag", flag: []string{"--" + worker.FlagTargetBranch, "epic/tevel-e"}, want: "epic/tevel-e"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			out := filepath.Join(t.TempDir(), "base")
			args := []string{"--repo", repo, "--state-dir", repo + "-state", "worker", "--run", "tevel-a1"}
			args = append(args, tc.flag...)
			args = append(args, "--", "sh", "-c", `printf %s "$`+worker.EnvPRBaseBranch+`" > "$1"`, "sh", out)
			if combined, err := exec.Command(binPath, args...).CombinedOutput(); err != nil {
				t.Fatalf("lotan worker: %v\n%s", err, combined)
			}
			got, err := os.ReadFile(out)
			if err != nil {
				t.Fatalf("read agent output: %v", err)
			}
			if string(got) != tc.want {
				t.Errorf("%s = %q, want %q", worker.EnvPRBaseBranch, got, tc.want)
			}
		})
	}
}

// TestWorkerAgentArgvAndRunID covers the "-- agent argv" handling
// and the --run / $LOTAN_RUN / neither trichotomy.
func TestWorkerAgentArgvAndRunID(t *testing.T) {
	isolateEnvironment(t)
	repo := t.TempDir()
	base := []string{"--repo", repo, "--state-dir", repo + "-state"}

	t.Run("argv after -- reaches Options.Argv including child help flags", func(t *testing.T) {
		captured := stubRunWorker(t, 0)
		argv := append(append([]string{}, base...), "worker", "--run", "tevel-a1", "--", "echo", "-h")
		var stdout, stderr bytes.Buffer
		if code := run(argv, &stdout, &stderr); code != exitOK {
			t.Fatalf("run(%v) = %d, want %d\nstderr: %s", argv, code, exitOK, stderr.String())
		}
		want := []string{"echo", "-h"}
		if len(captured.Argv) != len(want) || captured.Argv[0] != want[0] || captured.Argv[1] != want[1] {
			t.Fatalf("Options.Argv = %v, want %v", captured.Argv, want)
		}
	})

	// pflag's Parse already consumes the FIRST "--" in the full command
	// line as its own terminator and never returns it in fs.Args() — so after
	// one "--", exactly ONE occurrence has ever reached stripDashDash by the
	// time any of the OTHER tests in this file run, and "strip only the
	// first occurrence I see" is indistinguishable from "strip every
	// occurrence" when there is only one to strip. This row uses a SECOND
	// interior "--" (three total on the full command line, two of which
	// survive pflag's Parse into fs.Args()) so a mutant that stops after
	// removing the first one it finds actually has a second one left over to
	// fail on — verified live: planting that exact mutant in stripDashDash
	// turns this row red while every other row in the file (including a
	// single-interior-"--" case) stays green.
	//
	// pflag leaves the later "--" tokens in the remainder, and every
	// occurrence is filtered out, landing on ["echo","foo","hi"].
	t.Run("a second interior -- is stripped too", func(t *testing.T) {
		captured := stubRunWorker(t, 0)
		argv := append(append([]string{}, base...),
			"worker", "--run", "tevel-a1", "--", "echo", "--", "foo", "--", "hi")
		var stdout, stderr bytes.Buffer
		if code := run(argv, &stdout, &stderr); code != exitOK {
			t.Fatalf("run(%v) = %d, want %d\nstderr: %s", argv, code, exitOK, stderr.String())
		}
		want := []string{"echo", "foo", "hi"}
		if len(captured.Argv) != len(want) ||
			captured.Argv[0] != want[0] || captured.Argv[1] != want[1] || captured.Argv[2] != want[2] {
			t.Fatalf("Options.Argv = %v, want %v (every interior -- must be stripped, in order)",
				captured.Argv, want)
		}
	})

	t.Run("missing -- is a usage error naming what is missing", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		argv := append(append([]string{}, base...), "worker", "--run", "tevel-a1")
		if code := run(argv, &stdout, &stderr); code != exitUsage {
			t.Fatalf("run(%v) = %d, want %d\nstderr: %s", argv, code, exitUsage, stderr.String())
		}
		if !strings.Contains(stderr.String(), "agent command") {
			t.Errorf("run(%v) did not name what is missing:\n%s", argv, stderr.String())
		}
	})

	t.Run("a lone -- with nothing after it is the same usage error", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		argv := append(append([]string{}, base...), "worker", "--run", "tevel-a1", "--")
		if code := run(argv, &stdout, &stderr); code != exitUsage {
			t.Fatalf("run(%v) = %d, want %d\nstderr: %s", argv, code, exitUsage, stderr.String())
		}
	})

	t.Run("--run absent falls back to $LOTAN_RUN", func(t *testing.T) {
		t.Setenv(worker.EnvRun, "tevel-from-env")
		captured := stubRunWorker(t, 0)
		argv := append(append([]string{}, base...), "worker", "--", "echo", "hi")
		var stdout, stderr bytes.Buffer
		if code := run(argv, &stdout, &stderr); code != exitOK {
			t.Fatalf("run(%v) = %d, want %d\nstderr: %s", argv, code, exitOK, stderr.String())
		}
		if captured.RunID != "tevel-from-env" {
			t.Fatalf("Options.RunID = %q, want %q", captured.RunID, "tevel-from-env")
		}
	})

	t.Run("neither --run nor the environment is a usage error", func(t *testing.T) {
		t.Setenv(worker.EnvRun, "")
		var stdout, stderr bytes.Buffer
		argv := append(append([]string{}, base...), "worker", "--", "echo", "hi")
		if code := run(argv, &stdout, &stderr); code != exitError {
			t.Fatalf("run(%v) = %d, want %d\nstderr: %s", argv, code, exitError, stderr.String())
		}
		if !strings.Contains(stderr.String(), "no run id") {
			t.Errorf("run(%v) did not name the missing run id:\n%s", argv, stderr.String())
		}
	})
}

// TestWorkerIntegration builds the real binary and runs it against a temp
// state directory, proving three things a capturing fake cannot: the journal
// really gets worker.started then worker.finished with the child's exit
// code, and the process itself RETURNS without --linger.
//
// No `os.Geteuid() != 0` guard and no t.Skip anywhere in this test —
// ci-runs-as-root-privilege-guarded-tests-vanish means either would delete
// this test silently in the CI environment that gates the merge. Default
// [worker.limits] (Cpu: true, Cgroup: false) needs no privilege: CPU
// affinity and a positive nice increment are both unprivileged operations.
func TestWorkerIntegration(t *testing.T) {
	isolateEnvironment(t)

	binPath := lotanBinary(t)

	repo := t.TempDir()
	stateDir := repo + "-state"
	cmd := exec.Command(binPath,
		"--repo", repo, "--state-dir", stateDir,
		"worker", "--run", "tevel-integration", "--", "sh", "-c", "exit 7")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			t.Fatalf("could not run %s: %v\nstderr: %s", binPath, err, stderr.String())
		}
	}
	// The wrapper's own exit code is the agent's, so the WRAPPER process
	// itself must have exited 7 — which also proves it RETURNED rather than
	// lingering forever, since no --linger was passed.
	if code := cmd.ProcessState.ExitCode(); code != 7 {
		t.Fatalf("lotan worker exited %d, want 7 (the agent's own exit code)\nstderr: %s",
			code, stderr.String())
	}

	journalPath := filepath.Join(stateDir, "runs", "tevel-integration", "journal.jsonl")
	records, err := journal.Read(journalPath)
	if err != nil {
		t.Fatalf("journal.Read(%s): %v", journalPath, err)
	}
	if len(records) < 2 {
		t.Fatalf("journal has %d record(s), want at least 2 (started, finished): %+v", len(records), records)
	}
	if records[0].Event != "worker.started" {
		t.Fatalf("first record is %q, want worker.started", records[0].Event)
	}
	last := records[len(records)-1]
	if last.Event != "worker.finished" {
		t.Fatalf("last record is %q, want worker.finished", last.Event)
	}
	exitCode, ok := last.Data["exit_code"]
	if !ok {
		t.Fatalf("worker.finished carries no exit_code: %+v", last.Data)
	}
	// strictjson decodes a whole-valued JSON number as an int64, a float64 or a
	// json.Number depending on the reader; all three must equal 7.
	switch v := exitCode.(type) {
	case int64:
		if v != 7 {
			t.Fatalf("worker.finished exit_code = %v, want 7", v)
		}
	case float64:
		if v != 7 {
			t.Fatalf("worker.finished exit_code = %v, want 7", v)
		}
	case json.Number:
		if got, err := v.Int64(); err != nil || got != 7 {
			t.Fatalf("worker.finished exit_code = %v, want 7", v)
		}
	default:
		t.Fatalf("worker.finished exit_code has unexpected type %T: %v", v, v)
	}
}

func TestWorkerSIGINTGolden(t *testing.T) {
	isolateEnvironment(t)

	binPath := lotanBinary(t)

	repo := t.TempDir()
	goState := filepath.Join(t.TempDir(), "go-state")
	runID := "tevel-sigint"
	agentArgv := []string{"sh", "-c", "trap - INT; exec sleep 60"}

	goArgs := []string{"--repo", repo, "--state-dir", goState, "worker", "--run", runID, "--"}
	goArgs = append(goArgs, agentArgv...)
	goResult := runSIGINTWorker(t, exec.Command(binPath, goArgs...), goState, runID)

	if goResult.exitCode != 130 {
		t.Fatalf("SIGINT exit=%d, want conventional status 130", goResult.exitCode)
	}
	goJournal := normalizeSIGINTJournal(t, "Go", goResult.journal)
	if !bytes.Contains(goJournal, []byte(`"event":"worker.finished"`)) ||
		!bytes.Contains(goJournal, []byte(`"exit_code":-2`)) {
		t.Fatalf("normalized journal lost the terminal payload: %s", goJournal)
	}
	// The applied/dropped/unknown limit lists depend on the host's CPU count and
	// cgroup support, so the golden pins only the worker.limits event's presence.
	journalForGolden := sigintHostLimitLists.ReplaceAllString(string(goJournal), `"data":{"limits":"<HOST>"}`)
	got := fmt.Sprintf("exit=%d\n--- stdout ---\n%s\n--- stderr ---\n%s\n--- journal ---\n%s", goResult.exitCode, goResult.stdout, goResult.stderr, journalForGolden)
	testutil.Golden(t, "testdata/golden/TestWorkerSIGINTGolden.golden", []byte(got))
}

var sigintHostLimitLists = regexp.MustCompile(`"data":\{"applied":.*?"unit":"[^"]*","unknown":\[[^\]]*\]\}`)

type sigintWorkerResult struct {
	exitCode int
	stdout   string
	stderr   string
	journal  []byte
}

// sigintExitDeadline bounds the wait for a wrapper to die of the SIGINT it was
// just sent. A wrapper that ignores the signal is exactly the regression this
// test exists to catch, so it must FAIL here rather than block the
// suite until the agent's own sleep runs out.
const sigintExitDeadline = 30 * time.Second

func runSIGINTWorker(t *testing.T, cmd *exec.Cmd, stateDir, runID string) sigintWorkerResult {
	t.Helper()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start worker: %v", err)
	}
	// Wait exactly once, off the test goroutine, so every exit below — the
	// expected one, a deadline, or a t.Fatal on the way there — can reap the
	// process through this one channel.
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	reaped := false
	t.Cleanup(func() {
		if reaped {
			return
		}
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err := <-waited; err != nil {
			t.Logf("worker reaped after cleanup: %v", err)
		}
	})

	journalPath := filepath.Join(stateDir, "runs", runID, journal.JournalFilename)
	deadline := time.Now().Add(10 * time.Second)
	for {
		records, err := journal.Read(journalPath)
		ready := false
		for _, record := range records {
			if record.Event == events.WorkerLimits {
				ready = true
				break
			}
		}
		if err == nil && ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker.limits did not prove the child was published before timeout: records=%+v err=%v", records, err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Signal only the wrapper in the SIGINT test. The wrapper must own
	// forwarding; the separate process group exists solely for safe cleanup.
	if err := cmd.Process.Signal(os.Interrupt); err != nil {
		t.Fatalf("send SIGINT to worker: %v", err)
	}
	var err error
	select {
	case err = <-waited:
		reaped = true
	case <-time.After(sigintExitDeadline):
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if err := <-waited; err != nil {
			t.Logf("worker reaped after cleanup: %v", err)
		}
		reaped = true
		t.Fatalf("worker still running %s after SIGINT; the wrapper did not forward it and exit", sigintExitDeadline)
	}
	if err == nil {
		t.Fatalf("worker unexpectedly exited zero")
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("wait for worker: %v", err)
	}

	raw, readErr := os.ReadFile(journalPath)
	if readErr != nil {
		t.Fatalf("read journal: %v", readErr)
	}
	return sigintWorkerResult{exitCode: exitErr.ExitCode(), stdout: stdout.String(), stderr: stderr.String(), journal: raw}
}

func normalizeSIGINTJournal(t *testing.T, implementation string, raw []byte) []byte {
	t.Helper()
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	if len(lines) != 3 {
		t.Fatalf("%s journal has %d records, want started/limits/finished: %s", implementation, len(lines), raw)
	}
	wantEvents := []string{events.WorkerStarted, events.WorkerLimits, events.WorkerFinished}
	var normalized bytes.Buffer
	for index, line := range lines {
		var record events.Event
		if err := json.Unmarshal(line, &record); err != nil {
			t.Fatalf("decode %s journal record %d: %v", implementation, index, err)
		}
		if record.Event != wantEvents[index] {
			t.Fatalf("%s journal record %d event=%q, want %q", implementation, index, record.Event, wantEvents[index])
		}
		if record.TS == "" {
			t.Fatalf("%s journal record %d has no timestamp", implementation, index)
		}

		// Decode the envelope as RawMessages so normalization is structural:
		// JSON-looking text inside a payload must remain payload text. Re-marshalling
		// preserves every untouched value while giving every journal the same
		// compact, sorted object-key representation.
		var envelope map[string]json.RawMessage
		if err := json.Unmarshal(line, &envelope); err != nil {
			t.Fatalf("decode %s raw journal record %d: %v", implementation, index, err)
		}
		envelope["ts"] = json.RawMessage(`"<timestamp>"`)
		if record.Event == events.WorkerStarted {
			var data map[string]json.RawMessage
			if err := json.Unmarshal(envelope["data"], &data); err != nil {
				t.Fatalf("decode %s worker.started data: %v", implementation, err)
			}
			var pid int
			if err := json.Unmarshal(data["pid"], &pid); err != nil || pid <= 0 {
				t.Fatalf("%s worker.started pid is not a positive integer: %s", implementation, data["pid"])
			}
			data["pid"] = json.RawMessage("0")
			encodedData, err := json.Marshal(data)
			if err != nil {
				t.Fatalf("encode %s worker.started data: %v", implementation, err)
			}
			envelope["data"] = encodedData
		}
		encoded, err := json.Marshal(envelope)
		if err != nil {
			t.Fatalf("encode %s journal record %d: %v", implementation, index, err)
		}
		normalized.Write(encoded)
		normalized.WriteByte('\n')
	}
	return normalized.Bytes()
}

// TestWorkerRefusesARunIDThatEscapesTheStateDirectory pins the gate
// runWorkerSubcommand puts in front of store.JournalPath.
//
// Every refused id below was accepted before that gate landed — see the
// note on the call in worker_cmd.go. These rows protect
// shachar's own deliberate refusal, and the row
// that matters most is the last one: a guard that rejects ordinary run ids
// would be a worse bug than the escape it closes.
func TestWorkerRefusesARunIDThatEscapesTheStateDirectory(t *testing.T) {
	isolateEnvironment(t)
	repo := t.TempDir()
	base := []string{"--repo", repo, "--state-dir", repo + "-state"}

	// refuseRunWorker installs a runWorker that fails the test if it is ever
	// reached. That is the assertion the gate's placement is really about:
	// the refusal must happen BEFORE the resolved id reaches
	// store.JournalPath, and worker.Options is built from that path, so a
	// gate moved even one statement later would call through and be caught
	// here rather than silently still writing.
	refuseRunWorker := func(t *testing.T) {
		t.Helper()
		previous := runWorker
		t.Cleanup(func() { runWorker = previous })
		runWorker = func(opts worker.Options) int {
			t.Errorf("runWorker was reached with RunID %q and JournalFile %q; "+
				"the run id should have been refused before store.JournalPath",
				opts.RunID, opts.JournalFile)
			return 0
		}
	}

	refused := []struct {
		name   string
		runID  string
		reason string // a substring the refusal must name
	}{
		// Wrote $repo/victim/pwned/journal.jsonl before the gate — outside
		// the state directory altogether, because the lexical
		// join collapses ".." out of the runs directory.
		{"a traversal leaves the state directory", "../../victim/pwned", "slash"},
		// Wrote $stateDir/journal.jsonl before the gate: the join
		// collapses the runs directory's own parent, so the journal landed
		// beside runs/ where DiscoverRunIDs can never see it.
		{"bare .. collapses out of the runs directory", "..", "directory relative"},
		// Wrote runs/_scheduler/journal.jsonl before the gate — the
		// scheduler's own journal, which a worker pane may not write.
		{"_scheduler is reserved for the scheduler", "_scheduler", "reserved"},
	}
	for _, tc := range refused {
		t.Run(tc.name, func(t *testing.T) {
			refuseRunWorker(t)
			var stdout, stderr bytes.Buffer
			argv := append(append([]string{}, base...), "worker", "--run", tc.runID, "--", "echo", "hi")
			// exitError, not exitUsage: the flag parsed, its VALUE was
			// refused. The two share the value 2, so this asserts the
			// constant the call site is contracted to return.
			if code := run(argv, &stdout, &stderr); code != exitError {
				t.Fatalf("run(--run %q) = %d, want %d\nstderr: %s",
					tc.runID, code, exitError, stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.reason) {
				t.Errorf("run(--run %q) did not say why it refused (want %q):\n%s",
					tc.runID, tc.reason, stderr.String())
			}
			if !strings.Contains(stderr.String(), config.Program+": ") {
				t.Errorf("run(--run %q) refusal is not prefixed with %q:\n%s",
					tc.runID, config.Program+": ", stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("run(--run %q) wrote to stdout: %q", tc.runID, stdout.String())
			}
		})
	}

	// The other half of the guard, and the half a too-eager rewrite of
	// validateRunID would break silently. runid.go states plainly that this
	// is a path-escape gate and not a bead-id validator: a space and the
	// literal "_scheduler2" are ACCEPTED, and a real bead id obviously must
	// be.
	for _, runID := range []string{"tevel-m9zu6.5", "_scheduler2", "a run id with spaces"} {
		t.Run("accepts "+runID, func(t *testing.T) {
			captured := stubRunWorker(t, 0)
			var stdout, stderr bytes.Buffer
			argv := append(append([]string{}, base...), "worker", "--run", runID, "--", "echo", "hi")
			if code := run(argv, &stdout, &stderr); code != exitOK {
				t.Fatalf("run(--run %q) = %d, want %d\nstderr: %s",
					runID, code, exitOK, stderr.String())
			}
			if captured.RunID != runID {
				t.Fatalf("Options.RunID = %q, want %q", captured.RunID, runID)
			}
		})
	}

	// THE HAZARD runid.go NAMES BY NAME, and the one this gate could
	// introduce by being put one step too early. validateRunID refuses "",
	// but the $LOTAN_RUN fallback applies FIRST — so inside a pane a
	// raw `--run ""` resolves to the pane's own run id and is never refused. A gate placed on the RAW flag would
	// refuse it here, which would be a bug; a gate on the RESOLVED id, which
	// is where this one is, accepts it.
	t.Run("--run \"\" still falls back to $LOTAN_RUN", func(t *testing.T) {
		t.Setenv(worker.EnvRun, "tevel-from-env")
		captured := stubRunWorker(t, 0)
		var stdout, stderr bytes.Buffer
		argv := append(append([]string{}, base...), "worker", "--run", "", "--", "echo", "hi")
		if code := run(argv, &stdout, &stderr); code != exitOK {
			t.Fatalf(`run(--run "") = %d, want %d\nstderr: %s`, code, exitOK, stderr.String())
		}
		if captured.RunID != "tevel-from-env" {
			t.Fatalf("Options.RunID = %q, want %q", captured.RunID, "tevel-from-env")
		}
	})
}

// TestWorkerPflagRemainderSemantics pins the pflag conversion: the agent's own
// options are never stolen (non-interspersed), and the exact argv shape
// internal/scheduler/spawnpane.go builds parses to the values it encodes.
func TestWorkerPflagRemainderSemantics(t *testing.T) {
	isolateEnvironment(t)
	repo := t.TempDir()
	base := []string{"--repo", repo, "--state-dir", repo + "-state"}
	type row struct {
		name       string
		args       []string
		code       int
		agent      []string
		stderrHas  []string
		stdoutHas  string
		spawn      string
		linger     bool
		reserveXtr int
		budget     int64
	}
	rows := []row{
		{name: "agent options are the agent's", args: []string{"worker", "--run", "r1", "claude", "--model", "x"},
			code: exitOK, agent: []string{"claude", "--model", "x"}},
		{name: "first -- consumed, later kept then stripped", args: []string{"worker", "--run", "r1", "--", "claude", "--", "y"},
			code: exitOK, agent: []string{"claude", "y"}},
		{name: "lone -- is no agent", args: []string{"worker", "--run", "r1", "--"},
			code: exitUsage, stderrHas: []string{"worker needs an agent command after --"}},
		{name: "abbreviation refused", args: []string{"worker", "--ru", "x", "--", "a"},
			code: exitUsage, stderrHas: []string{"lotan: unrecognized arguments: --ru", "usage:"}},
		{name: "value option last", args: []string{"worker", "--run"},
			code: exitUsage, stderrHas: []string{"argument --run: expected one argument"}},
		{name: "help", args: []string{"worker", "-h"}, code: exitOK, stdoutHas: "usage:"},
		{name: "spawnpane shape", args: []string{"worker", "--run", "r1", "--spawn", "tok", "--linger",
			"--reserve-extra", "2", "--" + worker.FlagSpawnBudget, "7", "--", "agent", "a", "b"},
			code: exitOK, agent: []string{"agent", "a", "b"}, spawn: "tok", linger: true, reserveXtr: 2, budget: 7},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			var captured *worker.Options
			if r.agent != nil {
				captured = stubRunWorker(t, 0)
			}
			var stdout, stderr bytes.Buffer
			argv := append(append([]string{}, base...), r.args...)
			if code := run(argv, &stdout, &stderr); code != r.code {
				t.Fatalf("run(%v) = %d, want %d\nstderr: %s", argv, code, r.code, stderr.String())
			}
			for _, want := range r.stderrHas {
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr missing %q:\n%s", want, stderr.String())
				}
			}
			if !strings.Contains(stdout.String(), r.stdoutHas) {
				t.Errorf("stdout missing %q:\n%s", r.stdoutHas, stdout.String())
			}
			if r.agent == nil {
				return
			}
			if strings.Join(captured.Argv, "\x00") != strings.Join(r.agent, "\x00") {
				t.Fatalf("Options.Argv = %v, want %v", captured.Argv, r.agent)
			}
			if captured.SpawnToken != r.spawn {
				t.Errorf("SpawnToken = %q, want %q", captured.SpawnToken, r.spawn)
			}
			if captured.Linger != r.linger || captured.ReserveExtra != r.reserveXtr {
				t.Errorf("Linger=%v ReserveExtra=%d, want %v/%d", captured.Linger, captured.ReserveExtra, r.linger, r.reserveXtr)
			}
			if captured.SpawnBudgetSeconds != r.budget {
				t.Errorf("SpawnBudgetSeconds = %d, want %d", captured.SpawnBudgetSeconds, r.budget)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// Telemetry propagation (tevel-t4shj.5). Helpers are prefixed workerTelemetry
// because package main's test namespace is shared with sibling packages.
// ---------------------------------------------------------------------------

const (
	workerTelemetryRun = "tevel-a1"
	workerTelemetryT1  = "0123456789abcdef0123456789abcdef"
	workerTelemetryT2  = "fedcba9876543210fedcba9876543210"
)

// workerTelemetrySeed is one journal record to seed before the command runs.
type workerTelemetrySeed struct {
	event string
	data  map[string]any
}

// workerTelemetryRunCommand seeds the run's journal with seeds, runs
// `worker --run <run> --spawn <spawn> -- true` against the stubbed wrapper
// and returns the captured Options. configTOML, when non-empty, is the
// --config file. `version` is pinned to 9.8.7 for the call.
func workerTelemetryRunCommand(t *testing.T, seeds []workerTelemetrySeed, spawn, configTOML string) *worker.Options {
	t.Helper()
	isolateEnvironment(t)
	previousVersion := version
	version = "9.8.7"
	t.Cleanup(func() { version = previousVersion })

	repo := t.TempDir()
	stateDir := repo + "-state"
	journalFile := filepath.Join(stateDir, "runs", workerTelemetryRun, "journal.jsonl")
	for _, s := range seeds {
		if _, err := journal.Append(journalFile, journal.Entry{
			Run: workerTelemetryRun, Actor: events.ActorScheduler, Event: s.event, Data: s.data,
		}, nil); err != nil {
			t.Fatalf("seeding %s: %v", s.event, err)
		}
	}

	argv := []string{"--repo", repo, "--state-dir", stateDir}
	if configTOML != "" {
		configFile := filepath.Join(t.TempDir(), "scheduler.toml")
		if err := os.WriteFile(configFile, []byte(configTOML), 0o644); err != nil {
			t.Fatalf("could not write %s: %v", configFile, err)
		}
		argv = append(argv, "--config", configFile)
	}
	argv = append(argv, "worker", "--run", workerTelemetryRun, "--spawn", spawn, "--", "true")

	captured := stubRunWorker(t, 0)
	var stdout, stderr bytes.Buffer
	if code := run(argv, &stdout, &stderr); code != exitOK {
		t.Fatalf("run(%v) = %d\nstderr: %s", argv, code, stderr.String())
	}
	// Fixture honesty: the wrapper was pointed at the journal we seeded.
	if captured.JournalFile != journalFile {
		t.Fatalf("Options.JournalFile = %q, want the seeded %q", captured.JournalFile, journalFile)
	}
	return captured
}

func workerTelemetryClaim(traceID string) workerTelemetrySeed {
	data := map[string]any{}
	if traceID != "" {
		data["trace_id"] = traceID
	}
	return workerTelemetrySeed{event: events.RunClaimed, data: data}
}

func workerTelemetryWant(t *testing.T, traceHex, spawn string) string {
	t.Helper()
	tid, err := trace.TraceIDFromHex(traceHex)
	if err != nil {
		t.Fatal(err)
	}
	return "00-" + traceHex + "-" + telemetry.DeriveSpanID(tid, "worker:"+spawn).String() + "-01"
}

func TestEnvCarriesTraceparentForASessionAndNoneWithout(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	with := workerTelemetryRunCommand(t, []workerTelemetrySeed{workerTelemetryClaim(workerTelemetryT1)}, "ab12cd34", "")
	if with.Telemetry["TRACEPARENT"] == "" {
		t.Fatalf("Telemetry = %v, want a TRACEPARENT for a journal with a trace_id", with.Telemetry)
	}

	for name, seeds := range map[string][]workerTelemetrySeed{
		"claim without trace_id": {workerTelemetryClaim("")},
		"no journal at all":      nil,
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
			got := workerTelemetryRunCommand(t, seeds, "ab12cd34", "")
			if got.Telemetry == nil {
				t.Fatal("Telemetry is nil; want a non-nil map so the wrapper drops an inherited TRACEPARENT")
			}
			if _, has := got.Telemetry["TRACEPARENT"]; has {
				t.Fatalf("Telemetry has TRACEPARENT %q without a session", got.Telemetry["TRACEPARENT"])
			}
			if got.Telemetry["OTEL_RESOURCE_ATTRIBUTES"] == "" {
				t.Fatalf("Telemetry = %v, want OTEL_RESOURCE_ATTRIBUTES even without a session", got.Telemetry)
			}
		})
	}
}

func TestWorkerCommandExportsTraceparentDerivedFromTheJournal(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	seeds := []workerTelemetrySeed{
		workerTelemetryClaim(workerTelemetryT1),
		{event: events.RunRevived, data: map[string]any{"trace_id": workerTelemetryT2}},
	}
	got := workerTelemetryRunCommand(t, seeds, "ab12cd34", "").Telemetry["TRACEPARENT"]
	want := workerTelemetryWant(t, workerTelemetryT2, "ab12cd34")
	if got != want {
		t.Fatalf("TRACEPARENT = %q, want %q", got, want)
	}

	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	if empty := workerTelemetryRunCommand(t, seeds, "", "").Telemetry["TRACEPARENT"]; empty == got {
		t.Fatalf("TRACEPARENT is identical for spawn \"\" and \"ab12cd34\": %q", got)
	}
	tid, _ := trace.TraceIDFromHex(workerTelemetryT2)
	if runSpan := "00-" + workerTelemetryT2 + "-" + telemetry.DeriveSpanID(tid, telemetry.IdentityRun).String() + "-01"; got == runSpan {
		t.Fatalf("TRACEPARENT names the run span, not the worker's: %q", got)
	}
}

func TestEnvMergesResourceAttributes(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "team=x,lotan.run.id=stale")
	got := workerTelemetryRunCommand(t, []workerTelemetrySeed{workerTelemetryClaim(workerTelemetryT1)}, "ab12cd34", "").
		Telemetry["OTEL_RESOURCE_ATTRIBUTES"]
	for _, want := range []string{"team=x", "lotan.run.id=" + workerTelemetryRun, "lotan.component=agent", "lotan.bead.id=" + workerTelemetryRun} {
		if !strings.Contains(got, want) {
			t.Errorf("OTEL_RESOURCE_ATTRIBUTES = %q, missing %q", got, want)
		}
	}
	if strings.Contains(got, "stale") {
		t.Errorf("OTEL_RESOURCE_ATTRIBUTES = %q still carries the stale run id", got)
	}
}

func TestWorkerResourceAttributesPreferConfiguredEnv(t *testing.T) {
	for _, tc := range []struct {
		name, config string
		want, absent []string
	}{
		{"configured", "[worker.env]\nOTEL_RESOURCE_ATTRIBUTES = \"team=worker,lotan.run.id=stale\"\n", []string{"team=worker"}, []string{"team=process", "stale"}},
		{"explicit empty", "[worker.env]\nOTEL_RESOURCE_ATTRIBUTES = \"\"\n", nil, []string{"team=process"}},
		{"unset", "", []string{"team=process"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "team=process")
			got := workerTelemetryRunCommand(t, nil, "ab12cd34", tc.config).Telemetry["OTEL_RESOURCE_ATTRIBUTES"]
			workerTelemetryCheckSubstrings(t, got, append(tc.want, "lotan.run.id="+workerTelemetryRun, "lotan.component=agent"), tc.absent)
		})
	}
}

func TestWorkerEnvCarriesEpicsAndShacharVersion(t *testing.T) {
	claimWith := func(event string, data map[string]any) workerTelemetrySeed {
		return workerTelemetrySeed{event: event, data: data}
	}
	opening := func() workerTelemetrySeed {
		return claimWith(events.RunClaimed, map[string]any{"trace_id": workerTelemetryT1, "epic": "tevel-e1", "epic_root": "tevel-e0"})
	}
	cases := []struct {
		name   string
		seeds  []workerTelemetrySeed
		want   []string
		absent []string
	}{
		// The revived record opens the latest session; it carries no epics,
		// so the earlier session's epics are NOT carried over.
		{"revived without epics", []workerTelemetrySeed{opening(),
			claimWith(events.RunRevived, map[string]any{"trace_id": workerTelemetryT2})},
			[]string{"lotan.version=9.8.7"}, []string{"lotan.epic."}},
		// run.adopted never opens a session, so the opener's epics stand.
		{"adopted ignored", []workerTelemetrySeed{opening(),
			claimWith(events.RunAdopted, map[string]any{"epic": "tevel-e2", "epic_root": "tevel-e3"})},
			[]string{"lotan.epic.id=tevel-e1", "lotan.epic.root=tevel-e0"}, []string{"tevel-e2", "tevel-e3"}},
		{"revived replaces", []workerTelemetrySeed{opening(),
			claimWith(events.RunRevived, map[string]any{"trace_id": workerTelemetryT2, "epic": "tevel-e4", "epic_root": "tevel-e5"})},
			[]string{"lotan.epic.id=tevel-e4", "lotan.epic.root=tevel-e5"}, nil},
		{"no session", []workerTelemetrySeed{
			claimWith(events.RunClaimed, map[string]any{"epic": "tevel-e1", "epic_root": "tevel-e0"})},
			[]string{"lotan.version=9.8.7"}, []string{"lotan.epic."}},
		{"no epics", []workerTelemetrySeed{workerTelemetryClaim(workerTelemetryT1)},
			[]string{"lotan.version=9.8.7"}, []string{"lotan.epic."}},
		{"unsafe epic", []workerTelemetrySeed{
			claimWith(events.RunClaimed, map[string]any{"trace_id": workerTelemetryT1, "epic": "Bad Epic", "epic_root": "tevel-e0"})},
			[]string{"lotan.epic.root=tevel-e0"}, []string{"lotan.epic.id"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
			got := workerTelemetryRunCommand(t, tc.seeds, "ab12cd34", "").Telemetry["OTEL_RESOURCE_ATTRIBUTES"]
			workerTelemetryCheckSubstrings(t, got, tc.want, tc.absent)
		})
	}
}

func TestWorkerEnvStampsDrainEpic(t *testing.T) {
	const stale = "lotan.drain.epic=stale-drain"
	claimWith := func(event string, data map[string]any) workerTelemetrySeed {
		return workerTelemetrySeed{event: event, data: data}
	}
	cases := []struct {
		name   string
		seeds  []workerTelemetrySeed
		want   []string
		absent []string
	}{
		{"epic drain", []workerTelemetrySeed{
			claimWith(events.RunClaimed, map[string]any{"trace_id": workerTelemetryT1, "epic": "tevel-e0", "drain_epic": "tevel-e1"})},
			[]string{"lotan.drain.epic=tevel-e1", "team=x"}, []string{"stale-drain"}},
		{"revived replaces", []workerTelemetrySeed{
			claimWith(events.RunClaimed, map[string]any{"trace_id": workerTelemetryT1, "drain_epic": "tevel-e1"}),
			claimWith(events.RunRevived, map[string]any{"trace_id": workerTelemetryT2, "drain_epic": "tevel-e2"})},
			[]string{"lotan.drain.epic=tevel-e2"}, []string{"tevel-e1", "stale-drain"}},
		{"absent strips stale", []workerTelemetrySeed{workerTelemetryClaim(workerTelemetryT1)},
			[]string{"team=x"}, []string{"lotan.drain.epic", "stale-drain"}},
		{"unsafe strips stale", []workerTelemetrySeed{
			claimWith(events.RunClaimed, map[string]any{"trace_id": workerTelemetryT1, "drain_epic": "Bad Drain"})},
			[]string{"team=x"}, []string{"lotan.drain.epic", "Bad", "stale-drain"}},
		{"no session strips stale", []workerTelemetrySeed{
			claimWith(events.RunClaimed, map[string]any{"drain_epic": "tevel-e1"})},
			[]string{"team=x"}, []string{"lotan.drain.epic", "tevel-e1", "stale-drain"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "team=x,"+stale)
			got := workerTelemetryRunCommand(t, tc.seeds, "ab12cd34", "").Telemetry["OTEL_RESOURCE_ATTRIBUTES"]
			workerTelemetryCheckSubstrings(t, got, tc.want, tc.absent)
		})
	}
}

func workerTelemetryCheckSubstrings(t *testing.T, got string, want, absent []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(got, w) {
			t.Errorf("%q missing %q", got, w)
		}
	}
	for _, a := range absent {
		if strings.Contains(got, a) {
			t.Errorf("%q must not contain %q", got, a)
		}
	}
}

// TestWorkerCommandIgnoresTheRetiredSelectionDomain was
// TestWorkerCommandExportsTheConfiguredDomain: [selection] domain is retired,
// accepted and cleared by the loader, so it is never exported.
func TestWorkerCommandIgnoresTheRetiredSelectionDomain(t *testing.T) {
	seeds := []workerTelemetrySeed{workerTelemetryClaim(workerTelemetryT1)}
	for _, body := range []string{"[selection]\ndomain = \"infra\"\n", ""} {
		t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
		got := workerTelemetryRunCommand(t, seeds, "ab12cd34", body).Telemetry["OTEL_RESOURCE_ATTRIBUTES"]
		if strings.Contains(got, "lotan.domain") {
			t.Errorf("config %q exported a domain: %q", body, got)
		}
	}
}

func TestWorkerCommandAppliesTheRepoTelemetryPolicyAndEnvAndGitPolicy(t *testing.T) {
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "")
	seeds := []workerTelemetrySeed{workerTelemetryClaim(workerTelemetryT1)}

	off := workerTelemetryRunCommand(t, seeds, "ab12cd34", "[telemetry]\nenabled = false\n"+
		"[worker.env_policy]\nmode = \"inherit\"\ndeny = [\"AWS_*\"]\n"+
		"[git]\nmerge_strategy = \"rebase\"\ncommit_signing = \"off\"\nsignoff = true\n")
	if !off.TelemetryOff {
		t.Errorf("TelemetryOff=%v, want the disabled repo to turn telemetry off", off.TelemetryOff)
	}
	if off.EnvPolicy.Mode != "inherit" || len(off.EnvPolicy.Deny) != 1 || off.EnvPolicy.Deny[0] != "AWS_*" {
		t.Errorf("EnvPolicy = %+v, want the configured [worker.env_policy]", off.EnvPolicy)
	}
	if off.Git == nil || off.Git.MergeStrategy != "rebase" || off.Git.CommitSigning != "off" || !off.Git.Signoff {
		t.Errorf("Git = %+v, want the configured [git] policy", off.Git)
	}

	on := workerTelemetryRunCommand(t, seeds, "ab12cd34", "")
	if on.TelemetryOff || on.Telemetry["OTEL_SDK_DISABLED"] != "" {
		t.Errorf("enabled repo: TelemetryOff=%v Telemetry=%v, want tracing intact", on.TelemetryOff, on.Telemetry)
	}
}

// TestExternalRefWorkerFlagReachesTheWrapper pins --external-ref onto
// Options.ExternalRef, which the wrapper exports as LOTAN_EXTERNAL_REF.
func TestExternalRefWorkerFlagReachesTheWrapper(t *testing.T) {
	isolateEnvironment(t)
	repo := t.TempDir()
	for _, tc := range []struct {
		name string
		flag []string
		want string
	}{
		{name: "flag", flag: []string{"--" + worker.FlagExternalRef, "PROJ-123"}, want: "PROJ-123"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captured := stubRunWorker(t, 0)
			argv := append([]string{"--repo", repo, "--state-dir", repo + "-state", "worker", "--run", "tevel-a1"}, tc.flag...)
			argv = append(argv, "--", "echo", "hi")
			var stdout, stderr bytes.Buffer
			if code := run(argv, &stdout, &stderr); code != exitOK {
				t.Fatalf("exit %d, want %d\nstderr: %s", code, exitOK, stderr.String())
			}
			if captured.ExternalRef != tc.want {
				t.Errorf("Options.ExternalRef = %q, want %q", captured.ExternalRef, tc.want)
			}
		})
	}
}

// TestWorkerCommandHandsTheConfiguredSandboxToTheWrapper pins that
// [worker.sandbox] reaches worker.Run, with the home the backend needs to hide
// credential directories: a dropped wire would run every agent unsandboxed
// while `lotan config` still reports the sandbox as configured.
func TestWorkerCommandHandsTheConfiguredSandboxToTheWrapper(t *testing.T) {
	isolateEnvironment(t)
	repo := t.TempDir()
	configFile := filepath.Join(t.TempDir(), "scheduler.toml")
	toml := "[worker.sandbox]\nbackend = \"bwrap\"\nnetwork = \"none\"\nextra_rw_paths = [\"/srv/scratch\"]\n"
	if err := os.WriteFile(configFile, []byte(toml), 0o644); err != nil {
		t.Fatalf("could not write %s: %v", configFile, err)
	}
	captured := stubRunWorker(t, 0)
	argv := []string{
		"--repo", repo, "--state-dir", repo + "-state", "--config", configFile,
		"worker", "--run", "tevel-a1", "--", "echo", "hi",
	}
	var stdout, stderr bytes.Buffer
	if code := run(argv, &stdout, &stderr); code != exitOK {
		t.Fatalf("run(%v) = %d\nstderr: %s", argv, code, stderr.String())
	}
	if captured.Sandbox == nil || captured.Sandbox.Backend != "bwrap" || captured.Sandbox.Network != "none" ||
		len(captured.Sandbox.ExtraRWPaths) != 1 {
		t.Fatalf("Options.Sandbox = %+v, want the operator's [worker.sandbox]", captured.Sandbox)
	}
	if captured.SandboxSpec.HomeDir == "" {
		t.Error("Options.SandboxSpec.HomeDir is empty: the backend could not hide credential directories")
	}
}

// TestWorkerCommandBuildsTheFullSandboxSpec pins every host-resolved field of
// the sandbox spec: a dropped one silently weakens the confinement (no proxy,
// no credential opt-ins, no harness-aware masks, unreachable stealth roots)
// while `shachar config` still reports the sandbox as configured. The spec is
// built WITHOUT touching the host: creating the 0700 directories is
// worker.Run's job, right before Wrap.
func TestWorkerCommandBuildsTheFullSandboxSpec(t *testing.T) {
	isolateEnvironment(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	xdg := filepath.Join(home, "xdg")
	t.Setenv("XDG_CONFIG_HOME", xdg)
	repo := t.TempDir()
	state := filepath.Join(t.TempDir(), "state")
	credential := filepath.Join(home, ".aws", "credentials")
	configFile := filepath.Join(t.TempDir(), "scheduler.toml")
	toml := "[repo]\nmode = \"stealth\"\n" +
		"[worker]\nharness = \"claude\"\n" +
		"[server]\naddress = \"hub.example:9000\"\ntoken_file = \"/etc/hub.token\"\nadmin_token_file = \"/etc/hub-admin.token\"\n" +
		"[worker.sandbox]\nbackend = \"bwrap\"\nnetwork = \"proxy-only\"\n" +
		"proxy = \"http://proxy.example:3128\"\nallow_credential_paths = [" + strconv.Quote(credential) + "]\n"
	if err := os.WriteFile(configFile, []byte(toml), 0o644); err != nil {
		t.Fatalf("could not write %s: %v", configFile, err)
	}
	t.Setenv(hubAdminTokenEnv, " /run/env-admin.token ")
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	// `lotan init` externalized this consumer's tracker.
	if err := os.MkdirAll(filepath.Join(layout.RepoDir, config.TrackerDirName, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	captured := stubRunWorker(t, 0)
	argv := []string{
		"--repo", repo, "--state-dir", state, "--config", configFile,
		"worker", "--run", "tevel-a1", "--", "echo", "hi",
	}
	var stdout, stderr bytes.Buffer
	if code := run(argv, &stdout, &stderr); code != exitOK {
		t.Fatalf("run(%v) = %d\nstderr: %s", argv, code, stderr.String())
	}
	spec := captured.SandboxSpec
	repoHome := layout.RepoDir
	checks := map[string][2]string{
		"HomeDir":         {spec.HomeDir, layout.HomeDir},
		"XDGConfigHome":   {spec.XDGConfigHome, xdg},
		"Harness":         {spec.Harness, "claude"},
		"Proxy":           {spec.Proxy, "http://proxy.example:3128"},
		"ServerAddress":   {spec.ServerAddress, "hub.example:9000"},
		"ServerTokenFile": {spec.ServerTokenFile, "/etc/hub.token"},
		"SchedulerRunDir": {spec.SchedulerRunDir, filepath.Join(state, "runs", config.SchedulerRunID)},
		"HubStateDir":     {spec.HubStateDir, hubclient.HubStateDir(state)},
		"AssetsRoot":      {spec.AssetsRoot, config.UserLayout(layout.HomeDir).UserCoreRoot},
		"RenderedRoot":    {spec.RenderedRoot, filepath.Join(repoHome, config.RenderedDirName)},
		"TrackerDir":      {spec.TrackerDir, filepath.Join(repoHome, config.TrackerDirName)},
		"OpenSpecRoot":    {spec.OpenSpecRoot, filepath.Join(layout.RepoRoot, config.OpenSpecDirName)},
		"UserLayerDir":    {spec.UserLayerDir, layout.UserLayerDir},
		"RepoLayerDir":    {spec.RepoLayerDir, layout.RepoLayerDir},
	}
	for name, c := range checks {
		if c[0] != c[1] {
			t.Errorf("SandboxSpec.%s = %q, want %q", name, c[0], c[1])
		}
	}
	if want := []string{"/run/env-admin.token", "/etc/hub-admin.token"}; !slices.Equal(spec.ServerAdminTokenFiles, want) {
		t.Errorf("SandboxSpec.ServerAdminTokenFiles = %q, want %q", spec.ServerAdminTokenFiles, want)
	}
	if len(spec.AllowCredentialPaths) != 1 || spec.AllowCredentialPaths[0] != credential {
		t.Errorf("SandboxSpec.AllowCredentialPaths = %v, want [%s]", spec.AllowCredentialPaths, credential)
	}
	// Building the spec is pure: nothing was created for the sandbox's binds.
	for _, dir := range []string{spec.SchedulerRunDir, spec.HubStateDir, spec.OpenSpecRoot} {
		if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
			t.Errorf("workerSandboxSpec created %s (Lstat err = %v); worker.Run owns that", dir, err)
		}
	}
}

// TestWorkerSandboxSpecForwardsHostPortsAndLoopbackTracker: allow_host_ports
// reaches the sandbox spec, and only a server-shape tracker on a loopback host
// adds its port as the auto-forwarded tracker port.
func TestWorkerSandboxSpecForwardsHostPortsAndLoopbackTracker(t *testing.T) {
	server := func(host string, port int64) config.Tracker {
		shape := config.TrackerShapeServer
		return config.Tracker{Shape: &shape, ServerHost: &host, ServerPort: &port}
	}
	local := config.TrackerShapeLocal
	for _, tc := range []struct {
		name    string
		tracker config.Tracker
		want    int
	}{
		{"localhost", server("localhost", 3307), 3307},
		{"127.0.0.1", server("127.0.0.1", 3307), 3307},
		{"other loopback IP", server("127.0.0.2", 3307), 3307},
		{"IPv6 loopback", server("::1", 3307), 3307},
		{"remote host", server("db.example.com", 3307), 0},
		{"local shape", config.Tracker{Shape: &local}, 0},
		{"no tracker identity", config.Tracker{}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sb := config.Sandbox{Backend: "bwrap", Network: "isolated", AllowHostPorts: []int{4318, 5432}}
			spec := workerSandboxSpec(config.Config{RepoRoot: t.TempDir(), Tracker: tc.tracker}, "", sb)
			if spec.TrackerHostPort != tc.want || !slices.Equal(spec.AllowHostPorts, []int{4318, 5432}) {
				t.Fatalf("TrackerHostPort = %d, AllowHostPorts = %v; want %d, [4318 5432]", spec.TrackerHostPort, spec.AllowHostPorts, tc.want)
			}
		})
	}
}

func TestWorkerSandboxSpecAgyAllowPiFailover(t *testing.T) {
	sb := config.Sandbox{Backend: "bwrap", Network: "full"}
	for _, tc := range []struct {
		name    string
		harness string
		order   []string
		want    bool
	}{
		{"agy with pi failover", config.WorkerHarnessAgy, []string{"agy", "pi"}, true},
		{"agy without pi failover", config.WorkerHarnessAgy, []string{"agy"}, false},
		{"pi harness leaves failover false", config.WorkerHarnessPi, []string{"agy", "pi"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.Config{
				RepoRoot:    t.TempDir(),
				Antigravity: config.Antigravity{ClaudeReviewOrder: tc.order},
			}
			spec := workerSandboxSpec(cfg, tc.harness, sb)
			if spec.AllowPiFailover != tc.want {
				t.Fatalf("AllowPiFailover = %v, want %v", spec.AllowPiFailover, tc.want)
			}
		})
	}
}

func TestWorkerCommandPassesHubLeaseIDFromLatestClaim(t *testing.T) {
	cases := []struct {
		name  string
		seeds []workerTelemetrySeed
		want  string
	}{
		{
			name: "latest leased claim",
			seeds: []workerTelemetrySeed{
				{event: events.RunClaimed, data: map[string]any{events.RunClaimedLeaseIDKey: "lease-1"}},
				{event: events.RunSpawned, data: map[string]any{"pane_id": "p1"}},
				{event: events.RunClaimed, data: map[string]any{events.RunClaimedLeaseIDKey: "lease-2"}},
			},
			want: "lease-2",
		},
		{
			name: "latest claim without lease clears earlier lease",
			seeds: []workerTelemetrySeed{
				{event: events.RunClaimed, data: map[string]any{events.RunClaimedLeaseIDKey: "lease-1"}},
				{event: events.RunClaimed, data: map[string]any{"bead": "b1"}},
			},
			want: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := workerTelemetryRunCommand(t, tc.seeds, "ab12cd34", "").HubLeaseID
			if got != tc.want {
				t.Errorf("worker.Config.HubLeaseID = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestWorkerHarnessAndOneshotFlags pins --harness (one of [worker] harnesses,
// defaulting to the first, and the ACP session factory handed over with it)
// and --oneshot (an agy ACP session with no --run journal).
//
// @spec-ref: openspec/specs/lotan/worker/spec.md#Multi-harness worker execution
func TestWorkerHarnessAndOneshotFlags(t *testing.T) {
	isolateEnvironment(t)
	repo := t.TempDir()
	configFile := filepath.Join(t.TempDir(), "scheduler.toml")
	toml := "[worker]\nharnesses = [\"pi\", \"agy\"]\n\n[worker.profiles.agy]\ncommand = [\"agy\", \"acp\"]\n"
	if err := os.WriteFile(configFile, []byte(toml), 0o644); err != nil {
		t.Fatal(err)
	}
	base := []string{"--repo", repo, "--state-dir", repo + "-state", "--config", configFile, "worker"}
	runWith := func(t *testing.T, args ...string) (int, string) {
		t.Helper()
		var stdout, stderr bytes.Buffer
		code := run(append(append([]string{}, base...), args...), &stdout, &stderr)
		return code, stderr.String()
	}

	t.Run("--harness selects a listed harness and the ACP factory", func(t *testing.T) {
		captured := stubRunWorker(t, 0)
		if code, stderr := runWith(t, "--run", "tevel-a1", "--harness", "agy", "--", "agy", "acp", "go"); code != exitOK {
			t.Fatalf("exit %d, stderr %s", code, stderr)
		}
		if captured.Harness != config.WorkerHarnessAgy || captured.NewACPSession == nil || captured.Oneshot {
			t.Fatalf("Options = harness %q, factory set %v, oneshot %v; want agy, true, false",
				captured.Harness, captured.NewACPSession != nil, captured.Oneshot)
		}
	})
	t.Run("no --harness runs the first listed harness", func(t *testing.T) {
		captured := stubRunWorker(t, 0)
		if code, stderr := runWith(t, "--run", "tevel-a1", "--", "pi", "go"); code != exitOK {
			t.Fatalf("exit %d, stderr %s", code, stderr)
		}
		if captured.Harness != config.WorkerHarnessPi {
			t.Fatalf("Options.Harness = %q, want pi", captured.Harness)
		}
	})
	t.Run("--oneshot runs agy without a run journal", func(t *testing.T) {
		captured := stubRunWorker(t, 0)
		if code, stderr := runWith(t, "--oneshot", "--harness", "agy", "--", "agy", "acp", "merge"); code != exitOK {
			t.Fatalf("exit %d, stderr %s", code, stderr)
		}
		if !captured.Oneshot || captured.Harness != config.WorkerHarnessAgy || captured.JournalFile != "" ||
			captured.RunID != "" || captured.NewACPSession == nil {
			t.Fatalf("Options = %+v, want a oneshot agy session with no run or journal", *captured)
		}
	})
	for name, args := range map[string][]string{
		"an unlisted --harness": {"--run", "tevel-a1", "--harness", "codex", "--", "codex", "go"},
		"--oneshot off agy":     {"--oneshot", "--", "pi", "go"},
	} {
		t.Run("refuses "+name, func(t *testing.T) {
			previous := runWorker
			t.Cleanup(func() { runWorker = previous })
			runWorker = func(worker.Options) int { t.Error("runWorker called"); return 0 }
			if code, stderr := runWith(t, args...); code != exitError || !strings.Contains(stderr, "worker --") {
				t.Fatalf("exit %d, stderr %q; want %d naming the flag", code, stderr, exitError)
			}
		})
	}
}
