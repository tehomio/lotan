package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/supervisor"
	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/worker"
)

func setupWorkerAttachRun(t *testing.T, runID string) (options, string) {
	t.Helper()
	isolateEnvironment(t)
	repo, state := t.TempDir(), filepath.Join(t.TempDir(), "state")
	cfg := config.DefaultConfig(repo)
	cfg.StateDir = state
	runDir := cfg.RunDir(runID)
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	return options{repo: repo, stateDir: state}, runDir
}

func appendStreamRecord(t *testing.T, runDir string, rec worker.ACPStreamRecord) {
	t.Helper()
	data, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(worker.ACPStreamPath(runDir), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Write(append(data, '\n')); err != nil {
		t.Fatal(err)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Operator worker inspection and interactive steering via lotan attach --run
func TestAttachRunSteerWritesAtomicPrivateSteerFile(t *testing.T) {
	const runID = "lotan-abc"
	opts, runDir := setupWorkerAttachRun(t, runID)
	if err := worker.WriteACPMarker(runDir, worker.ACPMarker{
		PID: 1234, Spawn: "sp-1", Harness: "agy", StartedAt: "2026-12-28T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	got := runAttachSubcommand([]string{"--run", runID, "--steer", "Check edge case X"}, opts, "", &stdout, &stderr)
	if got != exitOK || stderr.Len() != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
	}
	if !strings.Contains(stdout.String(), "queued steer") {
		t.Fatalf("stdout=%q, want queued steer confirmation", stdout.String())
	}

	// Verify 0600 mode before claiming.
	entries, err := os.ReadDir(runDir)
	if err != nil {
		t.Fatal(err)
	}
	var steerName string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), worker.SteerFilePrefix) && strings.HasSuffix(e.Name(), ".json") {
			steerName = e.Name()
			info, statErr := e.Info()
			if statErr != nil {
				t.Fatal(statErr)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("steer file mode = %o, want 0600", info.Mode().Perm())
			}
		}
	}
	if steerName == "" {
		t.Fatalf("no steer-*.json found in %s", runDir)
	}

	claimed, err := worker.ClaimSteerFiles(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].Err != nil {
		t.Fatalf("claimed = %#v, want 1 valid steer file", claimed)
	}
	defer claimed[0].Remove()
	if claimed[0].Message.Schema != worker.SteerSchema || claimed[0].Message.Text != "Check edge case X" {
		t.Fatalf("message = %#v", claimed[0].Message)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Operator worker inspection and interactive steering via lotan attach --run
func TestAttachRunRefusesConductorOnlyFlags(t *testing.T) {
	cases := []struct {
		name     string
		argv     []string
		wantFlag string
	}{
		{name: "max-priority", argv: []string{"--run", "lotan-abc", "--max-priority", "1"}, wantFlag: "--max-priority"},
		{name: "interval", argv: []string{"--run", "lotan-abc", "--interval", "5"}, wantFlag: "--interval"},
		{name: "max-ticks", argv: []string{"--run", "lotan-abc", "--max-ticks", "2"}, wantFlag: "--max-ticks"},
		{name: "no-revive", argv: []string{"--run", "lotan-abc", "--no-revive"}, wantFlag: "--no-revive"},
		{name: "verbose", argv: []string{"--run", "lotan-abc", "--verbose"}, wantFlag: "--verbose"},
		{name: "no-reload", argv: []string{"--run", "lotan-abc", "--no-reload"}, wantFlag: "--no-reload"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts, runDir := setupWorkerAttachRun(t, "lotan-abc")
			var stdout, stderr bytes.Buffer
			got := runAttachSubcommand(tc.argv, opts, "", &stdout, &stderr)
			if got != exitUsage {
				t.Fatalf("exit=%d, want %d; stdout=%q stderr=%q", got, exitUsage, stdout.String(), stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantFlag) || !strings.Contains(stderr.String(), "--run") {
				t.Fatalf("stderr=%q, want both --run and %s named", stderr.String(), tc.wantFlag)
			}
			if worker.HasPendingSteerFiles(runDir) {
				t.Fatalf("conflicting flags wrote a steer file")
			}
			if _, err := os.Stat(filepath.Join(opts.stateDir, "fleets")); !os.IsNotExist(err) {
				t.Fatalf("conflicting flags created fleets registration dir: %v", err)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Operator worker inspection and interactive steering via lotan attach --run
func TestAttachRunValidationAndMissingRunErrors(t *testing.T) {
	t.Run("missing run directory exits nonzero", func(t *testing.T) {
		isolateEnvironment(t)
		opts := options{repo: t.TempDir(), stateDir: filepath.Join(t.TempDir(), "state")}
		var stdout, stderr bytes.Buffer
		got := runAttachSubcommand([]string{"--run", "lotan-missing"}, opts, "", &stdout, &stderr)
		if got == exitOK {
			t.Fatalf("expected nonzero exit for missing run, got 0; stdout=%q", stdout.String())
		}
		if !strings.Contains(stderr.String(), "lotan-missing") {
			t.Fatalf("stderr=%q, want missing run id named", stderr.String())
		}
	})

	t.Run("follow without run exits 2", func(t *testing.T) {
		isolateEnvironment(t)
		opts := options{repo: t.TempDir(), stateDir: filepath.Join(t.TempDir(), "state")}
		var stdout, stderr bytes.Buffer
		got := runAttachSubcommand([]string{"--follow"}, opts, "", &stdout, &stderr)
		if got != exitUsage {
			t.Fatalf("exit=%d, want %d; stderr=%q", got, exitUsage, stderr.String())
		}
		if !strings.Contains(stderr.String(), "--follow") || !strings.Contains(stderr.String(), "--run") {
			t.Fatalf("stderr=%q", stderr.String())
		}
	})

	t.Run("steer without run exits 2", func(t *testing.T) {
		isolateEnvironment(t)
		opts := options{repo: t.TempDir(), stateDir: filepath.Join(t.TempDir(), "state")}
		var stdout, stderr bytes.Buffer
		got := runAttachSubcommand([]string{"--steer", "hello"}, opts, "", &stdout, &stderr)
		if got != exitUsage {
			t.Fatalf("exit=%d, want %d; stderr=%q", got, exitUsage, stderr.String())
		}
		if !strings.Contains(stderr.String(), "--steer") || !strings.Contains(stderr.String(), "--run") {
			t.Fatalf("stderr=%q", stderr.String())
		}
	})

	t.Run("empty steer text exits 2 without writing file", func(t *testing.T) {
		opts, runDir := setupWorkerAttachRun(t, "lotan-abc")
		var stdout, stderr bytes.Buffer
		got := runAttachSubcommand([]string{"--run", "lotan-abc", "--steer", "   "}, opts, "", &stdout, &stderr)
		if got != exitUsage {
			t.Fatalf("exit=%d, want %d; stderr=%q", got, exitUsage, stderr.String())
		}
		if worker.HasPendingSteerFiles(runDir) {
			t.Fatalf("empty steer text wrote a steer file")
		}
	})
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Operator worker inspection and interactive steering via lotan attach --run
func TestAttachRunPrintsStreamAndPendingQuestions(t *testing.T) {
	const runID = "lotan-xyz"
	opts, runDir := setupWorkerAttachRun(t, runID)

	appendStreamRecord(t, runDir, worker.ACPStreamRecord{Seq: 1, Kind: string(worker.ACPEventAgentStart)})
	appendStreamRecord(t, runDir, worker.ACPStreamRecord{Seq: 2, Kind: string(worker.ACPEventTextDelta), Text: "Working on fix"})
	appendStreamRecord(t, runDir, worker.ACPStreamRecord{Seq: 3, Kind: string(worker.ACPEventToolStart), Tool: "run_command"})
	appendStreamRecord(t, runDir, worker.ACPStreamRecord{Seq: 4, Kind: string(worker.ACPEventToolEnd), Tool: "run_command"})

	cfg := config.DefaultConfig(opts.repo)
	cfg.StateDir = opts.stateDir
	st := store.New(cfg, func() time.Time { return time.Unix(10, 0) })
	q1, err := worker.Ask(st.JournalPath(runID), runID, "Deploy to staging?", events.ActorWorker, []string{"yes", "no"}, func() time.Time { return time.Unix(11, 0) })
	if err != nil {
		t.Fatal(err)
	}
	qAnswered, err := worker.Ask(st.JournalPath(runID), runID, "Already answered?", events.ActorWorker, nil, func() time.Time { return time.Unix(12, 0) })
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.Answer(st.JournalPath(runID), runID, qAnswered, "done", events.ActorHuman, func() time.Time { return time.Unix(13, 0) }); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	got := runAttachSubcommand([]string{"--run", runID}, opts, "", &stdout, &stderr)
	if got != exitOK || stderr.Len() != 0 {
		t.Fatalf("exit=%d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
	}
	out := stdout.String()
	for _, want := range []string{"[worker] turn started", "Working on fix", "[tool] run_command", "[ask " + q1 + "] Deploy to staging?", "yes | no"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "Already answered?") {
		t.Fatalf("stdout unexpectedly included already-answered question:\n%s", out)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Operator worker inspection and interactive steering via lotan attach --run
func TestAttachRunFollowTailsStreamAndInteractiveSteerAndAnswer(t *testing.T) {
	const runID = "lotan-live"
	opts, runDir := setupWorkerAttachRun(t, runID)
	if err := worker.WriteACPMarker(runDir, worker.ACPMarker{
		PID: 5678, Spawn: "sp-live", Harness: "agy", StartedAt: "2026-12-28T00:00:00Z",
	}); err != nil {
		t.Fatal(err)
	}
	appendStreamRecord(t, runDir, worker.ACPStreamRecord{Seq: 1, Kind: string(worker.ACPEventAgentStart)})

	cfg := config.DefaultConfig(opts.repo)
	cfg.StateDir = opts.stateDir
	st := store.New(cfg, func() time.Time { return time.Unix(20, 0) })
	qID, err := worker.Ask(st.JournalPath(runID), runID, "Proceed with rollout?", events.ActorWorker, nil, func() time.Time { return time.Unix(21, 0) })
	if err != nil {
		t.Fatal(err)
	}

	ticks := make(chan time.Time)
	inR, inW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	oldTicker, oldSig, oldIn := workerAttachNewTicker, workerAttachSignalContext, workerAttachInput
	workerAttachNewTicker = func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }
	workerAttachSignalContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	workerAttachInput = inR
	t.Cleanup(func() {
		workerAttachNewTicker = oldTicker
		workerAttachSignalContext = oldSig
		workerAttachInput = oldIn
	})

	var stdout, stderr lockedBuffer
	done := make(chan int, 1)
	go func() {
		done <- runAttachSubcommand([]string{"--run", runID, "--follow"}, opts, "", &stdout, &stderr)
	}()

	// First tick ensures initial drain completed and loop is active.
	ticks <- time.Unix(22, 0)

	// Append a new stream record and advance the ticker deterministically.
	appendStreamRecord(t, runDir, worker.ACPStreamRecord{Seq: 2, Kind: string(worker.ACPEventTextDelta), Text: "tail-update"})
	ticks <- time.Unix(23, 0)

	// Send interactive steer and /answer, then /quit.
	if _, err := io.WriteString(inW, "focus on tests\n/answer approved\n/quit\n"); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()

	code := <-done
	if code != exitOK || stderr.String() != "" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	out := stdout.String()
	for _, want := range []string{"[worker] turn started", "tail-update", "[ask " + qID + "] Proceed with rollout?", "[steer queued ", "[answered " + qID + "]"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout missing %q:\n%s", want, out)
		}
	}

	claimed, err := worker.ClaimSteerFiles(runDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed) != 1 || claimed[0].Err != nil || claimed[0].Message.Text != "focus on tests" {
		t.Fatalf("claimed steer = %#v", claimed)
	}
	claimed[0].Remove()

	run, err := st.LoadRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Questions) != 1 || run.Questions[0].Pending() || *run.Questions[0].Answer != "approved" {
		t.Fatalf("questions after /answer = %#v", run.Questions)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Operator worker inspection and interactive steering via lotan attach --run
func TestAttachRunFollowAnswerEnforcesSupervisorAdminGateAndRole(t *testing.T) {
	const runID = "lotan-sup"
	opts, runDir := setupWorkerAttachRun(t, runID)
	t.Setenv(supervisorrun.EnvSupervisorRuntime, "1")
	t.Setenv(supervisor.EnvSupervisorID, "sup-agent")

	cfg := config.DefaultConfig(opts.repo)
	cfg.StateDir = opts.stateDir
	st := store.New(cfg, func() time.Time { return time.Unix(30, 0) })
	qAdmin, err := worker.AskAdminOnly(st.JournalPath(runID), runID, "Approve prod deploy?", events.ActorWorker, nil, func() time.Time { return time.Unix(31, 0) })
	if err != nil {
		t.Fatal(err)
	}
	qNormal, err := worker.Ask(st.JournalPath(runID), runID, "Use feature flag?", events.ActorWorker, nil, func() time.Time { return time.Unix(32, 0) })
	if err != nil {
		t.Fatal(err)
	}

	ticks := make(chan time.Time)
	inR, inW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	oldTicker, oldSig, oldIn := workerAttachNewTicker, workerAttachSignalContext, workerAttachInput
	workerAttachNewTicker = func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }
	workerAttachSignalContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	workerAttachInput = inR
	t.Cleanup(func() {
		workerAttachNewTicker = oldTicker
		workerAttachSignalContext = oldSig
		workerAttachInput = oldIn
	})

	var stdout, stderr lockedBuffer
	done := make(chan int, 1)
	go func() {
		done <- runAttachSubcommand([]string{"--run", runID, "--follow"}, opts, "", &stdout, &stderr)
	}()

	ticks <- time.Unix(33, 0)
	if _, err := io.WriteString(inW, "/answer "+qAdmin+" yes\n/answer "+qNormal+" enabled\n/quit\n"); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()

	if code := <-done; code != exitOK {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	out := stdout.String()
	if !strings.Contains(out, "needs an admin") {
		t.Fatalf("stdout=%q, want admin-only refusal", out)
	}
	if !strings.Contains(out, "[answered "+qNormal+"]") {
		t.Fatalf("stdout=%q, want non-admin question answered", out)
	}

	run, err := st.LoadRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Questions) != 2 || !run.Questions[0].Pending() || run.Questions[1].Pending() || *run.Questions[1].Answer != "enabled" {
		t.Fatalf("questions = %#v, want qAdmin pending and qNormal answered", run.Questions)
	}

	records, err := journal.Read(filepath.Join(runDir, journal.JournalFilename))
	if err != nil {
		t.Fatal(err)
	}
	var answered []events.Event
	for _, rec := range records {
		if rec.Event == events.InputAnswered {
			answered = append(answered, rec)
		}
	}
	if len(answered) != 1 || answered[0].Data["question_id"] != qNormal || answered[0].Data[events.InputAnsweredRoleKey] != events.RoleSupervisor || answered[0].Data[events.InputAnsweredByKey] != "supervisor/sup-agent" {
		t.Fatalf("input.answered records = %#v, want single supervisor-attributed answer for %s", answered, qNormal)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Operator worker inspection and interactive steering via lotan attach --run
func TestAttachRunFollowAnswerRequiresIDWhenMultiplePending(t *testing.T) {
	const runID = "lotan-multi"
	opts, _ := setupWorkerAttachRun(t, runID)

	cfg := config.DefaultConfig(opts.repo)
	cfg.StateDir = opts.stateDir
	st := store.New(cfg, func() time.Time { return time.Unix(40, 0) })
	q1, err := worker.Ask(st.JournalPath(runID), runID, "First question?", events.ActorWorker, nil, func() time.Time { return time.Unix(41, 0) })
	if err != nil {
		t.Fatal(err)
	}
	q2, err := worker.Ask(st.JournalPath(runID), runID, "Second question?", events.ActorWorker, nil, func() time.Time { return time.Unix(42, 0) })
	if err != nil {
		t.Fatal(err)
	}

	ticks := make(chan time.Time)
	inR, inW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	oldTicker, oldSig, oldIn := workerAttachNewTicker, workerAttachSignalContext, workerAttachInput
	workerAttachNewTicker = func(time.Duration) (<-chan time.Time, func()) { return ticks, func() {} }
	workerAttachSignalContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	workerAttachInput = inR
	t.Cleanup(func() {
		workerAttachNewTicker = oldTicker
		workerAttachSignalContext = oldSig
		workerAttachInput = oldIn
	})

	var stdout, stderr lockedBuffer
	done := make(chan int, 1)
	go func() {
		done <- runAttachSubcommand([]string{"--run", runID, "--follow"}, opts, "", &stdout, &stderr)
	}()

	ticks <- time.Unix(43, 0)
	if _, err := io.WriteString(inW, "/answer ambiguous\n/answer "+q2+" targeted answer\n/quit\n"); err != nil {
		t.Fatal(err)
	}
	_ = inW.Close()

	if code := <-done; code != exitOK || stderr.String() != "" {
		t.Fatalf("exit=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	out := stdout.String()
	for _, want := range []string{"multiple pending questions", q1, q2, "[answered " + q2 + "]"} {
		if !strings.Contains(out, want) {
			t.Fatalf("stdout missing %q:\n%s", want, out)
		}
	}

	run, err := st.LoadRun(runID)
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Questions) != 2 || !run.Questions[0].Pending() || run.Questions[1].Pending() || *run.Questions[1].Answer != "targeted answer" {
		t.Fatalf("questions = %#v, want q1 pending and q2 answered", run.Questions)
	}
}
