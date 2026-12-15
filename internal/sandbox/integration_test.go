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
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

// liveGetSubcommand is the test binary's in-sandbox HTTP client (see TestMain).
const liveGetSubcommand = "_sandbox-test-get"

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
