package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/sandbox"
)

// waitFor receives one value from ch or fails the test after a bounded wait.
func waitFor[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

// An agy pane runs its agent through RunACP: the factory gets the real `agy
// acp` subprocess argv (model and prompt split off), worker-acp.json marks
// the live session, a steer-*.json written by the scheduler is steered into
// it, and the exit is journalled as for any other agent.
//
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
func TestRunAgyHarnessDrivesACPSession(t *testing.T) {
	journalFile := journalPath(t)
	runDir := filepath.Dir(journalFile)
	fake := newFakeACPSession(0)
	launches := make(chan ACPLaunch, 1)
	var out, diag bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- Run(Options{
			RunID:       "r1",
			JournalFile: journalFile,
			Clock:       frozen,
			SpawnToken:  "tok1",
			Harness:     config.WorkerHarnessAgy,
			Argv:        []string{"agy", "acp", "--model", "gemini-x", "--effort", "high", "/build r1"},
			NewACPSession: func(_ context.Context, l ACPLaunch) (ACPSession, error) {
				launches <- l
				return fake, nil
			},
			stdout: &out,
			stderr: &diag,
		})
	}()

	launch := waitFor(t, launches, "the ACP launch")
	if want := []string{"agy", "acp", "--process-per-session"}; !slices.Equal(launch.Argv, want) {
		t.Errorf("launch argv = %q, want %q", launch.Argv, want)
	}
	if launch.Model != "gemini-x" || !slices.Contains(launch.Env, EnvRun+"=r1") {
		t.Errorf("launch model %q / env missing %s=r1: %q", launch.Model, EnvRun, launch.Env)
	}
	if got := waitFor(t, fake.promptedCh, "the initial prompt"); got != "/build r1" {
		t.Errorf("initial prompt = %q, want /build r1", got)
	}
	marker, err := ReadACPMarker(runDir)
	if err != nil || marker.Spawn != "tok1" || marker.Harness != config.WorkerHarnessAgy || marker.Model != "gemini-x" {
		t.Fatalf("worker-acp.json = %+v, %v; want spawn tok1, harness agy, model gemini-x", marker, err)
	}

	if _, err := WriteSteerFile(runDir, "brief", "focus on the seam"); err != nil {
		t.Fatal(err)
	}
	if got := waitFor(t, fake.steeredCh, "the steer"); got != "focus on the seam" {
		t.Errorf("steered %q, want the brief text", got)
	}
	fake.events <- ACPEvent{Kind: ACPEventAgentStart}
	fake.events <- ACPEvent{Kind: ACPEventAgentEnd}

	if code := waitFor(t, done, "Run to return"); code != 0 {
		t.Fatalf("Run = %d, want 0 (stderr %q)", code, diag.String())
	}
	if _, err := ReadACPMarker(runDir); err == nil {
		t.Error("worker-acp.json still present after the session ended")
	}
	records := readJournal(t, journalFile)
	finished := recordNamed(t, records, events.WorkerFinished)
	if fmt.Sprint(finished.Data["exit_code"]) != "0" || finished.Data["spawn"] != "tok1" {
		t.Errorf("worker.finished = %v, want exit_code 0 and spawn tok1", finished.Data)
	}
	if got := eventNames(records); !slices.Equal(got, []string{events.WorkerStarted, events.WorkerFinished}) {
		t.Errorf("journal = %v, want worker.started then worker.finished", got)
	}
}

// An agy argv that is not `agy acp` never starts: the pane fails closed with
// worker.failed and exit 127, and no session is created.
func TestRunAgyHarnessRefusesNonACPArgv(t *testing.T) {
	journalFile := journalPath(t)
	called := false
	code := Run(Options{
		RunID:       "r1",
		JournalFile: journalFile,
		Clock:       frozen,
		Harness:     config.WorkerHarnessAgy,
		Argv:        []string{"agy", "chat", "hello"},
		NewACPSession: func(context.Context, ACPLaunch) (ACPSession, error) {
			called = true
			return nil, nil
		},
		stdout: &bytes.Buffer{},
		stderr: &bytes.Buffer{},
	})
	if code != exitCouldNotStart || called {
		t.Fatalf("Run = %d (factory called %v), want %d and no session", code, called, exitCouldNotStart)
	}
	recordNamed(t, readJournal(t, journalFile), events.WorkerFailed)
}

// An ACP session that cannot start journals worker.failed carrying why, as
// an exec start failure does, and exits 127.
func TestRunAgyHarnessJournalsAStartFailure(t *testing.T) {
	journalFile := journalPath(t)
	fake := newFakeACPSession(0)
	fake.startErr = errors.New("handshake refused")
	code := Run(Options{
		RunID:         "r1",
		JournalFile:   journalFile,
		Clock:         frozen,
		Harness:       config.WorkerHarnessAgy,
		Argv:          []string{"agy", "acp", "/build r1"},
		NewACPSession: func(context.Context, ACPLaunch) (ACPSession, error) { return fake, nil },
		acpRetry:      &RetryPolicy{MaxAttempts: 1},
		stdout:        &bytes.Buffer{},
		stderr:        &bytes.Buffer{},
	})
	if code != exitCouldNotStart {
		t.Fatalf("Run = %d, want %d", code, exitCouldNotStart)
	}
	failed := recordNamed(t, readJournal(t, journalFile), events.WorkerFailed)
	if msg, _ := failed.Data["error"].(string); !strings.Contains(msg, "handshake refused") {
		t.Errorf("worker.failed error = %q, want the start error", msg)
	}
}

// A oneshot (main-sync) runs one ACP session with no journal and no run
// directory: the prompt goes over ACP, the per-run variables stay out of the
// agent's environment, and the turn's outcome is the exit code.
//
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Agy ACP worker transport, structured run-directory steering IPC, and heartbeat liveness
func TestRunOneshotDrivesOneACPTurn(t *testing.T) {
	fake := newFakeACPSession(0)
	launches := make(chan ACPLaunch, 1)
	done := make(chan int, 1)
	go func() {
		done <- Run(Options{
			Oneshot: true,
			Harness: config.WorkerHarnessAgy,
			Argv:    []string{"agy", "acp", "merge main"},
			NewACPSession: func(_ context.Context, l ACPLaunch) (ACPSession, error) {
				launches <- l
				return fake, nil
			},
			stdout: &bytes.Buffer{},
			stderr: &bytes.Buffer{},
		})
	}()
	launch := waitFor(t, launches, "the ACP launch")
	for _, kv := range launch.Env {
		if name, _, _ := strings.Cut(kv, "="); name == EnvRun || name == EnvJournal || name == EnvUsageFile {
			t.Errorf("oneshot env carries %s", kv)
		}
	}
	if got := waitFor(t, fake.promptedCh, "the prompt"); got != "merge main" {
		t.Errorf("prompt = %q, want merge main", got)
	}
	fake.events <- ACPEvent{Kind: ACPEventAgentStart}
	fake.events <- ACPEvent{Kind: ACPEventMessageEnd, Err: "merge conflict I cannot resolve"}
	fake.events <- ACPEvent{Kind: ACPEventAgentEnd}
	if code := waitFor(t, done, "Run to return"); code != 1 {
		t.Fatalf("oneshot Run = %d, want 1 for a turn that ended in error", code)
	}
}

// Under the real Seatbelt (sandbox-exec) backend, an agy ACP pane appends
// --gemini-dir and --app-data-dir matching LOTAN_AGY_GEMINI_DIR and
// LOTAN_AGY_APP_DATA_DIR to the launched agy acp argv without duplicating
// flags already present.
//
// @spec-ref: openspec/specs/lotan/worker/isolation/spec.md#First-class Agy OS sandbox confinement on bwrap and Seatbelt
func TestRunAgySandboxDirFlags(t *testing.T) {
	cases := []struct {
		name     string
		runID    string
		argv     []string
		wantTail func(geminiDir, appDataDir string) []string
	}{
		{
			name:  "appends flags from seatbelt env overrides",
			runID: "r-sbx-agy",
			argv:  []string{"agy", "acp", "--model", "gemini-x", "/build r1"},
			wantTail: func(geminiDir, appDataDir string) []string {
				return []string{
					"agy", "acp", "--process-per-session",
					"--gemini-dir", geminiDir,
					"--app-data-dir", appDataDir,
				}
			},
		},
		{
			name:  "does not duplicate flags already present",
			runID: "r-sbx-agy-dedup",
			argv: []string{
				"agy", "acp",
				"--gemini-dir", "/explicit/gemini",
				"--app-data-dir=/explicit/data",
				"/build r1",
			},
			wantTail: func(_, _ string) []string {
				return []string{
					"agy", "acp",
					"--gemini-dir", "/explicit/gemini",
					"--app-data-dir=/explicit/data",
					"--process-per-session",
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if err := os.MkdirAll(filepath.Join(home, ".gemini", "antigravity-cli"), 0o700); err != nil {
				t.Fatal(err)
			}
			journalFile := journalPath(t)
			runDir := filepath.Dir(journalFile)
			tmp := t.TempDir()
			fakeBin := fakeSandboxBinary(t, "sandbox-exec", filepath.Join(t.TempDir(), "sandbox-exec.args"), `shift 2; exec "$@"`)

			fake := newFakeACPSession(0)
			launches := make(chan ACPLaunch, 1)
			var diag bytes.Buffer
			done := make(chan int, 1)
			go func() {
				done <- Run(Options{
					RunID:       tc.runID,
					JournalFile: journalFile,
					Clock:       frozen,
					Harness:     config.WorkerHarnessAgy,
					Argv:        tc.argv,
					Sandbox:     &config.Sandbox{Backend: sandbox.BackendSandboxExec},
					SandboxSpec: sandbox.Spec{HomeDir: home, Harness: config.WorkerHarnessAgy},
					SandboxHost: sandbox.Host{
						GOOS:     "darwin",
						TempDir:  tmp,
						LookPath: func(string) (string, error) { return fakeBin, nil },
					},
					NewACPSession: func(_ context.Context, l ACPLaunch) (ACPSession, error) {
						launches <- l
						return fake, nil
					},
					stdout: &bytes.Buffer{},
					stderr: &diag,
				})
			}()

			launch := waitFor(t, launches, "the ACP launch")
			envGeminiDir, ok := lookupRenderedEnv(launch.Env, sandbox.AgyGeminiDirEnv)
			if !ok {
				t.Fatalf("launch env missing %s", sandbox.AgyGeminiDirEnv)
			}
			if filepath.Dir(envGeminiDir) != runDir || !strings.HasPrefix(filepath.Base(envGeminiDir), "agy-gemini-") {
				t.Fatalf("%s = %q, want fresh agy-gemini-* under %q", sandbox.AgyGeminiDirEnv, envGeminiDir, runDir)
			}
			envAppDataDir, ok := lookupRenderedEnv(launch.Env, sandbox.AgyAppDataDirEnv)
			if !ok {
				t.Fatalf("launch env missing %s", sandbox.AgyAppDataDirEnv)
			}
			wantAppDataDir := filepath.Join(envGeminiDir, "antigravity-cli")
			if envAppDataDir != wantAppDataDir {
				t.Fatalf("%s = %q, want %q", sandbox.AgyAppDataDirEnv, envAppDataDir, wantAppDataDir)
			}

			if len(launch.Argv) < 3 || launch.Argv[0] != fakeBin || launch.Argv[1] != "-f" || filepath.Dir(launch.Argv[2]) != tmp {
				t.Fatalf("launch argv prefix = %q, want [%q -f <profile under %q> ...]", launch.Argv, fakeBin, tmp)
			}
			wantArgv := append([]string{fakeBin, "-f", launch.Argv[2]}, tc.wantTail(envGeminiDir, envAppDataDir)...)
			if !slices.Equal(launch.Argv, wantArgv) {
				t.Errorf("launch argv = %q, want %q", launch.Argv, wantArgv)
			}

			_ = waitFor(t, fake.promptedCh, "initial prompt")
			fake.events <- ACPEvent{Kind: ACPEventAgentStart}
			fake.events <- ACPEvent{Kind: ACPEventAgentEnd}
			if code := waitFor(t, done, "Run to return"); code != 0 {
				t.Fatalf("Run = %d, want 0 (stderr %q)", code, diag.String())
			}
		})
	}
}
