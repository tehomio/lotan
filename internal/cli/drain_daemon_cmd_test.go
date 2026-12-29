package cli

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/drainctl"
	"github.com/tehomio/lotan/internal/election"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/service"
)

// daemonHome is a private HOME for the registry-backed commands, with the
// working directory moved outside any Git repository.
func daemonHome(t *testing.T) string {
	t.Helper()
	isolateEnvironment(t)
	for _, name := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE", "GIT_PREFIX"} {
		t.Setenv(name, "")
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
	home := fitHome(t)
	t.Setenv("HOME", home)
	t.Chdir(fitHome(t))
	return home
}

// gitRepoAt creates a Git repository at parent/name with origin set to
// origin ("" for none) and returns its resolved root.
func gitRepoAt(t *testing.T, parent, name, origin string) string {
	t.Helper()
	dir := filepath.Join(parent, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cmds := [][]string{{"init", "-q"}}
	if origin != "" {
		cmds = append(cmds, []string{"remote", "add", "origin", origin})
	}
	for _, args := range cmds {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	root, err := fspath.ResolvePrefix(dir)
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// mustRun runs argv and fails the test unless it exits 0; it returns stdout.
func mustRun(t *testing.T, argv ...string) string {
	t.Helper()
	code, out, errOut := runCapture(t, argv...)
	if code != exitOK {
		t.Fatalf("%v exited %d\nstdout: %s\nstderr: %s", argv, code, out, errOut)
	}
	return out
}

// fakeDrainControl records the daemon verbs instead of spawning conductors.
type fakeDrainControl struct {
	calls []string // "<verb> <root>"
	err   error
}

func (f *fakeDrainControl) record(verb string, t drainctl.Target, action string) (drainctl.Result, error) {
	f.calls = append(f.calls, verb+" "+t.Root)
	if f.err != nil {
		return drainctl.Result{}, f.err
	}
	return drainctl.Result{Key: t.Key, Root: t.Root, Action: action, Runtime: drainctl.RuntimeSetsid, PID: 4242, LogPath: t.LogPath()}, nil
}

func (f *fakeDrainControl) Start(t drainctl.Target) (drainctl.Result, error) {
	return f.record("start", t, drainctl.ActionStarted)
}

func (f *fakeDrainControl) Stop(t drainctl.Target, _ bool) (drainctl.Result, error) {
	return f.record("stop", t, drainctl.ActionStopped)
}

func (f *fakeDrainControl) Restart(t drainctl.Target, _ bool) (drainctl.Result, error) {
	return f.record("restart", t, drainctl.ActionRestarted)
}

// installFakeDaemons routes the daemon verbs to a recording controller and
// the OS service manager to a recording systemd runner.
func installFakeDaemons(t *testing.T) (*fakeDrainControl, *process.RecordingRunner) {
	t.Helper()
	ctl := &fakeDrainControl{}
	runner := &process.RecordingRunner{}
	prevCtl, prevMgr := newDrainControl, newServiceManager
	newDrainControl = func(service.Manager) drainControl { return ctl }
	newServiceManager = func(home string) service.Manager {
		return service.Manager{Runner: runner, GOOS: "linux", Home: home, UID: 1000}
	}
	t.Cleanup(func() { newDrainControl, newServiceManager = prevCtl, prevMgr })
	return ctl, runner
}

func decodeJSON[T any](t *testing.T, out string) T {
	t.Helper()
	var v T
	if err := json.Unmarshal([]byte(out), &v); err != nil {
		t.Fatalf("decode %q: %v", out, err)
	}
	return v
}

func TestDrainDaemonTargetConflictsAreUsageErrors(t *testing.T) {
	daemonHome(t)
	installFakeDaemons(t)
	repo := gitRepoAt(t, t.TempDir(), "app", "")
	for _, argv := range [][]string{
		{"--repo", repo, "drain", "start", repo},
		{"--repo", repo, "drain", "stop", "--all"},
		{"drain", "restart", "--all", repo},
		{"--repo", repo, "drain", "logs", repo},
		{"--repo", repo, "up", repo},
		{"down", "--all", repo},
		{"--repo", repo, "service", "install", repo},
		{"--state-dir", t.TempDir(), "drain", "start", repo},
	} {
		if code, _, errOut := runCapture(t, argv...); code != exitUsage || errOut == "" {
			t.Errorf("%v = %d (stderr %q), want a usage refusal (2)", argv, code, errOut)
		}
	}
}

// The real start/stop/restart/logs lifecycle of a drain daemon, with the
// lotan.drain.control/v1 document, is IT-ISO-03 (internal/itest); this keeps
// the fast target-resolution unit: a registered alias, the working directory
// and --repo owner/repo each reach the controller with the repository root.
func TestDaemonVerbsResolveTheirTargetFromAliasCwdOrRepoFlag(t *testing.T) {
	daemonHome(t)
	ctl, _ := installFakeDaemons(t)
	repo := gitRepoAt(t, t.TempDir(), "lotan", "git@github.com:acme/lotan.git")
	mustRun(t, "repo", "register", repo, "--alias", "lot")

	mustRun(t, "drain", "start", "lot")
	t.Chdir(repo)
	mustRun(t, "drain", "stop")
	mustRun(t, "--repo", "acme/lotan", "drain", "restart")
	want := []string{"start " + repo, "stop " + repo, "restart " + repo}
	if !slices.Equal(ctl.calls, want) {
		t.Fatalf("calls = %v, want %v", ctl.calls, want)
	}
}

func TestDrainStartAllSelectsAutostartAndStopAllSelectsRunning(t *testing.T) {
	daemonHome(t)
	ctl, _ := installFakeDaemons(t)
	parent := t.TempDir()
	on := gitRepoAt(t, parent, "on", "")
	off := gitRepoAt(t, parent, "off", "")
	mustRun(t, "repo", "register", on, "--autostart")
	mustRun(t, "repo", "register", off)

	mustRun(t, "drain", "start", "--all")
	if want := []string{"start " + on}; !slices.Equal(ctl.calls, want) {
		t.Fatalf("start --all calls = %v, want %v", ctl.calls, want)
	}

	// off's conductor holds loop.lock: it, and only it, is running.
	stateDir := homeLayoutOf(t, off).DefaultStateDir
	if err := fspath.EnsurePrivateDir(stateDir); err != nil {
		t.Fatal(err)
	}
	el, err := election.New(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := el.TryAcquire(); err != nil || !ok {
		t.Fatalf("TryAcquire = %v, %v", ok, err)
	}
	t.Cleanup(func() { _ = el.Release() })
	ctl.calls = nil
	mustRun(t, "drain", "stop", "--all")
	if want := []string{"stop " + off}; !slices.Equal(ctl.calls, want) {
		t.Fatalf("stop --all calls = %v, want %v", ctl.calls, want)
	}
}

func TestDrainDaemonFailureExitsOne(t *testing.T) {
	daemonHome(t)
	ctl, _ := installFakeDaemons(t)
	ctl.err = errors.New("the drain daemon exited before taking loop.lock")
	repo := gitRepoAt(t, t.TempDir(), "app", "")
	code, out, _ := runCapture(t, "drain", "start", repo, "--json")
	if code != exitDaemonFailed {
		t.Fatalf("code = %d, want %d", code, exitDaemonFailed)
	}
	doc := decodeJSON[drainControlDocument](t, out)
	if len(doc.Drains) != 1 || doc.Drains[0].Action != "failed" || !strings.Contains(doc.Drains[0].Error, "loop.lock") {
		t.Fatalf("document = %+v", doc)
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#Detached drain daemon control (`lotan drain start|stop|restart|logs`)
func TestDrainLogsTailsTheTargetLog(t *testing.T) {
	daemonHome(t)
	repo := gitRepoAt(t, t.TempDir(), "app", "")
	if code, _, errOut := runCapture(t, "drain", "logs", repo); code != exitDaemonFailed || !strings.Contains(errOut, "drain.log") {
		t.Fatalf("missing log = %d (stderr %q), want 1 naming drain.log", code, errOut)
	}
	stateDir := homeLayoutOf(t, repo).DefaultStateDir
	if err := fspath.EnsurePrivateDir(stateDir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "drain.log"), []byte("one\ntwo\nthree\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out := mustRun(t, "drain", "logs", repo, "--lines", "2"); out != "two\nthree\n" {
		t.Fatalf("logs = %q", out)
	}
}
