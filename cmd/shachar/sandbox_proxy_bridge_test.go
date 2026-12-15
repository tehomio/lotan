// Tests for the hidden `_sandbox-proxy-bridge` helper.
//
// The helper's contract is process-level — it inherits stdio, forwards
// signals and becomes its agent's exit status — so these tests build the real
// binary and run it as a child, with a live Unix-socket proxy relay and a mock
// upstream proxy on loopback. The "agent" it runs is this test binary
// re-executed into agentHelperTest, which reports what the bridge gave it.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/sandbox"
)

const (
	bridgeAgentEnv     = "SHACHAR_BRIDGE_TEST_AGENT"
	bridgeTestDeadline = 30 * time.Second
)

// bridgeAgentReport is what agentHelperTest prints: the proxy environment the
// bridge handed it and the answer of a request sent through that proxy.
type bridgeAgentReport struct {
	Proxy       map[string]string `json:"proxy"`
	NoProxy     []string          `json:"no_proxy"`
	UserinfoSet bool              `json:"userinfo_set"`
	Status      int               `json:"status"`
	Body        string            `json:"body"`
	Err         string            `json:"err"`
}

// TestSandboxProxyBridgeAgentHelper is not a test: it is the agent process the
// bridge tests run, selected by bridgeAgentEnv.
func TestSandboxProxyBridgeAgentHelper(t *testing.T) {
	if os.Getenv(bridgeAgentEnv) != "1" {
		t.Skip("helper process for the _sandbox-proxy-bridge tests")
	}
	rep := bridgeAgentReport{Proxy: map[string]string{}}
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "ALL_PROXY", "all_proxy"} {
		rep.Proxy[name] = os.Getenv(name)
	}
	for _, name := range []string{"NO_PROXY", "no_proxy"} {
		if _, ok := os.LookupEnv(name); ok {
			rep.NoProxy = append(rep.NoProxy, name)
		}
	}
	_, rep.UserinfoSet = os.LookupEnv(sandbox.ProxyUserinfoEnv)
	proxyURL, err := url.Parse(rep.Proxy["HTTP_PROXY"])
	if err == nil {
		client := &http.Client{
			Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)},
			Timeout:   bridgeTestDeadline,
		}
		var resp *http.Response
		if resp, err = client.Get("http://upstream.invalid/ping"); err == nil {
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			rep.Status, rep.Body = resp.StatusCode, string(body)
		}
	}
	if err != nil {
		rep.Err = err.Error()
	}
	out, _ := json.Marshal(rep)
	_, _ = os.Stdout.Write(append([]byte("\n"), append(out, '\n')...))
}

// buildBridgeBinary builds the real shachar binary into a temp dir.
func buildBridgeBinary(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "shachar")
	build := exec.Command("go", "build", "-o", bin, ".")
	build.Dir = "."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build shachar: %v\n%s", err, out)
	}
	return bin
}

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

// TestSandboxProxyBridgeRunsTheAgentThroughTheRelay is the live path: the
// agent's only way out is the loopback port the bridge opened, which reaches a
// mock upstream proxy through a real Unix-socket relay.
func TestSandboxProxyBridgeRunsTheAgentThroughTheRelay(t *testing.T) {
	bin := buildBridgeBinary(t)

	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = upstream.Close() })
	requestLine := make(chan string, 1)
	go func() {
		for {
			conn, err := upstream.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = conn.Close() }()
				line, _ := bufio.NewReader(conn).ReadString('\n')
				select {
				case requestLine <- strings.TrimSpace(line):
				default:
				}
				_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\npong")
			}()
		}
	}()
	host, port, _ := net.SplitHostPort(upstream.Addr().String())
	relay, err := sandbox.StartUDSProxyRelay(sandbox.UpstreamProxy{Scheme: "http", Host: host, Port: port}, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = relay.Close() })

	cmd := bridgeCmd(t, bin, relay.SocketPath(), []string{
		bridgeAgentEnv + "=1",
		"HTTP_PROXY=http://stale.invalid:1", "https_proxy=http://stale.invalid:1",
		"NO_PROXY=*", "no_proxy=upstream.invalid",
		sandbox.ProxyUserinfoEnv + "=alice:p%40ss",
	}, os.Args[0], "-test.run=^TestSandboxProxyBridgeAgentHelper$")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if code := exitCodeOf(t, cmd.Run()); code != 0 {
		t.Fatalf("bridge exited %d\nstdout: %s\nstderr: %s", code, stdout.String(), stderr.String())
	}
	var rep bridgeAgentReport
	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	for _, line := range lines {
		if strings.HasPrefix(line, "{") {
			if err := json.Unmarshal([]byte(line), &rep); err != nil {
				t.Fatalf("agent report %q: %v", line, err)
			}
		}
	}
	if rep.Err != "" || rep.Status != http.StatusOK || rep.Body != "pong" {
		t.Fatalf("request through the bridge = %d %q (err %q), want 200 pong\nstdout: %s",
			rep.Status, rep.Body, rep.Err, stdout.String())
	}
	if got := <-requestLine; got != "GET http://upstream.invalid/ping HTTP/1.1" {
		t.Errorf("upstream saw request line %q, want the absolute-form GET relayed untouched", got)
	}
	want := rep.Proxy["HTTP_PROXY"]
	u, err := url.Parse(want)
	if err != nil || u.Scheme != "http" || u.Hostname() != "127.0.0.1" || u.Port() == "" ||
		u.User.String() != "alice:p%40ss" {
		t.Fatalf("HTTP_PROXY = %q, want http://alice:p%%40ss@127.0.0.1:<port>", want)
	}
	for name, got := range rep.Proxy {
		if got != want {
			t.Errorf("%s = %q, want %q (all six proxy variables point at the bridge)", name, got, want)
		}
	}
	if len(rep.NoProxy) != 0 {
		t.Errorf("agent still sees %v, which would let a destination bypass the relay", rep.NoProxy)
	}
	if rep.UserinfoSet {
		t.Errorf("agent still sees %s: the credential must be consumed by the bridge", sandbox.ProxyUserinfoEnv)
	}
	if strings.Contains(stderr.String(), "alice") || strings.Contains(stderr.String(), "p%40ss") {
		t.Errorf("bridge stderr leaks the userinfo: %s", stderr.String())
	}
}

// TestSandboxProxyBridgePropagatesTheAgentsExitStatus pins the status mapping:
// the agent's own code, 128+signal when a signal killed it, and the shell's
// 127/126 when it cannot be started.
func TestSandboxProxyBridgePropagatesTheAgentsExitStatus(t *testing.T) {
	bin := buildBridgeBinary(t)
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
	bin := buildBridgeBinary(t)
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

	for name, argv := range map[string][]string{"no subcommand": nil, "--help": {"--help"}} {
		stdout.Reset()
		stderr.Reset()
		run(argv, &stdout, &stderr)
		out := stdout.String() + stderr.String()
		if !strings.Contains(out, "usage:") {
			t.Fatalf("%s printed no usage:\n%s", name, out)
		}
		if strings.Contains(out, sandbox.ProxyBridgeSubcommand) {
			t.Errorf("%s usage names the hidden %s helper:\n%s", name, sandbox.ProxyBridgeSubcommand, out)
		}
	}
	if strings.Contains(admissionRootUsage, sandbox.ProxyBridgeSubcommand) {
		t.Errorf("admissionRootUsage names the hidden %s helper", sandbox.ProxyBridgeSubcommand)
	}
}
