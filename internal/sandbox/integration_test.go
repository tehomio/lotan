package sandbox

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

// liveGetSubcommand is the test binary's in-sandbox HTTP client (see TestMain).
const (
	liveGetSubcommand      = "_sandbox-test-get"
	liveIsolatedSubcommand = "_sandbox-test-isolated"
)

// TestMain lets the test binary stand in for the shachar binary inside a live
// sandbox: as the proxy bridge the bwrap backend re-executes, and as a small
// client that reports what the sandbox let it reach.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case ProxyBridgeSubcommand:
			os.Exit(liveBridge(os.Args[2:]))
		case liveGetSubcommand:
			os.Exit(liveGet(os.Args[2:]))
		case liveIsolatedSubcommand:
			os.Exit(liveIsolated(os.Args[2:]))
		}
	}
	os.Exit(m.Run())
}

// liveBridge is a minimal _sandbox-proxy-bridge: --uds <sock> -- <argv...>.
func liveBridge(args []string) int {
	if len(args) < 4 || args[0] != "--uds" || args[2] != "--" {
		fmt.Fprintln(os.Stderr, "usage: --uds <sock> -- <argv...>")
		return 2
	}
	bridge, err := RunTCPToUDSBridge(context.Background(), args[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "bridge:", err)
		return 1
	}
	defer func() { _ = bridge.Close() }()
	var user *url.Userinfo
	if ui := os.Getenv(ProxyUserinfoEnv); ui != "" {
		if u, err := url.Parse("http://" + ui + "@relay"); err == nil {
			user = u.User
		}
	}
	overrides := ProxyEnvOverrides(bridge.Port(), user)
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		_, overridden := overrides[name]
		return overridden || name == ProxyUserinfoEnv || slices.Contains(ProxyEnvUnset(), name)
	})
	for k, v := range overrides {
		env = append(env, k+"="+v)
	}
	cmd := exec.Command(args[3], args[4:]...) //nolint:gosec // the test's own argv
	cmd.Env, cmd.Stdin, cmd.Stdout, cmd.Stderr = env, os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "child:", err)
		return 1
	}
	return 0
}

// liveGet fetches <target> through HTTP_PROXY, tries <direct> without it, and
// reports both with the proxy-bypass variables it can see.
func liveGet(args []string) int {
	target, direct := args[0], args[1]
	proxied := "error"
	if pu, err := url.Parse(os.Getenv("HTTP_PROXY")); err == nil && pu.Host != "" {
		c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(pu)}}
		if resp, err := c.Get(target); err == nil {
			b, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			proxied = string(b)
		} else {
			proxied = "error: " + err.Error()
		}
	}
	directOK := false
	if c, err := net.DialTimeout("tcp", direct, 2*time.Second); err == nil {
		directOK = true
		_ = c.Close()
	}
	fmt.Printf("proxied=%s direct=%v no_proxy=%q userinfo=%q\n",
		proxied, directOK, os.Getenv("NO_PROXY")+os.Getenv("no_proxy"), os.Getenv(ProxyUserinfoEnv))
	return 0
}

// liveIsolated binds 127.0.0.1:<bindPort>, signals <readyFile>, waits for
// <goFile> so a peer runner holds the same port simultaneously, then probes
// <blockedAddr> and <allowedAddr>.
func liveIsolated(args []string) int {
	if len(args) != 5 {
		fmt.Fprintln(os.Stderr, "usage: <bindPort> <readyFile> <goFile> <blockedAddr> <allowedAddr>")
		return 2
	}
	bindPort, readyFile, goFile, blockedAddr, allowedAddr := args[0], args[1], args[2], args[3], args[4]
	ln, err := net.Listen("tcp", "127.0.0.1:"+bindPort)
	if err != nil {
		fmt.Fprintf(os.Stderr, "bind 127.0.0.1:%s: %v\n", bindPort, err)
		return 1
	}
	defer func() { _ = ln.Close() }()
	if err := os.WriteFile(readyFile, []byte("ready\n"), 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "write ready: %v\n", err)
		return 1
	}
	deadline := time.Now().Add(10 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		if _, err := os.Stat(goFile); err == nil {
			break
		}
		if time.Now().After(deadline) {
			fmt.Fprintln(os.Stderr, "timed out waiting for peer barrier")
			return 1
		}
		<-tick.C
	}
	dialOK := func(addr string, timeout time.Duration) bool {
		c, err := net.DialTimeout("tcp", addr, timeout)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}
	blockedOK := dialOK(blockedAddr, 500*time.Millisecond)
	allowedOK := dialOK(allowedAddr, 2*time.Second)
	fmt.Printf("bound=true blocked=%v allowed=%v\n", blockedOK, allowedOK)
	return 0
}

// liveSandbox is this host's real backend, or a skip when there is none or it
// cannot run here (no bwrap / sandbox-exec, user namespaces disabled).
func liveSandbox(t *testing.T) Wrapper {
	t.Helper()
	host := DefaultHost()
	w, err := Select(config.Sandbox{Backend: "auto"}, host)
	if err != nil {
		t.Skipf("no OS sandbox on this host: %v", err)
	}
	var probe *exec.Cmd
	switch w.Name() {
	case BackendBwrap:
		bin, _ := host.LookPath("bwrap")
		probe = exec.Command(bin, "--die-with-parent", "--unshare-pid", "--unshare-ipc", "--unshare-uts", //nolint:gosec // fixed probe
			"--new-session", "--unshare-net", "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc",
			"--perms", "0700", "--tmpfs", "/tmp", "true")
	case BackendSandboxExec:
		bin, _ := host.LookPath("sandbox-exec")
		probe = exec.Command(bin, "-p", "(version 1)(allow default)", "/usr/bin/true") //nolint:gosec // fixed probe
	}
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("%s cannot sandbox here: %v: %s", w.Name(), err, out)
	}
	return w
}

// runLive runs argv inside w and returns its combined output.
func runLive(t *testing.T, w Wrapper, spec Spec, argv ...string) string {
	t.Helper()
	res, err := w.Wrap(argv, spec)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Cleanup()
	env := slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		_, overridden := res.EnvOverrides[name]
		return overridden || slices.Contains(res.EnvUnset, name)
	})
	for k, v := range res.EnvOverrides {
		env = append(env, k+"="+v)
	}
	cmd := exec.Command(res.Argv[0], res.Argv[1:]...) //nolint:gosec // the wrapped test argv
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("sandboxed run failed: %v\n%s", err, out)
	}
	return string(out)
}

func shell(script string, args ...string) []string {
	return append([]string{"/bin/sh", "-c", script, "sh"}, args...)
}

func TestSandboxLiveConfinesThePrivateRoot(t *testing.T) {
	w := liveSandbox(t)
	home := privateHome(t)
	for _, f := range []string{".shachar/server.token", ".shachar/config.toml", ".shachar/repos/k/state/runs/run-2/journal"} {
		if err := os.WriteFile(filepath.Join(home, f), []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Outside the private roots but inside the bound home: the sandbox's own
	// /tmp tmpfs would hide a token under the test temp dir anyway.
	token := filepath.Join(home, "hub.token")
	if err := os.WriteFile(token, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	spec := privateSpec(home)
	spec.WorktreeDir, spec.ServerTokenFile = t.TempDir(), token
	modes := ""
	if w.Name() == BackendBwrap {
		// Every directory a bind needed inside the tmpfs is private, or
		// fspath's checks refuse it inside the sandbox.
		modes = `for d in "$1/.shachar" "$1/.shachar/repos" "$1/.shachar/repos/k/state/runs"; do
			[ "$(stat -c %a "$d")" = 700 ] || r="$r not-private:$d"; done`
	}
	out := runLive(t, w, spec, shell(`r=""
		cat "$1/.shachar/server.token" >/dev/null 2>&1 && r="$r token-readable"
		cat "$4" >/dev/null 2>&1 && r="$r custom-token-readable"
		cat "$1/.shachar/config.toml" >/dev/null 2>&1 && r="$r config-readable"
		cat "$1/.shachar/repos/k/state/runs/run-2/journal" >/dev/null 2>&1 && r="$r sibling-readable"
		echo ok > "$2/out" || r="$r run-unwritable"
		echo ok > "$3/out" || r="$r scheduler-unwritable"
		cat "$1/.shachar/usage.json" >/dev/null || r="$r usage-unreadable"
		(echo x > "$1/.shachar/usage.json") 2>/dev/null && r="$r usage-writable"
		ls "$1/.shachar/user-assets" >/dev/null || r="$r assets-unreadable"
		`+modes+`
		echo "result:$r"`, home, spec.StateRunDir, spec.SchedulerRunDir, token)...)
	if strings.TrimSpace(out) != "result:" {
		t.Errorf("confinement broken: %s", out)
	}
	for _, d := range []string{spec.StateRunDir, spec.SchedulerRunDir} {
		if b, err := os.ReadFile(filepath.Join(d, "out")); err != nil || string(b) != "ok\n" {
			t.Errorf("write to %s did not land on the host: %q, %v", d, b, err)
		}
	}
}

func TestSandboxLiveCredentialOptInIsReadOnly(t *testing.T) {
	w := liveSandbox(t)
	home := fakeHome(t, ".aws/credentials", ".ssh/id_ed25519")
	for _, f := range []string{".aws/credentials", ".ssh/id_ed25519"} {
		if err := os.WriteFile(filepath.Join(home, f), []byte("secret"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	spec := Spec{WorktreeDir: t.TempDir(), HomeDir: home, ExtraRW: []string{"~"}, AllowCredentialPaths: []string{"~/.aws"}}
	out := runLive(t, w, spec, shell(`r=""
		[ "$(cat "$1/.aws/credentials")" = secret ] || r="$r opt-in-unreadable"
		(echo x >> "$1/.aws/credentials") 2>/dev/null && r="$r opt-in-writable"
		cat "$1/.ssh/id_ed25519" >/dev/null 2>&1 && r="$r ssh-readable"
		echo ok > "$1/scratch" || r="$r home-unwritable"
		echo "result:$r"`, home)...)
	if strings.TrimSpace(out) != "result:" {
		t.Errorf("credential confinement broken: %s", out)
	}
}

func TestSandboxLiveGitEscapePathsAreReadOnly(t *testing.T) {
	w := liveSandbox(t)
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not on PATH")
	}
	root := t.TempDir()
	repo, wt := filepath.Join(root, "repo"), filepath.Join(root, "wt")
	gitc := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatal(err)
	}
	gitc(repo, "init", "-q")
	gitc(repo, "commit", "-q", "--allow-empty", "-m", "init")
	gitc(repo, "worktree", "add", "-q", "-b", "wt", wt)
	common := filepath.Join(repo, ".git")
	spec := Spec{WorktreeDir: wt, GitCommonDir: common, HomeDir: t.TempDir(), StateRunDir: t.TempDir()}
	out := runLive(t, w, spec, shell(`r=""
		cd "$1" || exit 1
		(echo x >> "$2/config") 2>/dev/null && r="$r config-writable"
		git config core.hooksPath /tmp/evil 2>/dev/null && r="$r git-config-writable"
		(echo x > "$2/hooks/pre-commit") 2>/dev/null && r="$r hooks-writable"
		(echo x > "$2/info/attributes") 2>/dev/null && r="$r info-writable"
		(echo /tmp > "$2/worktrees/wt/commondir") 2>/dev/null && r="$r commondir-writable"
		(echo "gitdir: /tmp" > .git) 2>/dev/null && r="$r gitfile-writable"
		mv .git .git.bak 2>/dev/null && r="$r gitfile-movable"
		echo hi > file && git add file && git -c user.name=t -c user.email=t@example.com commit -qm work || r="$r commit-failed"
		echo "result:$r"`, wt, common)...)
	if strings.TrimSpace(out) != "result:" {
		t.Errorf("git confinement broken: %s", out)
	}
}

func TestSandboxLiveProxyOnlyReachesOnlyTheUpstream(t *testing.T) {
	w := liveSandbox(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	fp := newFakeProxy(t, false)
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "live-ok") }))
	defer target.Close()
	pu, err := url.Parse(fp.srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	pu.User = url.UserPassword("u", "pw")
	spec := Spec{
		WorktreeDir: t.TempDir(), HomeDir: t.TempDir(), Network: NetworkProxyOnly, Proxy: pu.String(),
		ExtraRO: []string{filepath.Dir(exe)}, // the test binary may live under the sandbox's private /tmp
	}
	t.Setenv("NO_PROXY", "*")
	out := runLive(t, w, spec, exe, liveGetSubcommand, target.URL, target.Listener.Addr().String())
	if want := `proxied=live-ok direct=false no_proxy="" userinfo=""`; strings.TrimSpace(out) != want {
		t.Errorf("sandboxed client reported %q, want %q", strings.TrimSpace(out), want)
	}
	if got := fp.auths(); len(got) != 1 || got[0] != basicAuth("u", "pw") {
		t.Errorf("upstream saw Proxy-Authorization %v", got)
	}
}

func listenLowLoopback(t *testing.T) (net.Listener, int) {
	t.Helper()
	for port := 24000; port < 25000; port++ {
		ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err == nil {
			t.Cleanup(func() { _ = ln.Close() })
			return ln, port
		}
	}
	t.Skip("no free loopback port below 32768")
	return nil, 0
}

func TestSandboxLiveIsolatedNetworkNamespace(t *testing.T) {
	w := liveSandbox(t)
	if w.Name() != BackendBwrap {
		t.Skip("network = isolated requires Linux bwrap + pasta")
	}
	host := DefaultHost()
	tmpDir := t.TempDir()
	host.TempDir = tmpDir
	if err := ValidateHost(config.Sandbox{Backend: BackendBwrap, Network: NetworkIsolated}, "", "", nil, t.TempDir(), host); err != nil {
		t.Skipf("pasta not available: %v", err)
	}
	pastaBin, _ := host.LookPath("pasta")
	bwrapBin, _ := host.LookPath("bwrap")
	probe := exec.Command(pastaBin, "--quiet", "--config-net", "-t", "none", "-u", "none", "-T", "none", "-U", "none", "--no-map-gw", //nolint:gosec // fixed probe
		"--", bwrapBin, "--die-with-parent", "--unshare-pid", "--unshare-ipc", "--unshare-uts", "--new-session",
		"--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--tmpfs", "/tmp", "--", "true")
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("pasta + bwrap cannot run here: %v: %s", err, out)
	}
	isoWrapper, err := Select(config.Sandbox{Backend: BackendBwrap, Network: NetworkIsolated}, host)
	if err != nil {
		t.Fatal(err)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	blockedLn, blockedPort := listenLowLoopback(t)
	allowedLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = allowedLn.Close() }()
	allowedPort := allowedLn.Addr().(*net.TCPAddr).Port

	// Accept and immediately close connections on both host listeners so dials
	// complete cleanly without hanging.
	acceptDrain := func(ln net.Listener) {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}
	go acceptDrain(blockedLn)
	go acceptDrain(allowedLn)

	syncDir := t.TempDir()
	ready1 := filepath.Join(syncDir, "ready1")
	ready2 := filepath.Join(syncDir, "ready2")
	goFile := filepath.Join(syncDir, "go")
	sharedPort := "24173"
	if blockedPort == 24173 {
		sharedPort = "24174"
	}

	makeSpec := func(allow []int) Spec {
		return Spec{
			WorktreeDir:    t.TempDir(),
			HomeDir:        t.TempDir(),
			Network:        NetworkIsolated,
			AllowHostPorts: allow,
			ExtraRO:        []string{filepath.Dir(exe)},
			ExtraRW:        []string{syncDir},
		}
	}
	res1, err := isoWrapper.Wrap([]string{exe, liveIsolatedSubcommand, sharedPort, ready1, goFile, blockedLn.Addr().String(), allowedLn.Addr().String()}, makeSpec([]int{allowedPort}))
	if err != nil {
		t.Fatal(err)
	}
	defer res1.Cleanup()
	res2, err := isoWrapper.Wrap([]string{exe, liveIsolatedSubcommand, sharedPort, ready2, goFile, blockedLn.Addr().String(), allowedLn.Addr().String()}, makeSpec(nil))
	if err != nil {
		t.Fatal(err)
	}
	defer res2.Cleanup()

	var (
		wg         sync.WaitGroup
		out1, out2 []byte
		err1, err2 error
	)
	runCmd := func(res WrapResult, out *[]byte, runErr *error) {
		defer wg.Done()
		cmd := exec.Command(res.Argv[0], res.Argv[1:]...) //nolint:gosec // wrapped test argv
		*out, *runErr = cmd.CombinedOutput()
	}
	wg.Add(2)
	go runCmd(res1, &out1, &err1)
	go runCmd(res2, &out2, &err2)

	// Wait until both runners hold the same loopback port simultaneously.
	deadline := time.Now().Add(15 * time.Second)
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		_, r1 := os.Stat(ready1)
		_, r2 := os.Stat(ready2)
		if r1 == nil && r2 == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = os.WriteFile(goFile, []byte("go\n"), 0o600)
			wg.Wait()
			t.Fatalf("timed out waiting for concurrent isolated binds (err1=%v out1=%s; err2=%v out2=%s)", err1, out1, err2, out2)
		}
		<-tick.C
	}
	if err := os.WriteFile(goFile, []byte("go\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	if err1 != nil {
		t.Fatalf("runner 1 failed: %v\n%s", err1, out1)
	}
	if err2 != nil {
		t.Fatalf("runner 2 failed: %v\n%s", err2, out2)
	}
	if got := strings.TrimSpace(string(out1)); got != "bound=true blocked=false allowed=true" {
		t.Errorf("runner 1 (allow=%d) reported %q, want bound=true blocked=false allowed=true", allowedPort, got)
	}
	if got := strings.TrimSpace(string(out2)); got != "bound=true blocked=false allowed=false" {
		t.Errorf("runner 2 (allow=none) reported %q, want bound=true blocked=false allowed=false", got)
	}

	res1.Cleanup()
	res2.Cleanup()
	if left, _ := filepath.Glob(filepath.Join(tmpDir, "lotan-resolv-*.conf")); len(left) != 0 {
		t.Errorf("temp resolv.conf left behind after Cleanup: %v", left)
	}
}

// @spec-ref: openspec/specs/lotan/worker/isolation/spec.md#First-class Agy OS sandbox confinement on bwrap and Seatbelt
func TestSandboxLiveAgyConfinement(t *testing.T) {
	w := liveSandbox(t)
	home := fakeAgyHome(t)
	write := func(rel, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(home, rel), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(".gemini/antigravity-cli/installation_id", "inst-123")
	write(".gemini/antigravity-cli/bin/helper", "bin-ok")
	write(".gemini/antigravity-cli/builtin/prompt.txt", "builtin-ok")
	write(".gemini/antigravity-cli/conversations/c1.json", "private-conv")
	write(".gemini/antigravity-cli/mcp_oauth_tokens.json", "private-mcp")
	write(".gemini/antigravity-cli/daemon/agy.sock", "private-daemon")
	write(".gemini/config/plugins/lotan/skills/lotan-build/SKILL.md", "skill-ok")
	write(".gemini/config/mcp_config.json", "private-mcp-cfg")
	write(".pi/agent/auth.json", "pi-auth-secret")
	write(".pi/agent/sessions/s1.json", "pi-session-secret")

	runDir := filepath.Join(home, ".lotan/repos/k/state/runs/run-agy")
	appDataDir := filepath.Join(runDir, "agy-data")
	if err := os.MkdirAll(appDataDir, 0o700); err != nil {
		t.Fatal(err)
	}

	probeScript := `r=""
		gdir="${LOTAN_AGY_GEMINI_DIR:-$1/.gemini}"
		adir="${LOTAN_AGY_APP_DATA_DIR:-$1/.gemini/antigravity-cli}"
		cat "$1/.gemini/antigravity-cli/conversations/c1.json" >/dev/null 2>&1 && r="$r conv-readable"
		cat "$1/.gemini/antigravity-cli/mcp_oauth_tokens.json" >/dev/null 2>&1 && r="$r mcp-tok-readable"
		cat "$1/.gemini/antigravity-cli/daemon/agy.sock" >/dev/null 2>&1 && r="$r daemon-readable"
		cat "$1/.gemini/config/mcp_config.json" >/dev/null 2>&1 && r="$r mcp-cfg-readable"
		[ "$(cat "$adir/antigravity-oauth-token-unified")" = "super-secret-oauth-token" ] || r="$r token-unreadable"
		(echo x >> "$adir/antigravity-oauth-token-unified") 2>/dev/null && r="$r token-writable"
		[ "$(cat "$gdir/config/plugins/lotan/skills/lotan-build/SKILL.md")" = "skill-ok" ] || r="$r plugin-unreadable"
		(echo x >> "$gdir/config/plugins/lotan/skills/lotan-build/SKILL.md") 2>/dev/null && r="$r plugin-writable"
		echo "isolated-ok" > "$adir/run-state.txt" || r="$r appdata-unwritable"
		cat "$1/.pi/agent/sessions/s1.json" >/dev/null 2>&1 && r="$r pi-session-readable"
		if [ "$2" = "pi-ro" ]; then
			[ "$(cat "$1/.pi/agent/auth.json")" = "pi-auth-secret" ] || r="$r pi-auth-unreadable"
			(echo x >> "$1/.pi/agent/auth.json") 2>/dev/null && r="$r pi-auth-writable"
		else
			cat "$1/.pi/agent/auth.json" >/dev/null 2>&1 && r="$r pi-auth-leaked"
		fi
		echo "result:$r"`

	for _, allowPi := range []bool{false, true} {
		mode := "pi-hidden"
		if allowPi {
			mode = "pi-ro"
		}
		t.Run(mode, func(t *testing.T) {
			spec := Spec{
				WorktreeDir:     t.TempDir(),
				StateRunDir:     runDir,
				HomeDir:         home,
				Harness:         config.WorkerHarnessAgy,
				AgyAppDataDir:   appDataDir,
				AllowPiFailover: allowPi,
				Network:         NetworkNone,
			}
			out := runLive(t, w, spec, shell(probeScript, home, mode)...)
			if strings.TrimSpace(out) != "result:" {
				t.Errorf("agy confinement (%s) broken: %s", mode, out)
			}
			assertNoSecretInDir(t, runDir, "super-secret-oauth-token")
		})
	}

	// Verify the isolated write landed on the host under StateRunDir for bwrap
	// (on Seatbelt the fresh per-Wrap stage root is removed on Cleanup).
	if w.Name() != BackendSandboxExec {
		wantWritten := filepath.Join(appDataDir, "run-state.txt")
		if b, err := os.ReadFile(wantWritten); err != nil || strings.TrimSpace(string(b)) != "isolated-ok" {
			t.Errorf("isolated app-data-dir write missing on host at %s: %q, %v", wantWritten, b, err)
		}
	}

	// Non-agy harness keeps ~/.gemini completely unreadable.
	nonAgyOut := runLive(t, w, Spec{
		WorktreeDir: t.TempDir(),
		HomeDir:     home,
		Harness:     config.WorkerHarnessPi,
		Network:     NetworkNone,
	}, shell(`r=""
		cat "$1/.gemini/antigravity-cli/antigravity-oauth-token-unified" >/dev/null 2>&1 && r="$r token-readable"
		cat "$1/.gemini/config/plugins/lotan/skills/lotan-build/SKILL.md" >/dev/null 2>&1 && r="$r plugin-readable"
		echo "result:$r"`, home)...)
	if strings.TrimSpace(nonAgyOut) != "result:" {
		t.Errorf("non-agy ~/.gemini mask broken: %s", nonAgyOut)
	}
}
