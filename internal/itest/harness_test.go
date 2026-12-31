//go:build integration

package itest_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hcrpc"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/itest"
)

// WaitFor polls cond — every 10ms, backing off to 50ms — until it reports
// true, and fails t naming desc when timeout passes first. It is the ONLY
// place under internal/itest allowed to sleep: scenarios wait for an
// observable condition, never for a fixed time. Call it from the test
// goroutine; cond may call t.Fatalf to give up early.
func WaitFor(t testing.TB, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	interval := 10 * time.Millisecond
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("itest: timed out after %s waiting for %s", timeout, desc)
		}
		time.Sleep(interval)
		interval = min(interval*2, 50*time.Millisecond)
	}
}

// WaitForSubprocess is WaitFor with a gentler backoff (50ms -> 200ms) for
// conditions that spawn a race-instrumented subprocess (such as `lotan tick`
// or `lotan status`), avoiding busy-polling CPU contention on low-vCPU runners.
func WaitForSubprocess(t testing.TB, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	interval := 50 * time.Millisecond
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("itest: timed out after %s waiting for %s", timeout, desc)
		}
		timer := time.NewTimer(interval)
		select {
		case <-timer.C:
		case <-t.Context().Done():
			timer.Stop()
			t.Fatalf("itest: context canceled while waiting for %s", desc)
		}
		interval = min(interval*2, 200*time.Millisecond)
	}
}

// passthroughEnv are the only ambient variables a scenario's processes
// inherit. Everything else — LOTAN_*, SHACHAR_*, VAULT_*, OTEL_*, GIT_*,
// ZELLIJ_*, TMUX*, HC_*, GH_*/GITHUB_*, XDG_* — is dropped, so the host's
// shell can never steer a scenario.
var passthroughEnv = []string{"PATH", "TMPDIR", "LANG", "LC_ALL", "TZ", "USER", "LOGNAME", "GORACE", "GOCOVERDIR"}

// procStopGrace is how long a stopped process group has between SIGTERM and
// SIGKILL.
const procStopGrace = 5 * time.Second

// raceScale multiplies d by itest.RaceHeadroom when the test binary was built
// with -race, matching itest.Budget so inner WaitFor deadlines do not trip
// prematurely while the scenario still has race headroom left.
func raceScale(d time.Duration) time.Duration {
	if itest.RaceEnabled() {
		return d * itest.RaceHeadroom
	}
	return d
}

// serverReadyTimeout bounds lotan-server's start (scaled by raceScale under -race).
const serverReadyTimeout = 10 * time.Second

// Env is one scenario's hermetic world: a private 0700 HOME, a clean
// environment, a real Git checkout with a bare origin, a per-test bin dir on
// PATH for shims, and every process it starts torn down (by process group)
// when the test ends. Captured output is dumped only when the test failed.
type Env struct {
	t testing.TB

	// Root is the scenario's temp root; everything below lives under it.
	Root string
	// Home is the private HOME (mode 0700).
	Home string
	// Repo is the working checkout; its origin remote is Origin.
	Repo string
	// Origin is the bare repository Repo pushes to.
	Origin string
	// BinDir is prepended to PATH; InstallShim writes trampolines here.
	BinDir string
	// ShimDir holds each shim's JSON state and lock.
	ShimDir string
	// EmptyHubStore has StartServer start on no hub store at all, so
	// lotan-server creates and migrates it, instead of on a copy of the
	// suite's migrated one.
	EmptyHubStore bool

	mu   sync.Mutex
	vars map[string]string
	logs []*capture
}

// NewEnv builds the scenario world for t.
func NewEnv(t testing.TB) *Env {
	t.Helper()
	root := t.TempDir()
	e := &Env{
		t:       t,
		Root:    root,
		Home:    filepath.Join(root, "home"),
		Repo:    filepath.Join(root, "repo"),
		Origin:  filepath.Join(root, "origin.git"),
		BinDir:  filepath.Join(root, "bin"),
		ShimDir: filepath.Join(root, "shims"),
		vars:    map[string]string{},
	}
	for _, d := range []string{e.Home, e.BinDir, e.ShimDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(e.Home, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, k := range passthroughEnv {
		if v, ok := os.LookupEnv(k); ok {
			e.vars[k] = v
		}
	}
	e.vars["PATH"] = e.BinDir + string(os.PathListSeparator) + e.vars["PATH"]
	e.vars["HOME"] = e.Home
	// A -race binary sleeps 1s at exit by default; every race-built lotan,
	// lotan-server and shim re-exec would pay it.
	e.vars["GORACE"] = strings.TrimSpace(e.vars["GORACE"] + " atexit_sleep_ms=0")
	// Keep each race-instrumented child process to a single OS thread/P so
	// parallel scenarios do not oversubscribe 4-vCPU CI runners.
	e.vars["GOMAXPROCS"] = "1"
	// Git reads only the private global config below: no system config, no
	// host ~/.gitconfig. It carries the identity commits need (env identity
	// variables would be scrubbed from some child environments) and the
	// default branch.
	gitconfig := filepath.Join(e.Home, ".gitconfig")
	writeFile(t, gitconfig, "[user]\n\tname = Lotan Itest\n\temail = itest@lotan.invalid\n[init]\n\tdefaultBranch = main\n", 0o600)
	e.vars["GIT_CONFIG_NOSYSTEM"] = "1"
	e.vars["GIT_CONFIG_SYSTEM"] = os.DevNull
	e.vars["GIT_CONFIG_GLOBAL"] = gitconfig
	e.vars["GIT_TERMINAL_PROMPT"] = "0"

	// Dumped last (cleanups run LIFO), after every process stopped.
	t.Cleanup(e.dumpLogsOnFailure)
	e.initRepo()
	return e
}

// initRepo creates Origin (bare) and Repo with one commit on main pushed to it,
// copying the template repository built once in TestMain.
func (e *Env) initRepo() {
	e.t.Helper()
	if err := copyTree(bins.TemplateOrigin, e.Origin); err != nil {
		e.t.Fatalf("copy template origin: %v", err)
	}
	if err := copyTree(bins.TemplateRepo, e.Repo); err != nil {
		e.t.Fatalf("copy template repo: %v", err)
	}
	cfgPath := filepath.Join(e.Repo, ".git", "config")
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		e.t.Fatalf("read copied git config: %v", err)
	}
	updated := strings.ReplaceAll(string(b), bins.TemplateOrigin, e.Origin)
	if err := os.WriteFile(cfgPath, []byte(updated), 0o644); err != nil {
		e.t.Fatalf("rewrite copied git config: %v", err)
	}
}

func copyTree(src, dst string) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, b, info.Mode().Perm())
	})
}

// Setenv sets one variable in every process the Env starts from now on.
func (e *Env) Setenv(key, value string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.vars[key] = value
}

// Getenv returns a variable of the scenario environment.
func (e *Env) Getenv(key string) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.vars[key]
}

// Environ is the scenario environment as KEY=VALUE pairs, sorted.
func (e *Env) Environ() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]string, 0, len(e.vars))
	for k, v := range e.vars {
		out = append(out, k+"="+v)
	}
	slices.Sort(out)
	return out
}

// Git runs git in Repo and returns its trimmed stdout, failing t on error.
func (e *Env) Git(args ...string) string {
	e.t.Helper()
	return e.run(e.Repo, "git", args...)
}

func (e *Env) run(dir, name string, args ...string) string {
	e.t.Helper()
	res := e.Run(e.t.Context(), dir, name, args...)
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

// Run runs name (resolved on the scenario PATH) in dir with the scenario
// environment, in its own process group that is killed when ctx ends, and
// returns its output and exit code. Only a failure to start fails t.
func (e *Env) Run(ctx context.Context, dir, name string, args ...string) Result {
	e.t.Helper()
	return e.RunInput(ctx, dir, nil, name, args...)
}

// RunInput is Run with stdin.
func (e *Env) RunInput(ctx context.Context, dir string, stdin io.Reader, name string, args ...string) Result {
	e.t.Helper()
	path, err := e.lookPath(name)
	if err != nil {
		e.t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = dir
	cmd.Env = e.Environ()
	cmd.Stdin = stdin
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return killGroup(cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	stdout := e.newCapture(filepath.Base(name) + " " + strings.Join(args, " ") + " [stdout]")
	stderr := e.newCapture(filepath.Base(name) + " " + strings.Join(args, " ") + " [stderr]")
	cmd.Stdout, cmd.Stderr = stdout, stderr
	err = cmd.Run()
	res := Result{Stdout: stdout.String(), Stderr: stderr.String(), Code: cmd.ProcessState.ExitCode()}
	var exitErr *exec.ExitError
	if err != nil && !errors.As(err, &exitErr) && cmd.ProcessState == nil {
		e.t.Fatalf("start %s: %v", name, err)
	}
	return res
}

// Lotan runs the compiled lotan binary in Repo.
func (e *Env) Lotan(ctx context.Context, args ...string) Result {
	e.t.Helper()
	return e.Run(ctx, e.Repo, bins.Lotan, args...)
}

// lookPath resolves name against the scenario PATH (not the test process's).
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
	return "", fmt.Errorf("%s: not found on the scenario PATH", name)
}

// Proc is a background process the Env started in its own process group.
type Proc struct {
	Name string
	cmd  *exec.Cmd
	out  *capture
	done chan struct{}
	err  error
	stop sync.Once
}

// Start launches argv in dir in the background, in its own process group,
// with stdout and stderr captured together. The group is stopped when the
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

// Stop sends SIGTERM to the process group, SIGKILLs it after procStopGrace,
// and waits for the leader; stragglers in the group are SIGKILLed too.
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

// groupAlive reports whether any process of group pgid is still alive.
func groupAlive(pgid int) bool { return syscall.Kill(-pgid, 0) == nil }

// Server is a live loopback lotan-server over a real SQLite hub store.
type Server struct {
	*Proc
	// Addr is host:port; URL is "http://" + Addr.
	Addr, URL string
	// Token is the admin bearer token, read from TokenFile.
	Token, TokenFile string
	// DBPath is the SQLite hub store.
	DBPath string
}

var listeningRE = regexp.MustCompile(`listening on (\S+)`)

// StartServer starts `lotan-server serve` on an ephemeral loopback port with
// its token file, SQLite store and workspace under Root, and waits until
// /healthz answers. extra flags are appended (a repeated flag's last value
// wins).
func (e *Env) StartServer(extra ...string) *Server {
	e.t.Helper()
	return e.startServerBinary(bins.Server, extra...)
}

// StartSeamServer is StartServer on bins.SeamServer, the lotan-server with
// hubcmd's test seams; set its LOTAN_SEAM_* variables with Setenv first.
func (e *Env) StartSeamServer(extra ...string) *Server {
	e.t.Helper()
	return e.startServerBinary(bins.SeamServer, extra...)
}

// startServerBinary is StartServer running the server binary bin.
func (e *Env) startServerBinary(bin string, extra ...string) *Server {
	e.t.Helper()
	dir := filepath.Join(e.Root, "hub")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		e.t.Fatal(err)
	}
	s := &Server{TokenFile: filepath.Join(dir, "token"), DBPath: filepath.Join(dir, "hub.sqlite")}
	if !e.EmptyHubStore {
		e.seedHubStore(s.DBPath)
	}
	// Disable fsync on disposable per-test SQLite stores so slow virtual disks
	// on CI runners do not add variance to migrations and writes.
	dbDSN := "file:" + filepath.ToSlash(s.DBPath) + "?_pragma=synchronous(OFF)"
	argv := append([]string{bin, "serve",
		"--listen", "127.0.0.1:0",
		"--token-file", s.TokenFile,
		"--db-dsn", dbDSN,
		"--workspace-dir", filepath.Join(dir, "workspaces"),
	}, extra...)
	s.Proc = e.Start("lotan-server", dir, argv...)
	WaitFor(e.t, raceScale(serverReadyTimeout), "lotan-server to listen", func() bool {
		if m := listeningRE.FindStringSubmatch(s.Output()); m != nil {
			s.Addr = m[1]
			return true
		}
		if s.Exited() {
			e.t.Fatalf("lotan-server exited before listening: %v\n%s", s.err, s.Output())
		}
		return false
	})
	s.URL = "http://" + s.Addr
	WaitFor(e.t, raceScale(serverReadyTimeout), "lotan-server /healthz", func() bool {
		if s.Exited() {
			e.t.Fatalf("lotan-server exited before ready: %v\n%s", s.err, s.Output())
		}
		code, _, err := s.get("/healthz", "")
		return err == nil && code == http.StatusOK
	})
	tok, err := hubserver.ReadToken(s.TokenFile)
	if err != nil {
		e.t.Fatalf("read lotan-server token: %v", err)
	}
	s.Token = tok
	return s
}

// migratedHubStore is the bytes of an empty SQLite hub store at the current
// schema, made once per suite by the same hubstore.Open lotan-server starts
// with.
var migratedHubStore = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "lotan-itest-hubstore-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "hub.sqlite")
	st, err := hubstore.Open(context.Background(), hubstore.Config{Driver: hubstore.DriverSQLite, DSN: path})
	if err != nil {
		return nil, err
	}
	// The last connection's close folds the write-ahead log into the file.
	if err := st.Close(); err != nil {
		return nil, err
	}
	if st, err := os.Stat(path + "-wal"); err == nil && st.Size() > 0 {
		return nil, fmt.Errorf("%s still has a write-ahead log after Close", path)
	}
	return os.ReadFile(path)
})

// seedHubStore puts a migrated, empty hub store at path unless a store is
// there already (a restart, or one the scenario seeded), so a scenario's first
// server start does not run the whole migration history again: under -race
// that is most of its start. Env.EmptyHubStore opts out.
func (e *Env) seedHubStore(path string) {
	e.t.Helper()
	if _, err := os.Stat(path); err == nil {
		return
	}
	b, err := migratedHubStore()
	if err != nil {
		e.t.Fatalf("migrate the template hub store: %v", err)
	}
	if err := os.WriteFile(path, b, 0o600); err != nil {
		e.t.Fatal(err)
	}
}

// Get requests path on the server, with the admin token when authed, and
// returns the status and body. A transport error fails t.
func (s *Server) Get(t testing.TB, path string, authed bool) (int, string) {
	t.Helper()
	token := ""
	if authed {
		token = s.Token
	}
	code, body, err := s.get(path, token)
	if err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return code, body
}

func (s *Server) get(path, token string) (int, string, error) {
	req, err := http.NewRequest(http.MethodGet, s.URL+path, nil)
	if err != nil {
		return 0, "", err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

// StartHC starts an in-process hc core (hcrpc.FakeHC) and points the
// scenario's HC_TERMINAL_SOCKET at it. The socket lives in a short temp dir
// because unix socket paths are length-limited.
func (e *Env) StartHC() *hcrpc.FakeHC {
	e.t.Helper()
	dir, err := os.MkdirTemp("", "lit-hc-")
	if err != nil {
		e.t.Fatal(err)
	}
	hc, err := hcrpc.NewFakeHC(dir)
	if err != nil {
		_ = os.RemoveAll(dir)
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() {
		hc.Close()
		_ = os.RemoveAll(dir)
	})
	e.Setenv(hcrpc.EnvSocket, hc.Path)
	return hc
}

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

// writeFile writes body to path. Written scripts are exec'd by parallel
// scenarios, so syscall.ForkLock (read side) is held while the file is open
// for writing: no concurrent fork can inherit that descriptor and make the
// exec fail with ETXTBSY (golang/go#22315).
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

// The harness's self-tests: Env, the server lifecycle, the shims and the
// registry contract every seam relies on. They verify the suite's own
// machinery, so they are plain tests, NOT registered scenarios: they hold no
// scenario ID, count against no scenario budget, and internal/itaudit never
// sees them.

// harnessContext bounds a self-test like a default scenario (Budget of a
// zero Scenario) without registering one.
func harnessContext(t testing.TB) context.Context {
	ctx, cancel := context.WithTimeout(t.Context(), itest.Budget(itest.Scenario{}))
	t.Cleanup(cancel)
	return ctx
}

func TestHarnessEnvAndServerLifecycle(t *testing.T) {
	t.Parallel()
	ctx := harnessContext(t)
	e := NewEnv(t)

	// Hermetic: private HOME, git pinned to the private config, and no
	// ambient LOTAN_/SHACHAR_/VAULT_/OTEL_ variable reaches a child even when
	// the suite itself runs inside a lotan pane.
	if st, err := os.Stat(e.Home); err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("HOME %s: mode %v, err %v; want 0700", e.Home, st.Mode().Perm(), err)
	}
	env := e.Run(ctx, e.Repo, "env")
	for _, line := range strings.Split(env.Stdout, "\n") {
		for _, banned := range []string{"LOTAN_", "SHACHAR_", "VAULT_", "OTEL_", "ZELLIJ", "TMUX"} {
			if strings.HasPrefix(line, banned) {
				t.Errorf("child environment leaks %q", line)
			}
		}
	}
	for _, want := range []string{"HOME=" + e.Home, "GIT_CONFIG_NOSYSTEM=1"} {
		if !slices.Contains(strings.Split(env.Stdout, "\n"), want) {
			t.Errorf("child environment lacks %q", want)
		}
	}
	if head, remote := e.Git("rev-parse", "HEAD"), e.Git("rev-parse", "origin/main"); head != remote {
		t.Fatalf("repo HEAD %s != origin/main %s; want a pushed initial commit", head, remote)
	}
	if res := e.Lotan(ctx, "--json", "config"); res.Code != 0 || !strings.Contains(res.Stdout, `"repo_root"`) {
		t.Fatalf("lotan --json config in the Env repo: exit %d\nstdout: %s\nstderr: %s", res.Code, res.Stdout, res.Stderr)
	}

	// The real server creates and migrates its own store here; the other
	// scenarios start on a copy of a migrated one.
	e.EmptyHubStore = true
	s := e.StartServer()
	if code, body := s.Get(t, "/healthz", false); code != http.StatusOK {
		t.Fatalf("/healthz = %d %q", code, body)
	}
	if code, _ := s.Get(t, "/api/v1/repos", false); code != http.StatusUnauthorized {
		t.Fatalf("/api/v1/repos without the token = %d, want 401", code)
	}
	if code, body := s.Get(t, "/api/v1/repos", true); code != http.StatusOK {
		t.Fatalf("/api/v1/repos with the admin token = %d %q, want 200", code, body)
	}

	// Teardown stops the whole process group and frees the port.
	s.Stop()
	WaitFor(t, 5*time.Second, "lotan-server's process group to exit", func() bool { return !groupAlive(s.Pid()) })
	if _, _, err := s.get("/healthz", ""); err == nil {
		t.Fatal("/healthz still answers after Stop")
	}

	// The hub kept a real, migrated SQLite store at DBPath.
	st, err := hubstore.Open(ctx, hubstore.Config{Driver: "sqlite", DSN: s.DBPath})
	if err != nil {
		t.Fatalf("open the server's SQLite hub store: %v", err)
	}
	defer func() { _ = st.Close() }()
	if _, err := st.ListRepos(ctx); err != nil {
		t.Fatalf("list repos in the server's hub store: %v", err)
	}
}

// register and quarantine reach the registry through function values: these
// calls feed it deliberately invalid, synthetic metadata through probeTB, and
// internal/itaudit's source scan of Register/Quarantine call sites (it matches
// calls of itest.Register, Register, itest.Quarantine and Quarantine) must
// not mistake them for real scenarios. Keep every probe call on these
// lower-case aliases.
var (
	register   = itest.Register
	quarantine = itest.Quarantine
)

// probeTB is a testing.TB that records instead of failing the real test, so
// the registry's own failures can be observed. Fatalf and Skipf stop the
// probe goroutine as the real ones do; unimplemented methods panic.
type probeTB struct {
	testing.TB
	name string

	mu       sync.Mutex
	failed   bool
	skipped  bool
	msgs     []string
	cleanups []func()
}

func (p *probeTB) Helper()                  {}
func (p *probeTB) Name() string             { return p.name }
func (p *probeTB) Context() context.Context { return context.Background() }
func (p *probeTB) Cleanup(f func()) {
	p.mu.Lock()
	p.cleanups = append(p.cleanups, f)
	p.mu.Unlock()
}

func (p *probeTB) record(failed, skipped bool, format string, a ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failed = p.failed || failed
	p.skipped = p.skipped || skipped
	p.msgs = append(p.msgs, fmt.Sprintf(format, a...))
}

func (p *probeTB) Errorf(format string, a ...any) { p.record(true, false, format, a...) }
func (p *probeTB) Fatalf(format string, a ...any) {
	p.record(true, false, format, a...)
	runtime.Goexit()
}

func (p *probeTB) Skipf(format string, a ...any) {
	p.record(false, true, format, a...)
	runtime.Goexit()
}

func (p *probeTB) Failed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failed
}

func (p *probeTB) text() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.Join(p.msgs, "\n")
}

// finish runs the probe's cleanups, last registered first.
func (p *probeTB) finish() {
	p.mu.Lock()
	cs := slices.Clone(p.cleanups)
	p.mu.Unlock()
	for i := len(cs) - 1; i >= 0; i-- {
		cs[i]()
	}
}

// probe runs fn against a fresh probeTB named name on its own goroutine.
func probe(name string, fn func(*probeTB)) *probeTB {
	p := &probeTB{name: name}
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn(p)
	}()
	<-done
	return p
}

func TestHarnessRegistryContract(t *testing.T) {
	t.Parallel()
	const spec = "openspec/specs/lotan/cli/spec.md#Epic closeout"
	refused := []struct {
		name, want string
		s          itest.Scenario
	}{
		{"malformed ID", "ID", itest.Scenario{ID: "cond-1", Boundary: "hub", Invariant: "wiring:x"}},
		{"no binding", "neither SpecRefs nor an Invariant", itest.Scenario{ID: "IT-SYNTH-90", Boundary: "hub"}},
		{"bad SpecRef", "SpecRef", itest.Scenario{ID: "IT-SYNTH-91", Boundary: "hub", SpecRefs: []string{"docs/cli.md"}}},
		{"SpecRef parent traversal", "SpecRef", itest.Scenario{ID: "IT-SYNTH-97", Boundary: "hub", SpecRefs: []string{"openspec/specs/lotan/a/../b/spec.md#Req"}}},
		{"SpecRef uppercase segment", "SpecRef", itest.Scenario{ID: "IT-SYNTH-98", Boundary: "hub", SpecRefs: []string{"openspec/specs/lotan/A/b/spec.md#Req"}}},
		{"SpecRef non-spec.md file", "SpecRef", itest.Scenario{ID: "IT-SYNTH-99", Boundary: "hub", SpecRefs: []string{"openspec/specs/lotan/a/b/notes.md#Req"}}},
		{"bad invariant class", "invariant", itest.Scenario{ID: "IT-SYNTH-92", Boundary: "hub", Invariant: "speed:fast"}},
		{"unknown boundary", "boundary", itest.Scenario{ID: "IT-SYNTH-93", Invariant: "wiring:x", Boundary: "ui"}},
		{"no boundary", "boundary", itest.Scenario{ID: "IT-SYNTH-95", Invariant: "wiring:x"}},
		{"over the 15s ceiling", "MaxDuration", itest.Scenario{ID: "IT-SYNTH-94", Boundary: "hub", SpecRefs: []string{spec}, MaxDuration: 16 * time.Second}},
		{"live over its ceiling", "MaxDuration", itest.Scenario{
			ID: "IT-SYNTH-96", Boundary: "live", Invariant: "wiring:x", MaxDuration: itest.MaxLiveScenarioDuration + time.Second,
		}},
	}
	for _, tc := range refused {
		p := probe("TestProbeRefused", func(p *probeTB) { register(p, tc.s) })
		if !p.Failed() || !strings.Contains(p.text(), tc.want) {
			t.Errorf("%s: failed=%v msgs=%q; want a failure naming %q", tc.name, p.Failed(), p.text(), tc.want)
		}
	}

	// A valid scenario gets a context bounded by its budget; its ID is then
	// taken for every other test, but not for itself re-running (-count=N).
	valid := itest.Scenario{ID: "IT-SYNTH-01", Boundary: "conductor", SpecRefs: []string{spec}}
	var deadline time.Time
	owner := probe("TestProbeOwner", func(p *probeTB) {
		ctx := register(p, valid)
		deadline, _ = ctx.Deadline()
	})
	if owner.Failed() || time.Until(deadline) <= 0 || time.Until(deadline) > itest.Budget(valid) {
		t.Fatalf("valid scenario: failed=%v msgs=%q deadline in %s; want a pass with a deadline within %s",
			owner.Failed(), owner.text(), time.Until(deadline), itest.Budget(valid))
	}
	owner.finish()
	if again := probe("TestProbeOwner", func(p *probeTB) { register(p, valid) }); again.Failed() {
		t.Errorf("the owning test re-registering its ID failed: %q", again.text())
	}
	if dup := probe("TestProbeOther", func(p *probeTB) { register(p, valid) }); !dup.Failed() || !strings.Contains(dup.text(), "duplicate") {
		t.Errorf("a second test claiming IT-SYNTH-01: failed=%v msgs=%q; want a duplicate failure", dup.Failed(), dup.text())
	}

	// Nested leaf SpecRef paths are accepted at arbitrary kebab-case depth.
	nested := itest.Scenario{
		ID:       "IT-SYNTH-04",
		Boundary: "conductor",
		SpecRefs: []string{
			"openspec/specs/lotan/cli/release/spec.md#Epic closeout",
			"openspec/specs/lotan/a/b/c/spec.md#Deep req",
		},
	}
	nestedProbe := probe("TestProbeNested", func(p *probeTB) { register(p, nested) })
	nestedProbe.finish()
	if nestedProbe.Failed() {
		t.Errorf("nested leaf SpecRefs failed: %q", nestedProbe.text())
	}

	// A live (Tier-2) scenario may take longer than the Tier-1 ceiling.
	live := itest.Scenario{ID: "IT-SYNTH-03", Boundary: "live", Invariant: "wiring:x", MaxDuration: time.Minute}
	var liveDeadline time.Time
	longLive := probe("TestProbeLive", func(p *probeTB) {
		ctx := register(p, live)
		liveDeadline, _ = ctx.Deadline()
	})
	longLive.finish()
	if longLive.Failed() || time.Until(liveDeadline) <= itest.Budget(itest.Scenario{}) {
		t.Errorf("live scenario with a 1m budget: failed=%v msgs=%q deadline in %s; want a pass past the Tier-1 budget",
			longLive.Failed(), longLive.text(), time.Until(liveDeadline))
	}

	// A scenario that outlives its budget fails at cleanup.
	slow := probe("TestProbeSlow", func(p *probeTB) {
		ctx := register(p, itest.Scenario{ID: "IT-SYNTH-02", Boundary: "hub", Invariant: "wiring:x", MaxDuration: 20 * time.Millisecond})
		WaitFor(p, 5*time.Second, "the scenario context to expire", func() bool { return ctx.Err() != nil })
	})
	if slow.Failed() {
		t.Fatalf("slow scenario failed before cleanup: %q", slow.text())
	}
	slow.finish()
	if !slow.Failed() || !strings.Contains(slow.text(), "over its") {
		t.Errorf("slow scenario after cleanup: failed=%v msgs=%q; want an over-budget failure", slow.Failed(), slow.text())
	}

	// Quarantine skips through its expiry day and fails closed after it.
	today := time.Now().UTC().Format(time.DateOnly)
	skip := probe("TestProbeQuarantined", func(p *probeTB) {
		quarantine(p, itest.QuarantineSpec{Bead: "lotan-w8us.3", Expires: today, Reason: "synthetic"})
	})
	if !skip.skipped || skip.Failed() {
		t.Errorf("quarantine expiring today: skipped=%v failed=%v msgs=%q; want a skip", skip.skipped, skip.Failed(), skip.text())
	}
	quarantineFails := []struct {
		name, want string
		q          itest.QuarantineSpec
	}{
		{"expired", "quarantine expired", itest.QuarantineSpec{Bead: "lotan-w8us.3", Expires: "2000-01-01", Reason: "synthetic"}},
		{"too far ahead", "days ahead", itest.QuarantineSpec{Bead: "lotan-w8us.3", Expires: time.Now().UTC().AddDate(0, 0, 45).Format(time.DateOnly), Reason: "synthetic"}},
		{"malformed date", "YYYY-MM-DD", itest.QuarantineSpec{Bead: "lotan-w8us.3", Expires: "next week", Reason: "synthetic"}},
		{"no bead", "Bead", itest.QuarantineSpec{Bead: "JIRA-1", Expires: today, Reason: "synthetic"}},
		{"no reason", "Reason", itest.QuarantineSpec{Bead: "lotan-w8us.3", Expires: today}},
	}
	for _, tc := range quarantineFails {
		p := probe("TestProbeQuarantineFails", func(p *probeTB) { quarantine(p, tc.q) })
		if !p.Failed() || p.skipped || !strings.Contains(p.text(), tc.want) {
			t.Errorf("%s: failed=%v skipped=%v msgs=%q; want a failure naming %q", tc.name, p.Failed(), p.skipped, p.text(), tc.want)
		}
	}
}
