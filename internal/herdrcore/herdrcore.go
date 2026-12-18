// Package herdrcore is the scheduler's herdr-core control surface: a CLI
// that implements multiplexer.Client by running the hc executable (herdr-core
// 0.1.20, looked up on PATH) through a process.Runner.
//
// # Terminals, not tabs
//
// hc has flat terminals and no tabs. A terminal has an address ("t7", fixed
// for the life of the core), an optional unique name and free-form key=value
// labels. Every grouping the scheduler sees is therefore a set of labels:
//
//   - A group is a fleet: the terminals sharing one lotan.fleet value. Its
//     GroupID is "fleet:" + that value.
//   - A tab is the set of live worker terminals sharing one herdr.tab value.
//     A tab id is "tab-" + random lowercase hex, never decimal, so the journal
//     carries it as a JSON string. A tab NewTab created is held in memory as
//     pending (name, sequence, group) until a live terminal carries its id;
//     from then on it is derived from terminals alone, so it vanishes with its
//     last live worker (Layout().TabsCloseWithLastWorker).
//   - A pane is a terminal; its id is the terminal address.
//
// A restarted scheduler rebuilds every fleet, tab, title and tab name from hc
// state alone.
//
// # Label vocabulary
//
//   - lotan.fleet: the fleet name. On the home terminal it is the source of
//     the fleet name, set by the operator (hc label <t> lotan.fleet=<name>)
//     or by RenameHome; NewPane writes it on every worker. RenameHome also
//     relabels every live terminal of the old fleet and regroups that fleet's
//     tabs. WriteChars refuses a terminal that carries neither a non-empty
//     value nor a non-empty lotan.supervisor.
//   - lotan.supervisor: the supervisor id of a terminal an operator's
//     supervisor session runs in, written or cleared by SetSupervisorLabel
//     only. It lets a conductor type a one-line skill-refresh notice into
//     that terminal (WriteChars); it makes the terminal neither a fleet
//     member nor a worker, so Snapshot and ClosePane ignore it.
//   - lotan.prompt_key and lotan.prompt_supervisor: the key of a prompt
//     terminal and the supervisor id that owns it, written by LaunchPrompt
//     only. A prompt terminal carries neither lotan.fleet, lotan.bead nor
//     lotan.supervisor, so it is never a fleet member, worker or supervisor:
//     Snapshot, ClosePane and WriteChars ignore it and it holds no
//     max_panes slot. ClosePrompt refuses a terminal without a prompt key.
//   - lotan.bead: written by NewPane and RenamePane only. Its value is the
//     pane title verbatim; a title containing a newline is refused. A
//     terminal carrying it is a worker candidate, and Title reads it.
//   - lotan.attention: the attention markers of the home name, written or
//     cleared by RenameHome only.
//   - lotan.tab_name and lotan.tab_seq: the worker tab's name and its
//     creation order (TabInfo.Position), on every terminal of the tab.
//     NewPane writes both; RenameTab rewrites lotan.tab_name.
//   - lotan.close_on_exit: "1" when NewPane was asked for closeOnExit. When
//     ls reports finished terminals hidden, Snapshot best-effort removes each
//     finished terminal that carries this label, lotan.fleet and lotan.bead.
//   - herdr.tab: the worker or supervisor tab id, written by NewPane and
//     LaunchSupervisor. herdr-app shows the terminal in that tab.
//   - herdr.space: resolved in precedence order from configured space
//     ([multiplexer] space via WithSpace), the home terminal's herdr.space
//     label, or LOTAN_HERDR_SPACE, and written by NewPane and
//     LaunchSupervisor; omitted when none is set. herdr-app shows the
//     terminal in that space.
//   - task: the display title herdr-app shows. NewPane and RenamePane write
//     the pane title to it, and bead_tracker.py writes "<workflow>: <bead>".
//     It is display-only: nothing here reads it.
//
// Snapshot keeps only terminals carrying a lotan.fleet label (and the home
// terminal), and release (ClosePane) refuses any terminal that does not carry
// both lotan.fleet and lotan.bead, so neither can touch a foreign
// terminal.
//
// # What was measured (hc 0.1.20, read-only commands only)
//
//   - `hc ls --json` prints {"hidden_finished":N,"terminals":[...]} with
//     address, cwd, state and a few display fields per terminal, and NO
//     labels; `--all` adds finished terminals. Snapshot therefore reads each
//     live terminal's labels with `hc get --json -- <t>`.
//   - `hc get --json` prints one terminal object with address, state ("live"
//     or "finished") and labels.
//   - `hc server status --json` carries core.id and holder.instance.
//   - A failed verb exits non-zero with {"error":{"kind":...,"message":...}}
//     on stderr; a gone terminal is kind not_found (exit 3).
//   - `hc run` and `hc read` print text unless given --json; NewPane passes
//     --json, DumpScreen does not.
//   - Option values are passed as --flag=value and positionals follow "--",
//     so a value beginning with "-" is never read as an option. hc accepted
//     both forms in the read-only and terminal-not-found probes.
//
// testdata holds the recorded replies. `hc run`, `hc label`, `hc kill` and
// `hc rm` were never run against an existing terminal; their replies follow
// hc's API schema (`hc schema`), and of them only the terminal address `hc
// run` prints is read.
//
// # Identity
//
// ServerInstance is core.id + "/" + holder.instance from `hc server status
// --json`. Endpoint is "hc:" + HC_TERMINAL_SOCKET, or "hc:default" without
// one. herdr-core has no sessions: no hc command this package runs carries
// --session.
//
// # Workers
//
// A worker is started with `hc run --bg --no-parent --no-notify`, so it
// outlives the scheduler's terminal and hc types nothing into any terminal;
// its argv is exec'd by hc, never typed into a shell. Its herdr-app tab is
// named best effort through internal/herdrapp, whose error is ignored.
//
// Every failure the Client contract documents carries errs.KindHerdrCore:
// errs.HerdrCoref, or errs.Wrap of a runner error that is not a non-zero
// exit.
package herdrcore

import (
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
)

const (
	// Bin is the hc executable, looked up on PATH.
	Bin = "hc"

	// EnvTerminalID is set by hc in every terminal; its presence means
	// "inside", and its value is the terminal's address.
	EnvTerminalID = multiplexer.EnvHerdrCoreInside
	// EnvTerminalSocket is the socket of the hc core a terminal belongs to.
	EnvTerminalSocket = multiplexer.EnvHerdrCoreSocket
	// EnvScope is the hc scope a terminal runs in. This package never reads
	// it; it is declared for callers that report the hc environment.
	EnvScope = multiplexer.EnvHerdrCoreScope
	// EnvSpace is the fallback herdr.space workspace id captured for headless
	// or daemonized conductors (systemd/launchd services or detached setsid
	// drains) when no explicit [multiplexer] space is configured and no live
	// home terminal carries herdr.space.
	EnvSpace = "LOTAN_HERDR_SPACE"
)

// The label keys this package reads or writes (see the package doc for who
// writes each).
const (
	LabelFleet      = "lotan.fleet"
	LabelSupervisor = "lotan.supervisor"
	// LabelPromptKey and LabelPromptSupervisor label a prompt terminal.
	LabelPromptKey        = "lotan.prompt_key"
	LabelPromptSupervisor = "lotan.prompt_supervisor"
	LabelBead             = "lotan.bead"
	LabelAttention        = "lotan.attention"
	LabelTabName          = "lotan.tab_name"
	LabelTabSeq           = "lotan.tab_seq"
	LabelCloseOnExit      = "lotan.close_on_exit"
	LabelTab              = "herdr.tab"
	LabelSpace            = "herdr.space"
	LabelTask             = "task"
)

// groupPrefix starts every GroupID: a group is a fleet.
const groupPrefix = "fleet:"

// defaultEndpoint is Endpoint's answer when no socket is named.
const defaultEndpoint = "hc:default"

var _ multiplexer.Client = (*CLI)(nil)

// pendingTab is a tab NewTab created that no live terminal carries yet.
type pendingTab struct {
	name  string
	seq   int64
	group multiplexer.GroupID
}

// knownTab is what NewPane needs to label a terminal of a tab that already
// has live terminals, as the last Snapshot read it.
type knownTab struct {
	name  string
	seq   int64
	group multiplexer.GroupID
}

// CLI drives the hc executable.
type CLI struct {
	runner        process.Runner
	env           map[string]string
	workersPerTab int
	markers       []string
	space         string

	// newName, newTabID and pause are seams for this package's tests; NewCLI
	// sets the real ones.
	newName  func() (string, error)
	newTabID func() (string, error)
	pause    func(time.Duration)

	// mu guards the fields below. It is never held across a runner call.
	mu sync.Mutex
	// pendingGroups are groups NewGroup created that no live terminal
	// carries yet, with their names.
	pendingGroups map[multiplexer.GroupID]string
	pendingTabs   map[multiplexer.TabID]pendingTab
	// tabs is every live tab the last Snapshot derived, plus any pending tab
	// NewPane has since started a terminal in.
	tabs map[multiplexer.TabID]knownTab
	// maxSeq is the highest tab sequence seen or handed out; NewTab uses the
	// next one, so a tab created after a restart sorts after older ones.
	maxSeq int64
	// instance is the answer the last successful ServerInstance cached for
	// one later ServerInstance(true) call; "" otherwise.
	instance string
}

// NewCLI builds a client over a Runner. A nil runner means process.Default.
// env is this process's environment: it is read for EnvTerminalID and
// EnvTerminalSocket, never handed to a child (hc and herdr-app inherit the
// process environment), and a nil env reads as empty. workersPerTab is
// reported by Layout as given. markers is the attention-marker vocabulary:
// RenameHome strips exactly these from a home name's end, and nothing else.
func NewCLI(runner process.Runner, env map[string]string, workersPerTab int, markers []string) *CLI {
	if runner == nil {
		runner = process.Default
	}
	if env == nil {
		env = map[string]string{}
	}
	return &CLI{
		runner:        runner,
		env:           env,
		workersPerTab: workersPerTab,
		markers:       append([]string(nil), markers...),
		newName:       randomName,
		newTabID:      randomTabID,
		pause:         time.Sleep,
		pendingGroups: map[multiplexer.GroupID]string{},
		pendingTabs:   map[multiplexer.TabID]pendingTab{},
		tabs:          map[multiplexer.TabID]knownTab{},
	}
}

// WithSpace pins the herdr.space workspace id attached to spawned worker and
// supervisor terminals, taking precedence over the home terminal's herdr.space
// label and EnvSpace. Empty defers to them.
func (c *CLI) WithSpace(space string) *CLI {
	c.space = space
	return c
}

// CurrentSpace returns the herdr.space label of the terminal named by
// env[EnvTerminalID] via `hc get --json`, or "" when EnvTerminalID is unset,
// hc is unavailable, the terminal is gone, or it carries no valid herdr.space
// label. It is best effort and never returns an error.
func CurrentSpace(runner process.Runner, env map[string]string) string {
	if env == nil || env[EnvTerminalID] == "" {
		return ""
	}
	space, err := NewCLI(runner, env, 0, nil).homeSpace()
	if err != nil {
		return ""
	}
	space = strings.TrimSpace(space)
	if space == "" || strings.ContainsFunc(space, unicode.IsControl) {
		return ""
	}
	return space
}

// Endpoint names the hc core a client built over env drives: "hc:" +
// env[EnvTerminalSocket], or "hc:default" when that is unset or empty. It runs
// no command, and a nil env reads as empty.
func Endpoint(env map[string]string) string {
	if socket := env[EnvTerminalSocket]; socket != "" {
		return "hc:" + socket
	}
	return defaultEndpoint
}

// Inside reports whether EnvTerminalID is present (presence, not value).
func (c *CLI) Inside() bool {
	_, ok := c.env[EnvTerminalID]
	return ok
}

// RequireInside refuses to run outside an hc terminal.
func (c *CLI) RequireInside() error {
	if c.Inside() {
		return nil
	}
	return errs.HerdrCoref("not running inside an hc terminal — %s is unset; "+
		"start the scheduler from an hc terminal or pass --multiplexer zellij", EnvTerminalID)
}

// HomePaneID is EnvTerminalID: the address of the terminal this process runs
// in. Unset or empty is refused.
func (c *CLI) HomePaneID() (string, error) {
	if id := c.env[EnvTerminalID]; id != "" {
		return id, nil
	}
	return "", errs.HerdrCoref("%s is unset; cannot identify the home terminal", EnvTerminalID)
}

// PaneIDFromEnv is env[EnvTerminalID] when env[EnvTerminalSocket] equals this
// client's own socket value (an unset socket reads as "", so two unset
// sockets are equal), else "". It reads no other variable.
func (c *CLI) PaneIDFromEnv(env map[string]string) string {
	if env[EnvTerminalSocket] != c.env[EnvTerminalSocket] {
		return ""
	}
	return env[EnvTerminalID]
}

// Layout is herdr-core's shape: grouped, workersPerTab workers per tab, a tab
// goes with its last worker, and argv is exec'd rather than typed into a
// shell.
func (c *CLI) Layout() multiplexer.Layout {
	return multiplexer.Layout{
		Grouped: true, WorkersPerTab: c.workersPerTab, TabsCloseWithLastWorker: true, TypesLaunchIntoShell: false,
	}
}

// home is the home terminal's address, or "" outside an hc terminal.
func (c *CLI) home() string {
	return c.env[EnvTerminalID]
}

// fleetOf is the fleet a group id names, or false when it is not a fleet
// group.
func fleetOf(group multiplexer.GroupID) (string, bool) {
	fleet, ok := strings.CutPrefix(string(group), groupPrefix)
	return fleet, ok && fleet != ""
}

// groupFor is the group id of a fleet; "" for no fleet.
func groupFor(fleet string) multiplexer.GroupID {
	if fleet == "" {
		return ""
	}
	return multiplexer.GroupID(groupPrefix + fleet)
}
