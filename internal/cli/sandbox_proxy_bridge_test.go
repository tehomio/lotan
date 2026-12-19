// Tests for the hidden `_sandbox-proxy-bridge` helper.
//
// The helper's contract is process-level — it inherits stdio, forwards
// signals and becomes its agent's exit status — so these tests run the shared
// build of the real binary (lotanBinary) as a child. The end-to-end relay path
// (a sandboxed agent reaching an upstream proxy through the bridge) is the
// integration journey IT-TRUST-04 in internal/itest.
package cli

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/sandbox"
)

const bridgeTestDeadline = 30 * time.Second

// bridgeCmd is the bridge process over argv, started with a hermetic env.
func bridgeCmd(t *testing.T, bin, sock string, env []string, agent ...string) *exec.Cmd {
	t.Helper()
	cmd := exec.Command(bin, append([]string{sandbox.ProxyBridgeSubcommand, "--uds", sock, "--"}, agent...)...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}, env...)
	return cmd
}

// exitCodeOf is cmd's exit status after Wait, -1 when it was not a plain exit.
func exitCodeOf(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("bridge did not run to an exit status: %v", err)
	}
	return ee.ExitCode()
}

// TestSandboxProxyBridgePropagatesTheAgentsExitStatus pins the status mapping:
// the agent's own code, 128+signal when a signal killed it, and the shell's
// 127/126 when it cannot be started.
func TestSandboxProxyBridgePropagatesTheAgentsExitStatus(t *testing.T) {
	bin := lotanBinary(t)
	sock := filepath.Join(t.TempDir(), "unused.sock")
	for _, tc := range []struct {
		name  string
		agent []string
		want  int
	}{
		{"exit code", []string{"sh", "-c", "exit 3"}, 3},
		{"signal death", []string{"sh", "-c", "kill -KILL $$"}, 128 + int(syscall.SIGKILL)},
		{"missing command", []string{"/nonexistent/agent"}, 127},
		{"not executable", []string{t.TempDir()}, 126},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := bridgeCmd(t, bin, sock, nil, tc.agent...)
			cmd.Stderr = io.Discard
			if got := exitCodeOf(t, cmd.Run()); got != tc.want {
				t.Errorf("exit status = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestSandboxProxyBridgeForwardsSignalsToTheAgent pins that SIGTERM reaches the
// agent (which then chooses its own status) instead of killing the bridge and
// orphaning it.
func TestSandboxProxyBridgeForwardsSignalsToTheAgent(t *testing.T) {
	bin := lotanBinary(t)
	sock := filepath.Join(t.TempDir(), "unused.sock")
	cmd := bridgeCmd(t, bin, sock, nil,
		"sh", "-c", "sleep 30 & trap 'kill $!; exit 7' TERM; echo ready; wait")
	cmd.Stderr = io.Discard
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	if line, err := bufio.NewReader(out).ReadString('\n'); err != nil || strings.TrimSpace(line) != "ready" {
		t.Fatalf("agent never became ready: %q, %v", line, err)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if got := exitCodeOf(t, err); got != 7 {
			t.Errorf("exit status = %d, want the agent's own 7 after it received SIGTERM", got)
		}
	case <-time.After(bridgeTestDeadline):
		t.Fatal("the bridge did not exit after SIGTERM: the signal was not forwarded to the agent")
	}
}

// TestSandboxProxyBridgeIsHiddenFromTheUsage pins the observable contract of
// the hidden helper: it is dispatched (its own diagnostic, not the unknown
// subcommand one) yet no usage output names it.
func TestSandboxProxyBridgeIsHiddenFromTheUsage(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{sandbox.ProxyBridgeSubcommand}, &stdout, &stderr); code != exitUsage {
		t.Errorf("run without --uds = %d, want %d\nstderr: %s", code, exitUsage, stderr.String())
	}
	if !strings.Contains(stderr.String(), "needs --uds") || strings.Contains(stderr.String(), "unknown subcommand") {
		t.Errorf("stderr = %q, want the bridge's own `needs --uds` diagnostic and no unknown-subcommand error", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	run([]string{"--help"}, &stdout, &stderr)
	out := stdout.String() + stderr.String()
	if !strings.Contains(out, "usage:") {
		t.Fatalf("--help printed no usage:\n%s", out)
	}
	if strings.Contains(out, sandbox.ProxyBridgeSubcommand) {
		t.Errorf("--help usage names the hidden %s helper:\n%s", sandbox.ProxyBridgeSubcommand, out)
	}
}
