// Package drainctl starts, stops and restarts a repository's drain conductor (`lotan --repo <root>
// serve`) and selects which registered repositories a boot or `--all` start covers.
//
// When the repository's native OS service is installed and its manager answers, every control verb
// is delegated to it so systemd or launchd never fights a manual signal by restarting a daemon the
// operator stopped. Otherwise the controller manages a detached setsid daemon directly: it appends
// stdout and stderr to <stateDir>/drain.log (0600), confirms the child took <stateDir>/loop.lock,
// and stops it with SIGTERM, waiting for the lock to release.
//
// loop.lock's flock, read through election.Probe, is the only liveness authority; the pid in it is
// informational.
package drainctl

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/election"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/repos"
	"github.com/tehomio/lotan/internal/service"
	"github.com/tehomio/lotan/internal/store"
)

// LogName is the daemon log inside the state directory.
const LogName = "drain.log"

// Runtime names reported for a daemon this package manages directly (the service runtimes are
// service.RuntimeSystemdUser and service.RuntimeLaunchd).
const RuntimeSetsid = "setsid"

// Action values of Result.
const (
	ActionStarted        = "started"
	ActionAlreadyRunning = "already_running"
	ActionStopped        = "stopped"
	ActionAlreadyStopped = "already_stopped"
	ActionRestarted      = "restarted"
)

const (
	defaultStartTimeout = 5 * time.Second
	defaultStopTimeout  = 10 * time.Second
	defaultKillTimeout  = 2 * time.Second
	defaultPoll         = 100 * time.Millisecond
	crashLogLines       = 20
)

// ErrStopTimeout reports a daemon that still held loop.lock after the SIGTERM grace period and was
// not force-killed.
var ErrStopTimeout = errors.New("drainctl: the drain daemon did not stop in time")

// Target is the repository a verb acts on.
type Target struct {
	// Key is the repo key (config.Layout.RepoKey); it names the OS service instance.
	Key string
	// Root is the canonical repository root passed to `lotan --repo`.
	Root string
	// StateDir is the conductor's state directory (config.Config.StateDir), holding loop.lock and
	// drain.log.
	StateDir string
	// Multiplexer and Session, when set, are forwarded as `--multiplexer` and `--session`.
	Multiplexer string
	Session     string
}

// LogPath is the daemon log of t.
func (t Target) LogPath() string { return filepath.Join(t.StateDir, LogName) }

// Result describes what a verb did.
type Result struct {
	Key     string
	Root    string
	Action  string
	Runtime string
	// PID is the conductor pid read from loop.lock, 0 when it is not (yet) known.
	PID     int
	LogPath string
	// Warning is a non-fatal note, e.g. a started daemon that has not yet taken the lock.
	Warning string
}

// Controller runs the verbs. The zero value is usable: it manages setsid daemons with the running
// executable and the production timings.
type Controller struct {
	// Service, when non-nil, is the OS service manager to delegate to for an installed unit.
	Service *service.Manager
	// Executable resolves the lotan binary to spawn; nil means the running executable with
	// symlinks resolved.
	Executable func() (string, error)
	// HerdrRunner executes `hc` when startDetached best-effort captures the
	// spawning terminal's herdr.space into LOTAN_HERDR_SPACE; nil means process.Default.
	HerdrRunner process.Runner

	// StartTimeout, StopTimeout, KillTimeout and Poll override the 5s / 10s / 2s / 100ms defaults.
	StartTimeout time.Duration
	StopTimeout  time.Duration
	KillTimeout  time.Duration
	Poll         time.Duration
}

// Start launches the drain daemon of t, idempotently: a daemon already holding loop.lock is
// reported as already_running and no second process is spawned.
func (c Controller) Start(t Target) (Result, error) {
	res := Result{Key: t.Key, Root: t.Root, LogPath: t.LogPath(), Runtime: RuntimeSetsid}
	delegate := c.delegate(t)
	if delegate {
		res.Runtime = c.Service.Runtime()
	}
	probe, err := election.Probe(t.StateDir)
	if err != nil {
		return res, err
	}
	if probe.Running {
		res.Action, res.PID = ActionAlreadyRunning, probe.PID
		return res, nil
	}
	if delegate {
		return c.startService(t, res)
	}
	return c.startDetached(t, res)
}

// Stop terminates the drain daemon of t, idempotently. A daemon that ignores SIGTERM for the stop
// timeout is SIGKILLed only when force is set, else ErrStopTimeout is returned.
func (c Controller) Stop(t Target, force bool) (Result, error) {
	res := Result{Key: t.Key, Root: t.Root, LogPath: t.LogPath(), Runtime: RuntimeSetsid}
	delegate := c.delegate(t)
	if delegate {
		res.Runtime = c.Service.Runtime()
	}
	before, err := election.Probe(t.StateDir)
	if err != nil {
		return res, err
	}
	res.PID = before.PID
	probe := before
	if delegate {
		// The service stop is idempotent and always issued when delegating: a unit in a
		// Restart=on-failure loop holds no lock between attempts yet must still be stopped.
		if err := c.Service.Stop(t.Key); err != nil {
			return res, err
		}
		if before.Running {
			if err := c.waitReleased(t, c.stopTimeout()); err == nil {
				res.Action = ActionStopped
				return res, nil
			}
		}
		if probe, err = election.Probe(t.StateDir); err != nil {
			return res, err
		}
	}
	if !probe.Running {
		res.Action = ActionAlreadyStopped
		if before.Running {
			res.Action = ActionStopped
		}
		return res, nil
	}
	res.PID = probe.PID
	if delegate && probe.PID <= 0 {
		// Another process (e.g. a setsid daemon started before `service install`) holds
		// loop.lock and names no pid: the service stop cannot reach it.
		return res, fmt.Errorf("%w: loop.lock is still held after the %s stop", ErrStopTimeout, res.Runtime)
	}
	// A holder the service stop left alive is signalled directly.
	return c.signalStop(t, res, probe.PID, force)
}

// signalStop SIGTERMs pid, the holder of loop.lock, waits for the release and, with force,
// escalates to SIGKILL.
func (c Controller) signalStop(t Target, res Result, pid int, force bool) (Result, error) {
	if pid <= 0 {
		return res, fmt.Errorf("drainctl: loop.lock is held but names no pid; stop the holder of %s by hand",
			filepath.Join(t.StateDir, election.LockFilename))
	}
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return res, fmt.Errorf("drainctl: signal pid %d: %w", pid, err)
	}
	if err := c.waitReleased(t, c.stopTimeout()); err != nil {
		if !force {
			return res, fmt.Errorf("%w: pid %d still holds loop.lock after %s; retry with --force to SIGKILL it",
				ErrStopTimeout, pid, c.stopTimeout())
		}
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return res, fmt.Errorf("drainctl: kill pid %d: %w", pid, err)
		}
		if err := c.waitReleased(t, c.killTimeout()); err != nil {
			return res, fmt.Errorf("%w: pid %d still holds loop.lock after SIGKILL", ErrStopTimeout, pid)
		}
	}
	res.Action = ActionStopped
	return res, nil
}

// Restart stops then starts the drain daemon of t. With an installed OS service it is the
// manager's own restart.
func (c Controller) Restart(t Target, force bool) (Result, error) {
	if c.delegate(t) {
		res := Result{Key: t.Key, Root: t.Root, LogPath: t.LogPath(), Runtime: c.Service.Runtime()}
		if err := c.Service.Restart(t.Key); err != nil {
			return res, err
		}
		res.Action = ActionRestarted
		res.PID, res.Warning = c.confirmLock(t)
		return res, nil
	}
	if _, err := c.Stop(t, force); err != nil {
		return Result{Key: t.Key, Root: t.Root, LogPath: t.LogPath(), Runtime: RuntimeSetsid}, err
	}
	res, err := c.Start(t)
	if err == nil && res.Action == ActionStarted {
		res.Action = ActionRestarted
	}
	return res, err
}

// delegate reports whether t's installed OS service is reachable.
func (c Controller) delegate(t Target) bool {
	return c.Service != nil && c.Service.IsInstalled(t.Key) && c.Service.IsAvailable()
}

func (c Controller) startService(t Target, res Result) (Result, error) {
	if err := c.Service.Start(t.Key); err != nil {
		return res, err
	}
	res.Action = ActionStarted
	res.PID, res.Warning = c.confirmLock(t)
	return res, nil
}

func (c Controller) startDetached(t Target, res Result) (Result, error) {
	bin, err := c.executable()
	if err != nil {
		return res, fmt.Errorf("drainctl: resolve the lotan executable: %w", err)
	}
	logf, err := openLog(t)
	if err != nil {
		return res, err
	}
	defer func() { _ = logf.Close() }()

	args := []string{"--repo", t.Root}
	if t.Multiplexer != "" {
		args = append(args, "--multiplexer", t.Multiplexer)
	}
	if t.Session != "" {
		args = append(args, "--session", t.Session)
	}
	args = append(args, "serve")
	cmd := exec.Command(bin, args...) //nolint:gosec // the running lotan binary
	cmd.Stdin = nil                   // /dev/null
	cmd.Stdout, cmd.Stderr = logf, logf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if strings.TrimSpace(os.Getenv(herdrcore.EnvSpace)) == "" {
		if space := herdrcore.CurrentSpace(c.HerdrRunner, environMap()); space != "" {
			cmd.Env = setEnv(os.Environ(), herdrcore.EnvSpace, space)
		}
	}
	if err := cmd.Start(); err != nil {
		return res, fmt.Errorf("drainctl: start %s: %w", bin, err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	res.Action = ActionStarted
	deadline := time.NewTimer(c.startTimeout())
	defer deadline.Stop()
	tick := time.NewTicker(c.poll())
	defer tick.Stop()
	for {
		if p, perr := election.Probe(t.StateDir); perr == nil && p.Running {
			res.PID = p.PID
			if res.PID == 0 {
				res.PID = cmd.Process.Pid
			}
			return res, nil
		}
		select {
		case werr := <-exited:
			// The child may have taken the lock in the instant before it exited; the lock decides.
			if p, perr := election.Probe(t.StateDir); perr == nil && p.Running {
				res.PID = p.PID
				return res, nil
			}
			return res, fmt.Errorf("drainctl: the drain daemon exited before taking loop.lock (%s)\n%s",
				exitStatus(werr), logTail(t.LogPath(), crashLogLines))
		case <-deadline.C:
			res.PID = cmd.Process.Pid
			res.Warning = fmt.Sprintf("the daemon (pid %d) is alive but has not taken loop.lock after %s; see %s",
				cmd.Process.Pid, c.startTimeout(), t.LogPath())
			return res, nil
		case <-tick.C:
		}
	}
}

// confirmLock waits for t's loop.lock to be held, for a daemon the OS service manager started.
func (c Controller) confirmLock(t Target) (pid int, warning string) {
	deadline := time.Now().Add(c.startTimeout())
	for {
		if p, err := election.Probe(t.StateDir); err == nil && p.Running {
			return p.PID, ""
		}
		if time.Now().After(deadline) {
			return 0, fmt.Sprintf("the service was started but loop.lock is not held after %s; see %s",
				c.startTimeout(), t.LogPath())
		}
		time.Sleep(c.poll())
	}
}

func (c Controller) waitReleased(t Target, within time.Duration) error {
	deadline := time.Now().Add(within)
	for {
		p, err := election.Probe(t.StateDir)
		if err != nil {
			return err
		}
		if !p.Running {
			return nil
		}
		if time.Now().After(deadline) {
			return ErrStopTimeout
		}
		time.Sleep(c.poll())
	}
}

func (c Controller) executable() (string, error) {
	if c.Executable != nil {
		return c.Executable()
	}
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	return exe, nil
}

func (c Controller) startTimeout() time.Duration {
	return orDefault(c.StartTimeout, defaultStartTimeout)
}
func (c Controller) stopTimeout() time.Duration { return orDefault(c.StopTimeout, defaultStopTimeout) }
func (c Controller) killTimeout() time.Duration { return orDefault(c.KillTimeout, defaultKillTimeout) }
func (c Controller) poll() time.Duration        { return orDefault(c.Poll, defaultPoll) }

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// environMap copies os.Environ() into a map for best-effort hc space lookup.
func environMap() map[string]string {
	raw := os.Environ()
	env := make(map[string]string, len(raw))
	for _, kv := range raw {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

// setEnv returns a copy of env with key set to value, replacing any prior entry for key.
func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, prefix+value)
}

// openLog opens t's drain.log for append, 0600, creating its private directory first.
func openLog(t Target) (*os.File, error) {
	if err := ensureStateDir(t.StateDir); err != nil {
		return nil, fmt.Errorf("drainctl: prepare state directory: %w", err)
	}
	f, err := os.OpenFile(t.LogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return nil, fmt.Errorf("drainctl: open %s: %w", t.LogPath(), err)
	}
	return f, nil
}

// ensureStateDir makes the state directory private when it lies in the private root (the default
// layout) and otherwise just creates it.
func ensureStateDir(dir string) error {
	root, err := fspath.ActivePrivateRoot()
	if err == nil {
		if rel, rerr := filepath.Rel(root, dir); rerr == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return fspath.EnsurePrivateDir(dir)
		}
	}
	return os.MkdirAll(dir, 0o755)
}

func exitStatus(err error) string {
	var ee *exec.ExitError
	switch {
	case err == nil:
		return "exit status 0"
	case errors.As(err, &ee):
		return ee.Error()
	}
	return err.Error()
}

// logTail is the last n lines of the file at path, or a note when it cannot be read.
func logTail(path string, n int) string {
	lines, err := tailLines(path, n)
	if err != nil {
		return fmt.Sprintf("(could not read %s: %v)", path, err)
	}
	return strings.Join(lines, "\n")
}

// SelectBootRepos returns the registered repositories a boot or `--all` start covers: those with
// an active drain or an explicit autostart, sorted by root. A repository whose root is gone, or
// whose drain list cannot be read, is skipped with a warning instead of aborting the selection.
func SelectBootRepos(home string) (selected []repos.Entry, warnings []string, err error) {
	entries, err := repos.List(home)
	if err != nil {
		return nil, nil, err
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Root < entries[j].Root })
	for _, e := range entries {
		if fi, serr := os.Stat(e.Root); serr != nil || !fi.IsDir() {
			warnings = append(warnings, fmt.Sprintf("skipping %s: repository root %s is missing", e.Key, e.Root))
			continue
		}
		if e.Autostart {
			selected = append(selected, e)
			continue
		}
		active, derr := hasActiveDrains(e.Root)
		if derr != nil {
			warnings = append(warnings, fmt.Sprintf("skipping %s: cannot read drains: %v", e.Root, derr))
			continue
		}
		if active {
			selected = append(selected, e)
		}
	}
	return selected, warnings, nil
}

func hasActiveDrains(root string) (bool, error) {
	cfg, err := config.Load(root, "")
	if err != nil {
		return false, err
	}
	list, err := drains.List(store.New(cfg, nil))
	if err != nil {
		return false, err
	}
	return len(list) > 0, nil
}

// TailLogs writes the last lines lines of the log at logPath to w and, with follow, keeps writing
// appended bytes until ctx is done. A missing log is an error naming the path.
func TailLogs(ctx context.Context, w io.Writer, logPath string, lines int, follow bool) error {
	f, err := os.Open(logPath)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("drainctl: no drain log at %s: the daemon has never been started here", logPath)
		}
		return fmt.Errorf("drainctl: read %s: %w", logPath, err)
	}
	defer func() { _ = f.Close() }()
	tail, offset, err := tailFile(f, lines)
	if err != nil {
		return fmt.Errorf("drainctl: read %s: %w", logPath, err)
	}
	for _, l := range tail {
		if _, err := fmt.Fprintln(w, l); err != nil {
			return err
		}
	}
	if !follow {
		return nil
	}
	return followFile(ctx, w, f, offset)
}

// followFile keeps writing what f gains past offset, the end of what the tail already printed, so
// lines appended between the tail read and the follow are not lost.
func followFile(ctx context.Context, w io.Writer, f *os.File, offset int64) error {
	tick := time.NewTicker(200 * time.Millisecond)
	defer tick.Stop()
	buf := make([]byte, 32<<10)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick.C:
		}
		if fi, err := f.Stat(); err == nil && fi.Size() < offset { // truncated or rotated in place
			offset = 0
		}
		for {
			n, err := f.ReadAt(buf, offset)
			if n > 0 {
				if _, werr := w.Write(buf[:n]); werr != nil {
					return werr
				}
				offset += int64(n)
			}
			if err != nil || n == 0 {
				break
			}
		}
	}
}

// tailLines returns the last n lines of the file at path; n <= 0 yields none.
func tailLines(path string, n int) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	lines, _, err := tailFile(f, n)
	return lines, err
}

// tailFile returns the last n lines of f and the size it read up to, the offset a follower resumes
// from; n <= 0 yields no lines.
func tailFile(f *os.File, n int) ([]string, int64, error) {
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if n <= 0 {
		return nil, fi.Size(), nil
	}
	// Read backwards in chunks until n+1 newlines are seen or the file start is reached.
	const chunk = 64 << 10
	var data []byte
	pos := fi.Size()
	for pos > 0 && bytes.Count(data, []byte{'\n'}) <= n {
		size := int64(chunk)
		if pos < size {
			size = pos
		}
		pos -= size
		buf := make([]byte, size)
		if _, err := f.ReadAt(buf, pos); err != nil && !errors.Is(err, io.EOF) {
			return nil, 0, err
		}
		data = append(buf, data...)
	}
	var all []string
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64<<10), 1<<20)
	for sc.Scan() {
		all = append(all, sc.Text())
	}
	if err := sc.Err(); err != nil {
		return nil, 0, err
	}
	if pos > 0 && len(all) > 0 { // the first line is a fragment of a longer one
		all = all[1:]
	}
	if len(all) > n {
		all = all[len(all)-n:]
	}
	return all, fi.Size(), nil
}
