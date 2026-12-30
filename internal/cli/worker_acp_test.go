package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/subagent"
	"github.com/tehomio/lotan/internal/worker"
)

func TestWorkerACPSignalledChildRetriesWithPositiveCode(t *testing.T) {
	cases := []struct {
		name         string
		mode         string
		wantAttempts int
		wantCode     int
		wantDiagSub  string
	}{
		{
			name:         "sigkill_429_retries_as_code_1",
			mode:         "sigkill-429",
			wantAttempts: 2,
			wantCode:     1,
			wantDiagSub:  "transient/rate_limit",
		},
		{
			name:         "exit_127_falls_back_to_code_1",
			mode:         "exit-127",
			wantAttempts: 1,
			wantCode:     1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			var attempts int
			factory := func(fctx context.Context, _ int) (worker.ACPSession, error) {
				attempts++
				return newWorkerACPSession(fctx, worker.ACPLaunch{
					Argv: []string{os.Args[0], "-test.run=^$"},
					Env:  append(os.Environ(), fakeWorkerACPModeEnv+"="+tc.mode),
				})
			}

			var diag bytes.Buffer
			code, err := worker.RunACPWithRetry(ctx, factory, worker.ACPRunOptions{
				RunDir:        t.TempDir(),
				SpawnToken:    "spn-" + tc.mode,
				Harness:       "agy",
				InitialPrompt: "go",
				Output:        io.Discard,
				Diagnostics:   &diag,
				AbortGrace:    5 * time.Second,
				Retry: &worker.RetryPolicy{
					MaxAttempts: 2,
					Sleep:       func(context.Context, time.Duration) error { return nil },
				},
			})
			if attempts != tc.wantAttempts {
				t.Fatalf("attempts = %d, want %d (code=%d, err=%v)", attempts, tc.wantAttempts, code, err)
			}
			if code != tc.wantCode {
				t.Fatalf("exit code = %d, want %d (err=%v)", code, tc.wantCode, err)
			}
			if err == nil {
				t.Fatalf("err = nil, want non-nil crash error (code=%d)", code)
			}
			if tc.wantDiagSub != "" && !strings.Contains(diag.String(), tc.wantDiagSub) {
				t.Fatalf("diag = %q, want substring %q", diag.String(), tc.wantDiagSub)
			}
		})
	}
}

func TestWorkerACPMarkerUsesWrapperPID(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dir := t.TempDir()
	readyFIFO := filepath.Join(dir, "ready.fifo")
	gateFIFO := filepath.Join(dir, "gate.fifo")
	if err := syscall.Mkfifo(readyFIFO, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(gateFIFO, 0o600); err != nil {
		t.Fatal(err)
	}

	sess, err := newWorkerACPSession(ctx, worker.ACPLaunch{
		Argv: []string{os.Args[0], "-test.run=^$"},
		Env: append(os.Environ(),
			fakeWorkerACPModeEnv+"=gate",
			fakeWorkerACPReadyEnv+"="+readyFIFO,
			fakeWorkerACPGateEnv+"="+gateFIFO,
		),
	})
	if err != nil {
		t.Fatalf("newWorkerACPSession: %v", err)
	}

	runDir := filepath.Join(dir, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}

	type result struct {
		code int
		err  error
	}
	done := make(chan result, 1)
	go func() {
		code, rerr := worker.RunACP(ctx, sess, worker.ACPRunOptions{
			RunDir:        runDir,
			SpawnToken:    "spn-pid",
			Harness:       "agy",
			InitialPrompt: "go",
			Output:        io.Discard,
			Diagnostics:   io.Discard,
			AbortGrace:    5 * time.Second,
		})
		done <- result{code: code, err: rerr}
	}()

	// Wait until the fake child is inside session/prompt (marker is already written).
	rf, err := os.Open(readyFIFO)
	if err != nil {
		t.Fatalf("open ready fifo: %v", err)
	}
	line, err := bufio.NewReader(rf).ReadString('\n')
	_ = rf.Close()
	if err != nil {
		t.Fatalf("read child pid: %v", err)
	}
	childPID, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || childPID <= 0 {
		t.Fatalf("invalid child pid %q: %v", line, err)
	}

	marker, err := worker.ReadACPMarker(runDir)
	if err != nil {
		t.Fatalf("ReadACPMarker while running: %v", err)
	}
	if marker.PID != os.Getpid() || marker.PID == childPID {
		t.Errorf("marker.PID = %d, want wrapper pid %d (not child pid %d)", marker.PID, os.Getpid(), childPID)
	}

	gf, err := os.OpenFile(gateFIFO, os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("open gate fifo: %v", err)
	}
	_, _ = gf.WriteString("go\n")
	_ = gf.Close()

	res := <-done
	if res.code != 0 || res.err != nil {
		t.Fatalf("RunACP = (%d, %v), want (0, nil)", res.code, res.err)
	}
}

// TestWorkerACPSessionNewWiresSubagentMCPAndDelegationPrompt verifies the full
// worker.Run -> runACPPane -> newWorkerACPSession -> agyacp.Client path sends
// the lotan-subagent stdio MCP server and delegation systemPrompt.append on
// session/new.
func TestWorkerACPSessionNewWiresSubagentMCPAndDelegationPrompt(t *testing.T) {
	dir := t.TempDir()
	sessionNewPath := filepath.Join(dir, "session-new.json")
	journalFile := filepath.Join(dir, "run", "journal.jsonl")
	if err := os.MkdirAll(filepath.Dir(journalFile), 0o700); err != nil {
		t.Fatal(err)
	}

	code := worker.Run(worker.Options{
		RunID:       "r-mcp",
		JournalFile: journalFile,
		SpawnToken:  "spn-mcp",
		Harness:     config.WorkerHarnessAgy,
		Argv:        []string{"agy", "acp", "--model", "gemini-x", "implement task"},
		NewACPSession: func(ctx context.Context, launch worker.ACPLaunch) (worker.ACPSession, error) {
			launch.Argv = []string{os.Args[0], "-test.run=^$"}
			launch.Env = append(launch.Env,
				fakeWorkerACPModeEnv+"=complete",
				fakeWorkerACPSessionNewEnv+"="+sessionNewPath,
			)
			return newWorkerACPSession(ctx, launch)
		},
	})
	if code != 0 {
		t.Fatalf("worker.Run = %d, want 0", code)
	}

	raw, err := os.ReadFile(sessionNewPath)
	if err != nil {
		t.Fatalf("read captured session/new params: %v", err)
	}
	var params struct {
		MCPServers []struct {
			Name    string   `json:"name"`
			Command string   `json:"command"`
			Args    []string `json:"args"`
			Env     []any    `json:"env"`
		} `json:"mcpServers"`
		Meta struct {
			Antigravity struct {
				SystemPrompt struct {
					Append string `json:"append"`
				} `json:"systemPrompt"`
			} `json:"antigravity"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(raw, &params); err != nil {
		t.Fatalf("unmarshal session/new params %s: %v", raw, err)
	}

	wantExe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	if resolved, rerr := filepath.EvalSymlinks(wantExe); rerr == nil && resolved != "" {
		wantExe = resolved
	}

	if len(params.MCPServers) != 1 {
		t.Fatalf("session/new mcpServers = %s, want 1 entry", raw)
	}
	got := params.MCPServers[0]
	if got.Name != "lotan-subagent" || got.Command != wantExe || !slices.Equal(got.Args, []string{"subagent", "mcp"}) || got.Env == nil {
		t.Errorf("session/new mcpServers[0] = %+v, want name=lotan-subagent command=%q args=[subagent mcp] non-nil env", got, wantExe)
	}
	appendText := params.Meta.Antigravity.SystemPrompt.Append
	if !strings.Contains(appendText, subagent.MCPToolName) || !strings.Contains(appendText, "lotan subagent run") {
		t.Errorf("session/new _meta.antigravity.systemPrompt.append = %q, want delegation prompt naming %s and lotan subagent run", appendText, subagent.MCPToolName)
	}
}

// TestWorkerACPHandshakeExitRetriesAsStartupEOF drives a real child subprocess
// through newWorkerACPSession -> agyacp.Client -> worker.RunACPWithRetry to
// verify handshake-time agyacp.ErrNotRunning retries as transient startup_eof
// while preserving fatal/auth stderr precedence and post-progress fail-fast.
func TestWorkerACPHandshakeExitRetriesAsStartupEOF(t *testing.T) {
	t.Run("transient_startup_eof_retries_and_recovers", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		var attempts int
		var retryCats []worker.ErrorCategory
		factory := func(fctx context.Context, attempt int) (worker.ACPSession, error) {
			attempts = attempt
			mode := "complete"
			if attempt == 1 {
				mode = "handshake-exit"
			}
			return newWorkerACPSession(fctx, worker.ACPLaunch{
				Argv: []string{os.Args[0], "-test.run=^$"},
				Env:  append(os.Environ(), fakeWorkerACPModeEnv+"="+mode),
			})
		}

		var diag bytes.Buffer
		code, err := worker.RunACPWithRetry(ctx, factory, worker.ACPRunOptions{
			RunDir:        t.TempDir(),
			SpawnToken:    "spn-handshake-eof",
			Harness:       "agy",
			InitialPrompt: "go",
			Output:        io.Discard,
			Diagnostics:   &diag,
			AbortGrace:    5 * time.Second,
			Retry: &worker.RetryPolicy{
				MaxAttempts: 3,
				Sleep:       func(context.Context, time.Duration) error { return nil },
				OnRetry: func(_ int, cl worker.Classification, _ time.Duration, _ error) {
					retryCats = append(retryCats, cl.Category)
				},
			},
		})
		if code != 0 || err != nil {
			t.Fatalf("RunACPWithRetry = (%d, %v), want (0, nil) (diag=%q)", code, err, diag.String())
		}
		if attempts != 2 {
			t.Fatalf("attempts = %d, want 2", attempts)
		}
		if !slices.Equal(retryCats, []worker.ErrorCategory{worker.CategoryStartupEOF}) {
			t.Fatalf("retry categories = %v, want [%s]", retryCats, worker.CategoryStartupEOF)
		}
		if !strings.Contains(diag.String(), "retryable startup_eof failure") {
			t.Fatalf("diag = %q, want substring %q", diag.String(), "retryable startup_eof failure")
		}
	})

	t.Run("fatal_auth_stderr_during_handshake_fails_fast", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		var attempts int
		factory := func(fctx context.Context, attempt int) (worker.ACPSession, error) {
			attempts = attempt
			return newWorkerACPSession(fctx, worker.ACPLaunch{
				Argv: []string{os.Args[0], "-test.run=^$"},
				Env:  append(os.Environ(), fakeWorkerACPModeEnv+"=handshake-auth-fail"),
			})
		}

		var diag bytes.Buffer
		code, err := worker.RunACPWithRetry(ctx, factory, worker.ACPRunOptions{
			RunDir:        t.TempDir(),
			SpawnToken:    "spn-handshake-auth",
			Harness:       "agy",
			InitialPrompt: "go",
			Output:        io.Discard,
			Diagnostics:   &diag,
			AbortGrace:    5 * time.Second,
			Retry: &worker.RetryPolicy{
				MaxAttempts: 3,
				Sleep:       func(context.Context, time.Duration) error { return nil },
			},
		})
		if code == 0 || err == nil {
			t.Fatalf("RunACPWithRetry = (%d, %v), want non-zero exit and error", code, err)
		}
		if attempts != 1 {
			t.Fatalf("attempts = %d, want 1 (fatal auth stderr must fail fast)", attempts)
		}
		var re *worker.RetryError
		if !errors.As(err, &re) || re.Class != worker.ErrorClassFatal || re.Category != worker.CategoryAuth {
			t.Fatalf("err = %v, want *worker.RetryError{Class:fatal Category:auth}", err)
		}
	})

	t.Run("post_progress_crash_fails_fast", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		var attempts int
		factory := func(fctx context.Context, attempt int) (worker.ACPSession, error) {
			attempts = attempt
			return newWorkerACPSession(fctx, worker.ACPLaunch{
				Argv: []string{os.Args[0], "-test.run=^$"},
				Env:  append(os.Environ(), fakeWorkerACPModeEnv+"=post-progress-exit"),
			})
		}

		var diag bytes.Buffer
		code, err := worker.RunACPWithRetry(ctx, factory, worker.ACPRunOptions{
			RunDir:        t.TempDir(),
			SpawnToken:    "spn-post-progress",
			Harness:       "agy",
			InitialPrompt: "go",
			Output:        io.Discard,
			Diagnostics:   &diag,
			AbortGrace:    5 * time.Second,
			Retry: &worker.RetryPolicy{
				MaxAttempts: 3,
				Sleep:       func(context.Context, time.Duration) error { return nil },
			},
		})
		if code == 0 || err == nil {
			t.Fatalf("RunACPWithRetry = (%d, %v), want non-zero exit and error", code, err)
		}
		if attempts != 1 {
			t.Fatalf("attempts = %d, want 1 (post-progress exit must fail fast)", attempts)
		}
		var re *worker.RetryError
		if !errors.As(err, &re) || re.Class != worker.ErrorClassFatal || re.Category != worker.CategoryUnknown {
			t.Fatalf("err = %v, want *worker.RetryError{Class:fatal Category:unknown}", err)
		}
	})
}
