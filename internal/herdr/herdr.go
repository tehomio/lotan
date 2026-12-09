// Package herdr is the scheduler's herdr control surface: a CLI that
// implements multiplexer.Client by running the herdr binary through a
// process.Runner.
//
// # What was measured
//
// Every shape below was measured against herdr 0.9.5 on 2026-10-22, in an
// ISOLATED probe session (herdr --session shachar-probe-<pid>, with every
// HERDR_* variable unset, the server stopped and the session deleted
// afterwards), plus "herdr api schema --json". The operator's live session
// was never addressed. An agent's shell inherits HERDR_ENV and
// HERDR_SOCKET_PATH from the pane it runs in, so a bare herdr call from one
// mutates the LIVE fleet; this package's tests therefore run only against
// process.RecordingRunner, under a TestMain that unsets HERDR_* and points the
// socket at a path that does not exist. There is no herdr Fake: the neutral
// multiplexer.Fake is the double for callers.
//
//   - Every JSON verb prints {"id":"cli:<group>:<verb>","result":{...}} on
//     stdout and exits 0. Lists live under result.workspaces / result.tabs /
//     result.panes; workspace create answers result.{workspace,tab,root_pane},
//     tab create result.{tab,root_pane}, pane split result.pane.
//   - pane read --source visible prints PLAIN TEXT, not JSON; DumpScreen
//     returns it verbatim.
//   - A failed verb prints {"error":{"code":...,"message":...}} on STDERR and
//     exits 1. A usage error prints plain text on stderr and exits 2.
//   - Option values are SEPARATE WORDS. "--label -lead" is accepted, while
//     "--label=-lead2" is REJECTED (exit 2, unknown option). This is the
//     opposite of zellij's --name= spelling, which is why no argv here ever
//     uses --flag=value.
//   - There is NO "--" anywhere. herdr does not treat it as the end of
//     options: "tab rename T -- -x y" labels the tab "-- -x y". A positional
//     beginning with a hyphen is accepted as text ("pane rename P -x y"
//     labels the pane "-x y"), so names go in as plain positionals.
//   - pane run types its line into the pane's shell. It acknowledges
//     ADMISSION, not execution: exit 0 says the text was typed. With an
//     "exec " prefix the pane closes when the program exits, and a tab
//     closes with its last pane (Layout().TabsCloseWithLastWorker).
//   - workspace create and tab create both open a root pane in the cwd they
//     were given. That pane is FRESH: the next NewPane on its tab claims it
//     instead of splitting. A client built with a state dir also records it
//     on disk (see NewCLIWithState), so a restarted process can claim it
//     after re-verifying it; without one the record is in memory only. A
//     claimed pane's shell is NOT reliably in its tab's cwd (a startup file
//     may cd, and a missing dir becomes $HOME),
//     so whenever NewPane asks for a cwd the typed line is prefixed
//     "cd <cwd> && " (cwd single-quoted like argv), even when it equals the
//     tab's. A failed cd leaves the shell at its prompt, which the caller's
//     silent-pane check catches exactly as it catches a failed exec.
//   - "cd <cwd>" is only a plain directory change for an ABSOLUTE cwd: "-"
//     returns to $OLDPWD, "-P"/"-L" parse as options, and a relative path
//     consults CDPATH. So NewPane refuses a non-empty cwd that is not
//     absolute (multiplexer.LaunchSafe, which the scheduler also runs
//     before placement).
//   - A --cwd naming a directory that does not exist silently becomes $HOME.
//   - A pane's Title is its label ONLY. terminal_title and title are what
//     the program inside sets, and reading them would let a process print a
//     bead id and conjure a phantom run.
//   - HERDR_TAB_ID and HERDR_WORKSPACE_ID were observed holding a
//     placeholder ("w3:tX"); only HERDR_PANE_ID is trusted.
//   - A child herdr inherits this process's whole environment (run passes
//     zero-valued Options), HERDR_SOCKET_PATH, HERDR_ENV and HERDR_PANE_ID
//     included. Measured on 2026-10-24 with two isolated probe sessions A and
//     B: "--session A" reaches A even when HERDR_SOCKET_PATH names B's socket
//     or a path that does not exist, so --session wins and nothing is
//     scrubbed from the child's environment. Without --session,
//     HERDR_SOCKET_PATH decides.
//   - Pane ids are NOT unique across sessions: two fresh sessions each had
//     pane w1:p1 in workspace w1. An ambient HERDR_PANE_ID is only
//     meaningful in the session it came from.
//   - A pane of a NAMED session inherits HERDR_SESSION=<name> (with
//     HERDR_ENV, HERDR_PANE_ID, HERDR_TAB_ID, HERDR_WORKSPACE_ID,
//     HERDR_SOCKET_PATH and HERDR_BIN_PATH); a pane of the DEFAULT session
//     inherits no HERDR_SESSION. Measured on 2026-10-27 (tevel-mmt3jw.90);
//     PaneIDFromEnvInSession is built on it.
//
// # Error mapping
//
// A stderr JSON error with a code becomes errs.Herdrf("herdr <verb>:
// <message> (<code>)"), both strings scrubbed with term.ScrubName and capped
// at 200 code points, because herdr echoes caller-controlled text there.
// DumpScreen and ClosePane treat pane_not_found as success (the pane is
// already gone). Anything else that failed (plain-text stderr, exit 2, JSON
// without a code) becomes errs.Herdrf("%s", result.Describe()): ErrHerdr
// whose message is exactly the CommandResult's Describe text, as
// zellij.CLI.text does with errs.Zellijf. Nothing is wrapped, so the text
// is not doubled, and errors.As does not reach the *process.CommandFailed
// (zellij does not offer it either). Describe already names the argv, the
// exit code and the last stderr line, and the acceptance pins this text.
// Any other runner error is wrapped as "herdr <verb> failed: <cause>". The
// real runner (process.Default) reports a spawn failure or a timeout as a
// *process.CommandFailed (return code 127), so those take the Describe
// branch above.
//
// # The raise-point rule, field by field
//
// The shapes are pinned to 0.9.5. Where a later herdr omits, nulls or
// renames a field named here, this package REFUSES (ErrHerdr) when the field
// identifies a pane, tab or workspace, and DEFAULTS otherwise:
//
//   - REFUSE when absent, null or "": workspace_id in workspace records;
//     tab_id and workspace_id in tab records; pane_id, tab_id and
//     workspace_id in pane records; every id a creation response carries
//     and this package reads (workspace create: workspace.workspace_id,
//     tab.tab_id and root_pane.pane_id; tab create: tab.tab_id and
//     root_pane.pane_id; pane split: pane.pane_id);
//     the list key itself (workspaces, tabs, panes) when absent or null; a
//     top-level result that is absent or null. An id is returned as herdr
//     printed it and is never constructed.
//   - DEFAULT: label to "" (absent or null), number to 0, focused to false.
//     That includes a WORKSPACE label, even though it becomes HomeName and so
//     the fleet domain: an empty base is refused downstream by the scheduler
//     anchor, which owns that decision, and a missing label is not an
//     identity this package could guess.
//   - A field of the WRONG TYPE fails json.Unmarshal and is refused, as on
//     zellij. Unknown fields are ignored. Trailing data after the JSON value
//     is refused (json.Unmarshal, never json.Decoder).
//
// # WriteChars must never carry tracker text
//
// WriteChars types into a pane's shell. If a worker's exec failed, the pane
// is an interactive shell, and text typed there RUNS. Callers must only ever
// send fixed, scheduler-authored text through it.
package herdr

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/term"
)

const (
	// Bin is the herdr executable.
	Bin = "herdr"
	// EnvInside is set (possibly empty) in every herdr pane.
	EnvInside = "HERDR_ENV"
	// EnvPaneID is the id of the pane a process runs in.
	EnvPaneID = "HERDR_PANE_ID"
	// EnvSession names the herdr session when one is not given.
	EnvSession = "HERDR_SESSION"
	// EnvSocketPath is the herdr server socket a pane's processes inherit; the herdr binary reads it.
	// shachar never passes it anywhere itself; it is only reported.
	EnvSocketPath = "HERDR_SOCKET_PATH"
)

// errorCap caps herdr-supplied text interpolated into an error, in code
// points.
const errorCap = 200

// codePaneNotFound is the herdr error code for a pane that is already gone.
const codePaneNotFound = "pane_not_found"

// maxTypedLine caps, in bytes, the command line NewPane types into a pane's
// shell with pane run. A fresh pane's tty may still be in canonical (line)
// mode while its shell starts, and Linux keeps only 4095 bytes of a line plus
// its newline, silently dropping the rest: a cut after a closing quote runs a
// valid but shorter command, and a cut inside a quote leaves the shell
// waiting for more input. The cap leaves headroom below that limit.
const maxTypedLine = 4000

var _ multiplexer.Client = (*CLI)(nil)

// CLI drives the herdr binary.
type CLI struct {
	runner        process.Runner
	env           map[string]string
	session       string
	workersPerTab int

	// store mirrors fresh on disk; nil when no state dir was given.
	store *freshStore

	// mu guards ONLY fresh and groupOf. It is never held across a runner
	// call or a store call.
	mu sync.Mutex
	// fresh maps a tab NewGroup or NewTab created to its root pane's id,
	// until NewPane claims it. With a state dir the record is mirrored in
	// the store. A record made by an earlier process is claimed only after
	// a fresh "pane list" shows that pane still label-less in the same tab
	// and workspace of the same server ("session:<name>" or
	// "socket:<HERDR_SOCKET_PATH>") and the record is younger than
	// FreshRootMaxAge; otherwise it is dropped and NewPane splits. Without
	// a state dir a restart loses the record, and the root pane is split
	// beside. A label-less pane this fleet did not record is
	// never claimed or closed: herdr reports nothing about who opened a
	// pane, and it may be a person's shell or the home pane.
	fresh map[multiplexer.TabID]string
	// groupOf maps a tab to its workspace, filled by NewGroup, NewTab and
	// every Snapshot. Ids are never parsed to find it.
	groupOf map[multiplexer.TabID]multiplexer.GroupID

	// instanceMu guards ONLY socket. It is never held across a runner call.
	instanceMu sync.Mutex
	// socket is the path the last fully successful resolve cached for a later
	// ServerInstance(true) call; every ServerInstance call clears it on entry.
	// "" otherwise. One slot: see ServerInstance on concurrent callers.
	socket string
}

// NewCLI builds a client over a Runner.
//
// The three "not given" spellings, mirroring zellij.NewCLI:
//
//   - a NIL runner means process.Default, the real exec;
//   - a NIL env means the PROCESS environment, parsed into a map. A NON-NIL
//     EMPTY map means an EMPTY environment, which is how a test proves the
//     outside-herdr refusal;
//   - an EMPTY session means "take it from env[EnvSession]"; when that is
//     empty too, no --session is passed. NewCLI does not validate that value;
//     the production builder (newMultiplexer in cmd/shachar) refuses one
//     that config.RequireSessionName rejects.
//
// workersPerTab is reported by Layout as given. env is read for EnvInside,
// EnvPaneID, EnvSession and (to key persisted records) EnvSocketPath; it never
// reaches a child's environment.
//
// The client is in-memory only: it keeps no state on disk. See
// NewCLIWithState for one that does.
func NewCLI(runner process.Runner, session string, env map[string]string, workersPerTab int) *CLI {
	return NewCLIWithState(runner, session, env, workersPerTab, "")
}

// NewCLIWithState is NewCLI plus persistence of the fresh root panes NewTab
// and NewGroup record. stateDir "" disables persistence; otherwise the
// records live in FreshStateFilename inside stateDir, guarded by
// FreshLockFilename. It does no IO itself; the files are created on first use.
func NewCLIWithState(runner process.Runner, session string, env map[string]string, workersPerTab int, stateDir string) *CLI {
	if runner == nil {
		runner = process.Default
	}
	if env == nil {
		env = environMap()
	}
	return &CLI{
		runner:        runner,
		env:           env,
		session:       resolveSession(session, env),
		workersPerTab: workersPerTab,
		store:         newFreshStore(stateDir),
		fresh:         make(map[multiplexer.TabID]string),
		groupOf:       make(map[multiplexer.TabID]multiplexer.GroupID),
	}
}

// resolveSession is the session NewCLI addresses: the given one, else
// env[EnvSession].
func resolveSession(session string, env map[string]string) string {
	if session == "" {
		return env[EnvSession]
	}
	return session
}

// Endpoint names the herdr server a CLI built by NewCLI with the same session
// and env addresses, so the scheduler can bind journalled workspace proof to
// it: "session:" + the resolved session (session, else env[EnvSession]) when
// that is non-empty, because --session wins over the socket; otherwise
// "socket:" + env[EnvSocketPath] ("socket:" alone means herdr's default
// socket). Opaque; compared only for equality. A nil env is read as empty,
// never as the process environment.
func Endpoint(session string, env map[string]string) string {
	if resolved := resolveSession(session, env); resolved != "" {
		return "session:" + resolved
	}
	return "socket:" + env[EnvSocketPath]
}

// serverKey identifies the herdr server for persisted records. It is
// Endpoint for this client's resolved session and env, so a fresh-root record
// and journalled workspace proof name the same server the same way.
func (c *CLI) serverKey() string {
	return Endpoint(c.session, c.env)
}

// environMap parses os.Environ into a map, splitting each entry at its FIRST
// "=" so a value containing one survives.
func environMap() map[string]string {
	out := make(map[string]string)
	for _, entry := range os.Environ() {
		if key, value, ok := strings.Cut(entry, "="); ok {
			out[key] = value
		}
	}
	return out
}

// Inside reports whether EnvInside is PRESENT in the environment (presence,
// not truthiness: HERDR_ENV="" still counts).
func (c *CLI) Inside() bool {
	_, ok := c.env[EnvInside]
	return ok
}

// RequireInside refuses to run outside herdr, with the explanation.
func (c *CLI) RequireInside() error {
	if c.Inside() {
		return nil
	}
	return errs.Herdrf("not running inside a herdr pane — HERDR_ENV is unset; " +
		"start the scheduler from a herdr pane or pass --multiplexer zellij")
}

// PaneIDFromEnv is EnvPaneID, verbatim, or "" when unset. No other variable
// is read, so it does no session check: it is for this process's OWN
// environment (HomePaneID). Another process's environment goes through
// PaneIDFromEnvInSession, which the CLI method uses.
func PaneIDFromEnv(env map[string]string) string { return env[EnvPaneID] }

// PaneIDFromEnvInSession is PaneIDFromEnv for an environment that belongs to
// session: "" unless env[EnvSession] equals session exactly. Measured on herdr
// 0.9.5 in an isolated probe (tevel-mmt3jw.90): a pane of a NAMED session
// inherits HERDR_SESSION=<name>, and a pane of the DEFAULT session inherits no
// HERDR_SESSION. Pane ids are not unique across sessions, so a HERDR_PANE_ID
// from another session names a different pane that merely shares the id.
//
// Unlike zellij.PaneIDFromEnvInSession, an EMPTY session is a real binding
// here, not "unknown": a client that resolved no session addresses the
// default session, whose panes carry no HERDR_SESSION, so it matches exactly
// those. "default" is the name herdr session list shows for the default
// session; whether --session default addresses it was not measured. If it
// does, a client bound that way fails closed: the default session's panes
// carry no HERDR_SESSION, so none matches, and a wrapper is never
// signalled, only its pane closed.
func PaneIDFromEnvInSession(env map[string]string, session string) string {
	if env[EnvSession] != session {
		return ""
	}
	return PaneIDFromEnv(env)
}

// PaneIDFromEnv is the multiplexer.Client method: PaneIDFromEnvInSession
// against the session this client resolved.
func (c *CLI) PaneIDFromEnv(env map[string]string) string {
	return PaneIDFromEnvInSession(env, c.session)
}

// HomePaneID is EnvPaneID, verbatim. HERDR_TAB_ID and HERDR_WORKSPACE_ID are
// never read (see the package doc comment).
func (c *CLI) HomePaneID() (string, error) {
	id := PaneIDFromEnv(c.env)
	if id == "" {
		return "", errs.Herdrf("%s is unset; cannot identify the home pane", EnvPaneID)
	}
	return id, nil
}

// Layout is herdr's shape: grouped, workersPerTab panes per tab, a tab
// closes with its last pane, and a launch line is typed into a shell.
func (c *CLI) Layout() multiplexer.Layout {
	return multiplexer.Layout{
		Grouped: true, WorkersPerTab: c.workersPerTab, TabsCloseWithLastWorker: true, TypesLaunchIntoShell: true,
	}
}

// workspaceRecord, tabRecord and paneRecord are the wire shapes of list
// records. A null label decodes to "" (json leaves the string untouched).
type workspaceRecord struct {
	WorkspaceID string `json:"workspace_id"`
	Label       string `json:"label"`
	Number      int64  `json:"number"`
}

type tabRecord struct {
	TabID       string `json:"tab_id"`
	WorkspaceID string `json:"workspace_id"`
	Label       string `json:"label"`
	Number      int64  `json:"number"`
	Focused     bool   `json:"focused"`
}

type paneRecord struct {
	PaneID      string `json:"pane_id"`
	TabID       string `json:"tab_id"`
	WorkspaceID string `json:"workspace_id"`
	Label       string `json:"label"`
}

// Snapshot lists every workspace in ascending number order, then, per
// workspace, its tabs and its panes. That is 1+2N calls; a workspace closed
// between them fails the snapshot, and the caller's next tick retries.
//
// A label-less pane this client recorded as a fresh root (in memory, or on
// disk for this server with a matching tab and workspace) is reported with
// IsWorkerCandidate=false: it holds no worker and the next NewPane into its
// tab claims it. Snapshot reads the store but never writes it. A store read
// error is ignored on purpose: a tick must not fail over a local file, and
// the fallback counts the root as a slot, which is conservative.
func (c *CLI) Snapshot() (multiplexer.Snapshot, error) {
	workspaces, err := c.listWorkspaces()
	if err != nil {
		return multiplexer.Snapshot{}, err
	}

	var snap multiplexer.Snapshot
	homeNames := make(map[multiplexer.GroupID]string, len(workspaces))
	var panes []paneRecord
	for _, w := range workspaces {
		group := multiplexer.GroupID(w.WorkspaceID)
		homeNames[group] = w.Label
		snap.Groups = append(snap.Groups, multiplexer.GroupInfo{Group: group, Name: w.Label, Position: w.Number})

		tabs, err := c.listTabs(group)
		if err != nil {
			return multiplexer.Snapshot{}, err
		}
		for _, t := range tabs {
			snap.Tabs = append(snap.Tabs, multiplexer.TabInfo{
				TabID:    multiplexer.TabID(t.TabID),
				Name:     t.Label,
				Position: t.Number,
				Active:   t.Focused,
				Group:    multiplexer.GroupID(t.WorkspaceID),
			})
		}
		inGroup, err := c.listPanes(group)
		if err != nil {
			return multiplexer.Snapshot{}, err
		}
		panes = append(panes, inGroup...)
	}
	snap.Panes = paneInfos(panes, snap.Tabs, homeNames)

	c.markFreshRoots(snap.Panes)

	c.mu.Lock()
	for _, t := range snap.Tabs {
		c.groupOf[t.TabID] = t.Group
	}
	c.mu.Unlock()
	return snap, nil
}

// paneInfos assembles the snapshot's panes, naming each pane's tab from tabs
// and its home from homeNames (keyed by workspace). Every pane is reported as
// a worker candidate here; Snapshot then clears it for recorded fresh roots.
func paneInfos(panes []paneRecord, tabs []multiplexer.TabInfo, homeNames map[multiplexer.GroupID]string) []multiplexer.PaneInfo {
	tabNames := make(map[multiplexer.TabID]string, len(tabs))
	for _, t := range tabs {
		tabNames[t.TabID] = t.Name
	}
	var out []multiplexer.PaneInfo
	for _, p := range panes {
		tab := multiplexer.TabID(p.TabID)
		group := multiplexer.GroupID(p.WorkspaceID)
		out = append(out, multiplexer.PaneInfo{
			PaneID:            p.PaneID,
			Title:             p.Label,
			TabID:             tab,
			TabName:           tabNames[tab],
			Group:             group,
			HomeName:          homeNames[group],
			IsWorkerCandidate: true,
		})
	}
	return out
}

// listWorkspaces is "workspace list", refusing a record without an id, sorted
// stably by ascending number.
func (c *CLI) listWorkspaces() ([]workspaceRecord, error) {
	var listed struct {
		Workspaces *[]workspaceRecord `json:"workspaces"`
	}
	if err := c.result([]string{"workspace", "list"}, &listed); err != nil {
		return nil, err
	}
	if listed.Workspaces == nil {
		return nil, errs.Herdrf("herdr workspace list returned no workspaces")
	}
	workspaces := *listed.Workspaces
	for _, w := range workspaces {
		if w.WorkspaceID == "" {
			return nil, missing("workspace list", "workspace", "workspace_id")
		}
	}
	sort.SliceStable(workspaces, func(i, j int) bool { return workspaces[i].Number < workspaces[j].Number })
	return workspaces, nil
}

// listTabs is "tab list --workspace group", refusing a record without ids.
func (c *CLI) listTabs(group multiplexer.GroupID) ([]tabRecord, error) {
	var listed struct {
		Tabs *[]tabRecord `json:"tabs"`
	}
	if err := c.result([]string{"tab", "list", "--workspace", string(group)}, &listed); err != nil {
		return nil, err
	}
	if listed.Tabs == nil {
		return nil, errs.Herdrf("herdr tab list returned no tabs")
	}
	for _, t := range *listed.Tabs {
		if t.TabID == "" {
			return nil, missing("tab list", "tab", "tab_id")
		}
		if t.WorkspaceID == "" {
			return nil, missing("tab list", "tab", "workspace_id")
		}
	}
	return *listed.Tabs, nil
}

// listPanes is "pane list --workspace group", refusing a record without ids.
func (c *CLI) listPanes(group multiplexer.GroupID) ([]paneRecord, error) {
	var listed struct {
		Panes *[]paneRecord `json:"panes"`
	}
	if err := c.result([]string{"pane", "list", "--workspace", string(group)}, &listed); err != nil {
		return nil, err
	}
	if listed.Panes == nil {
		return nil, errs.Herdrf("herdr pane list returned no panes")
	}
	for _, p := range *listed.Panes {
		for _, field := range []struct{ name, value string }{
			{"pane_id", p.PaneID}, {"tab_id", p.TabID}, {"workspace_id", p.WorkspaceID},
		} {
			if field.value == "" {
				return nil, missing("pane list", "pane", field.name)
			}
		}
	}
	return *listed.Panes, nil
}

func missing(verb, kind, field string) error {
	return errs.Herdrf("herdr %s returned a %s with no %s", verb, kind, field)
}

// idRecord is the part of a created object this package reads.
type idRecord struct {
	WorkspaceID string `json:"workspace_id"`
	TabID       string `json:"tab_id"`
	PaneID      string `json:"pane_id"`
}

// NewGroup creates a workspace without focusing it and returns the id herdr
// printed. Like NewTab, it records the workspace's root tab and that tab's
// root pane as FRESH, so the first NewPane on the root tab claims the pane
// instead of splitting. The record is kept in memory and, with a state dir,
// on disk, so a restarted CLI with the same state dir and server can claim
// it. A response without a workspace, tab or root pane id
// is refused (each identifies something); what herdr created is then left
// behind, since there is no id to clean it up with.
//
// A caller that never places a worker in the root tab never claims this
// record: the scheduler makes that tab its console (it renames the tab and
// the pane and never types into it). Once the pane is labelled the record is
// inert, because a label-less pane is required both to claim it after a
// restart and to report it as a non-candidate. It is dropped when the pane
// is closed through ClosePane (as the scheduler's rollback of a workspace it
// could not journal does), and otherwise expires after FreshRootMaxAge or
// ages out under the store's record cap, oldest first.
func (c *CLI) NewGroup(name, cwd string) (multiplexer.GroupID, error) {
	if err := c.freshStateReadable("workspace create"); err != nil {
		return "", err
	}
	args := []string{"workspace", "create", "--label", term.ScrubName(name)}
	args = appendCwd(args, cwd)
	args = append(args, "--no-focus")
	var created struct {
		Workspace idRecord `json:"workspace"`
		Tab       idRecord `json:"tab"`
		RootPane  idRecord `json:"root_pane"`
	}
	if err := c.result(args, &created); err != nil {
		return "", err
	}
	if created.Workspace.WorkspaceID == "" {
		return "", noID("workspace create", "workspace")
	}
	if created.Tab.TabID == "" {
		return "", noID("workspace create", "tab")
	}
	if created.RootPane.PaneID == "" {
		return "", noID("workspace create", "root pane")
	}
	group := multiplexer.GroupID(created.Workspace.WorkspaceID)
	if err := c.persistFresh("workspace create", multiplexer.TabID(created.Tab.TabID), group, created.RootPane.PaneID); err != nil {
		return "", err
	}
	return group, nil
}

// NewTab creates a tab in group without focusing it, and records its root
// pane as FRESH: the next NewPane on this tab claims that pane
// instead of splitting. The record is kept in memory and, with a state dir,
// on disk, so a restarted CLI with the same state dir and server can claim
// it. A response without a tab or root pane id is refused
// (each identifies something); the tab herdr created is then left behind,
// since there is no id to clean it up with.
func (c *CLI) NewTab(group multiplexer.GroupID, name, cwd string) (multiplexer.TabID, error) {
	if err := c.freshStateReadable("tab create"); err != nil {
		return "", err
	}
	args := []string{"tab", "create", "--workspace", string(group)}
	args = appendCwd(args, cwd)
	args = append(args, "--label", term.ScrubName(name), "--no-focus")
	var created struct {
		Tab      idRecord `json:"tab"`
		RootPane idRecord `json:"root_pane"`
	}
	if err := c.result(args, &created); err != nil {
		return "", err
	}
	if created.Tab.TabID == "" {
		return "", noID("tab create", "tab")
	}
	if created.RootPane.PaneID == "" {
		return "", noID("tab create", "root pane")
	}
	tab := multiplexer.TabID(created.Tab.TabID)
	if err := c.persistFresh("tab create", tab, group, created.RootPane.PaneID); err != nil {
		return "", err
	}
	return tab, nil
}

// freshStateReadable refuses, before verb creates anything, when the state
// dir is configured but its record file cannot be read.
func (c *CLI) freshStateReadable(verb string) error {
	if c.store == nil {
		return nil
	}
	if _, err := c.store.read(); err != nil {
		return errs.Wrap(errs.KindHerdr, err, "herdr %s: fresh root pane state unavailable", verb)
	}
	return nil
}

// persistFresh records tab's root pane in memory, then on disk when a state
// dir is set. If the disk write fails, the in-memory record is removed and the
// root pane, whose id came from the create response, is closed (closing the
// tab or workspace with it), so the caller never sees a half-recorded tab.
func (c *CLI) persistFresh(verb string, tab multiplexer.TabID, group multiplexer.GroupID, rootPane string) error {
	c.recordFresh(tab, group, rootPane)
	if c.store == nil {
		return nil
	}
	rec := c.store.stamp(freshRoot{Server: c.serverKey(), WorkspaceID: string(group), TabID: string(tab), PaneID: rootPane})
	err := c.store.update(func(r []freshRoot) ([]freshRoot, bool, error) {
		return upsertFreshRoot(r, rec), true, nil
	})
	if err == nil {
		return nil
	}
	c.mu.Lock()
	delete(c.fresh, tab)
	c.mu.Unlock()
	wrapped := errs.Wrap(errs.KindHerdr, err, "herdr %s: could not record root pane %s", verb, rootPane)
	if cerr := c.ClosePane(rootPane, ""); cerr != nil {
		return fmt.Errorf("%w; %w", wrapped, cerr)
	}
	return wrapped
}

// recordFresh records tab's root pane as fresh, and tab as in group.
func (c *CLI) recordFresh(tab multiplexer.TabID, group multiplexer.GroupID, paneID string) {
	c.mu.Lock()
	c.fresh[tab] = paneID
	c.groupOf[tab] = group
	c.mu.Unlock()
}

// NewPane runs argv in a pane of tabID and returns the pane's id.
//
// multiplexer.LaunchSafe runs FIRST, on argv and cwd (it also refuses a
// non-empty cwd that is not absolute), before any herdr call and before the
// fresh root pane is claimed, so a refused launch costs nothing. A typed
// line longer than maxTypedLine bytes is refused the same way. It is measured
// with the "cd <cwd> && " prefix whenever cwd is non-empty, as a claimed root
// pane would type it: a split types no cd, but the check runs before the pane
// is chosen. The error names the length, never the line. Then the pane is
// the tab's fresh root pane if NewGroup or NewTab left one, else a split (to
// the right, at cwd) of the first pane herdr lists for the tab. A root pane
// recorded by an earlier process (with a state dir) counts as fresh only while
// the record is younger than FreshRootMaxAge and after a "pane list" shows it
// still label-less in the same tab and workspace; a
// record that fails that check is dropped and the pane is split beside. If
// the state cannot be read or updated, or the verifying pane list fails (the
// record is then kept), NewPane returns an error and neither types nor
// splits. A claimed record is removed from disk before anything is typed. The
// chosen pane, claimed or split, is then renamed to name, and argv,
// single-quoted by shellQuote, is typed into it with pane run as ONE argv
// element, prefixed "exec " when closeOnExit so the pane closes with the
// program.
//
// A claimed root pane's shell is not reliably anywhere: its tab was created
// in some cwd, but a startup file may have cd'd away, or herdr may have
// fallen back to $HOME. So when cwd is non-empty, the line ALWAYS becomes
// "cd <cwd> && " followed by the line above, with cwd single-quoted by
// shellQuote, even when cwd equals the tab's. A failed cd leaves the shell at
// its prompt, which the caller's silent-pane check catches as it does a
// failed exec. An empty cwd types no cd. A split pane is opened at cwd and
// never gets one.
//
// pane run acknowledges ADMISSION, not execution, and a cwd that does not
// exist silently becomes $HOME (see the package doc comment). A run error
// therefore does not prove the command never started: herdr may have
// admitted the line before the error (a runner timeout, for example). The
// pane NewPane closes on that error may have held a worker that started.
// Closing is deliberate, the safer failure, since no worker is left running
// unsupervised. So when that close succeeds, a NewPane error means no pane
// is left for the caller, not that nothing ran: it does not tell "never
// started" from "started, then killed".
//
// When the rename or the run fails, the pane is closed, best effort (a gone
// pane counts as closed), and the rename or run error is returned. If the
// close fails too, its error follows on the same line (see abandon) and the
// pane may be left open. A claimed root pane is closed the same way and is
// not recorded as fresh again; when it is its tab's last pane, herdr closes
// the tab with it, as it does when a worker exits. The caller's next
// NewPane on that tab then fails, as after a worker exits, and NewPane
// never recreates a tab.
func (c *CLI) NewPane(tabID multiplexer.TabID, name string, argv []string, cwd string, closeOnExit bool) (string, error) {
	if err := multiplexer.LaunchSafe(argv, cwd); err != nil {
		return "", err
	}
	if n := len(typedLine(argv, cwd, closeOnExit)); n > maxTypedLine {
		return "", errs.Herdrf("pane command line is %d bytes, over the %d-byte limit a herdr shell can be typed", n, maxTypedLine)
	}
	pane, cdTo, err := c.target(tabID, cwd)
	if err != nil {
		return "", err
	}
	if _, _, err := c.run([]string{"pane", "rename", pane, term.ScrubName(name)}); err != nil {
		return "", c.abandon(pane, err)
	}
	if _, _, err := c.run([]string{"pane", "run", pane, typedLine(argv, cdTo, closeOnExit)}); err != nil {
		return "", c.abandon(pane, err)
	}
	return pane, nil
}

// typedLine is the line NewPane types into a pane: argv single-quoted by
// shellQuote, prefixed "exec " when closeOnExit, and then "cd <cdTo> && "
// when cdTo is non-empty.
func typedLine(argv []string, cdTo string, closeOnExit bool) string {
	line := shellQuote(argv)
	if closeOnExit {
		line = "exec " + line
	}
	if cdTo != "" {
		line = "cd " + shellQuote([]string{cdTo}) + " && " + line
	}
	return line
}

// abandon closes a pane NewPane could not finish, best effort, and returns
// cause. A gone pane counts as closed (ClosePane treats pane_not_found as
// success). A failed close follows cause ON THE SAME LINE, as
// "<cause>; <close error>", so cause's text leads, errors.Is/As still reach
// both, and the join adds no line break. The joined text is for people, not
// to be parsed: "; " can also occur inside herdr's own message. errors.Is/As
// is the way to reach each error.
func (c *CLI) abandon(pane string, cause error) error {
	if err := c.ClosePane(pane, ""); err != nil {
		return fmt.Errorf("%w; %w", cause, err)
	}
	return cause
}

// target picks the pane NewPane uses: the tab's fresh root pane if one is
// waiting (see the NewPane doc for how a persisted record is verified), else a
// split at cwd. cdTo is cwd when the root pane was claimed, and "" for a
// split. A claimed record is removed from disk before target returns, so a later
// process does not claim it again.
//
// Two live clients may share one state dir: loop.lock keeps it to one
// conducting loop, but a one-shot `shachar tick` takes no lock. With a state
// dir, the disk record is therefore the claim's single source of truth, and
// both claim paths take it under the store's flock: an in-memory claim holds
// only if its disk record is still there, so whichever client removes the
// record first owns the pane and the other splits.
func (c *CLI) target(tabID multiplexer.TabID, cwd string) (pane, cdTo string, err error) {
	c.mu.Lock()
	rootID, inMem := c.fresh[tabID]
	if inMem {
		delete(c.fresh, tabID)
	}
	c.mu.Unlock()
	if inMem {
		pane, err = c.claimInMemory(tabID, rootID)
		if err != nil {
			return "", "", err
		}
		if pane != "" {
			return pane, cwd, nil
		}
	}
	group, err := c.resolveGroup(tabID)
	if err != nil {
		return "", "", err
	}
	// A lost in-memory claim splits: whatever record the disk now holds for
	// this tab belongs to another client, so it is not claimed here.
	if !inMem {
		claimed, err := c.claimPersisted(tabID, group)
		if err != nil {
			return "", "", err
		}
		if claimed != "" {
			return claimed, cwd, nil
		}
	}
	pane, err = c.split(tabID, group, cwd)
	return pane, "", err
}

// claimInMemory finishes claiming rootID, which target already took out of
// c.fresh. With a state dir the claim holds only if the disk record for tabID
// still names rootID; it is removed under the store's flock. A missing record
// (another process sharing the state dir claimed it first) or one naming a
// different pane returns "" with no error: the caller splits instead, and a
// different record is left for whoever wrote it. If the store fails the
// in-memory record is restored.
func (c *CLI) claimInMemory(tabID multiplexer.TabID, rootID string) (string, error) {
	if c.store == nil {
		return rootID, nil
	}
	server := c.serverKey()
	claimed := ""
	err := c.store.update(func(r []freshRoot) ([]freshRoot, bool, error) {
		rec, ok := findFreshRoot(r, server, tabID)
		if !ok || rec.PaneID != rootID {
			return r, false, nil
		}
		claimed = rootID
		return removeFreshRoot(r, server, tabID), true, nil
	})
	if err != nil {
		c.mu.Lock()
		if _, ok := c.fresh[tabID]; !ok {
			c.fresh[tabID] = rootID
		}
		c.mu.Unlock()
		return "", errs.Wrap(errs.KindHerdr, err, "herdr tab %s: fresh root pane state unavailable", tabID)
	}
	return claimed, nil
}

// claimPersisted claims tabID's on-disk record, if any, and returns its pane
// id, or "" when there is none or it fails verification. A record for another
// workspace is removed without listing; otherwise the pane is listed and the
// record removed whether or not it verifies. A pane-list error leaves the
// store unchanged (the record is kept) and is returned as is. A claim needs
// the same server, workspace, tab and pane, and an empty label.
func (c *CLI) claimPersisted(tabID multiplexer.TabID, group multiplexer.GroupID) (string, error) {
	if c.store == nil {
		return "", nil
	}
	server := c.serverKey()
	var claimed string
	var listErr error
	err := c.store.update(func(r []freshRoot) ([]freshRoot, bool, error) {
		rec, ok := findFreshRoot(r, server, tabID)
		if !ok {
			return r, false, nil
		}
		next := removeFreshRoot(r, server, tabID)
		if rec.WorkspaceID != string(group) {
			return next, true, nil
		}
		panes, err := c.listPanes(group)
		if err != nil {
			listErr = err
			return nil, false, err
		}
		if labelLessMatch(panes, rec) {
			claimed = rec.PaneID
		}
		return next, true, nil
	})
	if err != nil {
		if listErr != nil {
			return "", listErr
		}
		return "", errs.Wrap(errs.KindHerdr, err, "herdr tab %s: fresh root pane state unavailable", tabID)
	}
	return claimed, nil
}

// labelLessMatch reports whether panes lists rec's pane, label-less, in
// rec's tab and workspace.
func labelLessMatch(panes []paneRecord, rec freshRoot) bool {
	for _, p := range panes {
		if p.PaneID == rec.PaneID && p.TabID == rec.TabID && p.WorkspaceID == rec.WorkspaceID && p.Label == "" {
			return true
		}
	}
	return false
}

// markFreshRoots sets IsWorkerCandidate=false on every label-less pane in
// panes that this client recorded as a fresh root, in memory (same tab, pane
// and workspace) or on disk (same server, tab, pane and workspace). It never
// writes the store.
func (c *CLI) markFreshRoots(panes []multiplexer.PaneInfo) {
	c.mu.Lock()
	type memRoot struct {
		pane  string
		group multiplexer.GroupID
	}
	mem := make(map[multiplexer.TabID]memRoot, len(c.fresh))
	for tab, pane := range c.fresh {
		mem[tab] = memRoot{pane: pane, group: c.groupOf[tab]}
	}
	c.mu.Unlock()
	persisted := c.persistedRoots()
	for i, p := range panes {
		if p.Title != "" {
			continue
		}
		m, ok := mem[p.TabID]
		unclaimed := ok && m.pane == p.PaneID && m.group == p.Group
		for _, r := range persisted {
			if r.TabID == string(p.TabID) && r.PaneID == p.PaneID && r.WorkspaceID == string(p.Group) {
				unclaimed = true
			}
		}
		if unclaimed {
			panes[i].IsWorkerCandidate = false
		}
	}
}

// persistedRoots is the store's records for this server, or nil when there is
// no store or it cannot be read. A read error is ignored on purpose.
func (c *CLI) persistedRoots() []freshRoot {
	if c.store == nil {
		return nil
	}
	roots, err := c.store.read()
	if err != nil {
		return nil
	}
	var out []freshRoot
	for _, r := range roots {
		if r.Server == c.serverKey() {
			out = append(out, r)
		}
	}
	return out
}

// resolveGroup finds tabID's workspace, from what is known or else from a
// Snapshot. It is called outside any store lock.
func (c *CLI) resolveGroup(tabID multiplexer.TabID) (multiplexer.GroupID, error) {
	group, known := c.groupFor(tabID)
	if known {
		return group, nil
	}
	if _, err := c.Snapshot(); err != nil {
		return "", err
	}
	if group, known = c.groupFor(tabID); !known {
		return "", errs.Herdrf("herdr tab %s is not in any workspace", tabID)
	}
	return group, nil
}

// split opens a new pane to the right of the first pane of tabID, which lives
// in group.
func (c *CLI) split(tabID multiplexer.TabID, group multiplexer.GroupID, cwd string) (string, error) {
	panes, err := c.listPanes(group)
	if err != nil {
		return "", err
	}
	target := ""
	for _, p := range panes {
		if multiplexer.TabID(p.TabID) == tabID {
			target = p.PaneID
			break
		}
	}
	if target == "" {
		return "", errs.Herdrf("herdr tab %s has no pane to split", tabID)
	}
	args := []string{"pane", "split", target, "--direction", "right"}
	args = appendCwd(args, cwd)
	args = append(args, "--no-focus")
	var split struct {
		Pane idRecord `json:"pane"`
	}
	if err := c.result(args, &split); err != nil {
		return "", err
	}
	if split.Pane.PaneID == "" {
		return "", noID("pane split", "pane")
	}
	return split.Pane.PaneID, nil
}

func (c *CLI) groupFor(tabID multiplexer.TabID) (multiplexer.GroupID, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	group, ok := c.groupOf[tabID]
	return group, ok
}

// RenamePane relabels a pane. No "--": herdr would keep it as label text.
func (c *CLI) RenamePane(paneID, name string) error {
	_, _, err := c.run([]string{"pane", "rename", paneID, term.ScrubName(name)})
	return err
}

// RenameTab relabels a tab. No "--", as for RenamePane.
func (c *CLI) RenameTab(tabID multiplexer.TabID, name string) error {
	_, _, err := c.run([]string{"tab", "rename", string(tabID), term.ScrubName(name)})
	return err
}

// RenameHome relabels the workspace the pane lives in, found from a fresh
// Snapshot.
func (c *CLI) RenameHome(paneID, name string) error {
	snap, err := c.Snapshot()
	if err != nil {
		return err
	}
	pane, ok := snap.Pane(paneID)
	if !ok {
		return errs.Herdrf(multiplexer.HerdrUnknownHomePane, paneID)
	}
	_, _, err = c.run([]string{"workspace", "rename", string(pane.Group), term.ScrubName(name)})
	return err
}

// DumpScreen returns the pane's visible text verbatim (herdr prints plain
// text here, not JSON). A gone pane is ("", nil).
func (c *CLI) DumpScreen(paneID string) (string, error) {
	out, code, err := c.run([]string{"pane", "read", paneID, "--source", "visible"})
	if code == codePaneNotFound {
		return "", nil
	}
	return out, err
}

// FocusPane is refused: nothing on herdr needs focus, and closing is by id.
func (c *CLI) FocusPane(string) error {
	return errs.Herdrf("focus is not used on herdr")
}

// WriteChars types one collapsed, scrubbed line into a pane and presses
// Enter; a line with no content makes no call. The text must NEVER carry
// tracker text: if the pane is a shell, it runs (see the package doc).
func (c *CLI) WriteChars(paneID, text string) error {
	line := writeLine(text)
	if line == "" {
		return nil
	}
	if _, _, err := c.run([]string{"pane", "send-text", paneID, line}); err != nil {
		return err
	}
	_, _, err := c.run([]string{"pane", "send-keys", paneID, "Enter"})
	return err
}

// ClosePane closes a pane by id and never touches focus, so restoreFocusTo
// is ignored. A gone pane is success. Once the pane is closed or gone, its
// fresh-root record, if any, is dropped (forgetFresh); a failed close keeps it.
func (c *CLI) ClosePane(paneID, _ string) error {
	_, code, err := c.run([]string{"pane", "close", paneID})
	if code == codePaneNotFound {
		err = nil
	}
	if err != nil {
		return err
	}
	c.forgetFresh(paneID)
	return nil
}

// forgetFresh drops every fresh-root record of paneID, in memory and, with a
// state dir, on disk for this server. Best effort: a store error is ignored,
// since a kept record is re-verified by pane list before any claim. Records
// are matched by pane id alone, so if herdr reuses paneID for a new root
// pane before this runs, that fresh record is dropped too; the failure is
// safe, as the next worker splits beside that root instead of claiming it.
// It must not be called from inside a store.update callback.
func (c *CLI) forgetFresh(paneID string) {
	c.mu.Lock()
	for tab, pane := range c.fresh {
		if pane == paneID {
			delete(c.fresh, tab)
		}
	}
	c.mu.Unlock()
	if c.store == nil {
		return
	}
	server := c.serverKey()
	_ = c.store.update(func(r []freshRoot) ([]freshRoot, bool, error) {
		next := removeFreshRootPane(r, server, paneID)
		return next, len(next) != len(r), nil
	})
}

func appendCwd(args []string, cwd string) []string {
	if cwd == "" {
		return args
	}
	return append(args, "--cwd", cwd)
}

func noID(verb, kind string) error {
	return errs.Herdrf("herdr %s returned no %s id", verb, kind)
}

// argv prefixes args with the binary and, when a session is known, the
// --session selector. Every value is its own element; nothing is quoted or
// scrubbed here, and the session comes from config or the environment.
func (c *CLI) argv(args []string) []string {
	out := make([]string, 0, len(args)+3)
	out = append(out, Bin)
	if c.session != "" {
		out = append(out, "--session", c.session)
	}
	return append(out, args...)
}

// run runs one herdr verb with zero-valued Options (checked, default
// timeout, inherited environment, no cwd) and returns its stdout. On a
// failure carrying a herdr error code, the code is returned too, so a caller
// can tolerate one without matching message text. See the package doc
// comment for the error mapping.
func (c *CLI) run(args []string) (stdout, code string, err error) {
	verb := args[0] + " " + args[1]
	result, err := c.runner.Run(c.argv(args), process.Options{})
	if err == nil {
		return result.Stdout, "", nil
	}
	var failed *process.CommandFailed
	if !errors.As(err, &failed) {
		return "", "", errs.Wrap(errs.KindHerdr, err, "herdr %s failed", verb)
	}
	var reply struct {
		Error *struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(failed.Result.Stderr), &reply) == nil && reply.Error != nil && reply.Error.Code != "" {
		return "", reply.Error.Code, errs.Herdrf("herdr %s: %s (%s)", verb,
			term.Head(term.ScrubName(reply.Error.Message), errorCap),
			term.Head(term.ScrubName(reply.Error.Code), errorCap))
	}
	return "", "", errs.Herdrf("%s", failed.Result.Describe())
}

// result runs one JSON verb and decodes its "result" into into. A reply that
// is not JSON, carries trailing data, has no (or a null) result, or whose
// result does not fit into is refused.
func (c *CLI) result(args []string, into any) error {
	stdout, _, err := c.run(args)
	if err != nil {
		return err
	}
	verb := args[0] + " " + args[1]
	var reply struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal([]byte(stdout), &reply); err != nil {
		return errs.Herdrf("herdr %s did not return JSON: %q", verb, term.Head(stdout, errorCap))
	}
	if len(reply.Result) == 0 || string(reply.Result) == "null" {
		return errs.Herdrf("herdr %s returned no result", verb)
	}
	if err := json.Unmarshal(reply.Result, into); err != nil {
		return errs.Herdrf("herdr %s returned a result shachar cannot read: %v", verb, err)
	}
	return nil
}
