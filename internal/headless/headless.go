// Package headless is a multiplexer.Client that needs no terminal
// multiplexer: a pane is a detached subprocess the scheduler launched itself.
// It is for CI, containers and servers with no tmux, zellij or herdr, and for
// running a fleet that must outlive every terminal.
//
// # State
//
// Everything lives under <stateDir>/headless and is private to the user
// (directories 0700, files 0600):
//
//   - panes.json: the tabs, the panes and each pane's process id, rewritten
//     atomically (temp file and rename) under an flock on panes.lock, so a
//     restarted scheduler, or a second command such as `shachar release`,
//     sees the same panes.
//   - logs/<pane>.log: the pane's stdout and stderr, kept to LogCap by
//     dropping the oldest half whenever Snapshot or DumpScreen finds it
//     larger. The child appends straight to the file, so the cap holds from
//     one look to the next rather than byte by byte, and a write racing the
//     trim can be lost.
//   - in/<pane>.fifo: the pane's stdin, a FIFO the pane holds open for read
//     and write, so it never sees end-of-file. WriteChars writes a line to it.
//
// # Panes
//
// NewPane starts argv in its own session (Setsid), so the process outlives
// the scheduler and a terminal hangup does not reach it. A pane's id is
// "p<N>", never reused. The home pane, id "home", is the scheduler itself:
// it is always present, has no screen and no stdin, and cannot be closed.
//
// A tab is a name the scheduler groups panes under; there is one worker tab
// (Layout().WorkersPerTab == 0) and it persists when empty.
//
// # Liveness
//
// Snapshot drops every pane whose process is gone, with its log and FIFO. A
// process counts as alive when signal 0 reaches it and it still leads the
// process group it was started as, which guards against a recycled pid. An
// exited but unreaped (zombie) process is not alive.
// ClosePane sends SIGTERM to that process group, never to a pid that no longer
// leads one.
package headless

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/term"
)

const (
	// LogCap is the most a pane's log keeps: past it the oldest half goes.
	LogCap = 1 << 20
	// DumpTail is how much of a pane's log DumpScreen returns.
	DumpTail = 8 << 10

	// EnvPaneID and EnvStateDir are set in every pane's environment so a
	// process can name its own pane (PaneIDFromEnv).
	EnvPaneID   = "LOTAN_HEADLESS_PANE_ID"
	EnvStateDir = "LOTAN_HEADLESS_STATE_DIR"

	// HomePaneID is the id of the scheduler's own pane.
	HomePaneID = "home"
	homeTabID  = "t0"
	// defaultHomeName is the home name when NewClient is given none.
	defaultHomeName = "shachar"

	stateVersion = 1
	// stateFileMax is the most panes.json read; a larger file is refused.
	stateFileMax = 4 << 20

	lockWait = 10 * time.Second
	lockPoll = 10 * time.Millisecond

	// closeGrace is how long ClosePane waits for a SIGTERMed pane to exit, so
	// the next Snapshot normally no longer lists it.
	closeGrace = time.Second
	closePoll  = 10 * time.Millisecond

	// writeWait bounds WriteChars on a pane that is alive but not reading.
	writeWait = 2 * time.Second
)

// paneIDPattern is what NewPane allocates; a pane id that does not match never reaches a path.
var paneIDPattern = regexp.MustCompile(`^p[0-9]+$`)

var _ multiplexer.Client = (*Client)(nil)

// Client launches and tracks detached subprocesses.
type Client struct {
	dir string // <stateDir>/headless
	// stateDir is the directory NewClient was given.
	stateDir string
	// home is the home pane's name until RenameHome sets one.
	home string
}

// NewClient returns a client keeping its state under <stateDir>/headless.
// home names the home pane's tab until a RenameHome replaces it; "" is
// defaultHomeName. Nothing is created until the first write.
func NewClient(stateDir, home string) *Client {
	if home == "" {
		home = defaultHomeName
	}
	return &Client{dir: filepath.Join(stateDir, "headless"), stateDir: stateDir, home: home}
}

type tabRec struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type paneRec struct {
	ID          string   `json:"id"`
	TabID       string   `json:"tab_id"`
	Title       string   `json:"title"`
	PID         int      `json:"pid"`
	Argv        []string `json:"argv"`
	Cwd         string   `json:"cwd,omitempty"`
	CloseOnExit bool     `json:"close_on_exit"`
	StartedAt   int64    `json:"started_at"`
}

type state struct {
	Version  int       `json:"version"`
	NextID   int       `json:"next_id"`
	HomeName string    `json:"home_name,omitempty"`
	Tabs     []tabRec  `json:"tabs"`
	Panes    []paneRec `json:"panes"`
}

func (s *state) pane(id string) (int, bool) {
	for i, p := range s.Panes {
		if p.ID == id {
			return i, true
		}
	}
	return 0, false
}

func (s *state) tab(id string) (int, bool) {
	for i, t := range s.Tabs {
		if t.ID == id {
			return i, true
		}
	}
	return 0, false
}

func (s *state) homeName(fallback string) string {
	if s.HomeName != "" {
		return s.HomeName
	}
	return fallback
}

func (s *state) allocate(prefix string) string {
	s.NextID++
	return prefix + strconv.Itoa(s.NextID)
}

func (c *Client) statePath() string { return filepath.Join(c.dir, "panes.json") }
func (c *Client) lockPath() string  { return filepath.Join(c.dir, "panes.lock") }
func (c *Client) logPath(id string) string {
	return filepath.Join(c.dir, "logs", id+".log")
}
func (c *Client) fifoPath(id string) string {
	return filepath.Join(c.dir, "in", id+".fifo")
}

func (c *Client) mkdirs() error {
	for _, d := range []string{c.dir, filepath.Join(c.dir, "logs"), filepath.Join(c.dir, "in")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return errs.Wrap(errs.KindScheduler, err, "headless state directory")
		}
	}
	return nil
}

// load reads panes.json; a missing file is an empty state. The caller holds
// the lock when it means to write the result back.
func (c *Client) load() (*state, error) {
	f, err := os.OpenFile(c.statePath(), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return &state{Version: stateVersion}, nil
	}
	if err != nil {
		return nil, errs.Wrap(errs.KindScheduler, err, "headless state %s", c.statePath())
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errs.Schedulerf("headless state %s is not a readable regular file", c.statePath())
	}
	data, err := io.ReadAll(io.LimitReader(f, stateFileMax+1))
	if err != nil || len(data) > stateFileMax {
		return nil, errs.Schedulerf("headless state %s cannot be read (unreadable or over %d bytes)", c.statePath(), stateFileMax)
	}
	var s state
	if err := json.Unmarshal(data, &s); err != nil || s.Version != stateVersion {
		return nil, errs.Schedulerf("headless state %s is unreadable or from another version; remove it once no pane is running", c.statePath())
	}
	return &s, nil
}

// save writes the state atomically.
func (c *Client) save(s *state) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return errs.Wrap(errs.KindScheduler, err, "headless state")
	}
	tmp, err := os.CreateTemp(c.dir, "panes-*.json")
	if err != nil {
		return errs.Wrap(errs.KindScheduler, err, "headless state")
	}
	_, werr := tmp.Write(data)
	serr := tmp.Sync()
	cerr := tmp.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(tmp.Name())
		return errs.Wrap(errs.KindScheduler, err, "headless state")
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		_ = os.Remove(tmp.Name())
		return errs.Wrap(errs.KindScheduler, err, "headless state")
	}
	if err := os.Rename(tmp.Name(), c.statePath()); err != nil {
		_ = os.Remove(tmp.Name())
		return errs.Wrap(errs.KindScheduler, err, "headless state")
	}
	return nil
}

// lock takes the exclusive flock, bounded by lockWait, and returns its release.
func (c *Client) lock() (func(), error) {
	if err := c.mkdirs(); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(c.lockPath(), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, errs.Wrap(errs.KindScheduler, err, "headless state lock")
	}
	deadline := time.Now().Add(lockWait)
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if (!errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR)) || !time.Now().Before(deadline) {
			_ = f.Close()
			return nil, errs.Wrap(errs.KindScheduler, err, "headless state lock is held by another process")
		}
		time.Sleep(lockPoll)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}

// update runs fn over the state under the lock and saves the result when fn
// succeeds.
func (c *Client) update(fn func(*state) error) error {
	return c.updateIf(func(s *state) (bool, error) { return true, fn(s) })
}

// updateIf is update where fn says whether it changed the state; an
// unchanged state is not written.
func (c *Client) updateIf(fn func(*state) (changed bool, err error)) error {
	release, err := c.lock()
	if err != nil {
		return err
	}
	defer release()
	s, err := c.load()
	if err != nil {
		return err
	}
	changed, err := fn(s)
	if err != nil || !changed {
		return err
	}
	return c.save(s)
}

// alive reports whether pid is a live process that still leads the process
// group NewPane gave it.
func alive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	if zombie(pid) {
		return false
	}
	pgid, err := syscall.Getpgid(pid)
	return err == nil && pgid == pid
}

// zombie reports whether pid has exited but is not yet reaped. Signal 0 and
// getpgid both still succeed for such a process, so where the kernel exposes
// /proc (Linux) its stat state "Z" is what marks it dead. Elsewhere, or when
// the entry cannot be read, it is not reported as a zombie.
func zombie(pid int) bool {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	// Format: "pid (comm) S ...". comm may contain spaces and parentheses, so
	// the state is the first field after the LAST ')'.
	i := bytes.LastIndexByte(b, ')')
	if i < 0 || i+2 >= len(b) {
		return false
	}
	return b[i+2] == 'Z' || b[i+2] == 'X'
}

// Inside is always true: headless needs no terminal to be inside.
func (c *Client) Inside() bool { return true }

// RequireInside never refuses.
func (c *Client) RequireInside() error { return nil }

// HomePaneID is the scheduler's own pane, HomePaneID.
func (c *Client) HomePaneID() (string, error) { return HomePaneID, nil }

// PaneIDFromEnv is env[EnvPaneID] when env[EnvStateDir] is this client's
// state directory, else "".
func (c *Client) PaneIDFromEnv(env map[string]string) string {
	if env[EnvStateDir] != c.stateDir {
		return ""
	}
	return env[EnvPaneID]
}

// Layout is one persistent worker tab, no groups, and argv exec'd directly.
func (c *Client) Layout() multiplexer.Layout {
	return multiplexer.Layout{Grouped: false, WorkersPerTab: 0, TabsCloseWithLastWorker: false, TypesLaunchIntoShell: false}
}

// Snapshot lists the home pane and every pane whose process is alive, and
// forgets the rest, removing their logs and FIFOs. It also trims over-long logs.
func (c *Client) Snapshot() (multiplexer.Snapshot, error) {
	var snap multiplexer.Snapshot
	err := c.updateIf(func(s *state) (bool, error) {
		kept := s.Panes[:0:0]
		for _, p := range s.Panes {
			if alive(p.PID) {
				kept = append(kept, p)
				trimLog(c.logPath(p.ID))
				continue
			}
			c.removeFiles(p.ID)
		}
		changed := len(kept) != len(s.Panes)
		s.Panes = kept
		snap = s.snapshot(c.home)
		return changed, nil
	})
	return snap, err
}

func (s *state) snapshot(defaultHome string) multiplexer.Snapshot {
	home := s.homeName(defaultHome)
	snap := multiplexer.Snapshot{
		Tabs:  []multiplexer.TabInfo{{TabID: homeTabID, Name: home, Position: 0, Active: true}},
		Panes: []multiplexer.PaneInfo{{PaneID: HomePaneID, TabID: homeTabID, TabName: home, HomeName: home, IsWorkerCandidate: true}},
	}
	for i, t := range s.Tabs {
		snap.Tabs = append(snap.Tabs, multiplexer.TabInfo{TabID: multiplexer.TabID(t.ID), Name: t.Name, Position: int64(i + 1)})
	}
	for _, p := range s.Panes {
		name := ""
		if i, ok := s.tab(p.TabID); ok {
			name = s.Tabs[i].Name
		}
		snap.Panes = append(snap.Panes, multiplexer.PaneInfo{
			PaneID: p.ID, Title: p.Title, TabID: multiplexer.TabID(p.TabID), TabName: name, HomeName: name, IsWorkerCandidate: true,
		})
	}
	return snap
}

func (c *Client) removeFiles(id string) {
	_ = os.Remove(c.logPath(id))
	_ = os.Remove(c.fifoPath(id))
}

// trimLog drops the oldest half of a log larger than LogCap. Best effort.
func trimLog(path string) {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= LogCap {
		return
	}
	tail, err := readTail(path, LogCap/2)
	if err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	if f.Truncate(0) == nil {
		_, _ = f.WriteString(tail)
	}
}

// readTail is the last n bytes of the file at path, from the first complete
// UTF-8 character.
func readTail(path string, n int64) (string, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	offset := max(info.Size()-n, 0)
	buf := make([]byte, info.Size()-offset)
	read, err := f.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return "", err
	}
	buf = buf[:read]
	for len(buf) > 0 && offset > 0 && !utf8.RuneStart(buf[0]) {
		buf = buf[1:]
	}
	return string(buf), nil
}

// DumpScreen is the last DumpTail bytes of the pane's log. A pane the client
// does not hold, or one with no output yet, yields ("", nil).
func (c *Client) DumpScreen(paneID string) (string, error) {
	if !paneIDPattern.MatchString(paneID) {
		return "", nil
	}
	s, err := c.load()
	if err != nil {
		return "", err
	}
	if _, ok := s.pane(paneID); !ok {
		return "", nil
	}
	trimLog(c.logPath(paneID))
	text, err := readTail(c.logPath(paneID), DumpTail)
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", errs.Wrap(errs.KindScheduler, err, "headless pane %s log", paneID)
	}
	return text, nil
}

// NewGroup always refuses: there are no groups, and it must not be called for
// an ungrouped layout.
func (c *Client) NewGroup(_, _ string) (multiplexer.GroupID, error) {
	return "", errs.Schedulerf("headless has no workspaces; NewGroup must not be called for an ungrouped layout")
}

// NewTab records a tab named name; group and cwd are ignored.
func (c *Client) NewTab(_ multiplexer.GroupID, name, _ string) (multiplexer.TabID, error) {
	var id string
	err := c.update(func(s *state) error {
		id = s.allocate("t")
		s.Tabs = append(s.Tabs, tabRec{ID: id, Name: term.ScrubName(name)})
		return nil
	})
	return multiplexer.TabID(id), err
}

// NewPane starts argv, detached in its own session, as a pane of tabID. Its
// stdout and stderr go to the pane's log and its stdin is the pane's FIFO.
// closeOnExit makes no difference: a pane whose process has exited is dropped
// from the next Snapshot either way.
func (c *Client) NewPane(tabID multiplexer.TabID, name string, argv []string, cwd string, closeOnExit bool) (string, error) {
	if len(argv) == 0 || argv[0] == "" {
		return "", errs.Schedulerf("headless NewPane needs a command to run")
	}
	var id string
	err := c.update(func(s *state) error {
		if _, ok := s.tab(string(tabID)); !ok {
			return errs.Schedulerf("tab %q is not in this headless session", tabID)
		}
		id = s.allocate("p")
		pid, err := c.start(id, argv, cwd)
		if err != nil {
			return err
		}
		s.Panes = append(s.Panes, paneRec{
			ID: id, TabID: string(tabID), Title: term.ScrubName(name), PID: pid, Argv: argv, Cwd: cwd,
			CloseOnExit: closeOnExit, StartedAt: time.Now().Unix(),
		})
		return nil
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// start launches argv as pane id and returns its pid. It makes the pane's log
// and FIFO, and removes them again when the process does not start.
func (c *Client) start(id string, argv []string, cwd string) (pid int, err error) {
	fifo := c.fifoPath(id)
	c.removeFiles(id) // a leftover of a state file that was deleted under a running fleet
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		return 0, errs.Wrap(errs.KindScheduler, err, "headless pane %s stdin", id)
	}
	defer func() {
		if err != nil {
			c.removeFiles(id)
		}
	}()
	// RDWR keeps the FIFO from blocking on open and from ever reading EOF.
	in, err := os.OpenFile(fifo, os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return 0, errs.Wrap(errs.KindScheduler, err, "headless pane %s stdin", id)
	}
	defer func() { _ = in.Close() }()
	log, err := os.OpenFile(c.logPath(id), os.O_WRONLY|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return 0, errs.Wrap(errs.KindScheduler, err, "headless pane %s log", id)
	}
	defer func() { _ = log.Close() }()

	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = cwd
	cmd.Stdin, cmd.Stdout, cmd.Stderr = in, log, log
	cmd.Env = append(os.Environ(), EnvPaneID+"="+id, EnvStateDir+"="+c.stateDir)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, errs.Wrap(errs.KindScheduler, err, "headless pane %s: start %q", id, term.Head(term.ScrubName(argv[0]), 200))
	}
	// Reap the child if it exits while this process lives, so it is never a zombie that still answers signal 0.
	go func() { _ = cmd.Wait() }()
	return cmd.Process.Pid, nil
}

// RenamePane retitles a pane. The home pane has no title of its own: that is a no-op.
func (c *Client) RenamePane(paneID, name string) error {
	if paneID == HomePaneID {
		return nil
	}
	return c.update(func(s *state) error {
		i, ok := s.pane(paneID)
		if !ok {
			return errs.Schedulerf("pane %q is not in this headless session", paneID)
		}
		s.Panes[i].Title = term.ScrubName(name)
		return nil
	})
}

// RenameTab renames a tab; the home tab's name is the home name.
func (c *Client) RenameTab(tabID multiplexer.TabID, name string) error {
	name = term.ScrubName(name)
	return c.update(func(s *state) error {
		if string(tabID) == homeTabID {
			s.HomeName = name
			return nil
		}
		i, ok := s.tab(string(tabID))
		if !ok {
			return errs.Schedulerf("tab %q is not in this headless session", tabID)
		}
		s.Tabs[i].Name = name
		return nil
	})
}

// RenameHome renames the home pane's tab. A pane other than the home pane is refused.
func (c *Client) RenameHome(paneID, name string) error {
	if paneID != HomePaneID {
		return errs.Schedulerf("home pane %s is not in this headless session", paneID)
	}
	return c.RenameTab(homeTabID, name)
}

// FocusPane does nothing: there is no terminal to focus in.
func (c *Client) FocusPane(string) error { return nil }

// WriteChars writes text and a newline to the pane's stdin FIFO. A pane that
// is gone, or alive but not reading for writeWait, is an error.
func (c *Client) WriteChars(paneID, text string) error {
	if !paneIDPattern.MatchString(paneID) {
		return errs.Schedulerf("headless pane %q takes no input", paneID)
	}
	s, err := c.load()
	if err != nil {
		return err
	}
	i, ok := s.pane(paneID)
	if !ok || !alive(s.Panes[i].PID) {
		return errs.Schedulerf("headless pane %s is gone", paneID)
	}
	f, err := os.OpenFile(c.fifoPath(paneID), os.O_WRONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return errs.Wrap(errs.KindScheduler, err, "headless pane %s stdin", paneID)
	}
	defer func() { _ = f.Close() }()
	_ = f.SetWriteDeadline(time.Now().Add(writeWait))
	if _, err := f.WriteString(text + "\n"); err != nil {
		return errs.Wrap(errs.KindScheduler, err, "headless pane %s stdin", paneID)
	}
	return nil
}

// ClosePane sends SIGTERM to the pane's process group and gives it closeGrace
// to exit; a pane still alive after that stays listed until a Snapshot finds
// it dead. A pane that is already gone is success, the home pane is refused,
// and restoreFocusTo is ignored.
func (c *Client) ClosePane(paneID, _ string) error {
	if paneID == HomePaneID {
		return errs.Schedulerf("the headless home pane is the scheduler itself and cannot be closed")
	}
	s, err := c.load()
	if err != nil {
		return err
	}
	i, ok := s.pane(paneID)
	if !ok {
		return nil
	}
	pid := s.Panes[i].PID
	if alive(pid) {
		if err := syscall.Kill(-pid, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
			return errs.Wrap(errs.KindScheduler, err, "headless pane %s: SIGTERM", paneID)
		}
		for waited := time.Duration(0); alive(pid) && waited < closeGrace; waited += closePoll {
			time.Sleep(closePoll)
		}
	}
	if alive(pid) {
		return nil
	}
	return c.update(func(s *state) error {
		if i, ok := s.pane(paneID); ok && s.Panes[i].PID == pid {
			s.Panes = append(s.Panes[:i], s.Panes[i+1:]...)
			c.removeFiles(paneID)
		}
		return nil
	})
}

// ServerInstance is empty: headless has no server the scheduler binds proof to.
func (c *Client) ServerInstance(bool) (string, error) { return "", nil }
