package cli

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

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
