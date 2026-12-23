//go:build integration_live

// Package itestlive_test is the Tier-2 live integration suite: journeys that
// drive the compiled lotan and lotan-server binaries against REAL external
// dependencies — a Dolt SQL server and bd, tmux and herdr-core, the OS
// sandbox (bwrap on Linux, Seatbelt on macOS) and Postgres — instead of the
// Tier-1 doubles. Run it with `mise run go:test:it:live`.
//
// A missing dependency skips its journey with a diagnostic naming it; with
// LOTAN_ITEST_LIVE_STRICT=1 (the nightly job) it fails instead. A backend
// that cannot exist on this OS (Seatbelt on Linux, bwrap on macOS) and the
// optional herdr-core leg skip even in strict mode.
//
// This file is the suite's own harness. The Tier-1 harness lives in package
// itest_test files and cannot be imported, so the pieces a live journey needs
// — the hermetic environment, process-group teardown, the one-time binary
// build, polling and the capability gate — are kept here, smaller.
package itestlive_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/itest"
	"github.com/tehomio/lotan/internal/process"
)

// Environment variables the suite reads.
const (
	// envStrict turns a missing required live dependency from a skip into
	// a failure.
	envStrict = "LOTAN_ITEST_LIVE_STRICT"
	// envPostgresDSN names the Postgres server the hub-store journey uses.
	envPostgresDSN = "LOTAN_TEST_POSTGRES_DSN"
	// envV0190Bin names the published, checksum-verified
	// lotan-0.19.0-linux-amd64 the upgrade journey (IT-LIVE-06) drives.
	envV0190Bin = "LOTAN_ITEST_V0190_BIN"
	// envV0202Bin names the published, checksum-verified
	// lotan-0.20.2-linux-amd64 the upgrade journey (IT-LIVE-06) drives.
	envV0202Bin = "LOTAN_ITEST_V0202_BIN"
)

// agentArg as the first argument makes this test binary act as an in-pane
// agent instead of running tests (see runAgent in seam_sandbox_live_test.go).
const agentArg = "__lotan-itest-live-agent"

// bins are the binaries every journey shares, built once by TestMain.
var bins struct {
	// Dir holds them all. It is outside the temp dir on purpose: bwrap
	// mounts an empty tmpfs over /tmp, and the sandboxed agent and lotan's
	// proxy bridge must still be reachable inside the sandbox.
	Dir string
	// Lotan and Server are the compiled cmd/lotan and cmd/lotan-server.
	Lotan, Server string
	// Agent is a copy of this test binary in Dir.
	Agent string
}

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == agentArg {
		os.Exit(runAgent(os.Args[2:]))
	}
	os.Exit(runTests(m))
}

func runTests(m *testing.M) int {
	cleanup, err := buildBinaries()
	if err != nil {
		fmt.Fprintln(os.Stderr, "itest live:", err)
		return 1
	}
	defer cleanup()
	return m.Run()
}

// buildBinaries builds cmd/lotan and cmd/lotan-server once (with -race when
// this binary has it) and copies this test binary beside them.
func buildBinaries() (func(), error) {
	root, err := moduleRoot()
	if err != nil {
		return nil, err
	}
	base, err := os.UserCacheDir()
	if err != nil || os.MkdirAll(base, 0o700) != nil {
		base = "" // the temp dir: only the sandbox journey needs better
	}
	dir, err := os.MkdirTemp(base, "lotan-itest-live-")
	if err != nil {
		return nil, err
	}
	cleanup := func() { _ = os.RemoveAll(dir) }
	bins.Dir = dir
	bins.Lotan = filepath.Join(dir, "lotan")
	bins.Server = filepath.Join(dir, "lotan-server")
	bins.Agent = filepath.Join(dir, "itest-live-agent")
	targets := map[string]string{bins.Lotan: "./cmd/lotan", bins.Server: "./cmd/lotan-server"}
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex
		errs []error
	)
	for out, pkg := range targets {
		wg.Add(1)
		go func() {
			defer wg.Done()
			args := []string{"build", "-o", out}
			if itest.RaceEnabled() {
				args = append(args, "-race")
			}
			cmd := exec.Command("go", append(args, pkg)...)
			cmd.Dir = root
			if b, err := cmd.CombinedOutput(); err != nil {
				mu.Lock()
				errs = append(errs, fmt.Errorf("go build %s: %w\n%s", pkg, err, b))
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		cleanup()
		return nil, err
	}
	if err := copyExecutable(bins.Agent); err != nil {
		cleanup()
		return nil, err
	}
	return cleanup, nil
}

// releaseVersion is the version releaseLotan stamps: newer than every
// published release a journey upgrades from.
const releaseVersion = "0.21.0"

// releaseBuild is cmd/lotan as a release build, made once by releaseLotan.
var releaseBuild struct {
	once         sync.Once
	path, sha256 string
	err          error
}

// releaseLotan builds cmd/lotan once, without -race and stamped
// releaseVersion, into bins.Dir, and returns its path and SHA-256: the
// binary an older release's self-update swaps in. bins.Lotan stays a dev
// build, which can never be updated.
func releaseLotan(t testing.TB) (path, digest string) {
	t.Helper()
	releaseBuild.once.Do(func() {
		root, err := moduleRoot()
		if err != nil {
			releaseBuild.err = err
			return
		}
		out := filepath.Join(bins.Dir, "lotan-"+releaseVersion)
		cmd := exec.Command("go", "build", "-o", out, "-ldflags", "-X main.version="+releaseVersion, "./cmd/lotan")
		cmd.Dir = root
		if b, err := cmd.CombinedOutput(); err != nil {
			releaseBuild.err = fmt.Errorf("go build ./cmd/lotan as %s: %w\n%s", releaseVersion, err, b)
			return
		}
		f, err := os.Open(out)
		if err != nil {
			releaseBuild.err = err
			return
		}
		defer func() { _ = f.Close() }()
		h := sha256.New()
		if _, err := io.Copy(h, f); err != nil {
			releaseBuild.err = err
			return
		}
		releaseBuild.path, releaseBuild.sha256 = out, hex.EncodeToString(h.Sum(nil))
	})
	if releaseBuild.err != nil {
		t.Fatal(releaseBuild.err)
	}
	return releaseBuild.path, releaseBuild.sha256
}

// copyExecutable copies this test binary to dst.
func copyExecutable(dst string) error {
	self, err := os.Executable()
	if err != nil {
		return err
	}
	return copyFileTo(self, dst)
}

// copyFileTo copies src to dst (mode 0755), holding ForkLock so a concurrent
// fork cannot inherit the descriptor of an executable about to be run
// (ETXTBSY, golang/go#22315).
func copyFileTo(src, dst string) error {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	return copyFile(src, dst)
}

// copyFile copies from to dst, creating dst with mode 0755.
func copyFile(from, dst string) error {
	src, err := os.Open(from)
	if err != nil {
		return err
	}
	defer func() { _ = src.Close() }()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, src); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// moduleRoot walks up from the working directory to the one holding go.mod.
func moduleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("no go.mod above the test's working directory")
		}
		dir = parent
	}
}

// ---- capability gate -----------------------------------------------------

// strict reports whether a missing required dependency must fail.
func strict() bool {
	v := strings.TrimSpace(os.Getenv(envStrict))
	return v == "1" || strings.EqualFold(v, "true")
}

// missing reports an absent REQUIRED live dependency: a skip naming it
// locally, a failure under LOTAN_ITEST_LIVE_STRICT=1.
func missing(t testing.TB, format string, args ...any) {
	t.Helper()
	what := fmt.Sprintf(format, args...)
	if strict() {
		t.Fatalf("live dependency missing: %s (%s=1 fails closed)", what, envStrict)
	}
	t.Skipf("live dependency missing: %s (set %s=1 to fail instead of skipping)", what, envStrict)
}

// notApplicable skips a journey or leg that cannot run here whatever is
// installed — another OS's sandbox, or an optional backend. Strict mode
// skips it too.
func notApplicable(t testing.TB, format string, args ...any) {
	t.Helper()
	t.Skipf("not applicable: "+format, args...)
}

// toolProbeTimeout bounds one capability probe run.
const toolProbeTimeout = 30 * time.Second

// needTool resolves a required executable on PATH, or reports it missing.
// With probe arguments it also runs the tool once (see probeTool) and
// reports it missing unless that succeeds.
func needTool(t testing.TB, name, purpose string, probe ...string) string {
	t.Helper()
	p, err := probeTool(t, name, probe...)
	if err != nil {
		missing(t, "%s (%s): %v", name, purpose, err)
	}
	return p
}

// probeTool resolves name on PATH and, with probe arguments, runs it once
// from an empty private HOME, failing unless that succeeds: a
// version-manager shim with no version selected is on PATH but does not run.
func probeTool(t testing.TB, name string, probe ...string) (string, error) {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		return "", fmt.Errorf("not on PATH: %w", err)
	}
	if len(probe) > 0 {
		ctx, cancel := context.WithTimeout(t.Context(), toolProbeTimeout)
		defer cancel()
		dir := t.TempDir()
		cmd := exec.CommandContext(ctx, p, probe...)
		cmd.Dir = dir
		cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + dir}
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("does not run: `%s %s`: %w: %s", p, strings.Join(probe, " "), err,
				strings.TrimSpace(string(out)))
		}
	}
	return p, nil
}

// ---- polling ---------------------------------------------------------------

// WaitFor polls cond — every 10ms, backing off to 100ms — until it reports
// true, and fails t naming desc when timeout passes first. Journeys wait for
// an observable condition, never for a fixed time (internal/itaudit bans
// time.Sleep in this directory). cond may call t.Fatalf to give up early.
func WaitFor(t testing.TB, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	interval := 10 * time.Millisecond
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("itest live: timed out after %s waiting for %s", timeout, desc)
		}
		select {
		case <-t.Context().Done():
			t.Fatalf("itest live: test ended while waiting for %s", desc)
		case <-time.After(interval):
		}
		interval = min(interval*2, 100*time.Millisecond)
	}
}

// ---- hermetic environment --------------------------------------------------

// passthroughEnv are the only ambient variables a journey's processes
// inherit; LOTAN_*, BEADS_*, TMUX*, HC_*, XDG_*, GIT_* and the rest never
// reach them.
var passthroughEnv = []string{"PATH", "LANG", "LC_ALL", "TZ", "USER", "LOGNAME", "GORACE", "GOCOVERDIR"}

// procStopGrace is how long a stopped process group has before SIGKILL.
const procStopGrace = 5 * time.Second

// Env is one journey's hermetic world: a private 0700 HOME, a scrubbed
// environment, optionally a Git checkout with a bare origin, and every
// process group it starts torn down when the test ends. Captured output is
// dumped only when the test failed.
type Env struct {
	t testing.TB

	// Root is the journey's temp root. Home is the private HOME, Repo the
	// working checkout (after InitRepo) and Origin its bare remote.
	Root, Home, Repo, Origin string

	// ctx bounds every command Must runs; t.Context() until UseContext
	// narrows it to the scenario's budget.
	ctx context.Context

	mu   sync.Mutex
	vars map[string]string
	logs []*capture
}

// NewEnv builds the journey world for t.
func NewEnv(t testing.TB) *Env {
	t.Helper()
	root := t.TempDir()
	e := &Env{
		t:      t,
		Root:   root,
		Home:   filepath.Join(root, "home"),
		Repo:   filepath.Join(root, "repo"),
		Origin: filepath.Join(root, "origin.git"),
		ctx:    t.Context(),
		vars:   map[string]string{},
	}
	if err := os.MkdirAll(e.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, k := range passthroughEnv {
		if v, ok := os.LookupEnv(k); ok {
			e.vars[k] = v
		}
	}
	e.vars["HOME"] = e.Home
	e.vars["TMPDIR"] = os.TempDir()
	e.vars["GORACE"] = strings.TrimSpace(e.vars["GORACE"] + " atexit_sleep_ms=0")
	e.vars["BD_NON_INTERACTIVE"] = "1"
	gitconfig := filepath.Join(e.Home, ".gitconfig")
	writeFile(t, gitconfig, "[user]\n\tname = Lotan Live Itest\n\temail = itest@lotan.invalid\n[init]\n\tdefaultBranch = main\n", 0o600)
	e.vars["GIT_CONFIG_NOSYSTEM"] = "1"
	e.vars["GIT_CONFIG_SYSTEM"] = os.DevNull
	e.vars["GIT_CONFIG_GLOBAL"] = gitconfig
	e.vars["GIT_TERMINAL_PROMPT"] = "0"
	t.Cleanup(e.dumpLogsOnFailure)
	return e
}

// UseContext bounds the commands Must runs by ctx — the scenario context
// itest.Register returns, so a journey's subprocesses end with its budget.
func (e *Env) UseContext(ctx context.Context) { e.ctx = ctx }

// InitRepo creates Origin (bare) and Repo with one commit on main pushed to it.
func (e *Env) InitRepo() {
	e.t.Helper()
	e.Must("", "git", "init", "--quiet", "--bare", "--initial-branch=main", e.Origin)
	e.Must("", "git", "init", "--quiet", "--initial-branch=main", e.Repo)
	writeFile(e.t, filepath.Join(e.Repo, "README.md"), "# itest live\n", 0o644)
	e.Git("add", "README.md")
	e.Git("commit", "--quiet", "-m", "initial commit")
	e.Git("remote", "add", "origin", e.Origin)
	e.Git("push", "--quiet", "-u", "origin", "main")
}

// Setenv sets one variable in every process the Env starts from now on.
func (e *Env) Setenv(key, value string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.vars[key] = value
}

// Unsetenv removes one variable from every process the Env starts from now on.
func (e *Env) Unsetenv(key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.vars, key)
}

// Getenv returns a variable of the journey environment.
func (e *Env) Getenv(key string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.vars[key]
}

// Vars is a copy of the journey environment.
func (e *Env) Vars() map[string]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make(map[string]string, len(e.vars))
	for k, v := range e.vars {
		out[k] = v
	}
	return out
}

// Environ is the journey environment as sorted KEY=VALUE pairs.
func (e *Env) Environ() []string {
	vars := e.Vars()
	out := make([]string, 0, len(vars))
	for k, v := range vars {
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out
}

// Git runs git in Repo and returns its trimmed stdout, failing t on error.
func (e *Env) Git(args ...string) string {
	e.t.Helper()
	return e.Must(e.Repo, "git", args...)
}

// Must runs name in dir and returns its trimmed stdout, failing t on a
// non-zero exit.
func (e *Env) Must(dir, name string, args ...string) string {
	e.t.Helper()
	res := e.Run(e.ctx, dir, name, args...)
	if res.Code != 0 {
		e.t.Fatalf("%s %s: exit %d\nstdout: %s\nstderr: %s", name, strings.Join(args, " "), res.Code, res.Stdout, res.Stderr)
	}
	return strings.TrimSpace(res.Stdout)
}

// Result is a finished foreground command.
type Result struct {
	Stdout, Stderr string
	// Code is the exit code; -1 when the process did not exit normally.
	Code int
}

// Run runs name (resolved on the journey PATH) in dir with the journey
// environment, in its own process group killed when ctx ends. Only a
// failure to start fails t.
func (e *Env) Run(ctx context.Context, dir, name string, args ...string) Result {
	e.t.Helper()
	path, err := e.lookPath(name)
	if err != nil {
		e.t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = dir
	cmd.Env = e.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	label := filepath.Base(name) + " " + strings.Join(args, " ")
	stdout, stderr := e.newCapture(label+" [stdout]"), e.newCapture(label+" [stderr]")
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = cmd.Run()
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) && cmd.ProcessState == nil {
		e.t.Fatalf("start %s: %v", name, err)
	}
	return Result{Stdout: stdout.String(), Stderr: stderr.String(), Code: cmd.ProcessState.ExitCode()}
}

// cleanupRun runs a teardown command from a t.Cleanup, where the test's own
// context is already done, ignoring its result.
func (e *Env) cleanupRun(dir, name string, args ...string) {
	ctx, cancel := context.WithTimeout(context.Background(), procStopGrace)
	defer cancel()
	_ = e.Run(ctx, dir, name, args...)
}

// lookPath resolves name against the journey PATH.
func (e *Env) lookPath(name string) (string, error) {
	if strings.ContainsRune(name, os.PathSeparator) {
		return name, nil
	}
	for _, dir := range filepath.SplitList(e.Getenv("PATH")) {
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s: not found on the journey PATH", name)
}

// Proc is a background process in its own process group.
type Proc struct {
	Name string
	cmd  *exec.Cmd
	out  *capture
	done chan struct{}
	err  error
	stop sync.Once
}

// Start launches argv in dir in the background, in its own process group,
// with stdout and stderr captured together; the group is stopped when the
// test ends (or earlier by Stop).
func (e *Env) Start(name, dir string, argv ...string) *Proc {
	e.t.Helper()
	path, err := e.lookPath(argv[0])
	if err != nil {
		e.t.Fatal(err)
	}
	cmd := exec.Command(path, argv[1:]...)
	cmd.Dir = dir
	cmd.Env = e.Environ()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	out := e.newCapture(name)
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		e.t.Fatalf("start %s: %v", name, err)
	}
	p := &Proc{Name: name, cmd: cmd, out: out, done: make(chan struct{})}
	go func() {
		p.err = cmd.Wait()
		close(p.done)
	}()
	e.t.Cleanup(p.Stop)
	return p
}

// Pid is the process (and process-group) id.
func (p *Proc) Pid() int { return p.cmd.Process.Pid }

// Output is everything the process wrote so far.
func (p *Proc) Output() string { return p.out.String() }

// Exited reports whether the process has exited.
func (p *Proc) Exited() bool {
	select {
	case <-p.done:
		return true
	default:
		return false
	}
}

// Stop SIGTERMs the process group, SIGKILLs it after procStopGrace, and
// waits for the leader.
func (p *Proc) Stop() {
	p.stop.Do(func() {
		_ = killGroup(p.Pid(), syscall.SIGTERM)
		timer := time.NewTimer(procStopGrace)
		defer timer.Stop()
		select {
		case <-p.done:
		case <-timer.C:
		}
		_ = killGroup(p.Pid(), syscall.SIGKILL)
		<-p.done
	})
}

func killGroup(pgid int, sig syscall.Signal) error {
	if err := syscall.Kill(-pgid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}

// pidAlive reports whether process pid still runs. Signal 0 still succeeds
// for an exited process nobody has reaped yet — an orphan whose adoptive
// init (a container's PID 1) does not reap — so where /proc exposes it
// (Linux) a stat state of Z or X counts as gone, as in internal/headless.
func pidAlive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return true
	}
	// "pid (comm) S ...": comm may hold spaces and parentheses, so the
	// state follows the last ')'.
	i := bytes.LastIndexByte(b, ')')
	if i < 0 || i+2 >= len(b) {
		return true
	}
	return b[i+2] != 'Z' && b[i+2] != 'X'
}

// shortTempDir is a fresh short directory for unix sockets, whose paths are
// length-limited; it is removed when the test ends.
func shortTempDir(t testing.TB, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// freePort returns a loopback TCP port that was free a moment ago, for a
// server that cannot listen on :0 and report it.
func freePort(t testing.TB) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

// envRunner is process.Default with the journey environment instead of the
// test process's own, refusing every program but the allowed ones so an
// adapter's best-effort side call (herdr-app) never reaches the host.
type envRunner struct {
	env     map[string]string
	allowed []string
}

func (r envRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	if len(argv) == 0 || !slices.Contains(r.allowed, filepath.Base(argv[0])) {
		return process.CommandResult{}, fmt.Errorf("itest live: %q is not allowed in this journey", argv)
	}
	if opts.Env == nil {
		opts.Env = r.env
	}
	return process.Default.Run(argv, opts)
}

// ---- lotan-server -----------------------------------------------------------

// serverReadyTimeout bounds lotan-server's start.
const serverReadyTimeout = 30 * time.Second

// Server is a live loopback lotan-server.
type Server struct {
	*Proc
	// Addr is host:port; URL is "http://" + Addr.
	Addr, URL string
	// Token is the admin bearer token, read from TokenFile.
	Token, TokenFile string
}

var listeningRE = regexp.MustCompile(`listening on (\S+)`)

// StartServer starts `lotan-server serve` on an ephemeral loopback port over
// the hub store dbDSN (a SQLite path or a postgres:// URL), with its token
// file and workspace under dir, and waits until it is ready.
func (e *Env) StartServer(dir, dbDSN string, extra ...string) *Server {
	e.t.Helper()
	s := e.LaunchServer(dir, dbDSN, extra...)
	s.Ready(e.t)
	return s
}

// LaunchServer starts lotan-server like StartServer without waiting, so
// several can start at once; call Ready before using it.
func (e *Env) LaunchServer(dir, dbDSN string, extra ...string) *Server {
	e.t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		e.t.Fatal(err)
	}
	s := &Server{TokenFile: filepath.Join(dir, "token")}
	argv := append([]string{bins.Server, "serve",
		"--listen", "127.0.0.1:0",
		"--token-file", s.TokenFile,
		"--db-dsn", dbDSN,
		"--workspace-dir", filepath.Join(dir, "workspaces"),
	}, extra...)
	s.Proc = e.Start("lotan-server "+filepath.Base(dir), dir, argv...)
	return s
}

// Ready waits until the server listens and /healthz answers, then reads its
// admin token.
func (s *Server) Ready(t testing.TB) {
	t.Helper()
	WaitFor(t, serverReadyTimeout, s.Name+" to listen", func() bool {
		if m := listeningRE.FindStringSubmatch(s.Output()); m != nil {
			s.Addr = m[1]
			return true
		}
		if s.Exited() {
			t.Fatalf("%s exited before listening: %v\n%s", s.Name, s.err, s.Output())
		}
		return false
	})
	s.URL = "http://" + s.Addr
	WaitFor(t, serverReadyTimeout, s.Name+" /healthz", func() bool {
		if s.Exited() {
			t.Fatalf("%s exited before ready: %v\n%s", s.Name, s.err, s.Output())
		}
		code, _, err := s.call(t.Context(), http.MethodGet, "/healthz", "", nil)
		return err == nil && code == http.StatusOK
	})
	tok, err := hubserver.ReadToken(s.TokenFile)
	if err != nil {
		t.Fatalf("read %s token: %v", s.Name, err)
	}
	s.Token = tok
}

// hubCallTimeout bounds one hub HTTP request.
const hubCallTimeout = 15 * time.Second

func (s *Server) call(ctx context.Context, method, path, token string, body io.Reader) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.URL+path, body)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := (&http.Client{Timeout: hubCallTimeout}).Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, b, err
}

// Call sends one admin-authenticated request; body nil sends none, a
// proto.Message is sent as protojson and anything else as JSON. A transport
// error fails t.
func (s *Server) Call(t testing.TB, method, path string, body any) (int, []byte) {
	t.Helper()
	var reader io.Reader
	switch b := body.(type) {
	case nil:
	case proto.Message:
		data, err := protojson.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	default:
		data, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(data)
	}
	code, out, err := s.call(t.Context(), method, path, s.Token, reader)
	if err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	return code, out
}

// Get is an admin GET that must answer 200, decoded into m.
func (s *Server) Get(t testing.TB, path string, m proto.Message) {
	t.Helper()
	code, body := s.Call(t, http.MethodGet, path, nil)
	if code != http.StatusOK {
		t.Fatalf("GET %s = %d %s, want 200", path, code, body)
	}
	if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal(body, m); err != nil {
		t.Fatalf("GET %s: decode %s: %v", path, body, err)
	}
}

// MintWorkerToken mints a worker token for repos and returns its secret.
func (s *Server) MintWorkerToken(t testing.TB, name string, repos ...string) string {
	t.Helper()
	code, body := s.Call(t, http.MethodPost, "/api/v1/tokens", map[string]any{"name": name, "repos": repos})
	if code != http.StatusOK && code != http.StatusCreated {
		t.Fatalf("POST /api/v1/tokens = %d %s", code, body)
	}
	var minted struct {
		Name  string `json:"name"`
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &minted); err != nil || minted.Name != name || minted.Token == "" {
		t.Fatalf("mint response %s (%v): want token %s with a secret", body, err, name)
	}
	return minted.Token
}

// ---- output capture --------------------------------------------------------

// capture is a concurrency-safe output buffer the failure dump reads.
type capture struct {
	name string
	mu   sync.Mutex
	buf  bytes.Buffer
}

func (e *Env) newCapture(name string) *capture {
	c := &capture{name: name}
	e.mu.Lock()
	e.logs = append(e.logs, c)
	e.mu.Unlock()
	return c
}

func (c *capture) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Write(p)
}

func (c *capture) String() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.String()
}

// dumpTailBytes bounds each captured stream in the failure dump.
const dumpTailBytes = 16 << 10

func (e *Env) dumpLogsOnFailure() {
	if !e.t.Failed() {
		return
	}
	e.mu.Lock()
	logs := slices.Clone(e.logs)
	e.mu.Unlock()
	for _, c := range logs {
		out := c.String()
		if out == "" {
			continue
		}
		if len(out) > dumpTailBytes {
			out = "…" + out[len(out)-dumpTailBytes:]
		}
		e.t.Logf("--- %s ---\n%s", c.name, out)
	}
}

// writeFile writes body to path, creating its directory. ForkLock is held
// so a concurrent fork cannot inherit the descriptor of a script about to be
// exec'd (ETXTBSY, golang/go#22315).
func writeFile(t testing.TB, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	syscall.ForkLock.RLock()
	err := os.WriteFile(path, []byte(body), mode)
	syscall.ForkLock.RUnlock()
	if err != nil {
		t.Fatal(err)
	}
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
