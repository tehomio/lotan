// Package zellij is the scheduler's zellij control surface.
//
// Only the operations the scheduler needs, each pinned to what zellij
// actually supports (verified against 0.44):
//
//   - new-pane --tab-id spawns into a NON-ACTIVE tab and prints the new pane
//     id, so spawning never steals the user's focus;
//
//   - rename-pane -p / rename-tab -t target by id, and an EXPLICITLY-SET
//     pane name outranks any OSC title the process inside later emits —
//     which matters, because agent CLIs retitle their own pane constantly;
//
//   - close-pane has NO id form, and — the harder fact, verified against
//     0.44.3 — it is a SILENT NO-OP WITH ZERO CLIENTS ATTACHED: it closes
//     the REQUESTING CLIENT'S focused pane, so with nobody attached
//     focus-pane-id returns 0, close-pane returns 0, and the pane is still
//     there. NewPane's optional closeOnExit ties a pane's lifetime to the
//     process it runs instead, letting it be reaped headless by terminating
//     that process — but it is OPT-IN, false by
//     default, because it is only safe paired with the wrapper's own linger,
//     and that pairing is the CALLER'S to make at one call
//     site, not this module's to assume. Without it — the default, and every
//     legacy pane spawned before the flag existed — close-pane is still how
//     a pane is culled: focus the victim, close it, focus back to the home
//     pane — the one operation that disturbs focus, and it happens only on
//     reap.
//
//   - dump-screen -p prints any pane's viewport to stdout WITHOUT focusing
//     it, which is what lets the scheduler watch a pane it must not disturb.
//
// The -slaves tab keeps a plain shell "console" pane for its whole life
// (ConsolePaneSuffix). Zellij DELETES a tab when its last pane closes, so
// without that pane the tab would evaporate every time the final worker was
// reaped and be recreated on the next spawn — churning tab ids and losing
// the tab's position in the bar.
//
// # Zellij's exit code answers the wrong question
//
// This is the design rule for everything below.
// zellij's EXIT CODE ANSWERS "WAS THE COMMAND WELL-FORMED", NOT "DID
// ANYTHING HAPPEN". Two commands exit 0 while doing nothing, both measured
// against a real detached 0.44.3 session:
//
//  1. close-pane with zero clients attached, as above.
//  2. new-pane --tab-id with a NONEXISTENT tab id exits 0 and PRINTS A PANE
//     ID THAT NEVER EXISTS. Nothing is created. That is safe in this
//     scheduler only because every tab id it passes came out of list-tabs; a
//     caller CONSTRUCTING a tab id would get a plausible-looking id for a
//     pane it can never find.
//
// So: assert against a fresh Snapshot, never against the absence of an error
// from a write. NewPane returning an id and ClosePane returning nil are both
// statements about the COMMAND, not about the session.
//
// # Where this package stops, and why (the reap boundary)
//
// The code that ACTS on the rule above — dumping a fresh snapshot after a
// reap and asserting the pane is gone — belongs to the reconciler, and it is
// deliberately not here. A client that re-snapshotted
// inside ClosePane would be guessing at a retry policy (how many times? how
// long between?) that only the reconciler's tick can own, and it would make
// every cull cost an extra list-panes whether or not the caller cared.
//
// What this package therefore lands is the two halves it can own honestly:
// the caveats as doc comments at the decision site (NewPane, ClosePane), and
// a Fake (fake_client.go) that MODELS THE TIE rather than recording the call — its
// ClosePane REMOVES the pane, so the test a caller writes against a
// real client ("gone from the next snapshot") is already the test its double
// answers. Nothing here reports success on the strength of an exit code that
// the fake would not also make true.
//
// # Leading-hyphen flag injection is refused ELSEWHERE, and guarded HERE
//
// Session and tab names reach argv as VALUES. A session name beginning with
// a hyphen would be read by zellij as a flag instead; for a tab name the two
// mechanisms in the next section remove that reading. For a CONFIGURED value
// those refusals live in internal/config, which validates the session and
// tab settings — this package does NOT re-validate a CONFIGURED value FOR
// VALIDATION PURPOSES, and must not quietly reject one at call time on the
// grounds that it looks wrong, because that would move the refusal away from
// the layer that owns it and leave two places to disagree; an operator who
// set a bad value gets to fix it, not have it silently rewritten out from
// under them. THE EXCEPTION IS SCRUBBING: NewTab and RenameTab do quietly
// strip what term.ScrubName strips from a configured tab name on the way
// to argv (see the scrubbing section below) — that is not a judgment about
// whether the operator's value is acceptable, only a guarantee about what an
// argv element can safely contain, and it is the one quiet rewrite this
// package is allowed to make on a configured value. What this package owes
// internal/config's arrangement otherwise is that a value it let through
// cannot be re-read as a flag once this package puts it in argv. That used
// to rest on every name arriving as a SINGLE, STANDALONE element, never
// concatenated into the preceding flag — a property that delivers
// flag-safety only CONDITIONALLY, on the value not itself beginning with a
// hyphen. The two mechanisms in the next section deliver it unconditionally,
// so the standalone property is NARROWED rather than dropped: it is
// retained, and still asserted by the argv tests, for --session, --cwd and
// --tab-id, for the reasons the next section's "NOT CHANGED, deliberately"
// paragraph gives value by value.
//
// # The guard at the argv boundary
//
// term.ScrubName only DELETES, and deletion can MOVE a hyphen to the
// front: a control character standing between the start of a name and a
// hyphen is deleted, and the hyphen becomes first. ScrubName's own doc
// comment records the input and the passes. So a name that never led with a
// hyphen can arrive at an argv site leading with one, and there a hyphen is
// what zellij's clap parser reads as a flag. Two measured 0.44.3 results,
// each stated as measured rather than generalized: rename-tab -t 0 --help
// EXITS 0 AND RENAMES NOTHING — the parser eats the name as a flag and the
// rename is silently lost; and new-pane --name -p binds the "-p" to
// --plugin, a misparse into a DIFFERENT flag, which that invocation then
// happens to surface as a conflict with the spawned command.
//
// The name-shaped elements this package builds are therefore placed where
// that reading is unavailable. Which of the two spellings applies follows
// from the ARGUMENT SHAPE the subcommand gives the name, because "--" is the
// end-of-FLAGS marker: it guards POSITIONALS, and it cannot carry an
// OPTION's value at any site.
//
//   - A name taken as a BARE POSITIONAL (rename-pane, rename-tab,
//     write-chars) gets a literal "--" in front of it: everything after the
//     end-of-flags marker is a value.
//   - A name taken as an OPTION VALUE (new-tab's and new-pane's --name)
//     rides inside its own flag word as --name=<value>, everything after
//     the first "=" being literal to clap. "--" cannot do this job at
//     either site: --name -- -x makes the -x a POSITIONAL rather than
//     --name's value, and -- --name -x stops --name being a flag at all.
//     (Both subcommands do also spend a "--" of their own — new-tab's
//     grammar on an initial command, new-pane's on the spawned argv NewPane
//     emits — but that is corroboration, not the reason.)
//
// NEITHER SPELLING CHANGES A BYTE OF THE NAME, which is the whole reason to
// prefer them. A guard inside ScrubName would be either a refusal — which
// the scrubbing section below rules out for tracker text, at length and for
// the same reasons term.ScrubName's own doc gives — or a second
// substitution policy bolted onto a function whose doc argues for deletion
// rather than substitution; and the scrub cannot know that its result will
// become an argv word. Rewriting the value here instead (strip the hyphens,
// prefix a space, prefix U+2011) would be a second silent rewrite layered on
// the scrub, would need a policy nobody has decided, and would degrade a
// legitimate name that starts with a hyphen.
//
// NOT CHANGED, deliberately, so the omission does not read as an oversight:
// focus-pane-id, dump-screen, close-pane, the literal 13 that WriteChars
// presses, --session, --cwd and --tab-id. Most of those are fixed literals
// this package writes, ids round-tripped out of zellij's own JSON, or — for
// --session — a value internal/config already refuses: the same provenance
// acceptance internal/beads records for bd ids. --cwd is the one with none
// of that behind it. It is a caller-supplied path, and no layer in this
// module refuses a leading-hyphen one today. It is left alone because it
// carries neither half of what made the names worth guarding. A name is
// tracker text that can GAIN a leading hyphen on the way here, promoted by
// the scrub; a cwd is a path, and nothing upstream of it scrubs, so nothing
// upstream of it can promote a hyphen. And where new-pane --name -p
// bound the -p to --plugin SILENTLY, --cwd -p FAILS CLOSED (measured against
// 0.44.3): clap absorbs the -p as --plugin and then errors, because
// consuming the word starves --cwd of its own required value. A
// hyphen-leading cwd is a loud NewPane failure, never a silent misparse. If
// either of those ever stops holding, the guard belongs where the path is
// built rather than here.
//
// Tracked as tevel-0ffng. The gap is operator-observable because this package
// is reachable from the command package since the conductor verbs.
//
// # Tracker text is scrubbed here too, and that is a different invariant
//
// term.ScrubName strips what a name-shaped value may not carry — its
// own doc comment is the authority on that set and this package does
// not restate it — out of every
// NAME-SHAPED argv element this package builds THAT IS NOT THE SESSION NAME:
// NewPane's --name, NewTab's --name, RenamePane's and RenameTab's name
// argument, and the line WriteChars types. That is a SCRUB, not a refusal,
// and it does not contradict the refusal section further above — the two
// apply to different inputs. --session is a third, deliberate exception
// alongside the two the BOUNDARY bullet below already names — see there for
// why.
//
//   - internal/config's leading-hyphen refusal is UNCHANGED and still owned
//     there. But scrubbing is not neutral about hyphens the way it is about
//     the characters it deletes: it removes no hyphen, and it can still
//     PROMOTE one to the front, by deleting the character that stood in
//     front of it. Tracker text has no config layer to refuse it, so that
//     case is answered at this file's argv sites instead — see the section
//     above. Do not read this bullet as saying the argv boundary needs no
//     guard of its own.
//   - A CONFIGURED value (a session or tab base) came from an operator who
//     can fix a bad one, so refusing it is the right remedy and belongs one
//     layer up, as above. TRACKER text — a bead title, a PR state marker, a
//     brief the reconciler composed — has no config layer validating it and
//     no operator standing between the tracker and this call; there is no
//     other owner to defer to. Refusing it here would let anyone who can set
//     a bead title stop the fleet's whole pane lifecycle, which is worse
//     than the control character being refused; a scrub cannot be abused
//     that way.
//   - The scrub runs at BOTH ends, deliberately: naming.RenderPaneTitle
//     scrubs the tracker-derived segments when a title is rendered, and this
//     boundary scrubs every name-shaped argv element AGAIN, whoever built it
//     — including a marker that came from config and a brief the reconciler
//     composed, neither of which the renderer ever sees. Either alone leaves
//     one half open; this is the same argument term.ScrubTerminalText's
//     own doc comment already makes for report text, applied one layer over.
//   - The guarantee has a BOUNDARY: names and the typed line are scrubbed;
//     the spawned argv after "--" and the cwd are NOT — see NewPane for the
//     argv, and the "NOT CHANGED, deliberately" paragraph above for the cwd.
//     The SESSION NAME is a third exception, deliberate for the opposite
//     reason: it is not benign text like a tab name, it is an ADDRESSING
//     IDENTIFIER that has to match exactly what zellij already knows the
//     session as. Scrubbing it would risk silently targeting a different
//     session, or none — a correctness failure, not a safety win — so
//     argv's --session <name> (built in the argv method below) carries the
//     session string unscrubbed.
//   - The old no-caller claim was already false before the command package
//     imported this package: scheduler's anchor and spawn paths call NewTab
//     and NewPane; its retitle paths call RenamePane and RenameTab; and the
//     compaction reset, brief, and refresh paths call WriteChars.
package zellij

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/term"
)

const (
	// Bin is the zellij executable, always argv[0].
	Bin = "zellij"
	// EnvPaneID names the pane the scheduler itself runs in.
	EnvPaneID = "ZELLIJ_PANE_ID"
	// EnvSession names the session the scheduler itself runs in.
	EnvSession = "ZELLIJ_SESSION_NAME"
	// EnvInside is set by zellij inside any pane; its PRESENCE, not its
	// value, is what InsideZellij tests.
	EnvInside = "ZELLIJ"
	// ConsolePaneSuffix names the plain shell console pane a slaves tab
	// keeps for its whole life, so zellij does not delete the tab when the
	// last worker is reaped (see the package doc comment). It has NO READER
	// anywhere in this module today: Fake.NewTab titles that console pane
	// "bash", not this
	// constant. Treat it as a name reserved for the reconciler,
	// which will need to recognise the console pane when it counts workers
	// — not as an active contract yet.
	ConsolePaneSuffix = "console"

	// TerminalPanePrefix is stamped in front of a terminal pane's bare
	// zellij id to build the id this package hands around — see PaneKey's
	// own doc comment for why the prefix is not decoration: plugin and
	// terminal ids overlap in zellij's own numbering, so a bare id would
	// collide. Every spelling of this prefix in the package — PaneKey,
	// HomePaneID, NewPane's id-shape check, and the Fake's own pane ids —
	// must agree with this constant rather than repeat the literal, because
	// a typo in any one spelling is a pane the scheduler can never find.
	TerminalPanePrefix = "terminal_"
	// PluginPanePrefix is TerminalPanePrefix's counterpart for a plugin
	// pane. See TerminalPanePrefix's doc comment.
	PluginPanePrefix = "plugin_"
)

// PaneInfo is one pane as list-panes reports it. Value semantics.
//
// NOTE for anyone constructing one by hand: zellij reports panes as
// selectable by default, but Go's zero value for IsSelectable is FALSE. A
// PaneInfo built from a bare struct literal is therefore NOT a worker
// candidate unless IsSelectable is set explicitly. Every construction site in
// this package sets it deliberately.
type PaneInfo struct {
	PaneID          string
	Title           string
	TabID           int64
	TabName         string
	IsPlugin        bool
	IsFocused       bool
	IsFloating      bool
	IsSuppressed    bool
	IsSelectable    bool
	Exited          bool
	ExitStatus      *int64
	TerminalCommand *string
}

// IsWorkerCandidate reports whether p is a real, visible terminal pane — not
// a tab-bar/status-bar plugin, not hidden.
func (p PaneInfo) IsWorkerCandidate() bool {
	return !p.IsPlugin && p.IsSelectable && !p.IsSuppressed
}

// TabInfo is one tab as list-tabs reports it.
type TabInfo struct {
	TabID    int64
	Name     string
	Position int64
	Active   bool
}

// Snapshot is one consistent read of the session: every pane and every tab.
//
// The type and the Client method that produces it share a name. Go permits
// it — a method name lives in the type's method set, not the package block.
type Snapshot struct {
	Panes []PaneInfo
	Tabs  []TabInfo
}

// Pane returns the pane with this id. The EMPTY id is never found —
// a caller holding no pane id must not accidentally match one.
func (s Snapshot) Pane(paneID string) (PaneInfo, bool) {
	if paneID == "" {
		return PaneInfo{}, false
	}
	for _, pane := range s.Panes {
		if pane.PaneID == paneID {
			return pane, true
		}
	}
	return PaneInfo{}, false
}

// Tab returns the tab with this id. A NIL id is never found —
// the pointer stands in for "no tab" so that tab 0, a real tab, stays
// distinguishable from it.
func (s Snapshot) Tab(tabID *int64) (TabInfo, bool) {
	if tabID == nil {
		return TabInfo{}, false
	}
	for _, tab := range s.Tabs {
		if tab.TabID == *tabID {
			return tab, true
		}
	}
	return TabInfo{}, false
}

// PanesInTab returns the WORKER-CANDIDATE panes of one tab, in snapshot
// order. Plugins and hidden panes are filtered out here rather than by the
// caller, because every caller wants the same filter and the one that forgot
// it would count the tab bar as a worker.
func (s Snapshot) PanesInTab(tabID int64) []PaneInfo {
	out := []PaneInfo{}
	for _, pane := range s.Panes {
		if pane.TabID == tabID && pane.IsWorkerCandidate() {
			out = append(out, pane)
		}
	}
	return out
}

// PaneKey builds the id this package uses for a pane: "plugin_<id>" when the
// record is a plugin, "terminal_<id>" otherwise.
//
// The prefix is not decoration. Plugin and terminal ids OVERLAP in zellij's
// own numbering — plugin 0 and terminal 0 are two different panes — so a bare
// id would collide and the scheduler would dump the tab bar's screen looking
// for a worker.
func PaneKey(id int64, isPlugin bool) string {
	prefix := TerminalPanePrefix
	if isPlugin {
		prefix = PluginPanePrefix
	}
	return prefix + strconv.FormatInt(id, 10)
}

// Client is the zellij surface the scheduler drives: exactly the twelve
// operations it calls, and no more. Implemented by CLI (shells out) and by
// Fake (an in-memory session, fake.go).
type Client interface {
	// InsideZellij reports whether this process is running inside a zellij
	// pane at all.
	InsideZellij() bool
	// RequireInside is InsideZellij as a refusal.
	RequireInside() error
	// HomePaneID is the pane the scheduler itself occupies, normalised.
	HomePaneID() (string, error)
	// Session is the session this client addresses: the one it was built with, else its environment's
	// EnvSession; "" when neither is known.
	Session() string
	// Snapshot reads every pane and every tab.
	Snapshot() (Snapshot, error)
	// DumpScreen returns a pane's viewport WITHOUT focusing it.
	DumpScreen(paneID string) (string, error)
	// NewTab creates a tab and returns its id. An EMPTY cwd means "not
	// given".
	NewTab(name, cwd string) (int64, error)
	// NewPane spawns argv in a pane of tabID and returns the new pane id.
	//
	// closeOnExit is LAST because Go has no keyword-only arguments, and it
	// is the parameter that most needs to be explicit:
	// it is OPT-IN, false by default, and it MUST be paired with the
	// wrapper's own linger AT THE SAME CALL SITE. Without that pairing an
	// agent that crashes vanishes its own pane instantly and the
	// dead-worker circuit breaker never sees it. An EMPTY cwd means "not
	// given".
	NewPane(tabID int64, name string, argv []string, cwd string, closeOnExit bool) (string, error)
	// RenamePane sets a pane's title by id.
	RenamePane(paneID, name string) error
	// RenameTab sets a tab's name by id.
	RenameTab(tabID int64, name string) error
	// FocusPane moves focus to a pane by id.
	FocusPane(paneID string) error
	// WriteChars types one line into a pane and presses Enter.
	WriteChars(paneID, text string) error
	// ClosePane closes a pane and restores focus. An EMPTY restoreFocusTo
	// means "do not restore".
	ClosePane(paneID, restoreFocusTo string) error
}

// CLI is the real Client: a thin, testable wrapper over "zellij action".
type CLI struct {
	runner  process.Runner
	env     map[string]string
	session string
}

var (
	_ Client = (*CLI)(nil)
	_ Client = (*Fake)(nil)
)

// NewCLI builds a client over a Runner.
//
// The three "not given" spellings:
//
//   - a NIL runner means process.Default;
//   - a NIL env means the PROCESS environment, parsed into a map. A NON-NIL EMPTY map
//     means an EMPTY environment, which is how a test proves the
//     outside-zellij refusal — the two look identical in a diff and are not;
//   - an EMPTY session means "take it from env[EnvSession]".
//
// DOCUMENTED SIMPLIFICATION on the last one: Go's empty string stands in for
// "not given", so an EXPLICITLY-EMPTY session is indistinguishable from an
// absent one. No caller has that case —
// a session name comes from config validation or from the environment, and
// neither can produce "" while meaning it.
func NewCLI(runner process.Runner, session string, env map[string]string) *CLI {
	if runner == nil {
		runner = process.Default
	}
	if env == nil {
		env = environMap()
	}
	return &CLI{runner: runner, env: env, session: ResolveSession(session, env)}
}

// ResolveSession is the one statement of the session-resolution rule: the
// bound session when one is given, else env[EnvSession] ("" when neither is
// known). NewCLI binds every client through it, so a caller that needs the
// session of a client it built reads CLI.Session (or BoundSession on an
// adapted client) instead of re-deriving it; a caller with no client to ask,
// such as an operator banner, calls this.
func ResolveSession(session string, env map[string]string) string {
	if session != "" {
		return session
	}
	return env[EnvSession]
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

// EnvironMap returns the process environment in the form accepted by CLI.
// The implementation remains in environMap because static environment guards
// use that declaration as their taint anchor.
func EnvironMap() map[string]string { return environMap() }

// InsideZellij reports whether EnvInside is PRESENT in the environment (its
// presence, not its truthiness, so ZELLIJ="" still counts) or a session is known.
func (c *CLI) InsideZellij() bool {
	_, present := c.env[EnvInside]
	return present || c.session != ""
}

// RequireInside refuses to run outside zellij, with the explanation.
func (c *CLI) RequireInside() error {
	if c.InsideZellij() {
		return nil
	}
	return errs.Zellijf(
		"not running inside a zellij session — the scheduler's home pane is " +
			"where it anchors its tabs. Start it from a pane inside zellij.",
	)
}

// PaneIDFromEnv returns the pane id in env[EnvPaneID], normalised to this
// package's prefixed form: zellij exports a BARE number in EnvPaneID, where
// every id this package hands around carries its kind (see PaneKey). An id
// that already contains an underscore is assumed to be prefixed already and is
// returned unchanged. "" when EnvPaneID is unset or empty; no other variable
// is read.
func PaneIDFromEnv(env map[string]string) string {
	raw := env[EnvPaneID]
	if raw == "" {
		return ""
	}
	if strings.Contains(raw, "_") {
		return raw
	}
	return TerminalPanePrefix + raw
}

// foreignSessionRefusal is HomePaneID's refusal when this process runs in a zellij
// session other than the one the client is bound to. Both names are %q-quoted
// because they are environment- or operator-sourced and may carry escape sequences.
const foreignSessionRefusal = "home pane is in zellij session %q, not the bound session %q — run this from a pane inside the session it should live in"

// PaneIDFromEnvInSession is PaneIDFromEnv for an environment that belongs to session: it is "" unless
// session is non-empty and env[EnvSession] equals it exactly. zellij numbers panes per session, so a
// ZELLIJ_PANE_ID from another session names a different pane that merely shares the number.
func PaneIDFromEnvInSession(env map[string]string, session string) string {
	if session == "" || env[EnvSession] != session {
		return ""
	}
	return PaneIDFromEnv(env)
}

// Session is the resolved session NewCLI settled on.
func (c *CLI) Session() string { return c.session }

// HomePaneID is the scheduler's own pane, normalised by PaneIDFromEnv.
//
// The pane id comes from the environment of the session this process was
// launched in, and zellij pane ids are small per-session integers, so when
// $ZELLIJ_SESSION_NAME is set and names a session other than the one this
// client is bound to, the id would name an unrelated pane in the bound
// session: that is refused, as a scheduler error (no zellij action failed)
// and with no zellij call of its own. An unset
// $ZELLIJ_SESSION_NAME is left to the callers' snapshot membership check.
func (c *CLI) HomePaneID() (string, error) {
	if ambient := c.env[EnvSession]; ambient != "" && c.session != "" && ambient != c.session {
		return "", errs.Schedulerf(foreignSessionRefusal, ambient, c.session)
	}
	id := PaneIDFromEnv(c.env)
	if id == "" {
		return "", errs.Zellijf("%s is unset; cannot identify the home pane", EnvPaneID)
	}
	return id, nil
}

// Snapshot reads every pane and every tab, in that order.
func (c *CLI) Snapshot() (Snapshot, error) {
	paneRecords, err := c.json([]string{"action", "list-panes", "-a", "-j"})
	if err != nil {
		return Snapshot{}, err
	}
	panes := make([]PaneInfo, 0, len(paneRecords))
	for _, raw := range paneRecords {
		pane, err := paneFrom(raw)
		if err != nil {
			return Snapshot{}, err
		}
		panes = append(panes, pane)
	}

	tabRecords, err := c.json([]string{"action", "list-tabs", "-a", "-j"})
	if err != nil {
		return Snapshot{}, err
	}
	tabs := make([]TabInfo, 0, len(tabRecords))
	for _, raw := range tabRecords {
		tab, err := tabFrom(raw)
		if err != nil {
			return Snapshot{}, err
		}
		tabs = append(tabs, tab)
	}
	return Snapshot{Panes: panes, Tabs: tabs}, nil
}

// paneRecord is the wire shape of one list-panes record. Pointer fields are
// the ones whose absence (or null) is meaningful.
type paneRecord struct {
	ID              *int64  `json:"id"`
	IsPlugin        bool    `json:"is_plugin"`
	Title           string  `json:"title"`
	TabID           int64   `json:"tab_id"`
	TabName         string  `json:"tab_name"`
	IsFocused       bool    `json:"is_focused"`
	IsFloating      bool    `json:"is_floating"`
	IsSuppressed    bool    `json:"is_suppressed"`
	IsSelectable    *bool   `json:"is_selectable"`
	Exited          bool    `json:"exited"`
	ExitStatus      *int64  `json:"exit_status"`
	TerminalCommand *string `json:"terminal_command"`
}

// tabRecord is the wire shape of one list-tabs record.
type tabRecord struct {
	TabID    int64  `json:"tab_id"`
	Name     string `json:"name"`
	Position int64  `json:"position"`
	Active   bool   `json:"active"`
}

// paneFrom decodes one list-panes record. A record that does not fit
// paneRecord, or that carries no id, is refused: a degraded value would
// attribute a pane to the wrong identity. is_selectable absent or null means
// selectable.
func paneFrom(raw json.RawMessage) (PaneInfo, error) {
	var rec paneRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return PaneInfo{}, errs.Zellijf("zellij returned a pane record shachar cannot read: %v", err)
	}
	if rec.ID == nil {
		return PaneInfo{}, errs.Zellijf("zellij returned a pane with no id")
	}
	return PaneInfo{
		PaneID:          PaneKey(*rec.ID, rec.IsPlugin),
		Title:           rec.Title,
		TabID:           rec.TabID,
		TabName:         rec.TabName,
		IsPlugin:        rec.IsPlugin,
		IsFocused:       rec.IsFocused,
		IsFloating:      rec.IsFloating,
		IsSuppressed:    rec.IsSuppressed,
		IsSelectable:    rec.IsSelectable == nil || *rec.IsSelectable,
		Exited:          rec.Exited,
		ExitStatus:      rec.ExitStatus,
		TerminalCommand: rec.TerminalCommand,
	}, nil
}

// tabFrom decodes one list-tabs record.
func tabFrom(raw json.RawMessage) (TabInfo, error) {
	var rec tabRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return TabInfo{}, errs.Zellijf("zellij returned a tab record shachar cannot read: %v", err)
	}
	return TabInfo(rec), nil
}

// DumpScreen returns the text currently on a pane's screen, without focusing
// it.
//
// dump-screen takes -p and prints to stdout when --path is omitted, so
// reading a pane costs the user's cursor nothing — the same no-focus property
// rename-pane -p and write-chars -p already rely on, and what lets the
// scheduler watch a pane it must never disturb.
//
// The VIEWPORT ONLY. --full would add the scrollback, which is unbounded and
// mostly history, where the only question here is what is on screen NOW.
//
// Returned VERBATIM, not stripped: a stall check that compares one dump
// against the last needs the bytes zellij printed, not a normalised form.
//
// KNOWN-UNTESTED CONTRACT: for a WELL-FORMED pane id whose pane has since
// gone, zellij 0.44.3 exits 0 and prints a single newline — it does NOT fail.
// The stall check depends on that (a pane that vanished between the snapshot
// and the dump must not raise mid-phase), and the suite's Fake models it, but
// NO TEST DRIVES THAT RESPONSE THROUGH THIS METHOD, because doing so needs a
// live zellij session. Verified by hand against 0.44.3; treat it as an
// assumption about the tool rather than something the suite proves.
func (c *CLI) DumpScreen(paneID string) (string, error) {
	return c.text([]string{"action", "dump-screen", "-p", paneID})
}

// NewTab creates a tab and returns the id zellij printed for it.
//
// name is scrubbed with term.ScrubName before it reaches argv (see the
// package doc comment's "Tracker text is scrubbed here too" section), the
// same as RenameTab's name argument — the two take the same class of value
// and must not disagree on whether it gets scrubbed. This is defence in
// depth, not a behaviour change for control-free input, ONLY FOR THE BASE:
// internal/fleets' RequireTabBase already refuses a control character in a
// tab BASE before it ever reaches here. It does not refuse everything
// ScrubName strips; where the two sets diverge, term.ScrubName's own doc
// comment is the authority. It is NOT a claim about the full tab name this
// method actually receives: naming.DecorateTab appends marker strings
// (config/types.go) onto that base, and those markers are validated nowhere —
// bead tevel-vehyy tracks closing that gap. Until it does, this scrub is the
// only thing standing between an unvalidated marker and argv.
//
// It reaches argv as --name=<name>, attached, so a scrubbed name that begins
// with a hyphen cannot be read as a flag — see the package doc comment's
// "The guard at the argv boundary" section for why the guard is here and in
// this spelling.
func (c *CLI) NewTab(name, cwd string) (int64, error) {
	args := []string{"action", "new-tab", "--name=" + term.ScrubName(name)}
	if cwd != "" {
		args = append(args, "--cwd", cwd)
	}
	out, err := c.text(args)
	if err != nil {
		return 0, err
	}
	// The id is the LAST line of the trimmed output: slice after the final
	// "\n" (a "\r\n" terminator was already removed by TrimSpace). Empty
	// output and an unparseable last line share one message.
	stripped := strings.TrimSpace(out)
	if stripped == "" {
		return 0, errs.Zellijf("could not read new tab id from %q", out)
	}
	tabID, perr := strconv.ParseInt(strings.TrimSpace(stripped[strings.LastIndexByte(stripped, '\n')+1:]), 10, 64)
	if perr != nil {
		return 0, errs.Zellijf("could not read new tab id from %q", out)
	}
	return tabID, nil
}

// NewPane spawns argv in a new pane of tabID and returns its id.
//
// closeOnExit ties the pane's lifetime to the SPAWNED PROCESS (verified
// against 0.44.3), so the pane vanishes headless when that process exits
// rather than sitting closed-but-present for a close-pane that does nothing
// with zero clients attached — see the package doc comment.
//
// It is OPT-IN and false by default, and it is only safe once PAIRED WITH THE
// WRAPPER'S OWN LINGER: without that pairing, an agent that
// crashes vanishes its own pane instantly and the dead-worker circuit breaker
// never sees it. The one caller that sets this derives both
// halves from a single local and puts --linger on the argv IN THE SAME
// BREATH — the pairing is a property of one call site, not of merge ordering,
// which is why this parameter exists rather than a package-level default.
//
// REMEMBER what an id coming back means: new-pane --tab-id with a nonexistent
// tab id exits 0 and prints a pane id that never existed. The id is evidence
// the command was well-formed, not that a pane appeared.
//
// name is scrubbed with term.ScrubName before it reaches argv (see the
// package doc comment's "Tracker text is scrubbed here too" section) — argv
// and cwd deliberately are NOT. argv is a COMMAND this fleet built, not
// text, and silently rewriting a command is a worse failure than the one
// scrubbing exists to prevent. cwd is a PATH, built upstream rather than
// scrubbed, and a leading-hyphen one makes this command fail loudly rather
// than misparse quietly — the package doc comment's "NOT CHANGED,
// deliberately" paragraph carries that argument and what it was measured
// against.
//
// name reaches argv as --name=<name>, attached, so a scrubbed name that
// begins with a hyphen cannot be read as a flag; the attached form rather
// than a "--" because "--" here already marks the spawned argv — see the
// package doc comment's "The guard at the argv boundary" section.
func (c *CLI) NewPane(tabID int64, name string, argv []string, cwd string, closeOnExit bool) (string, error) {
	command := []string{
		"action", "new-pane", "--tab-id", strconv.FormatInt(tabID, 10),
		"--name=" + term.ScrubName(name),
	}
	if cwd != "" {
		command = append(command, "--cwd", cwd)
	}
	if closeOnExit {
		command = append(command, "--close-on-exit")
	}
	// The "--" separator and the spawned argv are ALWAYS LAST, unaffected
	// by where --close-on-exit lands.
	command = append(command, "--")
	command = append(command, argv...)

	out, err := c.text(command)
	if err != nil {
		return "", err
	}
	stripped := strings.TrimSpace(out)
	paneID := strings.TrimSpace(stripped[strings.LastIndexByte(stripped, '\n')+1:])
	if !strings.HasPrefix(paneID, TerminalPanePrefix) && !strings.HasPrefix(paneID, PluginPanePrefix) {
		return "", errs.Zellijf("could not read new pane id from %q", out)
	}
	return paneID, nil
}

// RenamePane sets a pane's title by id. An explicitly-set name outranks any
// OSC title the process inside later emits, which is the whole reason the
// scheduler names panes rather than reading them.
//
// name is scrubbed with term.ScrubName before it reaches argv — see the
// package doc comment's "Tracker text is scrubbed here too" section — and
// follows a literal "--", so a scrubbed name that begins with a hyphen
// cannot be read as a flag; see that comment's "The guard at the argv
// boundary" section.
func (c *CLI) RenamePane(paneID, name string) error {
	_, err := c.text([]string{"action", "rename-pane", "-p", paneID, "--", term.ScrubName(name)})
	return err
}

// RenameTab sets a tab's name by id.
//
// name is scrubbed with term.ScrubName before it reaches argv — see the
// package doc comment's "Tracker text is scrubbed here too" section — and
// follows a literal "--", so a scrubbed name that begins with a hyphen
// cannot be read as a flag; see that comment's "The guard at the argv
// boundary" section.
func (c *CLI) RenameTab(tabID int64, name string) error {
	_, err := c.text([]string{
		"action", "rename-tab", "-t", strconv.FormatInt(tabID, 10), "--",
		term.ScrubName(name),
	})
	return err
}

// FocusPane moves focus to a pane by id. The ONLY operation here that
// disturbs the user's cursor, and it exists for ClosePane's sake.
func (c *CLI) FocusPane(paneID string) error {
	_, err := c.text([]string{"action", "focus-pane-id", paneID})
	return err
}

// WriteChars types into a pane's stdin, as if a human had, and presses Enter.
//
// Unlike ClosePane this needs no focus dance — write-chars takes -p — so
// briefing a pane never steals the user's cursor.
//
// NEWLINES ARE STRIPPED RATHER THAN SENT. A TUI agent reads Enter as SUBMIT,
// so a multi-line message would submit its first line and leave the rest
// typed into whatever prompt came back; callers send ONE line, and the
// trailing Enter — byte 13, a CARRIAGE RETURN, what the terminal actually
// delivers for the key — is what makes the agent read it.
//
// A CONTENT-FREE brief WRITES NOTHING and returns nil — there is no Enter to
// press for a message with no content, and a brief that is nothing but an
// escape must not become an empty line plus a keypress. What counts as
// content is writeLine's decision, not this function's, so the Fake answers
// "would the real client have called at all?" with the same code rather than
// a second copy of it. The wire form, and why the pipeline is ordered the
// way it is, are argued on writeLine.
//
// The typed line follows a literal "--", so a line that begins with a hyphen
// cannot be read as a flag — see the package doc comment's "The guard at the
// argv boundary" section. The Enter that follows carries no caller text and
// needs none.
func (c *CLI) WriteChars(paneID, text string) error {
	line := writeLine(text)
	if line == "" {
		return nil
	}
	if _, err := c.text([]string{"action", "write-chars", "-p", paneID, "--", line}); err != nil {
		return err
	}
	_, err := c.text([]string{"action", "write", "-p", paneID, "13"})
	return err
}

// writeLine renders the wire form of a typed line: collapsed, scrubbed,
// collapsed again. It returns "" when the text has no content to send, which
// is the signal not to call zellij at all.
//
// It is a package-level function rather than a method because BOTH the real
// CLI and the Fake need it, and they need it to be the same code. The Fake
// has to mirror the no-call outcome — a double that recorded a call the real
// client would never make is a false-green channel — and a hand-copied
// predicate in the double is a copy that can drift silently: each suite would
// keep passing right up until an input where the two disagree reaches a
// caller. One definition, two callers, nothing to drift.
//
// The collapse is strings.Fields, which separates on unicode.IsSpace.
// U+001C-U+001F are NOT separators; they stay inside a field and
// term.ScrubName deletes them afterwards.
//
// ORDER IS LOAD-BEARING — collapse, THEN scrub, THEN collapse AGAIN, THEN the
// empty check. This is the one entry point in this package where
// term.ScrubName does NOT run first: scrubbing before the first collapse
// would delete control characters that sit BETWEEN words and could FUSE
// words an adjacent real separator (a newline, say) had split. Collapsing
// first rejoins the real whitespace with single spaces, and only then does
// ScrubName remove the control characters strings.Fields does not treat as
// whitespace ("a" + U+001C + "b" is one field and scrubs to "ab").
//
// THE SECOND COLLAPSE IS NOT OPTIONAL. A field that scrubs to nothing (a
// lone ESC, say) leaves behind the space that flanked it in the join —
// ScrubName only deletes characters, it never re-closes the gap a deleted
// field leaves. Measured against the real CLI before this fix existed:
// "\x1b hello" wrote " hello" (a leading space), "a \x1b b" wrote "a  b" (a
// doubled space), and "hello \x1b" wrote "hello " (a trailing space) — all
// three broke the "collapsed onto one line" contract this function
// documents, and a leading space is meaningful in some shells and prompts.
// Re-running strings.Fields + join on the SCRUBBED string is the fix and the
// complete fix: after the first collapse every remaining space is a
// single ASCII space between fields, so a second Fields pass cannot fuse
// anything a real separator legitimately split. Merely
// strings.TrimSpace-ing the once-collapsed line would fix the leading/trailing
// case but leave a doubled space in the middle untouched.
//
// "" IS THE CONTENT-FREE SIGNAL, and callers may test it with a bare ==.
// That is a property of the second collapse rather than an oversight:
// strings.Fields and strings.TrimSpace share one space predicate
// (unicode.IsSpace), so strings.Join(strings.Fields(x), " ") can only be ""
// or a string that begins and ends on a non-space rune. strings.TrimSpace-ing this
// function's result could never change it. The case that would argue for a
// strip — two escapes separated by a real space, which scrub down to a lone
// space — is already "" on return, because the second Fields pass finds no
// fields in " " at all.
func writeLine(text string) string {
	collapsed := strings.Join(strings.Fields(text), " ")
	scrubbed := term.ScrubName(collapsed)
	return strings.Join(strings.Fields(scrubbed), " ")
}

// ClosePane closes a pane by id: zellij can only close the FOCUSED pane, so
// this focuses the victim, closes it, and focuses back.
//
// AND IT MAY DO NOTHING AT ALL. With zero clients attached, close-pane is a
// silent no-op that still exits 0 (see the package doc comment). A nil return
// from this method means the commands were well-formed, NOT that the pane is
// gone; the caller that cares must re-read Snapshot. Panes spawned with
// NewPane's closeOnExit are reaped by terminating their process instead, and
// do not come through here.
//
// TestASuccessfulCloseDoesNotMeanThePaneIsGone pins that, so the caveat is a
// test rather than only a paragraph.
//
// Focus is restored EVEN WHEN THE CLOSE FAILS, and any error from that second
// focus is SWALLOWED — never leave the user parked in the slaves tab because
// a close failed. Go has no finally: this saves the close's error and does the
// restore explicitly rather than deferring it, because the restore has to run
// before the single return decides the result, and there is exactly one exit
// path to sequence — a defer here would hide that ordering behind a mechanism
// the function does not otherwise need.
//
// The initial focus is OUTSIDE that guarantee, so it sits outside
// the restore: if the victim cannot be focused, nothing was closed and there is
// nothing to restore from.
func (c *CLI) ClosePane(paneID, restoreFocusTo string) error {
	if err := c.FocusPane(paneID); err != nil {
		return err
	}
	_, closeErr := c.text([]string{"action", "close-pane"})
	if restoreFocusTo != "" && restoreFocusTo != paneID {
		_ = c.FocusPane(restoreFocusTo)
	}
	return closeErr
}

// argv prefixes args with the binary and, when a session is known, the
// --session selector.
//
// The session name is its OWN ELEMENT. Nothing here builds a shell string,
// and nothing here quotes: the whole argv is passed to exec as a list, which
// is what makes a name containing a space or a quote harmless.
//
// The only value THIS function contributes is the session name, and a
// session beginning with a hyphen is the one shape it cannot make safe;
// internal/config refuses that one. Read this as a statement about the
// prefix built below and nothing else — it says nothing about args, whose
// NAME-SHAPED values are placed out of flag position by the methods that
// build them, for the reasons the package doc comment's "The guard at the
// argv boundary" section gives. Where every OTHER caller-supplied value in
// args sits is settled by the method that builds it; the package doc
// comment's "NOT CHANGED, deliberately" paragraph accounts value by value
// for the ones no such placement covers.
func (c *CLI) argv(args []string) []string {
	out := make([]string, 0, len(args)+3)
	out = append(out, Bin)
	if c.session != "" {
		out = append(out, "--session", c.session)
	}
	return append(out, args...)
}

// text runs one zellij action and returns its stdout.
//
// The Options are ZERO-VALUED: no cwd, no environment override, the default
// timeout, and CHECKED (process.Options.NoCheck is false by default, so a
// non-zero exit is an error).
//
// A failing command becomes errs.ErrZellij carrying the failure's Describe()
// text. Any OTHER error the Runner returns is wrapped as
// errs.ErrZellij with the cause intact, so errors.Is/As can still reach it.
func (c *CLI) text(args []string) (string, error) {
	result, err := c.runner.Run(c.argv(args), process.Options{})
	if err != nil {
		var failed *process.CommandFailed
		if errors.As(err, &failed) {
			return "", errs.Zellijf("%s", failed.Result.Describe())
		}
		return "", errs.Wrap(errs.KindZellij, err, "%s failed", strings.Join(args, " "))
	}
	return result.Stdout, nil
}

// json runs one zellij action and decodes its stdout as a list of records.
//
// The stdout is passed to the decoder UNSTRIPPED. json.Unmarshal rejects
// trailing content after the value.
//
// A DECODE FAILURE is errs.ErrZellij naming the args and the first
// rawOutputCap CODE POINTS of the raw output. The message joins the ARGS,
// WITHOUT the zellij prefix, and the suite matches on it.
//
// A top-level ARRAY yields its OBJECT elements, dropping any non-object; ANY
// OTHER shape, INCLUDING A TOP-LEVEL OBJECT, yields an EMPTY slice with NO
// error: a zellij that answered with an object would be a version skew the
// caller sees as "no panes", where a zellij that answered with prose is a
// broken invocation.
func (c *CLI) json(args []string) ([]json.RawMessage, error) {
	raw, err := c.text(args)
	if err != nil {
		return nil, err
	}
	var top json.RawMessage
	if err := json.Unmarshal([]byte(raw), &top); err != nil {
		return nil, jsonError(args, raw)
	}
	records := []json.RawMessage{}
	var items []json.RawMessage
	if err := json.Unmarshal(top, &items); err != nil {
		return records, nil
	}
	for _, item := range items {
		trimmed := bytes.TrimLeft(item, " \t\r\n")
		if len(trimmed) > 0 && trimmed[0] == '{' {
			records = append(records, item)
		}
	}
	return records, nil
}

// rawOutputCap caps, in CODE POINTS, the raw zellij stdout quoted into a
// decode error. This package's own policy: it bounds untrusted subprocess text
// on its way into an error message, and is free to diverge from any other
// package's cap that happens to share the value.
const rawOutputCap = 200

// jsonError renders the "did not return JSON" message. The truncation is
// rawOutputCap CODE POINTS, not bytes — term.Head slices code points, so a
// multi-byte prefix is never cut mid-rune. It stays a named constructor even with json as its only
// caller, because it names the message this package's tests assert on.
func jsonError(args []string, raw string) error {
	return errs.Zellijf("%s did not return JSON: %q", strings.Join(args, " "), term.Head(raw, rawOutputCap))
}
