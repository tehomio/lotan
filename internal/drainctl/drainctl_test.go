package drainctl_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drainctl"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/election"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/repos"
	"github.com/tehomio/lotan/internal/service"
	"github.com/tehomio/lotan/internal/store"
)

const (
	fakeModeEnv  = "DRAINCTL_TEST_FAKE_DAEMON"
	fakeStateEnv = "DRAINCTL_TEST_STATE_DIR"
)

// TestMain lets the test binary stand in for `lotan --repo <root> serve`: Controller spawns
// os.Executable(), and the DRAINCTL_TEST_FAKE_DAEMON mode picks the daemon's behavior.
func TestMain(m *testing.M) {
	switch os.Getenv(fakeModeEnv) {
	case "":
		os.Exit(m.Run())
	case "crash":
		_, _ = os.Stderr.WriteString("config: [multiplexer] session \"gone\" does not exist\n")
		os.Exit(3)
	case "hold", "ignore-term":
		ch := make(chan os.Signal, 1)
		if os.Getenv(fakeModeEnv) == "hold" {
			signal.Notify(ch, syscall.SIGTERM)
		} else {
			signal.Ignore(syscall.SIGTERM)
		}
		el, err := election.New(os.Getenv(fakeStateEnv))
		if err != nil {
			os.Exit(4)
		}
		if ok, err := el.TryAcquire(); err != nil || !ok {
			os.Exit(5)
		}
		if space, set := os.LookupEnv(herdrcore.EnvSpace); set {
			_, _ = os.Stdout.WriteString(herdrcore.EnvSpace + "=" + space + "\n")
		}
		<-ch            // blocks forever in ignore-term mode
		syscall.Exit(0) // os.Exit can hang under -race with the signal goroutine running
	}
}

// setup isolates HOME and returns its canonical path.
func setup(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil { // fspath refuses a group-writable home
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home
}

const testKey = "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

func target(home string) drainctl.Target {
	return drainctl.Target{
		Key:      testKey,
		Root:     "/work/acme/lotan",
		StateDir: filepath.Join(home, ".lotan", "repos", testKey, "state"),
	}
}

func fakeDaemon(t *testing.T, mode string, tgt drainctl.Target) {
	t.Helper()
	t.Setenv(fakeModeEnv, mode)
	t.Setenv(fakeStateEnv, tgt.StateDir)
	t.Cleanup(func() { // never leak a daemon past the test
		if p, err := election.Probe(tgt.StateDir); err == nil && p.Running && p.PID > 0 {
			_ = syscall.Kill(p.PID, syscall.SIGKILL)
		}
	})
}

func fast() drainctl.Controller {
	return drainctl.Controller{
		StartTimeout: 5 * time.Second,
		StopTimeout:  500 * time.Millisecond,
		KillTimeout:  2 * time.Second,
		Poll:         10 * time.Millisecond,
		Executable:   os.Executable,
	}
}

func TestStartIsDetachedLoggedAndIdempotentAndStopReleasesTheLock(t *testing.T) {
	home := setup(t)
	tgt := target(home)
	fakeDaemon(t, "hold", tgt)
	c := fast()

	res, err := c.Start(tgt)
	if err != nil {
		t.Fatal(err)
	}
	if res.Action != drainctl.ActionStarted || res.Runtime != "setsid" || res.PID <= 0 || res.LogPath != filepath.Join(tgt.StateDir, "drain.log") {
		t.Fatalf("Start = %+v", res)
	}
	if fi, err := os.Stat(res.LogPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("drain.log: %v, %v; want mode 0600", fi, err)
	}
	if p, err := election.Probe(tgt.StateDir); err != nil || !p.Running {
		t.Fatalf("Probe after Start = %+v, %v", p, err)
	}

	again, err := c.Start(tgt)
	if err != nil || again.Action != drainctl.ActionAlreadyRunning || again.PID != res.PID {
		t.Fatalf("second Start = %+v, %v; want already_running on pid %d", again, err, res.PID)
	}

	stopped, err := c.Stop(tgt, false)
	if err != nil || stopped.Action != drainctl.ActionStopped {
		t.Fatalf("Stop = %+v, %v", stopped, err)
	}
	if p, _ := election.Probe(tgt.StateDir); p.Running {
		t.Fatal("loop.lock still held after Stop")
	}
	if again, err := c.Stop(tgt, false); err != nil || again.Action != drainctl.ActionAlreadyStopped {
		t.Fatalf("second Stop = %+v, %v; want already_stopped", again, err)
	}
}

func TestStartReportsTheLogTailWhenTheDaemonCrashesEarly(t *testing.T) {
	home := setup(t)
	tgt := target(home)
	fakeDaemon(t, "crash", tgt)

	_, err := fast().Start(tgt)
	if err == nil {
		t.Fatal("Start succeeded although the daemon exited without taking loop.lock")
	}
	for _, want := range []string{"exit status 3", `session "gone" does not exist`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error lacks %q: %v", want, err)
		}
	}
}

func TestStopEscalatesToSIGKILLOnlyWithForce(t *testing.T) {
	home := setup(t)
	tgt := target(home)
	fakeDaemon(t, "ignore-term", tgt)
	c := fast()
	if _, err := c.Start(tgt); err != nil {
		t.Fatal(err)
	}

	if _, err := c.Stop(tgt, false); !errors.Is(err, drainctl.ErrStopTimeout) {
		t.Fatalf("Stop without force = %v, want ErrStopTimeout", err)
	}
	if p, _ := election.Probe(tgt.StateDir); !p.Running {
		t.Fatal("daemon died without force")
	}
	res, err := c.Stop(tgt, true)
	if err != nil || res.Action != drainctl.ActionStopped {
		t.Fatalf("Stop with force = %+v, %v", res, err)
	}
	if p, _ := election.Probe(tgt.StateDir); p.Running {
		t.Fatal("loop.lock still held after forced Stop")
	}
}

// serviceFake stands in for systemd: starting the unit takes loop.lock, stopping it releases it.
type serviceFake struct {
	process.RecordingRunner
	el *election.Election
}

func (s *serviceFake) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	res, err := s.RecordingRunner.Run(argv, opts)
	if len(argv) >= 4 && argv[0] == "systemctl" && argv[1] == "--user" {
		switch argv[2] {
		case "start":
			_, _ = s.el.TryAcquire()
		case "stop":
			_ = s.el.Release()
		}
	}
	return res, err
}

func installedService(t *testing.T, home string, rr process.Runner) *service.Manager {
	t.Helper()
	m := service.Manager{Runner: rr, GOOS: "linux", Home: home, UID: 1000}
	err := m.Install(service.Unit{Key: testKey, Root: "/work/acme/lotan", Executable: "/bin/lotan", Env: map[string]string{"PATH": "/bin"}},
		service.InstallOptions{NoStart: true})
	if err != nil {
		t.Fatal(err)
	}
	return &m
}

func TestInstalledAvailableServiceIsDelegatedToInsteadOfSpawning(t *testing.T) {
	home := setup(t)
	tgt := target(home)
	if err := fspath.EnsurePrivateDir(tgt.StateDir); err != nil {
		t.Fatal(err)
	}
	el, err := election.New(tgt.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	fake := &serviceFake{el: el}
	c := fast()
	c.Service = installedService(t, home, fake)
	c.Executable = func() (string, error) { return "", errors.New("must not spawn a setsid daemon") }
	unit := "lotan-drain@" + testKey + ".service"

	res, err := c.Start(tgt)
	if err != nil || res.Action != drainctl.ActionStarted || res.Runtime != "systemd-user" {
		t.Fatalf("Start = %+v, %v", res, err)
	}
	if got := fake.CallsMatching("systemctl", "--user", "start", unit); len(got) != 1 {
		t.Fatalf("start calls = %v", fake.Calls)
	}
	if res, err := c.Stop(tgt, false); err != nil || res.Action != drainctl.ActionStopped || res.Runtime != "systemd-user" {
		t.Fatalf("Stop = %+v, %v", res, err)
	}
	if got := fake.CallsMatching("systemctl", "--user", "stop", unit); len(got) != 1 {
		t.Fatalf("stop calls = %v", fake.Calls)
	}
}

func TestDelegatedStopSignalsAForeignLockHolderTheServiceCannotReach(t *testing.T) {
	home := setup(t)
	tgt := target(home)
	fakeDaemon(t, "ignore-term", tgt)
	if _, err := fast().Start(tgt); err != nil { // a setsid daemon predating `service install`
		t.Fatal(err)
	}
	rr := &process.RecordingRunner{}
	c := fast()
	c.Service = installedService(t, home, rr)

	if _, err := c.Stop(tgt, false); !errors.Is(err, drainctl.ErrStopTimeout) {
		t.Fatalf("Stop without force = %v, want ErrStopTimeout", err)
	}
	res, err := c.Stop(tgt, true)
	if err != nil || res.Action != drainctl.ActionStopped {
		t.Fatalf("Stop with force = %+v, %v", res, err)
	}
	if p, _ := election.Probe(tgt.StateDir); p.Running {
		t.Fatal("loop.lock still held after forced delegated Stop")
	}
	if got := rr.CallsMatching("systemctl", "--user", "stop", "lotan-drain@"+testKey+".service"); len(got) != 2 {
		t.Errorf("service stop calls = %v, want one per Stop", rr.Calls)
	}
}

func TestUnavailableServiceFallsBackToSetsid(t *testing.T) {
	home := setup(t)
	tgt := target(home)
	fakeDaemon(t, "hold", tgt)
	fake := &process.RecordingRunner{}
	fake.Register([]string{"systemctl", "--user", "show-environment"}, "", 1)
	c := fast()
	c.Service = installedService(t, home, fake)

	res, err := c.Start(tgt)
	if err != nil || res.Runtime != "setsid" || res.Action != drainctl.ActionStarted {
		t.Fatalf("Start = %+v, %v; want a setsid daemon", res, err)
	}
	if got := fake.CallsMatching("systemctl", "--user", "start"); len(got) != 0 {
		t.Fatalf("an unreachable manager must not be asked to start: %v", got)
	}
}

func newRepo(t *testing.T, dir, name string) config.Layout {
	t.Helper()
	root := filepath.Join(dir, name)
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("git", "-C", root, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	layout, err := config.ResolveLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	return layout
}

func TestSelectBootReposTakesActiveDrainsAndAutostartAndSkipsMissingRoots(t *testing.T) {
	home := setup(t)
	work := t.TempDir()
	now := time.Now()
	active, auto, idle, gone := newRepo(t, work, "a-active"), newRepo(t, work, "b-auto"), newRepo(t, work, "c-idle"), newRepo(t, work, "d-gone")
	for _, l := range []config.Layout{active, auto, idle, gone} {
		if _, err := repos.Touch(l, now); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := repos.SetAutostart(home, auto.RepoKey, true); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(active.RepoRoot, "")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Selection.Mode = config.SelectionModeDrains
	if err := fspath.EnsurePrivateDir(cfg.StateDir); err != nil { // the store would MkdirAll it 0755
		t.Fatal(err)
	}
	fb := beads.NewFake()
	fb.Records["epic-1"] = beads.Record{ID: "epic-1", IssueType: "epic"}
	if _, err := drains.Add(store.New(cfg, nil), fb, cfg, drains.AddRequest{ID: "epic-1", SetBy: "human"}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(gone.RepoRoot); err != nil {
		t.Fatal(err)
	}

	got, warnings, err := drainctl.SelectBootRepos(home)
	if err != nil {
		t.Fatal(err)
	}
	var roots []string
	for _, e := range got {
		roots = append(roots, e.Basename)
	}
	if strings.Join(roots, ",") != "a-active,b-auto" {
		t.Errorf("selected = %v, want [a-active b-auto]", roots)
	}
	if len(warnings) != 1 || !strings.Contains(warnings[0], gone.RepoRoot) {
		t.Errorf("warnings = %v, want one naming the missing root", warnings)
	}
}

func TestTailLogsPrintsLastLinesFollowsAppendsAndNamesAMissingLog(t *testing.T) {
	path := filepath.Join(t.TempDir(), "drain.log")
	if err := drainctl.TailLogs(context.Background(), &bytes.Buffer{}, path, 5, false); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("missing log error = %v, want it to name %s", err, path)
	}
	if err := os.WriteFile(path, []byte("one\ntwo\nthree\nfour\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := drainctl.TailLogs(context.Background(), &out, path, 2, false); err != nil || out.String() != "three\nfour\n" {
		t.Fatalf("tail = %q, %v", out.String(), err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	followed := &lockedBuffer{}
	done := make(chan error, 1)
	go func() { done <- drainctl.TailLogs(ctx, followed, path, 1, true) }()
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(followed.String(), "four") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("five\n")
	_ = f.Close()
	for !strings.Contains(followed.String(), "five") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if got := followed.String(); got != "four\nfive\n" {
		t.Fatalf("followed = %q, want four then the appended five", got)
	}
}

// lockedBuffer is a bytes.Buffer safe for the follower goroutine and the test to share.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestStartDetachedCapturesHerdrSpace(t *testing.T) {
	t.Run("captures from live HC_TERMINAL_ID", func(t *testing.T) {
		home := setup(t)
		tgt := target(home)
		fakeDaemon(t, "hold", tgt)
		hc := herdrcore.NewFakeHC()
		term := hc.AddTerminal("home", map[string]string{herdrcore.LabelSpace: "sp-detached"})
		t.Setenv(herdrcore.EnvTerminalID, term)
		t.Setenv(herdrcore.EnvSpace, "")

		c := fast()
		c.HerdrRunner = hc
		if _, err := c.Start(tgt); err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = c.Stop(tgt, true) }()

		logBytes, err := os.ReadFile(tgt.LogPath())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(logBytes), "LOTAN_HERDR_SPACE=sp-detached") {
			t.Errorf("drain.log = %q, want LOTAN_HERDR_SPACE=sp-detached", string(logBytes))
		}
	})

	t.Run("preserves existing LOTAN_HERDR_SPACE", func(t *testing.T) {
		home := setup(t)
		tgt := target(home)
		fakeDaemon(t, "hold", tgt)
		hc := herdrcore.NewFakeHC()
		term := hc.AddTerminal("home", map[string]string{herdrcore.LabelSpace: "sp-live"})
		t.Setenv(herdrcore.EnvTerminalID, term)
		t.Setenv(herdrcore.EnvSpace, "sp-preset")

		c := fast()
		c.HerdrRunner = hc
		if _, err := c.Start(tgt); err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = c.Stop(tgt, true) }()

		logBytes, err := os.ReadFile(tgt.LogPath())
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(logBytes), "LOTAN_HERDR_SPACE=sp-preset") {
			t.Errorf("drain.log = %q, want LOTAN_HERDR_SPACE=sp-preset", string(logBytes))
		}
		if len(hc.Calls()) != 0 {
			t.Errorf("preset LOTAN_HERDR_SPACE should skip hc get, calls = %v", hc.Calls())
		}
	})

	t.Run("succeeds when hc is unreachable", func(t *testing.T) {
		home := setup(t)
		tgt := target(home)
		fakeDaemon(t, "hold", tgt)
		hc := herdrcore.NewFakeHC()
		hc.SetDown(true)
		t.Setenv(herdrcore.EnvTerminalID, "t1")
		t.Setenv(herdrcore.EnvSpace, "")

		c := fast()
		c.HerdrRunner = hc
		if _, err := c.Start(tgt); err != nil {
			t.Fatalf("Start failed when hc down: %v", err)
		}
		defer func() { _, _ = c.Stop(tgt, true) }()
	})
}
