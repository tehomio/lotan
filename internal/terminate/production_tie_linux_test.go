//go:build linux

// Seam proof for the PRODUCTION tie composition. It mirrors the call sites
// cmd/shachar/lifecycle_release_cmd.go and internal/scheduler/release.go:
// terminate.ReleasePane with OpenProcess nil (=> OpenPID, a real pidfd) and
// Tied = TiedVia(ReadProcEnviron, mux.PaneIDFromEnv), where mux is
// zellij.Adapt(zellij.NewCLI(...)) bound to a session. The upstream packages
// each prove their half; this proves the halves fit, against a real child.
//
// zellij is never run: the CLI gets a recording runner with no responses and
// the tests assert it was never called. The only process signalled is a child
// this file starts, with an explicit environment.
package terminate_test

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/herdr"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/zellij"
)

type closeCall struct{ paneID, restore string }

type recordingCloser struct{ calls []closeCall }

func (c *recordingCloser) ClosePane(paneID, restoreFocusTo string) error {
	c.calls = append(c.calls, closeCall{paneID, restoreFocusTo})
	return nil
}

func startChild(t *testing.T, session string) *exec.Cmd {
	t.Helper()
	return startChildWithEnv(t, "ZELLIJ_PANE_ID=7", "ZELLIJ_SESSION_NAME="+session)
}

// startChildWithEnv starts a sleep whose environment is exactly paneEnv plus
// the marker and PATH.
func startChildWithEnv(t *testing.T, paneEnv ...string) *exec.Cmd {
	t.Helper()
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("sleep not on PATH")
	}
	cmd := exec.Command(sleepPath, "60")
	cmd.Env = append(slices.Clone(paneEnv),
		"SHACHAR_TIE_SECRET=must-not-be-read",
		"PATH="+os.Getenv("PATH"),
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	// /proc/<pid>/environ can read empty (or as the parent's pre-exec snapshot)
	// for an instant after Start returns; wait for a marker only the child's
	// explicit env carries, never one a zellij-hosted parent could also have.
	deadline := time.Now().Add(5 * time.Second)
	for {
		raw, _ := os.ReadFile(fmt.Sprintf("/proc/%d/environ", cmd.Process.Pid))
		if strings.Contains(string(raw), "SHACHAR_TIE_SECRET=must-not-be-read") {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("child environ never became readable")
		}
		time.Sleep(5 * time.Millisecond)
	}
	return cmd
}

// productionMux builds the production adapter over a runner that must never run.
func productionMux(t *testing.T, session string) multiplexer.Client {
	t.Helper()
	runner := &process.RecordingRunner{}
	t.Cleanup(func() {
		if len(runner.Calls) != 0 {
			t.Errorf("zellij CLI was invoked: %v", runner.Calls)
		}
	})
	return zellij.Adapt(zellij.NewCLI(runner, session, map[string]string{}))
}

func prodSnapshot() multiplexer.Snapshot {
	return multiplexer.Snapshot{Panes: []multiplexer.PaneInfo{{PaneID: "terminal_7"}}}
}

func waitSignaled(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("Wait = %v, want *exec.ExitError", err)
		}
		ws, ok := ee.Sys().(syscall.WaitStatus)
		if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGTERM {
			t.Fatalf("child status = %v, want killed by SIGTERM", ee)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("child was not signalled within 10s")
	}
}

// assertAlive proves the child was not signalled. Signal 0 is useless here: it
// succeeds on a zombie, which is what a SIGTERMed, unreaped child is. So after
// a settle delay (long enough for a delivered SIGTERM to kill it) read the
// kernel's process state and fail on Z (zombie) or X (dead).
func assertAlive(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	time.Sleep(200 * time.Millisecond)
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", cmd.Process.Pid))
	if err != nil {
		t.Fatalf("child should still be alive: %v", err)
	}
	// Format: "pid (comm) S ..."; comm may contain spaces/parens, so anchor
	// on the last ')'.
	stat := string(raw)
	i := strings.LastIndex(stat, ")")
	if i < 0 || len(stat) < i+3 {
		t.Fatalf("unparseable /proc stat: %q", stat)
	}
	if state := stat[i+2]; state == 'Z' || state == 'X' || state == 'x' {
		t.Fatalf("child was signalled: process state %c, want alive", state)
	}
}

func TestProductionTieSignalsTheWrapperInTheBoundSession(t *testing.T) {
	cmd := startChild(t, "fleet-S")
	mux := productionMux(t, "fleet-S")
	closer := &recordingCloser{}
	pid := int64(cmd.Process.Pid)

	out, err := terminate.ReleasePane(closer, prodSnapshot(), "terminal_7", &pid,
		terminate.ReleaseOptions{Tied: terminate.TiedVia(terminate.ReadProcEnviron, mux.PaneIDFromEnv)})
	if err != nil {
		t.Fatalf("ReleasePane: %v", err)
	}
	if out == nil || !out.OK {
		t.Fatalf("outcome = %+v, want OK", out)
	}
	if want := fmt.Sprintf("sent SIGTERM to wrapper %d", pid); out.Reason != want {
		t.Fatalf("Reason = %q, want %q", out.Reason, want)
	}
	if len(closer.calls) != 0 {
		t.Fatalf("ClosePane called: %v", closer.calls)
	}
	waitSignaled(t, cmd)
}

func TestProductionTieRefusesTheSamePaneNumberInAnotherSession(t *testing.T) {
	cmd := startChild(t, "fleet-T")
	mux := productionMux(t, "fleet-S")
	closer := &recordingCloser{}
	pid := int64(cmd.Process.Pid)

	out, err := terminate.ReleasePane(closer, prodSnapshot(), "terminal_7", &pid,
		terminate.ReleaseOptions{Tied: terminate.TiedVia(terminate.ReadProcEnviron, mux.PaneIDFromEnv)})
	if err != nil {
		t.Fatalf("ReleasePane: %v", err)
	}
	want := fmt.Sprintf("wrapper pid %d is not tied to pane terminal_7", pid)
	if out == nil || out.OK || out.Reason != want {
		t.Fatalf("outcome = %+v, want not-OK %q", out, want)
	}
	if len(closer.calls) != 1 || closer.calls[0] != (closeCall{"terminal_7", ""}) {
		t.Fatalf("ClosePane calls = %v, want one (terminal_7, \"\")", closer.calls)
	}
	assertAlive(t, cmd)
}

func TestProductionTieReadsOnlyTheTieKeys(t *testing.T) {
	cmd := startChild(t, "fleet-S")
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", cmd.Process.Pid))
	if err != nil {
		t.Fatalf("read raw environ: %v", err)
	}
	if !strings.Contains(string(raw), "SHACHAR_TIE_SECRET=") {
		t.Fatal("fixture dishonest: raw environ lacks SHACHAR_TIE_SECRET")
	}
	got, err := terminate.ReadProcEnviron(cmd.Process.Pid)
	if err != nil {
		t.Fatalf("ReadProcEnviron: %v", err)
	}
	want := map[string]string{"ZELLIJ_PANE_ID": "7", "ZELLIJ_SESSION_NAME": "fleet-S"}
	if !maps.Equal(got, want) {
		t.Fatalf("environ = %v, want %v", got, want)
	}
}

func TestProductionTieNilTiedSignalsNothing(t *testing.T) {
	cmd := startChild(t, "fleet-S")
	closer := &recordingCloser{}
	pid := int64(cmd.Process.Pid)

	out, err := terminate.ReleasePane(closer, prodSnapshot(), "terminal_7", &pid, terminate.ReleaseOptions{})
	if err != nil {
		t.Fatalf("ReleasePane: %v", err)
	}
	want := fmt.Sprintf("wrapper pid %d is not tied to pane terminal_7", pid)
	if out == nil || out.OK || out.Reason != want {
		t.Fatalf("outcome = %+v, want not-OK %q", out, want)
	}
	assertAlive(t, cmd)
}

// productionHerdr builds the production herdr client bound to session ("" is
// the default session) over a runner that must never run.
func productionHerdr(t *testing.T, session string) multiplexer.Client {
	t.Helper()
	runner := &process.RecordingRunner{}
	t.Cleanup(func() {
		if len(runner.Calls) != 0 {
			t.Errorf("herdr CLI was invoked: %v", runner.Calls)
		}
	})
	return herdr.NewCLI(runner, session, map[string]string{}, 2)
}

// The herdr half of the seam, through the real ReadProcEnviron: a named
// session exports HERDR_SESSION into its panes and the default session
// exports none (measured on herdr 0.9.5, tevel-mmt3jw.90), so HERDR_SESSION
// must be one of the TieEnvKeys or every named-session tie fails closed.
func TestProductionHerdrTieRequiresTheBoundSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		session string
		env     []string
		tied    bool
	}{
		{"named session", "fleet-S", []string{"HERDR_PANE_ID=w1:p7", "HERDR_SESSION=fleet-S"}, true},
		{"default session", "", []string{"HERDR_PANE_ID=w1:p7"}, true},
		{"another named session", "fleet-S", []string{"HERDR_PANE_ID=w1:p7", "HERDR_SESSION=fleet-T"}, false},
		{"default-session pane, named client", "fleet-S", []string{"HERDR_PANE_ID=w1:p7"}, false},
		{"named-session pane, default client", "", []string{"HERDR_PANE_ID=w1:p7", "HERDR_SESSION=fleet-T"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := startChildWithEnv(t, tc.env...)
			mux := productionHerdr(t, tc.session)
			closer := &recordingCloser{}
			pid := int64(cmd.Process.Pid)
			snap := multiplexer.Snapshot{Panes: []multiplexer.PaneInfo{{PaneID: "w1:p7"}}}

			out, err := terminate.ReleasePane(closer, snap, "w1:p7", &pid,
				terminate.ReleaseOptions{Tied: terminate.TiedVia(terminate.ReadProcEnviron, mux.PaneIDFromEnv)})
			if err != nil {
				t.Fatalf("ReleasePane: %v", err)
			}
			if tc.tied {
				if out == nil || !out.OK || len(closer.calls) != 0 {
					t.Fatalf("outcome = %+v closes = %v, want OK and no close", out, closer.calls)
				}
				waitSignaled(t, cmd)
				return
			}
			want := fmt.Sprintf("wrapper pid %d is not tied to pane w1:p7", pid)
			if out == nil || out.OK || out.Reason != want {
				t.Fatalf("outcome = %+v, want not-OK %q", out, want)
			}
			assertAlive(t, cmd)
		})
	}
}
