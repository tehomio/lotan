// Package multiplexer is the backend-neutral terminal-multiplexer contract
// the scheduler drives. Its adapters are zellij (internal/zellij Adapt), herdr
// (internal/herdr), herdr-core (internal/herdrcore), tmux (internal/tmux) and
// headless (internal/headless: detached subprocesses, no multiplexer). Every id is an opaque string: the zellij
// adapter renders its integer tab id as decimal, herdr's ids look like
// "w1:t2" and "w1:p3".
//
// THE PACKAGE IS A LEAF: it imports only internal/errs, internal/term and the
// standard library. internal/config imports it (to validate the configured
// backend), and internal/naming -> internal/model -> internal/config would
// then cycle, which is why stripMarkers below is a copy of naming's rather
// than an import. TestPackageImportsOnlyErrsAndTerm enforces the rule.
package multiplexer

import (
	"path/filepath"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/term"
)

var _ Client = (*Fake)(nil)

// The refusal messages for RenameHome on a pane the session does not hold,
// one per backend. Each is a format taking the pane id; the herdr client,
// the zellij adapter and Fake (in the matching Layout) all build their
// refusal from these, so the double cannot drift from either backend.
const (
	// HerdrUnknownHomePane is herdr's refusal, wrapped in errs.Herdrf.
	HerdrUnknownHomePane = "herdr pane %s is not in the snapshot; cannot rename its workspace"
	// ZellijUnknownHomePane is zellij's refusal, wrapped in errs.Zellijf.
	ZellijUnknownHomePane = "home pane %s is not in this zellij session"
)

// TabID is an opaque tab id. The zellij adapter renders its int64 tab id as
// decimal; herdr uses ids like "w1:t2".
type TabID string

// GroupID is a group id: a herdr workspace id. It is "" on zellij, where
// every tab is ungrouped.
type GroupID string

// PaneInfo is one pane as a Snapshot reports it.
type PaneInfo struct {
	PaneID  string
	Title   string
	TabID   TabID
	TabName string
	Group   GroupID
	// HomeName is the name the fleet domain derives from when this is the
	// home pane: the tab name on zellij, the workspace label on herdr.
	HomeName string
	// IsWorkerCandidate is, on zellij, !plugin && selectable && !suppressed;
	// on herdr it is true except for a tab's unclaimed root pane: one the
	// client itself created with NewGroup or NewTab and recorded as fresh,
	// that is still label-less. That pane is the one the next NewPane into
	// its tab claims, and it holds no worker.
	IsWorkerCandidate bool
}

// TabInfo is one tab as a Snapshot reports it.
type TabInfo struct {
	TabID TabID
	Name  string
	// Position orders tabs; the lowest sorts first. On zellij it is the
	// tab's `position` from `list-tabs -j` (its 0-based order in the session);
	// on herdr it is the tab's `number` within its workspace.
	Position int64
	Active   bool
	Group    GroupID
}

// GroupInfo is one group (a herdr workspace) as a Snapshot reports it.
type GroupInfo struct {
	Group GroupID
	Name  string
	// Position orders groups; the lowest sorts first (GroupNamed picks the
	// lowest). On herdr it is the workspace's `number`; zellij has no groups,
	// so it is unused there.
	Position int64
}

// Snapshot is the multiplexer's panes, tabs and groups at one instant.
type Snapshot struct {
	Panes  []PaneInfo
	Tabs   []TabInfo
	Groups []GroupInfo
}

// Layout describes the shape of the multiplexer's world.
type Layout struct {
	// Grouped is true on herdr and herdr-core, where tabs live in groups (workspaces); false
	// on zellij.
	Grouped bool
	// WorkersPerTab is 0 for unbounded (zellij: a single worker tab); on
	// herdr and herdr-core it is the panes_per_tab setting.
	WorkersPerTab int
	// TabsCloseWithLastWorker is true on herdr and herdr-core (measured on herdr): the tab goes with
	// its last pane. False on zellij, where the console pane keeps the tab.
	TabsCloseWithLastWorker bool
	// TypesLaunchIntoShell is true on herdr and herdr-core, which types a pane's launch line
	// into the pane's shell rather than exec'ing argv; false on zellij. The
	// scheduler runs LaunchSafe before placement exactly when it is true.
	TypesLaunchIntoShell bool
}

// MayReuse and AskServer name Client.ServerInstance's reuse argument at a
// call site: MayReuse lets the backend answer from what an earlier call
// learned, AskServer always asks the server.
const (
	MayReuse  = true
	AskServer = false
)

// Client is what the scheduler needs from a multiplexer.
type Client interface {
	// Inside reports whether this process runs inside the multiplexer.
	Inside() bool
	// RequireInside errors (zellij: errs.Zellijf; herdr: errs.Herdrf) when it
	// does not.
	RequireInside() error
	// HomePaneID is the pane the scheduler itself runs in.
	HomePaneID() (string, error)
	// PaneIDFromEnv is the pane id, in this backend's snapshot form, that a
	// process environment names through THIS backend's own pane variable
	// (zellij: ZELLIJ_PANE_ID normalised to terminal_N, and only when the
	// environment's ZELLIJ_SESSION_NAME equals the session the client is
	// bound to, since zellij numbers panes per session; "" when the client
	// knows no session. herdr: HERDR_PANE_ID verbatim, and only when the
	// environment's HERDR_SESSION equals the client's session, where an
	// unset HERDR_SESSION is the default session and matches an unbound
	// client), or "" when
	// it names none. It reads only env, never the process environment, and
	// never another backend's variable.
	PaneIDFromEnv(env map[string]string) string
	// Snapshot lists the current panes, tabs and groups.
	Snapshot() (Snapshot, error)
	// Layout reports the shape of the multiplexer's world.
	Layout() Layout
	// DumpScreen returns a pane's screen text. A gone pane yields ("", nil)
	// on BOTH backends.
	DumpScreen(paneID string) (string, error)
	// NewGroup creates a group (herdr workspace). Zellij: errs.Zellijf; it is
	// never called when !Layout().Grouped.
	NewGroup(name, cwd string) (GroupID, error)
	// NewTab creates a tab in group; zellij ignores group.
	NewTab(group GroupID, name, cwd string) (TabID, error)
	// NewPane spawns argv in a pane of tabID and returns its id.
	NewPane(tabID TabID, name string, argv []string, cwd string, closeOnExit bool) (string, error)
	// RenamePane retitles a pane.
	RenamePane(paneID, name string) error
	// RenameTab renames a tab.
	RenameTab(tabID TabID, name string) error
	// RenameHome renames what the home pane's name derives from: on zellij the
	// pane's tab, on herdr its workspace. It looks the pane up in a fresh
	// Snapshot of its own and REFUSES a pane that is not there (zellij:
	// errs.Zellijf; herdr: errs.Herdrf) — so a caller that skips a vanished
	// home pane by checking its own snapshot must still expect this error if
	// the pane leaves in between.
	RenameHome(paneID, name string) error
	// FocusPane moves focus to a pane.
	FocusPane(paneID string) error
	// WriteChars types one line of text into a pane.
	WriteChars(paneID, text string) error
	// ClosePane closes a pane. Zellij focuses it first and focuses
	// restoreFocusTo afterwards; herdr closes by id and ignores restoreFocusTo.
	ClosePane(paneID, restoreFocusTo string) error
	// ServerInstance identifies the server instance this client currently reaches, opaque and compared
	// only for equality: a server restart under the same endpoint changes it. ("", nil) means the backend
	// has no instance the scheduler binds to (zellij). An error means it could not be measured; a caller
	// binding proof to it must then treat the instance as unknown and prove nothing.
	// One answer alone does not show the server is live (herdr's answer may come from a socket a killed
	// server left behind), so a caller binds proof only to two equal answers around an operation that
	// succeeded against the server.
	// reuse true lets the backend answer from what an earlier call learned instead of asking the server
	// again (herdr: it stats the socket path an earlier call resolved, without re-checking that the server
	// is running); reuse false always asks the server. A caller binding proof passes true only on the
	// first call of a bracket and false on the second, so the second call always asks the server.
	ServerInstance(reuse bool) (string, error)
}

// Pane finds a pane by id. The empty id is never found.
func (s Snapshot) Pane(paneID string) (PaneInfo, bool) {
	if paneID == "" {
		return PaneInfo{}, false
	}
	for _, p := range s.Panes {
		if p.PaneID == paneID {
			return p, true
		}
	}
	return PaneInfo{}, false
}

// Tab finds a tab by id. The empty id is never found.
func (s Snapshot) Tab(tabID TabID) (TabInfo, bool) {
	if tabID == "" {
		return TabInfo{}, false
	}
	for _, t := range s.Tabs {
		if t.TabID == tabID {
			return t, true
		}
	}
	return TabInfo{}, false
}

// PanesInTab lists the worker-candidate panes of a tab, in snapshot order.
// The empty id yields nil.
func (s Snapshot) PanesInTab(tabID TabID) []PaneInfo {
	if tabID == "" {
		return nil
	}
	var out []PaneInfo
	for _, p := range s.Panes {
		if p.TabID == tabID && p.IsWorkerCandidate {
			out = append(out, p)
		}
	}
	return out
}

// TabsInGroup lists the tabs of a group in snapshot order. The "" group
// yields the ungrouped tabs, which on zellij is all of them.
func (s Snapshot) TabsInGroup(group GroupID) []TabInfo {
	var out []TabInfo
	for _, t := range s.Tabs {
		if t.Group == group {
			out = append(out, t)
		}
	}
	return out
}

// NamedAs reports whether g's name, with markers stripped and
// surrounding space trimmed, equals name's under case folding — the
// rule GroupNamed matches by. An empty stripped query is never a match.
func (g GroupInfo) NamedAs(name string, markers []string) bool {
	return g.namedAsQuery(groupQuery(name, markers), markers)
}

// groupQuery is name normalised the way NamedAs and GroupNamed compare it:
// markers stripped, surrounding space trimmed.
func groupQuery(name string, markers []string) string {
	return strings.TrimSpace(stripMarkers(name, markers))
}

// namedAsQuery is NamedAs over an already-normalised query (groupQuery), so
// GroupNamed normalises its query once rather than once per group.
func (g GroupInfo) namedAsQuery(want string, markers []string) bool {
	if want == "" {
		return false
	}
	return strings.EqualFold(groupQuery(g.Name, markers), want)
}

// GroupNamed finds the groups that match name by GroupInfo.NamedAs, and
// counts how many groups matched. Among several it keeps the lowest
// Position (ties keep the earlier group). No match, or an empty query, is
// (GroupInfo{}, 0).
func (s Snapshot) GroupNamed(name string, markers []string) (GroupInfo, int) {
	want := groupQuery(name, markers)
	if want == "" {
		return GroupInfo{}, 0
	}
	var best GroupInfo
	count := 0
	for _, g := range s.Groups {
		if !g.namedAsQuery(want, markers) {
			continue
		}
		count++
		if count == 1 || g.Position < best.Position {
			best = g
		}
	}
	return best, count
}

// stripMarkers is a copy of naming.StripMarkers (internal/naming/naming.go).
// It is copied, not imported, because naming -> model -> config -> multiplexer
// would be an import cycle. TestStripMarkersMatchesNaming in leaf_test.go
// keeps the two identical. Change both together.
func stripMarkers(name string, markers []string) string {
	known := make([]string, 0, len(markers))
	for _, marker := range markers {
		if scrubbed := term.ScrubName(marker); scrubbed != "" {
			known = append(known, scrubbed)
		}
	}
	stripped := strings.TrimSpace(name)
	if len(known) == 0 {
		return stripped
	}
	changed := true
	for changed {
		changed = false
		for _, marker := range known {
			if strings.HasSuffix(stripped, marker) {
				stripped = strings.TrimSpace(stripped[:len(stripped)-len(marker)])
				changed = true
			}
		}
	}
	return stripped
}

// DecimalTabID is the SINGLE definition of a zellij-shaped tab id: one or
// more ASCII decimal digits that fit an int64. It reports the parsed value
// and true, or 0 and false for anything else (empty, a sign, whitespace, a
// herdr id, or an overflow). TabIDJournalValue and the zellij adapter both
// call it, so the journal's integer encoding and the adapter's acceptance
// cannot drift apart.
func DecimalTabID(id TabID) (int64, bool) {
	if id == "" {
		return 0, false
	}
	for i := 0; i < len(id); i++ {
		if id[i] < '0' || id[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(string(id), 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// TabIDJournalValue is how a tab id is written to the journal: zellij's
// integer ids stay the byte-identical integer they always were, herdr's ids
// journal as strings.
func TabIDJournalValue(id TabID) any {
	if n, ok := DecimalTabID(id); ok {
		return n
	}
	return string(id)
}

// LaunchSafe is the SINGLE definition of the launch-line rule; the herdr
// client and the scheduler both call it. A launch line typed into a shell
// must carry no control character, and a non-empty cwd must be absolute: it
// is typed as "cd <cwd> && ", and only an absolute cwd is a plain directory
// change ("-" is $OLDPWD, "-P" an option, a relative path consults CDPATH,
// and it resolves from wherever the shell happens to be). The error names
// WHERE (an argv index, or cwd), never the bytes. argv is checked before cwd,
// and a cwd control character before a relative cwd.
func LaunchSafe(argv []string, cwd string) error {
	for i, a := range argv {
		if hasLaunchControl(a) {
			return errs.Herdrf("argv[%d] carries a control character and cannot be typed into a herdr shell", i)
		}
	}
	if hasLaunchControl(cwd) {
		return errs.Herdrf("cwd carries a control character and cannot be typed into a herdr shell")
	}
	if cwd != "" && !filepath.IsAbs(cwd) {
		return errs.Herdrf("cwd is not an absolute path and cannot be typed into a herdr shell")
	}
	return nil
}

// hasLaunchControl reports a byte in 0x00-0x1F or 0x7F, a rune in
// U+0080-U+009F, or an undecodable byte in 0x80-0x9F — the 8-bit form of a
// C1 control (0x9B is CSI), which ranging decodes as U+FFFD and so would
// otherwise pass. Such a byte cannot begin a valid encoding, so wherever the
// range loop stops on one it is undecodable. Other invalid bytes (0xA0-0xFF)
// are not C1 controls and are not refused.
func hasLaunchControl(s string) bool {
	for i := 0; i < len(s); i++ {
		if b := s[i]; b < 0x20 || b == 0x7f {
			return true
		}
	}
	for i, r := range s {
		if (r >= 0x80 && r <= 0x9f) || (s[i] >= 0x80 && s[i] <= 0x9f) {
			return true
		}
	}
	return false
}
