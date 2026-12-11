// Package tmux is the scheduler's tmux control surface: a CLI that implements
// multiplexer.Client by running the tmux executable (looked up on PATH)
// through a process.Runner.
//
// # Windows, not tabs
//
// A tmux window is a shachar tab and a tmux pane is a shachar pane. Window ids
// ("@3") and pane ids ("%12") are unique for the life of the tmux server, so
// they are the TabID and the pane id as they stand. There are no groups: the
// layout is ungrouped, workersPerTab workers share one "<base>-slaves-N" window,
// and a window goes with its last pane (tmux's default, remain-on-exit off).
//
// # State kept in tmux itself
//
// Every fact the scheduler needs after a restart lives in tmux pane options,
// never in a file or in memory, so a restarted scheduler rebuilds its view
// from `tmux list-panes` alone:
//
//   - @shachar_title: the pane title NewPane and RenamePane set. Snapshot reports it
//     as PaneInfo.Title, falling back to the pane's own title. A program that
//     rewrites the terminal title (OSC 0/2) cannot disturb it.
//   - @shachar_fresh: "1" on the root pane NewTab leaves in a new window. That
//     pane runs an idle placeholder and holds no worker, so Snapshot reports it
//     with IsWorkerCandidate=false; the next NewPane into the window claims it
//     (respawn-pane) instead of splitting.
//
// # Launching
//
// A worker's argv is exec'd by tmux, never typed into a shell: with more than
// one word tmux execs it directly, and a lone word is wrapped as
// `env -- word` because tmux would otherwise hand a single word to a shell.
// Layout().TypesLaunchIntoShell is therefore false.
//
// # Scope
//
// A client bound to a session (--session) sees and creates windows only in
// that session. An unbound client scopes itself to the session of its home pane
// ($TMUX_PANE) and, with no home pane, to every session on the server.
//
// Errors carry errs.KindScheduler.
package tmux

import (
	"strconv"
	"strings"
	"sync"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/term"
)

const (
	// Bin is the tmux executable, looked up on PATH.
	Bin = "tmux"

	// EnvInside is set by tmux in every pane; its presence means "inside".
	EnvInside = multiplexer.EnvTmuxInside
	// EnvPane is set by tmux in every pane; its value is the pane's id.
	EnvPane = "TMUX_PANE"
)

// The pane options this package reads and writes (see the package doc).
const (
	optTitle = "@shachar_title"
	optFresh = "@shachar_fresh"
)

// idlePlaceholder is what a fresh root pane runs until NewPane claims it. It
// writes nothing, so it cannot retitle the pane or fill its screen.
var idlePlaceholder = []string{"tail", "-f", "/dev/null"}

// fieldSep separates the fields of a -F format. It is the ASCII unit
// separator: tmux cannot print NUL, and no id, name or title scrubbed by
// term.ScrubName carries a control character.
const fieldSep = "\x1f"

// escapedFieldSep is how tmux may print fieldSep when it escapes control
// characters in command output.
const escapedFieldSep = `\037`

var _ multiplexer.Client = (*CLI)(nil)

// CLI drives the tmux executable.
type CLI struct {
	runner        process.Runner
	session       string
	env           map[string]string
	workersPerTab int

	// mu guards instance. It is never held across a runner call.
	mu sync.Mutex
	// instance is the last successful ServerInstance answer, served to a
	// later ServerInstance(true).
	instance string
}

// NewCLI builds a client over a Runner. A nil runner means process.Default.
// session, when non-empty, binds the client to that tmux session. env is this
// process's environment: it is read for EnvInside and EnvPane, never handed to
// a child (tmux inherits the process environment), and a nil env reads as
// empty. workersPerTab is reported by Layout as given.
func NewCLI(runner process.Runner, session string, env map[string]string, workersPerTab int) *CLI {
	if runner == nil {
		runner = process.Default
	}
	if env == nil {
		env = map[string]string{}
	}
	return &CLI{runner: runner, session: session, env: env, workersPerTab: workersPerTab}
}

// Endpoint names the tmux server a client built over env drives: "tmux:" + the
// server socket path $TMUX names, or "tmux:default" without one.
func Endpoint(env map[string]string) string {
	if socket := socketOf(env[EnvInside]); socket != "" {
		return "tmux:" + socket
	}
	return "tmux:default"
}

// socketOf is the socket path in a $TMUX value, "<socket>,<server pid>,<session>".
// The path may itself contain commas, so only the last two fields are cut.
func socketOf(tmuxEnv string) string {
	for range 2 {
		i := strings.LastIndexByte(tmuxEnv, ',')
		if i < 0 {
			break
		}
		tmuxEnv = tmuxEnv[:i]
	}
	return tmuxEnv
}

// Inside reports whether EnvInside is present (presence, not value).
func (c *CLI) Inside() bool {
	_, ok := c.env[EnvInside]
	return ok
}

// RequireInside refuses to run outside a tmux pane.
func (c *CLI) RequireInside() error {
	if c.Inside() {
		return nil
	}
	return errs.Schedulerf("not running inside tmux — %s is unset; "+
		"start the scheduler from a tmux pane or pass --multiplexer zellij", EnvInside)
}

// HomePaneID is EnvPane: the id of the pane this process runs in. Unset or
// empty is refused.
func (c *CLI) HomePaneID() (string, error) {
	if id := c.env[EnvPane]; id != "" {
		return id, nil
	}
	return "", errs.Schedulerf("%s is unset; cannot identify the home tmux pane", EnvPane)
}

// PaneIDFromEnv is env[EnvPane] when env names the same tmux server socket as
// this client's own environment, else "". Pane ids are per server, so a pane
// of another server is not ours. It reads no other variable.
func (c *CLI) PaneIDFromEnv(env map[string]string) string {
	if socketOf(env[EnvInside]) != socketOf(c.env[EnvInside]) {
		return ""
	}
	return env[EnvPane]
}

// Layout is tmux's shape: ungrouped, workersPerTab workers per window, a
// window goes with its last pane, and argv is exec'd rather than typed.
func (c *CLI) Layout() multiplexer.Layout {
	return multiplexer.Layout{
		Grouped: false, WorkersPerTab: c.workersPerTab, TabsCloseWithLastWorker: true, TypesLaunchIntoShell: false,
	}
}

// result is one tmux invocation's outcome, never an error for a non-zero exit.
type result struct {
	stdout, stderr string
	code           int
}

func (r result) ok() bool { return r.code == 0 }

// gone reports a failure that names a pane, window or session tmux does not have.
func (r result) gone() bool {
	return !r.ok() && (strings.Contains(r.stderr, "can't find") || strings.Contains(r.stderr, "no server running"))
}

// exec runs one tmux command. Only a failure to run tmux at all is an error;
// a non-zero exit is reported in the result for the caller to judge.
func (c *CLI) exec(args ...string) (result, error) {
	argv := append([]string{Bin}, args...)
	res, err := c.runner.Run(argv, process.Options{NoCheck: true})
	if err != nil {
		return result{}, errs.Wrap(errs.KindScheduler, err, "tmux %s", args[0])
	}
	return result{stdout: res.Stdout, stderr: res.Stderr, code: res.ReturnCode}, nil
}

// run is exec for a command that must succeed.
func (c *CLI) run(args ...string) (string, error) {
	res, err := c.exec(args...)
	if err != nil {
		return "", err
	}
	if !res.ok() {
		return "", failure(args[0], res)
	}
	return res.stdout, nil
}

// failure is the error for a tmux command that exited non-zero.
func failure(verb string, res result) error {
	detail := term.Head(term.ScrubName(strings.TrimSpace(res.stderr)), 200)
	return errs.Schedulerf("tmux %s exited %d: %s", verb, res.code, detail)
}

// sessionTarget is the -t value naming the bound session, "" when unbound.
// The "=" makes the match exact and the trailing ":" makes it a session.
func (c *CLI) sessionTarget() string {
	if c.session == "" {
		return ""
	}
	return "=" + c.session + ":"
}

// snapPane is one list-panes row.
type snapPane struct {
	paneID, windowID, windowName string
	windowIndex                  int64
	windowActive                 bool
	sessionID, sessionName       string
	title                        string
	fresh                        bool
}

const snapshotFormat = "#{pane_id}" + fieldSep + "#{window_id}" + fieldSep + "#{window_name}" + fieldSep +
	"#{window_index}" + fieldSep + "#{window_active}" + fieldSep + "#{session_id}" + fieldSep +
	"#{session_name}" + fieldSep + "#{" + optFresh + "}" + fieldSep + "#{" + optTitle + "}" + fieldSep + "#{pane_title}"

// splitFields cuts one list-panes row into n fields at fieldSep, whether tmux
// printed the separator raw or escaped; the last field keeps any further
// separators. A tmux-escaped backslash ("\\") is one backslash.
func splitFields(line string, n int) []string {
	var fields []string
	var cur strings.Builder
	for i := 0; i < len(line); {
		switch {
		case len(fields) < n-1 && strings.HasPrefix(line[i:], fieldSep):
			fields = append(fields, cur.String())
			cur.Reset()
			i += len(fieldSep)
		case len(fields) < n-1 && strings.HasPrefix(line[i:], escapedFieldSep):
			fields = append(fields, cur.String())
			cur.Reset()
			i += len(escapedFieldSep)
		case strings.HasPrefix(line[i:], `\\`):
			cur.WriteByte('\\')
			i += 2
		default:
			cur.WriteByte(line[i])
			i++
		}
	}
	return append(fields, cur.String())
}

// listPanes reads every pane tmux reports for args (list-panes' target flags).
func (c *CLI) listPanes(args ...string) ([]snapPane, error) {
	out, err := c.run(append([]string{"list-panes"}, append(args, "-F", snapshotFormat)...)...)
	if err != nil {
		return nil, err
	}
	var panes []snapPane
	for line := range strings.SplitSeq(out, "\n") {
		if line == "" {
			continue
		}
		f := splitFields(line, 10)
		if len(f) != 10 || !strings.HasPrefix(f[0], "%") || !strings.HasPrefix(f[1], "@") {
			return nil, errs.Schedulerf("tmux list-panes: unreadable row %q", term.Head(term.ScrubName(line), 200))
		}
		index, err := strconv.ParseInt(f[3], 10, 64)
		if err != nil {
			return nil, errs.Schedulerf("tmux list-panes: window index %q of pane %s is not a number", f[3], f[0])
		}
		title := f[8]
		if title == "" {
			title = f[9]
		}
		panes = append(panes, snapPane{
			paneID: f[0], windowID: f[1], windowName: f[2], windowIndex: index, windowActive: f[4] == "1",
			sessionID: f[5], sessionName: f[6], fresh: f[7] == "1", title: title,
		})
	}
	return panes, nil
}

// scoped is every pane of the sessions this client works in (see the package doc).
func (c *CLI) scoped() ([]snapPane, error) {
	all, err := c.listPanes("-a")
	if err != nil {
		return nil, err
	}
	home := c.env[EnvPane]
	var out []snapPane
	for _, p := range all {
		switch {
		case c.session != "":
			if p.sessionName == c.session {
				out = append(out, p)
			}
		case home != "":
			if homeSession, ok := sessionOf(all, home); !ok || p.sessionID == homeSession {
				out = append(out, p)
			}
		default:
			out = append(out, p)
		}
	}
	return out, nil
}

// sessionOf is the session id of pane paneID among panes.
func sessionOf(panes []snapPane, paneID string) (string, bool) {
	for _, p := range panes {
		if p.paneID == paneID {
			return p.sessionID, true
		}
	}
	return "", false
}

// Snapshot lists the panes and windows of this client's scope. Every pane and
// tab is ungrouped, and HomeName is the window name.
func (c *CLI) Snapshot() (multiplexer.Snapshot, error) {
	panes, err := c.scoped()
	if err != nil {
		return multiplexer.Snapshot{}, err
	}
	s := multiplexer.Snapshot{}
	seen := map[string]bool{}
	for _, p := range panes {
		s.Panes = append(s.Panes, multiplexer.PaneInfo{
			PaneID: p.paneID, Title: p.title, TabID: multiplexer.TabID(p.windowID), TabName: p.windowName,
			HomeName: p.windowName, IsWorkerCandidate: !p.fresh,
		})
		if !seen[p.windowID] {
			seen[p.windowID] = true
			s.Tabs = append(s.Tabs, multiplexer.TabInfo{
				TabID: multiplexer.TabID(p.windowID), Name: p.windowName, Position: p.windowIndex, Active: p.windowActive,
			})
		}
	}
	return s, nil
}

// DumpScreen returns the visible text of a pane (`capture-pane -p`). A pane
// that is gone yields ("", nil).
func (c *CLI) DumpScreen(paneID string) (string, error) {
	if err := requirePaneID(paneID); err != nil {
		return "", err
	}
	res, err := c.exec("capture-pane", "-p", "-t", paneID)
	if err != nil {
		return "", err
	}
	if res.gone() {
		return "", nil
	}
	if !res.ok() {
		return "", failure("capture-pane", res)
	}
	return res.stdout, nil
}

// NewGroup always refuses: tmux has no workspaces, and it must not be called
// for an ungrouped layout.
func (c *CLI) NewGroup(_, _ string) (multiplexer.GroupID, error) {
	return "", errs.Schedulerf("tmux has no workspaces; NewGroup must not be called for an ungrouped layout")
}

// NewTab creates a window named name, in the bound session when there is one;
// group is ignored. The window's root pane runs an idle placeholder and is
// marked fresh for the next NewPane to claim.
func (c *CLI) NewTab(_ multiplexer.GroupID, name, cwd string) (multiplexer.TabID, error) {
	args := []string{"new-window", "-d", "-P", "-F", "#{window_id} #{pane_id}"}
	if target := c.sessionTarget(); target != "" {
		args = append(args, "-t", target)
	}
	args = append(args, "-n", term.ScrubName(name))
	if cwd != "" {
		args = append(args, "-c", cwd)
	}
	out, err := c.run(append(args, idlePlaceholder...)...)
	if err != nil {
		return "", err
	}
	ids := strings.Fields(out)
	if len(ids) != 2 || requireWindowID(multiplexer.TabID(ids[0])) != nil || requirePaneID(ids[1]) != nil {
		return "", errs.Schedulerf("tmux new-window printed %q, want a window id and a pane id", term.Head(term.ScrubName(out), 200))
	}
	if _, err := c.run("set-option", "-p", "-t", ids[1], optFresh, "1"); err != nil {
		// An unmarked placeholder would be mistaken for a worker: take the window down again.
		_, _ = c.exec("kill-window", "-t", ids[0])
		return "", err
	}
	return multiplexer.TabID(ids[0]), nil
}

// NewPane starts argv in a pane of tabID and returns the pane id. The tab's
// fresh root pane is claimed when it has one (respawn-pane); otherwise the
// tab is split. closeOnExit false keeps the pane, dead, after argv exits.
func (c *CLI) NewPane(tabID multiplexer.TabID, name string, argv []string, cwd string, closeOnExit bool) (string, error) {
	if err := requireWindowID(tabID); err != nil {
		return "", err
	}
	if len(argv) == 0 || argv[0] == "" {
		return "", errs.Schedulerf("tmux NewPane needs a command to run")
	}
	panes, err := c.listPanes("-t", string(tabID))
	if err != nil {
		return "", err
	}
	exit := "off"
	if !closeOnExit {
		exit = "on"
	}
	cmd := execArgv(argv)
	var paneID string
	if fresh, ok := freshRoot(panes); ok {
		paneID = fresh
		if _, err := c.run("set-option", "-p", "-t", paneID, "remain-on-exit", exit); err != nil {
			return "", err
		}
		args := []string{"respawn-pane", "-k", "-t", paneID}
		if cwd != "" {
			args = append(args, "-c", cwd)
		}
		if _, err := c.run(append(args, cmd...)...); err != nil {
			return "", err
		}
	} else {
		args := []string{"split-window", "-d", "-P", "-F", "#{pane_id}", "-t", string(tabID)}
		if cwd != "" {
			args = append(args, "-c", cwd)
		}
		out, err := c.run(append(args, cmd...)...)
		if err != nil {
			return "", err
		}
		paneID = strings.TrimSpace(out)
		if err := requirePaneID(paneID); err != nil {
			return "", errs.Schedulerf("tmux split-window printed %q, want a pane id", term.Head(term.ScrubName(out), 200))
		}
		// Best effort, and racy only for a command that exits at once: the
		// split has no way to carry the option in.
		_, _ = c.exec("set-option", "-p", "-t", paneID, "remain-on-exit", exit)
		_, _ = c.exec("select-layout", "-t", string(tabID), "tiled")
	}
	if err := c.label(paneID, name); err != nil {
		// A running pane that is unmarked or untitled would be invisible to the scheduler: take it down.
		_, _ = c.exec("kill-pane", "-t", paneID)
		return "", err
	}
	return paneID, nil
}

// label gives a pane its title and clears its fresh mark, so it reads as a worker.
func (c *CLI) label(paneID, name string) error {
	if err := c.RenamePane(paneID, name); err != nil {
		return err
	}
	_, err := c.exec("set-option", "-p", "-u", "-t", paneID, optFresh)
	return err
}

// freshRoot is the pane NewTab left unclaimed in a window.
func freshRoot(panes []snapPane) (string, bool) {
	for _, p := range panes {
		if p.fresh {
			return p.paneID, true
		}
	}
	return "", false
}

// execArgv is the words after the command's flags in new-window, split-window
// and respawn-pane. tmux execs several words directly but hands a lone word to
// a shell, so a lone word is wrapped to keep it one program name.
func execArgv(argv []string) []string {
	if len(argv) == 1 {
		return []string{"env", "--", argv[0]}
	}
	return argv
}

// RenamePane retitles a pane. The title is kept in a pane option the running
// program cannot overwrite, and mirrored to the terminal title.
func (c *CLI) RenamePane(paneID, name string) error {
	if err := requirePaneID(paneID); err != nil {
		return err
	}
	name = term.ScrubName(name)
	if _, err := c.run("set-option", "-p", "-t", paneID, optTitle, "--", name); err != nil {
		return err
	}
	_, err := c.run("select-pane", "-t", paneID, "-T", name)
	return err
}

// RenameTab renames a window.
func (c *CLI) RenameTab(tabID multiplexer.TabID, name string) error {
	if err := requireWindowID(tabID); err != nil {
		return err
	}
	_, err := c.run("rename-window", "-t", string(tabID), "--", term.ScrubName(name))
	return err
}

// RenameHome renames the window of the home pane, since on tmux the home name
// derives from the window. A pane this client's scope does not hold is refused.
func (c *CLI) RenameHome(paneID, name string) error {
	snapshot, err := c.Snapshot()
	if err != nil {
		return err
	}
	pane, ok := snapshot.Pane(paneID)
	if !ok {
		return errs.Schedulerf("home pane %s is not in this tmux session", paneID)
	}
	return c.RenameTab(pane.TabID, name)
}

// FocusPane selects a pane and its window.
func (c *CLI) FocusPane(paneID string) error {
	if err := requirePaneID(paneID); err != nil {
		return err
	}
	if _, err := c.run("select-window", "-t", paneID); err != nil {
		return err
	}
	_, err := c.run("select-pane", "-t", paneID)
	return err
}

// WriteChars types text into a pane literally and presses Enter.
func (c *CLI) WriteChars(paneID, text string) error {
	if err := requirePaneID(paneID); err != nil {
		return err
	}
	if _, err := c.run("send-keys", "-t", paneID, "-l", "--", text); err != nil {
		return err
	}
	_, err := c.run("send-keys", "-t", paneID, "Enter")
	return err
}

// ClosePane kills a pane; one that is already gone is success.
// restoreFocusTo is ignored.
func (c *CLI) ClosePane(paneID, _ string) error {
	if err := requirePaneID(paneID); err != nil {
		return err
	}
	res, err := c.exec("kill-pane", "-t", paneID)
	if err != nil {
		return err
	}
	if res.ok() || res.gone() {
		return nil
	}
	return failure("kill-pane", res)
}

// ServerInstance is the pid of the tmux server (`display-message -p
// '#{pid}'`): a server restarted under the same socket has another pid. With
// reuse it answers from the last successful call when there was one. A failed
// command or unreadable output is an error, never ("", nil).
func (c *CLI) ServerInstance(reuse bool) (string, error) {
	c.mu.Lock()
	cached := c.instance
	c.mu.Unlock()
	if reuse && cached != "" {
		return cached, nil
	}
	out, err := c.run("display-message", "-p", "#{pid}")
	if err != nil {
		return "", err
	}
	pid := strings.TrimSpace(out)
	if !isDigits(pid) {
		return "", errs.Schedulerf("tmux display-message printed %q, want the server pid", term.Head(term.ScrubName(out), 200))
	}
	c.mu.Lock()
	c.instance = pid
	c.mu.Unlock()
	return pid, nil
}

func requirePaneID(id string) error {
	if len(id) < 2 || id[0] != '%' || !isDigits(id[1:]) {
		return errs.Schedulerf("%q is not a tmux pane id", id)
	}
	return nil
}

func requireWindowID(id multiplexer.TabID) error {
	if len(id) < 2 || id[0] != '@' || !isDigits(string(id[1:])) {
		return errs.Schedulerf("%q is not a tmux window id", id)
	}
	return nil
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
