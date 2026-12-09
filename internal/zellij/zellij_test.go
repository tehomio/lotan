package zellij

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/term"
)

// The suite's pane and tab fixtures.
const (
	panesJSON = `[
		{"id": 0, "is_plugin": true, "title": "zellij:tab-bar", "tab_id": 2,
		 "tab_name": "Agentic", "is_selectable": false},
		{"id": 7, "is_plugin": false, "title": "scheduler", "tab_id": 2,
		 "tab_name": "Agentic", "is_selectable": true, "is_focused": true},
		{"id": 11, "is_plugin": false, "title": "tevel-a1 · work", "tab_id": 5,
		 "tab_name": "Agentic-slaves", "is_selectable": true, "exited": true,
		 "exit_status": 1}
	]`
	tabsJSON = `[
		{"tab_id": 2, "name": "Agentic", "position": 1, "active": true},
		{"tab_id": 5, "name": "Agentic-slaves", "position": 2}
	]`
)

// newTestClient builds the standard fixture: session "s", ZELLIJ_PANE_ID "7",
// list-panes and list-tabs scripted with the fixtures above.
func newTestClient(t *testing.T) (*CLI, *process.RecordingRunner) {
	t.Helper()
	runner := &process.RecordingRunner{}
	runner.Register([]string{"zellij", "--session", "s", "action", "list-panes"}, panesJSON, 0)
	runner.Register([]string{"zellij", "--session", "s", "action", "list-tabs"}, tabsJSON, 0)
	return NewCLI(runner, "", map[string]string{EnvSession: "s", EnvPaneID: "7"}), runner
}

// onlyCall returns the single recorded call matching prefix, failing when
// there is not exactly one.
func onlyCall(t *testing.T, runner *process.RecordingRunner, prefix ...string) []string {
	t.Helper()
	calls := runner.CallsMatching(prefix...)
	if len(calls) != 1 {
		t.Fatalf("want exactly 1 call matching %v, got %d: %v", prefix, len(calls), calls)
	}
	return calls[0]
}

// callIndex returns the POSITION in runner.Calls of the single call matching
// prefix, failing when there is not exactly one.
//
// It is onlyCall's positional twin, and it exists because everything else in
// this suite inspects calls INDEPENDENTLY: onlyCall answers what was called,
// CallsMatching answers how often, and neither can see ORDER. Two operations
// here are defined by their sequence rather than by their arguments —
// close-pane acts on whatever is focused, and Enter submits whatever was
// typed before it — so for those the interleaving IS the behaviour.
func callIndex(t *testing.T, runner *process.RecordingRunner, prefix ...string) int {
	t.Helper()
	found := -1
	for i, call := range runner.Calls {
		if len(call) >= len(prefix) && slices.Equal(call[:len(prefix)], prefix) {
			if found >= 0 {
				t.Fatalf("want exactly 1 call matching %v, got several: %v", prefix, runner.Calls)
			}
			found = i
		}
	}
	if found < 0 {
		t.Fatalf("no call matching %v in %v", prefix, runner.Calls)
	}
	return found
}

// lastN is the tail assertion this suite makes over and over. It takes
// a length because the guard sites carry a "--" the others do not, so the
// window that reaches past the value to its FLAG is four words there and
// three elsewhere.
func lastN(call []string, n int) []string {
	if len(call) < n {
		return call
	}
	return call[len(call)-n:]
}

func paneIDs(panes []PaneInfo) []string {
	out := make([]string, 0, len(panes))
	for _, pane := range panes {
		out = append(out, pane.PaneID)
	}
	return out
}

// -- reads ------------------------------------------------------------------

func TestPluginAndTerminalIDsDoNotCollide(t *testing.T) {
	client, _ := newTestClient(t)
	snapshot, err := client.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	got := paneIDs(snapshot.Panes)
	slices.Sort(got)
	want := []string{"plugin_0", "terminal_11", "terminal_7"}
	if !slices.Equal(got, want) {
		t.Fatalf("pane ids = %v, want %v", got, want)
	}
}

// TestAPaneWithNoIDIsRefused: a record without an id used to render as
// "terminal_None"; two such records would collide, so it is now an error.
func TestAPaneWithNoIDIsRefused(t *testing.T) {
	for _, raw := range []string{`[{"tab_id": 1}]`} {
		client, runner := newTestClient(t)
		runner.Register([]string{"zellij", "--session", "s", "action", "list-panes"}, raw, 0)
		_, err := client.Snapshot()
		if !errors.Is(err, errs.ErrZellij) {
			t.Fatalf("%s: error = %v, want an errs.ErrZellij", raw, err)
		}
		if !strings.Contains(err.Error(), "no id") {
			t.Fatalf("%s: error %q does not say the id is missing", raw, err)
		}
	}
}

// TestANonObjectTopLevelIsAnEmptySnapshot: only an array yields records.
func TestANonObjectTopLevelIsAnEmptySnapshot(t *testing.T) {
	for _, raw := range []string{`{"id": 1}`, `null`} {
		client, runner := newTestClient(t)
		runner.Register([]string{"zellij", "--session", "s", "action", "list-panes"}, raw, 0)
		runner.Register([]string{"zellij", "--session", "s", "action", "list-tabs"}, raw, 0)
		snapshot, err := client.Snapshot()
		if err != nil {
			t.Fatalf("%s: Snapshot: %v", raw, err)
		}
		if len(snapshot.Panes) != 0 || len(snapshot.Tabs) != 0 {
			t.Fatalf("%s: snapshot = %+v, want empty", raw, snapshot)
		}
	}
}

func TestExitStatusIsCarriedThrough(t *testing.T) {
	client, _ := newTestClient(t)
	snapshot, err := client.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	pane, ok := snapshot.Pane("terminal_11")
	if !ok {
		t.Fatal("terminal_11 missing from the snapshot")
	}
	if !pane.Exited {
		t.Error("terminal_11 should be Exited")
	}
	if pane.ExitStatus == nil || *pane.ExitStatus != 1 {
		t.Errorf("ExitStatus = %v, want a pointer to 1", pane.ExitStatus)
	}
	// A pane that never exited carries NO exit status, which is the whole
	// reason the field is a pointer rather than an int.
	home, _ := snapshot.Pane("terminal_7")
	if home.ExitStatus != nil {
		t.Errorf("terminal_7 ExitStatus = %v, want nil", *home.ExitStatus)
	}
}

func TestSnapshotLookupsRefuseTheEmptyAndTheAbsent(t *testing.T) {
	client, _ := newTestClient(t)
	snapshot, err := client.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if _, ok := snapshot.Pane(""); ok {
		t.Error("the empty pane id must never match a pane")
	}
	if _, ok := snapshot.Tab(nil); ok {
		t.Error("a nil tab id must never match a tab")
	}
	five := int64(5)
	tab, ok := snapshot.Tab(&five)
	if !ok || tab.Name != "Agentic-slaves" || tab.Position != 2 || tab.Active {
		t.Fatalf("Tab(5) = %+v, %v", tab, ok)
	}
	two := int64(2)
	if tab, _ := snapshot.Tab(&two); !tab.Active {
		t.Error("tab 2 is the active one in the fixture")
	}
}

func TestANonIntegerExitStatusIsRefused(t *testing.T) {
	for _, raw := range []string{`1.0`, `"1"`} {
		runner := &process.RecordingRunner{}
		runner.Register([]string{"zellij", "action", "list-panes"},
			`[{"id": 1, "exit_status": `+raw+`}]`, 0)
		runner.Register([]string{"zellij", "action", "list-tabs"}, `[]`, 0)
		client := NewCLI(runner, "", map[string]string{EnvInside: ""})
		_, err := client.Snapshot()
		if !errors.Is(err, errs.ErrZellij) {
			t.Fatalf("exit_status %s: error = %v, want an errs.ErrZellij", raw, err)
		}
	}
}

func TestTerminalCommandIsCarriedOnlyForStrings(t *testing.T) {
	// A string is carried; null and absent are nil. A non-string is a
	// typed-decode error (see TestANonStringTerminalCommandIsRefused).
	runner := &process.RecordingRunner{}
	runner.Register([]string{"zellij", "action", "list-panes"},
		`[{"id": 1, "terminal_command": "zsh -l"}, {"id": 2, "terminal_command": null}, {"id": 3}]`, 0)
	runner.Register([]string{"zellij", "action", "list-tabs"}, `[]`, 0)
	client := NewCLI(runner, "", map[string]string{EnvInside: ""})
	snapshot, err := client.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if got := snapshot.Panes[0].TerminalCommand; got == nil || *got != "zsh -l" {
		t.Errorf("string terminal_command = %v, want a pointer to zsh -l", got)
	}
	if got := snapshot.Panes[1].TerminalCommand; got != nil {
		t.Errorf("null terminal_command = %q, want nil", *got)
	}
	if got := snapshot.Panes[2].TerminalCommand; got != nil {
		t.Errorf("absent terminal_command = %q, want nil", *got)
	}
}

func TestANonStringTerminalCommandIsRefused(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "list-panes"},
		`[{"id": 2, "terminal_command": 7}]`, 0)
	if _, err := client.Snapshot(); !errors.Is(err, errs.ErrZellij) {
		t.Fatalf("error = %v, want an errs.ErrZellij", err)
	}
}

// TestIsSelectableIsThreeWay pins the distinction the whole worker-candidate
// filter rests on: absent AND null both mean selectable; only an explicit
// false is not. A mutant that decodes into a plain bool would turn an absent
// key into non-selectable and empty every tab.
func TestIsSelectableIsThreeWay(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"zellij", "action", "list-panes"}, `[
		{"id": 1, "tab_id": 9},
		{"id": 2, "tab_id": 9, "is_selectable": false},
		{"id": 3, "tab_id": 9, "is_selectable": null},
		{"id": 4, "tab_id": 9, "is_selectable": true}
	]`, 0)
	runner.Register([]string{"zellij", "action", "list-tabs"}, `[]`, 0)
	client := NewCLI(runner, "", map[string]string{EnvInside: ""})
	snapshot, err := client.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	want := []bool{true, false, true, true}
	for i, pane := range snapshot.Panes {
		if pane.IsSelectable != want[i] {
			t.Errorf("pane %s IsSelectable = %v, want %v", pane.PaneID, pane.IsSelectable, want[i])
		}
	}
	// And the consequence that matters: every pane except the explicit
	// is_selectable:false one (absent, null, true) is a worker candidate.
	got := paneIDs(snapshot.PanesInTab(9))
	if !slices.Equal(got, []string{"terminal_1", "terminal_3", "terminal_4"}) {
		t.Fatalf("PanesInTab(9) = %v, want [terminal_1 terminal_3 terminal_4]", got)
	}
}

// TestWorkerCandidacyRequiresEveryCondition covers the two arms the shared
// fixture proves only INCIDENTALLY. Its one plugin record is ALSO
// non-selectable, so an IsWorkerCandidate that dropped the !IsPlugin test
// still filters the tab bar out for the other reason; and nothing in the
// fixture sets is_suppressed at all, so dropping that test changes no answer.
//
// Both mutants promote a non-worker into the worker count — the tab bar, or a
// pane zellij is hiding — and the reconciler would then rename it, brief it
// and dump-screen it looking for an agent. So each condition gets a record
// that isolates it: selectable-and-plugin, and selectable-and-suppressed.
func TestWorkerCandidacyRequiresEveryCondition(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"zellij", "action", "list-panes"}, `[
		{"id": 0, "tab_id": 9, "is_plugin": true, "is_selectable": true},
		{"id": 1, "tab_id": 9, "is_selectable": true, "is_suppressed": true},
		{"id": 2, "tab_id": 9, "is_selectable": true}
	]`, 0)
	runner.Register([]string{"zellij", "action", "list-tabs"}, `[]`, 0)
	client := NewCLI(runner, "", map[string]string{EnvInside: ""})
	snapshot, err := client.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	// The records themselves first, so a failure says which coercion went
	// wrong rather than only that the filter answered oddly.
	if plugin := snapshot.Panes[0]; !plugin.IsPlugin || !plugin.IsSelectable {
		t.Fatalf("plugin_0 = %+v, want a SELECTABLE plugin", plugin)
	}
	if hidden := snapshot.Panes[1]; !hidden.IsSuppressed || !hidden.IsSelectable {
		t.Fatalf("terminal_1 = %+v, want a SELECTABLE suppressed pane", hidden)
	}
	if got := paneIDs(snapshot.PanesInTab(9)); !slices.Equal(got, []string{"terminal_2"}) {
		t.Fatalf("PanesInTab(9) = %v, want [terminal_2]: a selectable plugin and a "+
			"selectable suppressed pane are both still non-workers", got)
	}
}

// -- environment ------------------------------------------------------------

func TestAMissingPaneIDEnvironmentVariableIsAnError(t *testing.T) {
	client := NewCLI(&process.RecordingRunner{}, "", map[string]string{EnvSession: "s"})
	_, err := client.HomePaneID()
	if !errors.Is(err, errs.ErrZellij) {
		t.Fatalf("error = %v, want an errs.ErrZellij", err)
	}
	if !strings.Contains(err.Error(), EnvPaneID) {
		t.Fatalf("error %q does not name %s", err, EnvPaneID)
	}
}

func TestRunningOutsideZellijIsRefusedWithAnExplanation(t *testing.T) {
	// A NON-NIL EMPTY env means an EMPTY environment, which is the only way
	// to construct a client that is outside zellij. A nil env would read the
	// real process environment and this test would depend on where it ran.
	client := NewCLI(&process.RecordingRunner{}, "", map[string]string{})
	if client.InsideZellij() {
		t.Fatal("a client with an empty environment and no session is not inside zellij")
	}
	err := client.RequireInside()
	if !errors.Is(err, errs.ErrZellij) {
		t.Fatalf("error = %v, want an errs.ErrZellij", err)
	}
	if !strings.Contains(err.Error(), "not running inside a zellij session") {
		t.Fatalf("error %q lacks the explanation", err)
	}
}

func TestInsideZellijTestsPresenceNotTruthiness(t *testing.T) {
	// ZELLIJ set to the empty string still counts as inside. A truthiness test would refuse to start in a
	// real pane whose ZELLIJ happened to be empty.
	client := NewCLI(&process.RecordingRunner{}, "", map[string]string{EnvInside: ""})
	if !client.InsideZellij() {
		t.Error("an empty-but-present ZELLIJ means inside")
	}
	if err := client.RequireInside(); err != nil {
		t.Errorf("RequireInside: %v", err)
	}
	// A session alone is also enough, with no ZELLIJ at all.
	session := NewCLI(&process.RecordingRunner{}, "s", map[string]string{})
	if !session.InsideZellij() {
		t.Error("a known session means inside")
	}
}

func TestNewCLIDefaults(t *testing.T) {
	t.Run("a nil env means the process environment", func(t *testing.T) {
		t.Setenv(EnvSession, "live-session")
		t.Setenv(EnvPaneID, "42")
		client := NewCLI(&process.RecordingRunner{}, "", nil)
		if client.session != "live-session" {
			t.Fatalf("session = %q, want live-session", client.session)
		}
		if got, err := client.HomePaneID(); err != nil || got != "terminal_42" {
			t.Fatalf("HomePaneID = %q, %v", got, err)
		}
	})
	t.Run("a session-less client omits the selector entirely", func(t *testing.T) {
		// Not the same as passing an empty one: --session "" would be a
		// selector for a session with no name.
		client := NewCLI(&process.RecordingRunner{}, "", map[string]string{EnvInside: ""})
		got := client.argv([]string{"action", "list-tabs"})
		if !slices.Equal(got, []string{"zellij", "action", "list-tabs"}) {
			t.Fatalf("argv = %v", got)
		}
	})
}

// -- spawning ---------------------------------------------------------------

func TestSpawningTargetsATabWithoutChangingFocus(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "new-pane"}, "terminal_12\n", 0)

	paneID, err := client.NewPane(5, "tevel-a1 · work", []string{"agent", "go"}, "/wt/a1", false)
	if err != nil {
		t.Fatalf("NewPane: %v", err)
	}
	if paneID != "terminal_12" {
		t.Fatalf("pane id = %q, want terminal_12", paneID)
	}

	call := onlyCall(t, runner, "zellij", "--session", "s", "action", "new-pane")
	i := slices.Index(call, "--tab-id")
	if i < 0 || call[i+1] != "5" {
		t.Fatalf("--tab-id not followed by 5 in %v", call)
	}
	if !slices.Equal(lastN(call, 3), []string{"--", "agent", "go"}) {
		t.Fatalf("last three = %v, want [-- agent go]", lastN(call, 3))
	}
	if calls := runner.CallsMatching("zellij", "--session", "s", "action", "focus-pane-id"); len(calls) != 0 {
		t.Fatalf("spawning must not focus anything, got %v", calls)
	}
}

// TestSpawningOmitsCloseOnExitByDefault carries the rationale:
// closeOnExit is OPT-IN, false by default, because it is only safe
// paired with the wrapper's own linger and nothing wires that pairing yet. A
// pane spawned with no opinion on the matter must not silently start
// vanishing the instant its process exits — that would bypass the dead-worker
// circuit breaker for every caller that never asked for --close-on-exit.
func TestSpawningOmitsCloseOnExitByDefault(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "new-pane"}, "terminal_12\n", 0)

	if _, err := client.NewPane(5, "tevel-a1 · work", []string{"agent", "go"}, "/wt/a1", false); err != nil {
		t.Fatalf("NewPane: %v", err)
	}

	call := onlyCall(t, runner, "zellij", "--session", "s", "action", "new-pane")
	if slices.Contains(call, "--close-on-exit") {
		t.Fatalf("--close-on-exit must be absent by default, got %v", call)
	}
	if !slices.Equal(lastN(call, 3), []string{"--", "agent", "go"}) {
		t.Fatalf("last three = %v, want [-- agent go]", lastN(call, 3))
	}
}

// TestSpawningTiesThePanesLifetimeToTheSpawnedProcessWhenRequested carries the
// other half: closeOnExit is what lets a reap
// terminate the wrapper process and have the pane vanish headless with zero
// clients attached — the whole reason close-pane (a silent no-op in that
// case) is no longer how a worker pane spawned this way is reaped. The caller
// that passes this is also the one that must pass linger to the wrapper.
func TestSpawningTiesThePanesLifetimeToTheSpawnedProcessWhenRequested(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "new-pane"}, "terminal_12\n", 0)

	if _, err := client.NewPane(5, "tevel-a1 · work", []string{"agent", "go"}, "/wt/a1", true); err != nil {
		t.Fatalf("NewPane: %v", err)
	}

	call := onlyCall(t, runner, "zellij", "--session", "s", "action", "new-pane")
	if !slices.Contains(call, "--close-on-exit") {
		t.Fatalf("--close-on-exit must be present when requested, got %v", call)
	}
	// Still immediately after the "--" that separates zellij's own flags
	// from the spawned argv — unaffected by where --close-on-exit lands.
	if !slices.Equal(lastN(call, 3), []string{"--", "agent", "go"}) {
		t.Fatalf("last three = %v, want [-- agent go]", lastN(call, 3))
	}
}

func TestSpawningOmitsTheCwdFlagWhenNoCwdIsGiven(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "new-pane"}, "terminal_12\n", 0)

	if _, err := client.NewPane(5, "x", []string{"true"}, "", false); err != nil {
		t.Fatalf("NewPane: %v", err)
	}
	call := onlyCall(t, runner, "zellij", "--session", "s", "action", "new-pane")
	if slices.Contains(call, "--cwd") {
		t.Fatalf("an empty cwd means not given, got %v", call)
	}
}

func TestAnUnparseablePaneIDIsAnError(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "new-pane"}, "something went wrong", 0)

	// Note the exit code is ZERO. zellij's exit code answers "was the
	// command well-formed", so the only evidence available here is what it
	// printed.
	_, err := client.NewPane(5, "x", []string{"true"}, "", false)
	if !errors.Is(err, errs.ErrZellij) {
		t.Fatalf("error = %v, want an errs.ErrZellij", err)
	}
	if !strings.Contains(err.Error(), "could not read new pane id") {
		t.Fatalf("error %q lacks the explanation", err)
	}
}

func TestEmptyOutputIsAnUnparseablePaneIDRatherThanAnEmptyID(t *testing.T) {
	for _, out := range []string{"  \n"} {
		client, runner := newTestClient(t)
		runner.Register([]string{"zellij", "--session", "s", "action", "new-pane"}, out, 0)
		_, err := client.NewPane(5, "x", []string{"true"}, "", false)
		if !errors.Is(err, errs.ErrZellij) || !strings.Contains(err.Error(), "could not read new pane id") {
			t.Errorf("NewPane(%q) error = %v, want a could-not-read errs.ErrZellij", out, err)
		}
	}
}

func TestANewTabReturnsItsID(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "new-tab"}, "5\n", 0)
	got, err := client.NewTab("Agentic-slaves", "/repo")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	if got != 5 {
		t.Fatalf("NewTab = %d, want 5", got)
	}
}

func TestANewTabWithUnreadableOutputIsAnError(t *testing.T) {
	// "٧" is an Arabic-Indic digit: strconv does not accept it, and the
	// id is refused.
	for _, out := range []string{"", "abc", "٧"} {
		client, runner := newTestClient(t)
		runner.Register([]string{"zellij", "--session", "s", "action", "new-tab"}, out, 0)
		if _, err := client.NewTab("x", ""); !errors.Is(err, errs.ErrZellij) ||
			!strings.Contains(err.Error(), "could not read new tab id") {
			t.Errorf("NewTab(%q) error = %v, want a could-not-read errs.ErrZellij", out, err)
		}
	}
}

// -- id parsing: last line of the trimmed output -----------------------------

// TestNewTabAndNewPaneTakeTheLastLineOfTheTrimmedOutput pins the split both
// id parsers use: TrimSpace the whole output, then take what follows the final
// "\n". Only "\n" (and the "\n" of "\r\n") ends a line.
func TestNewTabAndNewPaneTakeTheLastLineOfTheTrimmedOutput(t *testing.T) {
	tabs := []struct {
		name string
		out  string
		want int64
	}{
		{"crlf terminator", "3\r\n", 3},
		{"noise line before the id", "noise\n7\n", 7},
		{"crlf between lines", "noise\r\n8\r\n", 8},
		{"NEL is not a line boundary but is trimmed at the edge", "9\u0085", 9},
	}
	for _, tc := range tabs {
		t.Run("new-tab "+tc.name, func(t *testing.T) {
			client, runner := newTestClient(t)
			runner.Register([]string{"zellij", "--session", "s", "action", "new-tab"}, tc.out, 0)
			got, err := client.NewTab("x", "")
			if err != nil {
				t.Fatalf("NewTab: %v", err)
			}
			if got != tc.want {
				t.Fatalf("NewTab = %d, want %d", got, tc.want)
			}
		})
	}
	t.Run("new-tab a U+001D is not a line boundary, so the line is unparseable", func(t *testing.T) {
		client, runner := newTestClient(t)
		runner.Register([]string{"zellij", "--session", "s", "action", "new-tab"}, "9\x1d12\n", 0)
		if _, err := client.NewTab("x", ""); !errors.Is(err, errs.ErrZellij) {
			t.Fatalf("error = %v, want an errs.ErrZellij", err)
		}
	})
	t.Run("new-tab a lone CR is not a line boundary", func(t *testing.T) {
		client, runner := newTestClient(t)
		runner.Register([]string{"zellij", "--session", "s", "action", "new-tab"}, "9\r12\n", 0)
		if _, err := client.NewTab("x", ""); !errors.Is(err, errs.ErrZellij) {
			t.Fatalf("error = %v, want an errs.ErrZellij", err)
		}
	})

	panes := []struct {
		name string
		out  string
		want string
	}{
		{"crlf terminator", "terminal_4\r\n", "terminal_4"},
		{"noise line before the id", "warning: something\nterminal_12", "terminal_12"},
		{"plugin pane", "plugin_3\n", "plugin_3"},
	}
	for _, tc := range panes {
		t.Run("new-pane "+tc.name, func(t *testing.T) {
			client, runner := newTestClient(t)
			runner.Register([]string{"zellij", "--session", "s", "action", "new-pane"}, tc.out, 0)
			got, err := client.NewPane(5, "x", []string{"true"}, "", false)
			if err != nil {
				t.Fatalf("NewPane: %v", err)
			}
			if got != tc.want {
				t.Fatalf("NewPane = %q, want %q", got, tc.want)
			}
		})
	}
	t.Run("new-pane a U+001D is part of the line", func(t *testing.T) {
		client, runner := newTestClient(t)
		runner.Register([]string{"zellij", "--session", "s", "action", "new-pane"},
			"warning: something\x1dterminal_12", 0)
		if _, err := client.NewPane(5, "x", []string{"true"}, "", false); !errors.Is(err, errs.ErrZellij) {
			t.Fatalf("error = %v, want an errs.ErrZellij", err)
		}
	})
}

// -- renaming ---------------------------------------------------------------

// -- closing ----------------------------------------------------------------

// TestTheCloseIsIssuedWhileTheVictimIsStillFocused pins the one property the
// rest of this section is structurally blind to: close-pane has NO id form and
// acts on WHATEVER IS FOCUSED, so the sequence is the entire mechanism.
//
// A ClosePane that restored focus BEFORE issuing close-pane satisfies every
// other assertion here — the same two focus targets in the same order, the
// same single close-pane call, the same end state at terminal_7 — and against
// a live session it closes the HOME pane, killing the scheduler instead of the
// worker. The focus calls and the close are only meaningful INTERLEAVED.
func TestTheCloseIsIssuedWhileTheVictimIsStillFocused(t *testing.T) {
	client, runner := newTestClient(t)
	if err := client.ClosePane("terminal_11", "terminal_7"); err != nil {
		t.Fatalf("ClosePane: %v", err)
	}
	victim := callIndex(t, runner, "zellij", "--session", "s", "action", "focus-pane-id", "terminal_11")
	closed := callIndex(t, runner, "zellij", "--session", "s", "action", "close-pane")
	home := callIndex(t, runner, "zellij", "--session", "s", "action", "focus-pane-id", "terminal_7")
	if victim > closed || closed > home {
		t.Fatalf("call order was focus(victim)=%d, close-pane=%d, focus(home)=%d; want strictly increasing: %v",
			victim, closed, home, runner.Calls)
	}
}

// TestAFailedFocusAbortsTheCloseEntirely is the ERROR-PATH half of
// TestTheCloseIsIssuedWhileTheVictimIsStillFocused, and it guards the same
// disaster from the other side. close-pane acts on WHATEVER IS FOCUSED, so if
// the focus that was supposed to select the victim failed, the focused pane is
// still the one the user was on — issuing close-pane anyway closes the HOME
// pane and, because close-pane exits 0, reports success while doing it.
//
// The absence assertion is the load-bearing one: an implementation that
// swallowed the focus error would still end at terminal_7 and would still
// return, so only "no close-pane was issued at all" separates it.
//
// This is also why the initial focus sits OUTSIDE ClosePane's restore
// guarantee (see its doc comment): nothing was closed, so there is nothing to
// restore from.
func TestAFailedFocusAbortsTheCloseEntirely(t *testing.T) {
	client, runner := newTestClient(t)
	// Registered on the VICTIM's argv specifically, so the restore focus —
	// a different, longer-prefix-distinct call — is untouched and would be
	// recorded if the implementation carried on to make it.
	runner.Register([]string{"zellij", "--session", "s", "action", "focus-pane-id", "terminal_11"}, "boom", 1)

	err := client.ClosePane("terminal_11", "terminal_7")
	if !errors.Is(err, errs.ErrZellij) {
		t.Fatalf("error = %v, want an errs.ErrZellij", err)
	}
	if calls := runner.CallsMatching("zellij", "--session", "s", "action", "close-pane"); len(calls) != 0 {
		t.Fatalf("a close was issued after the victim could not be focused: %v", runner.Calls)
	}
	// And no restore either: the cursor never moved, so there is nothing to
	// put back.
	if got := focusTargets(runner); !slices.Equal(got, []string{"terminal_11"}) {
		t.Fatalf("focus targets = %v, want just the one failed attempt [terminal_11]", got)
	}
}

// TestClosingAPaneShellsOutToExactlyTheExpectedArgv pins close-pane's WHOLE
// argv, which nothing else in this suite can see: onlyCall, CallsMatching and
// callIndex are all PREFIX matchers, and close-pane is the one command with no
// trailing arguments for lastN to check, so every other assertion about it
// is satisfied by an argv with junk appended.
//
// The headline fact about this command is that it has NO ID FORM. A well-meant
// "close-pane -p <id>" — or "--all" — reads as correct and is rejected non-zero
// by real zellij, turning every reap into an error the fake would never show.
func TestClosingAPaneShellsOutToExactlyTheExpectedArgv(t *testing.T) {
	client, runner := newTestClient(t)
	if err := client.ClosePane("terminal_11", "terminal_7"); err != nil {
		t.Fatalf("ClosePane: %v", err)
	}
	call := onlyCall(t, runner, "zellij", "--session", "s", "action", "close-pane")
	want := []string{"zellij", "--session", "s", "action", "close-pane"}
	if !slices.Equal(call, want) {
		t.Fatalf("argv = %#v, want %#v", call, want)
	}
}

func TestFocusIsRestoredEvenWhenTheCloseFails(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "close-pane"}, "boom", 1)

	err := client.ClosePane("terminal_11", "terminal_7")
	if !errors.Is(err, errs.ErrZellij) {
		t.Fatalf("error = %v, want an errs.ErrZellij", err)
	}
	got := focusTargets(runner)
	if len(got) == 0 || got[len(got)-1] != "terminal_7" {
		t.Fatalf("focus targets = %v, want to end at terminal_7", got)
	}
}

func TestARestoreTargetEqualToTheVictimIsNotFocusedBack(t *testing.T) {
	// Focusing a pane that was just closed is a request zellij cannot
	// satisfy.
	client, runner := newTestClient(t)
	if err := client.ClosePane("terminal_11", "terminal_11"); err != nil {
		t.Fatalf("ClosePane: %v", err)
	}
	if got := focusTargets(runner); !slices.Equal(got, []string{"terminal_11"}) {
		t.Fatalf("focus targets = %v, want just [terminal_11]", got)
	}
}

func TestAnEmptyRestoreTargetLeavesFocusWhereTheCloseLeftIt(t *testing.T) {
	client, runner := newTestClient(t)
	if err := client.ClosePane("terminal_11", ""); err != nil {
		t.Fatalf("ClosePane: %v", err)
	}
	if got := focusTargets(runner); !slices.Equal(got, []string{"terminal_11"}) {
		t.Fatalf("focus targets = %v, want just [terminal_11]", got)
	}
}

func focusTargets(runner *process.RecordingRunner) []string {
	out := []string{}
	for _, call := range runner.CallsMatching("zellij", "--session", "s", "action", "focus-pane-id") {
		out = append(out, call[len(call)-1])
	}
	return out
}

// -- briefing ---------------------------------------------------------------

func TestBriefingAPaneTypesTheLineThenPressesEnter(t *testing.T) {
	client, runner := newTestClient(t)
	if err := client.WriteChars("terminal_11", "re-read the reference"); err != nil {
		t.Fatalf("WriteChars: %v", err)
	}
	chars := onlyCall(t, runner, "zellij", "--session", "s", "action", "write-chars")
	if !slices.Equal(lastN(chars, 4), []string{"-p", "terminal_11", "--", "re-read the reference"}) {
		t.Fatalf("write-chars tail = %v", lastN(chars, 4))
	}
	// Byte 13, a carriage return — what the terminal delivers for the Enter
	// key, and what makes a TUI agent read the line instead of leaving it
	// typed.
	enter := onlyCall(t, runner, "zellij", "--session", "s", "action", "write")
	if !slices.Equal(lastN(enter, 3), []string{"-p", "terminal_11", "13"}) {
		t.Fatalf("write tail = %v", lastN(enter, 3))
	}
	// The THEN in this test's name, which the two assertions above cannot see:
	// checked independently they are identical under a swap. An Enter that
	// arrived FIRST would submit whatever prompt the agent was already sitting
	// on and then leave the brief typed, unsent, into whatever came back —
	// exactly the failure the collapse-to-one-line rule exists to prevent,
	// reached from the other side.
	if charsAt, enterAt := callIndex(t, runner, chars...), callIndex(t, runner, enter...); charsAt > enterAt {
		t.Fatalf("write-chars was call %d and Enter call %d; the line must be typed first: %v",
			charsAt, enterAt, runner.Calls)
	}
}

// TestBriefingNeverStealsFocus: write-chars takes -p, so unlike close-pane
// there is no focus dance — briefing a pane must not yank the user's cursor
// into the slaves tab.
func TestBriefingNeverStealsFocus(t *testing.T) {
	client, runner := newTestClient(t)
	if err := client.WriteChars("terminal_11", "hello"); err != nil {
		t.Fatalf("WriteChars: %v", err)
	}
	if calls := runner.CallsMatching("zellij", "--session", "s", "action", "focus-pane-id"); len(calls) != 0 {
		t.Fatalf("briefing focused something: %v", calls)
	}
}

// TestAMultiLineBriefingIsCollapsedToOneLine: Enter submits, so an embedded
// newline would send the first line and leave the rest typed into whatever
// prompt came back.
func TestAMultiLineBriefingIsCollapsedToOneLine(t *testing.T) {
	client, runner := newTestClient(t)
	if err := client.WriteChars("terminal_11", "first line\nsecond line\n\n  third  "); err != nil {
		t.Fatalf("WriteChars: %v", err)
	}
	chars := onlyCall(t, runner, "zellij", "--session", "s", "action", "write-chars")
	if got := chars[len(chars)-1]; got != "first line second line third" {
		t.Fatalf("line = %q", got)
	}
}

func TestAnEmptyBriefingWritesNothing(t *testing.T) {
	client, runner := newTestClient(t)
	if err := client.WriteChars("terminal_11", "   \n  "); err != nil {
		t.Fatalf("WriteChars: %v", err)
	}
	if calls := runner.CallsMatching("zellij", "--session", "s", "action", "write-chars"); len(calls) != 0 {
		t.Fatalf("an empty briefing wrote %v", calls)
	}
	// And no bare Enter either — pressing submit on an empty prompt is a
	// message of its own.
	if calls := runner.CallsMatching("zellij", "--session", "s", "action", "write"); len(calls) != 0 {
		t.Fatalf("an empty briefing pressed Enter: %v", calls)
	}
}

// -- dumping ----------------------------------------------------------------

func TestDumpingAScreenShellsOutToExactlyTheExpectedArgv(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "dump-screen"}, "", 0)

	if _, err := client.DumpScreen("terminal_11"); err != nil {
		t.Fatalf("DumpScreen: %v", err)
	}
	if len(runner.Calls) != 1 {
		t.Fatalf("want exactly one call, got %v", runner.Calls)
	}
	want := []string{"zellij", "--session", "s", "action", "dump-screen", "-p", "terminal_11"}
	if !slices.Equal(runner.Calls[0], want) {
		t.Fatalf("argv = %v, want %v", runner.Calls[0], want)
	}
}

func TestDumpingAScreenReturnsStdoutVerbatim(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "dump-screen"}, "line one\nline two\n", 0)
	got, err := client.DumpScreen("terminal_11")
	if err != nil {
		t.Fatalf("DumpScreen: %v", err)
	}
	// Including the trailing newline: a stall check compares one dump
	// against the last, so a normalising client would report movement that
	// never happened, or hide movement that did.
	if got != "line one\nline two\n" {
		t.Fatalf("DumpScreen = %q", got)
	}
}

func TestANonZeroExitFromDumpScreenIsAZellijError(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "dump-screen"}, "boom", 1)
	_, err := client.DumpScreen("terminal_11")
	if !errors.Is(err, errs.ErrZellij) {
		t.Fatalf("error = %v, want an errs.ErrZellij", err)
	}
	// And it carries the failed command's own description, so the message
	// names the argv and the exit code rather than only the tool.
	if !strings.Contains(err.Error(), "exited 1") {
		t.Fatalf("error %q does not describe the failure", err)
	}
}

// -- JSON -------------------------------------------------------------------

// TestTheJSONErrorTruncatesToExactlyTwoHundredCodePoints is
// TestTheJSONErrorTruncatesAtCodePointsNotBytes's exact-length twin: that
// test only asserts the 200-code-point prefix is CONTAINED in the message,
// which an off-by-one (a 201-code-point truncation) would also satisfy.
// Asserting the 201-code-point form is ABSENT is what catches that mutant —
// an exact-length assertion.
func TestTheJSONErrorTruncatesToExactlyTwoHundredCodePoints(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "list-panes"},
		strings.Repeat("€", 250)+" not json", 0)
	_, err := client.Snapshot()
	if !errors.Is(err, errs.ErrZellij) {
		t.Fatalf("error = %v, want an errs.ErrZellij", err)
	}
	want200 := strconv.Quote(strings.Repeat("€", 200))
	if !strings.Contains(err.Error(), want200) {
		t.Fatalf("error %q does not carry exactly 200 code points of the raw output", err)
	}
	want201 := strconv.Quote(strings.Repeat("€", 201))
	if strings.Contains(err.Error(), want201) {
		t.Fatalf("error %q carries 201 code points, want exactly 200", err)
	}
}

// TestTheJSONErrorRendersByteIdenticallyForShortOutput pins the rendering for
// a SHORT raw stdout — no truncation in play — including the %q quoting,
// character for character.
func TestTheJSONErrorRendersByteIdenticallyForShortOutput(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "list-panes"}, "oops", 0)
	_, err := client.Snapshot()
	if !errors.Is(err, errs.ErrZellij) {
		t.Fatalf("error = %v, want an errs.ErrZellij", err)
	}
	want := `action list-panes -a -j did not return JSON: "oops"`
	if err.Error() != want {
		t.Fatalf("error = %q, want %q", err.Error(), want)
	}
}

func TestNonObjectElementsOfTheArrayAreDropped(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "list-panes"},
		`[{"id": 1}, "nonsense", 7, null, {"id": 2}]`, 0)
	snapshot, err := client.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if got := paneIDs(snapshot.Panes); !slices.Equal(got, []string{"terminal_1", "terminal_2"}) {
		t.Fatalf("pane ids = %v", got)
	}
}

// -- raise points: the numeric coercions ------------------------------------
//
// The three tests below pin the numeric-coercion rule: an unparseable
// non-empty value refuses because 0 is a plausible-but-wrong tab.
// Deleting one un-pins that answer and lets it flip back silently.

// TestAnUnparseableTabIDRefusesWithTheExactMessage is the typed-decode refusal, pinned by message: a non-integer tab_id
// is refused rather than degrading to tab 0.
func TestAnUnparseableTabIDRefusesWithTheExactMessage(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "list-panes"},
		`[{"id": 1, "tab_id": "abc"}]`, 0)
	_, err := client.Snapshot()
	if !errors.Is(err, errs.ErrZellij) {
		t.Fatalf("error = %v, want an errs.ErrZellij", err)
	}
	if !strings.Contains(err.Error(), "zellij returned a pane record shachar cannot read") {
		t.Fatalf("error = %q, want the unreadable-pane-record message", err.Error())
	}
}

// TestANonIntegerTabFieldIsRefusedRatherThanSilentlyZero is the TAB half of
// the test above, which only drives the PANE record's tab_id. tabFrom has two
// coercions of its own, and a mutant that swallowed either would answer a tab
// at position 0 — the leftmost slot in the bar, which the scheduler reads to
// place its slaves tab — or a tab whose id is 0, a real tab it would then
// spawn workers into.
func TestANonIntegerTabFieldIsRefusedRatherThanSilentlyZero(t *testing.T) {
	for _, tc := range []struct {
		name string
		tabs string
	}{
		{"tab_id", `[{"tab_id": "not a number", "name": "x", "position": 1}]`},
		{"position", `[{"tab_id": 5, "name": "x", "position": "not a number"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, runner := newTestClient(t)
			// Later registrations win, so this replaces the fixture's tabs.
			runner.Register([]string{"zellij", "--session", "s", "action", "list-tabs"}, tc.tabs, 0)
			_, err := client.Snapshot()
			if !errors.Is(err, errs.ErrZellij) {
				t.Fatalf("error = %v, want an errs.ErrZellij", err)
			}
			if !strings.Contains(err.Error(), tc.name) {
				t.Fatalf("error %q does not name the field it refused", err)
			}
		})
	}
}

// -- flag injection ---------------------------------------------------------

// TestTheRemainingCommandsShellOutToExactlyTheExpectedArgv closes the same hole
// TestClosingAPaneShellsOutToExactlyTheExpectedArgv closes, for the commands
// that had no whole-slice assertion anywhere: onlyCall, CallsMatching and
// callIndex all match on a PREFIX, and lastN only reaches a fixed-length
// TAIL, so an argv is only fully pinned where some test compares the entire
// slice. new-tab, new-pane, rename-tab and rename-pane get that below; these
// five did not.
//
// The reads are the ones that matter most. `-a` is what makes list-panes and
// list-tabs report the WHOLE session rather than the focused tab, and the
// scheduler's every worker pane lives in another tab — drop it and Snapshot
// goes quietly blind to exactly the panes it exists to manage, with no error
// anywhere. `-j` is what makes the output JSON at all. Neither flag is
// observable through the fake, which answers a registered prefix regardless of
// what follows it.
func TestTheRemainingCommandsShellOutToExactlyTheExpectedArgv(t *testing.T) {
	client, runner := newTestClient(t)
	if _, err := client.Snapshot(); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := client.FocusPane("terminal_11"); err != nil {
		t.Fatalf("FocusPane: %v", err)
	}
	if err := client.WriteChars("terminal_11", "brief"); err != nil {
		t.Fatalf("WriteChars: %v", err)
	}

	for _, want := range [][]string{
		{"zellij", "--session", "s", "action", "list-panes", "-a", "-j"},
		{"zellij", "--session", "s", "action", "list-tabs", "-a", "-j"},
		{"zellij", "--session", "s", "action", "focus-pane-id", "terminal_11"},
		{"zellij", "--session", "s", "action", "write-chars", "-p", "terminal_11", "--", "brief"},
		{"zellij", "--session", "s", "action", "write", "-p", "terminal_11", "13"},
	} {
		call := onlyCall(t, runner, want[:5]...)
		if !slices.Equal(call, want) {
			t.Fatalf("argv = %#v, want %#v", call, want)
		}
	}
}

// TestNoNameReachesArgvWhereClapCouldReadItAsAFlag asserts the whole argv,
// element by element, for every command that carries a caller-supplied name,
// so the GUARD'S POSITION is pinned and not merely its presence.
//
// This test was TestEveryNameReachesArgvAsItsOwnElement, and it asserted that
// every name arrives as one standalone word after its own flag. That property
// was a PROXY: it keeps a name from being re-read as a flag only when the
// value does not itself begin with a hyphen, and term.ScrubName can promote
// a hyphen to the front of a name it never led. The end-of-flags "--" and the
// attached --name= form deliver the real property unconditionally, so the
// proxy is narrowed rather than dropped — it still holds, and is still
// asserted below, for --session, --cwd and --tab-id, whose values keep the
// provenance and config-layer arguments the package doc comment gives.
//
// internal/config's leading-hyphen refusals are unaffected: they still live at
// the config layer and still refuse. They simply stop being the only thing
// between a configured value and a misparse.
func TestNoNameReachesArgvWhereClapCouldReadItAsAFlag(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"zellij", "--session", "s p a c e", "action", "new-tab"}, "5\n", 0)
	runner.Register([]string{"zellij", "--session", "s p a c e", "action", "new-pane"}, "terminal_12\n", 0)
	client := NewCLI(runner, "s p a c e", map[string]string{})

	if _, err := client.NewTab("tab name", "/repo dir"); err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	if _, err := client.NewPane(5, "pane name", []string{"agent", "go"}, "/wt dir", false); err != nil {
		t.Fatalf("NewPane: %v", err)
	}
	if err := client.RenameTab(5, "tab renamed"); err != nil {
		t.Fatalf("RenameTab: %v", err)
	}
	if err := client.RenamePane("terminal_12", "pane renamed"); err != nil {
		t.Fatalf("RenamePane: %v", err)
	}

	for _, tc := range []struct {
		prefix []string
		want   []string
	}{
		{
			[]string{"zellij", "--session", "s p a c e", "action", "new-tab"},
			[]string{"zellij", "--session", "s p a c e", "action", "new-tab", "--name=tab name", "--cwd", "/repo dir"},
		},
		{
			[]string{"zellij", "--session", "s p a c e", "action", "new-pane"},
			[]string{
				"zellij", "--session", "s p a c e", "action", "new-pane",
				"--tab-id", "5", "--name=pane name", "--cwd", "/wt dir", "--", "agent", "go",
			},
		},
		{
			[]string{"zellij", "--session", "s p a c e", "action", "rename-tab"},
			[]string{"zellij", "--session", "s p a c e", "action", "rename-tab", "-t", "5", "--", "tab renamed"},
		},
		{
			[]string{"zellij", "--session", "s p a c e", "action", "rename-pane"},
			[]string{"zellij", "--session", "s p a c e", "action", "rename-pane", "-p", "terminal_12", "--", "pane renamed"},
		},
	} {
		call := onlyCall(t, runner, tc.prefix...)
		if !slices.Equal(call, tc.want) {
			t.Fatalf("argv = %#v, want %#v", call, tc.want)
		}
	}

	// Stated as its own assertion so a future "tidy" that joins a flag to
	// its value fails here with a message that says why: none of the three
	// flags listed here may carry an "=" joining it to its value, and nothing
	// may be a shell invocation.
	//
	// "--name=" is NOT in the list, and its absence is the deliberate
	// exception: the attached form is how a name that begins with a hyphen is
	// kept from being re-read as a flag, and the four whole-argv rows above
	// assert that form positively. The three that remain keep the standalone
	// shape for the reason the doc comment above gives.
	for _, call := range runner.Calls {
		for _, word := range call {
			if strings.HasPrefix(word, "--session=") ||
				strings.HasPrefix(word, "--cwd=") || strings.HasPrefix(word, "--tab-id=") {
				t.Fatalf("flag and value concatenated in %v: %q", call, word)
			}
			if word == "-c" || word == "sh" || word == "bash" {
				t.Fatalf("argv built through a shell: %v", call)
			}
		}
	}
}

// -- argv scrubbing (M3, tevel-m9zu6.27) -------------------------------------

// TestRenamePaneScrubsNewlineAndTabEvenThoughScrubTerminalTextKeepsThem is
// acceptance_tests row 3: the name path is STRONGER than the report path.
// ScrubTerminalText deliberately keeps TAB and LF for prose; a name is not
// prose, so term.ScrubName (via this entry point) removes them too.
func TestRenamePaneScrubsNewlineAndTabEvenThoughScrubTerminalTextKeepsThem(t *testing.T) {
	client, runner := newTestClient(t)
	if err := client.RenamePane("terminal_11", "a\nb\tc"); err != nil {
		t.Fatalf("RenamePane: %v", err)
	}
	call := onlyCall(t, runner, "zellij", "--session", "s", "action", "rename-pane")
	if got := call[len(call)-1]; got != "abc" {
		t.Fatalf("name = %q, want %q (ScrubTerminalText alone would have kept the tab and newline)", got, "abc")
	}
}

// TestWriteCharsScrubsAfterCollapsingNotBefore is acceptance_tests row 4 and
// pins the ordering the package doc comment argues for: collapse, THEN
// scrub. The ordering row is "a\nb": collapsing first turns the newline into
// a space ("a b"), while scrubbing first would delete it and fuse the words
// ("ab"). strings.Fields does not treat U+001C as a separator, so "a" +
// U+001C + "b" is one field and the scrub deletes the control character:
// "ab" (the same in either order, so it pins the scrub, not the order). The
// last row also proves a real separator beside it still collapses: "a\u00a0\x1cb"
// becomes "a b", not "a  b" — the scrub runs on the collapsed line and the
// second collapse closes any gap.
func TestWriteCharsScrubsAfterCollapsingNotBefore(t *testing.T) {
	client, runner := newTestClient(t)
	if err := client.WriteChars("terminal_11", "a\nb"); err != nil {
		t.Fatalf("WriteChars: %v", err)
	}
	chars := onlyCall(t, runner, "zellij", "--session", "s", "action", "write-chars")
	if got := chars[len(chars)-1]; got != "a b" {
		t.Fatalf("line = %q, want %q (collapse runs before the scrub)", got, "a b")
	}

	client, runner = newTestClient(t)
	if err := client.WriteChars("terminal_11", "a\x1cb"); err != nil {
		t.Fatalf("WriteChars: %v", err)
	}
	chars = onlyCall(t, runner, "zellij", "--session", "s", "action", "write-chars")
	if got := chars[len(chars)-1]; got != "ab" {
		t.Fatalf("line = %q, want %q (U+001C is scrubbed, not a separator)", got, "ab")
	}

	client, runner = newTestClient(t)
	if err := client.WriteChars("terminal_11", "a\u00a0\x1cb"); err != nil {
		t.Fatalf("WriteChars: %v", err)
	}
	chars = onlyCall(t, runner, "zellij", "--session", "s", "action", "write-chars")
	if got := chars[len(chars)-1]; got != "a b" {
		t.Fatalf("line = %q, want %q", got, "a b")
	}
}

// TestWriteCharsWithMultipleContentFreeFieldsWritesNothing pins the fix for
// the bug the row-5 case above did not exercise: TWO escapes, not one. Fields
// treats ESC as a non-separator, so "\x1b \x1b" (and the \n-separated variant)
// collapses to two fields, "\x1b" and "\x1b", which join back to
// ESC-space-ESC. ScrubName removes only the two escapes, leaving a lone
// space — non-empty under a plain == "" check, so the OLD check let both
// write-chars and the Enter write fire and put a blank line into the pane.
// The check must run against the STRIPPED line, not the bare scrubbed one.
func TestWriteCharsWithMultipleContentFreeFieldsWritesNothing(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
	}{
		{"space-separated", "\x1b \x1b"},
		{"newline-separated", "\x1b\n\x1b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, runner := newTestClient(t)
			if err := client.WriteChars("terminal_11", tc.text); err != nil {
				t.Fatalf("WriteChars: %v", err)
			}
			if len(runner.Calls) != 0 {
				t.Fatalf("a brief that scrubs to nothing but whitespace made calls: %v", runner.Calls)
			}
		})
	}
}

// TestWriteCharsRecollapsesAfterScrubbing pins the fix for a bug the tests
// above did not exercise: a field that scrubs to nothing — as opposed to a
// field that IS the whole message — leaves the space that flanked it behind
// in the first collapse's join, because ScrubName only deletes characters
// and never re-closes the gap. Measured against the pre-fix behaviour: a
// leading, doubled, or trailing space would reach argv, breaking the
// "collapsed onto one line" contract WriteChars documents. The fix re-runs
// strings.Fields + join on the scrubbed string, so all three residues must be
// gone.
func TestWriteCharsRecollapsesAfterScrubbing(t *testing.T) {
	for _, tc := range []struct {
		name string
		text string
		want string
	}{
		{"leading residue", "\x1b hello", "hello"},
		{"doubled residue", "a \x1b b", "a b"},
		{"trailing residue", "hello \x1b", "hello"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, runner := newTestClient(t)
			if err := client.WriteChars("terminal_11", tc.text); err != nil {
				t.Fatalf("WriteChars: %v", err)
			}
			chars := onlyCall(t, runner, "zellij", "--session", "s", "action", "write-chars")
			if got := chars[len(chars)-1]; got != tc.want {
				t.Fatalf("line = %q, want %q (re-collapse after scrub must remove the residue space)", got, tc.want)
			}
		})
	}
}

// TestNewPaneDoesNotScrubTheSpawnedArgvOrCwdDeliberately is acceptance_tests
// row 6, named so the next reader cannot mistake this for a bug: argv is a
// COMMAND this fleet built, not text, and cwd is a PATH — silently rewriting
// either is a worse failure than the control character being left alone. See
// the package doc comment and NewPane's own doc comment for the argument.
func TestNewPaneDoesNotScrubTheSpawnedArgvOrCwdDeliberately(t *testing.T) {
	client, runner := newTestClient(t)
	runner.Register([]string{"zellij", "--session", "s", "action", "new-pane"}, "terminal_12\n", 0)

	argv := []string{"agent", "a\tb"}
	cwd := "/wt/a\tb"
	if _, err := client.NewPane(5, "worker", argv, cwd, false); err != nil {
		t.Fatalf("NewPane: %v", err)
	}
	call := onlyCall(t, runner, "zellij", "--session", "s", "action", "new-pane")
	if !slices.Equal(lastN(call, 3), []string{"--", "agent", "a\tb"}) {
		t.Fatalf("spawned argv = %v, want the TAB preserved verbatim", lastN(call, 3))
	}
	i := slices.Index(call, "--cwd")
	if i < 0 || call[i+1] != cwd {
		t.Fatalf("--cwd = %v, want %q preserved verbatim", call, cwd)
	}
}

// -- the leading-hyphen argv guard (tevel-m9zu6.84) --------------------------

// hyphenWitness is the run's measured witness input, written as Go escapes
// because its first three bytes are invisible in a rendered view: c2 1b 80,
// then "-p". ScrubName deletes the ESC, which fuses c2 and 80 into U+0080, a
// C1 control the next pass deletes too — and the hyphen that was third is
// promoted to first.
const (
	hyphenWitness  = "\xc2\x1b\x80-p"
	hyphenScrubbed = "-p"
)

// assertNameFollowsEndOfFlags is the POSITIONAL half of the guard: the name is
// the last argv word and the word before it is exactly "--".
//
// It checks the TAIL rather than searching for the name, because at these
// sites the name and a flag can be the same string — "rename-pane -p ID -- -p"
// contains "-p" twice — and a search would find the flag.
func assertNameFollowsEndOfFlags(t *testing.T, call []string, name string) {
	t.Helper()
	if n := len(call); n < 2 || call[n-1] != name || call[n-2] != "--" {
		t.Fatalf("argv %#v does not end with \"--\" followed by the name %q", call, name)
	}
}

// assertNameIsAttachedToItsFlag is the OPTION half: the name rides inside its
// own flag word as --name=<value>, so there is no standalone word for clap to
// read as a flag. Both assertions are load-bearing — the second catches an
// implementation that emits the attached form AND a stray bare "--name".
func assertNameIsAttachedToItsFlag(t *testing.T, call []string, name string) {
	t.Helper()
	if !slices.Contains(call, "--name="+name) {
		t.Fatalf("argv %#v carries no %q element", call, "--name="+name)
	}
	if slices.Contains(call, "--name") {
		t.Fatalf("argv %#v still carries a bare \"--name\" word", call)
	}
}

// TestANameThatScrubsToALeadingHyphenCannotBeReadAsAFlag is the witness.
//
// The FIRST assertion is load-bearing and is not a redundant sanity check: it
// pins that the scrub really does promote the hyphen for this input, so the
// argv assertions below are exercising the hazard rather than a name that
// never led with a hyphen. It doubles as acceptance row 2 — the value that
// reaches argv is byte-identical to ScrubName's output, hyphen and all, which
// is what fails if someone later "fixes" this by stripping the hyphen.
func TestANameThatScrubsToALeadingHyphenCannotBeReadAsAFlag(t *testing.T) {
	if got := term.ScrubName(hyphenWitness); got != hyphenScrubbed {
		t.Fatalf("ScrubName(witness) = %q, want %q — the witness no longer promotes a hyphen, so the rest of this test proves nothing", got, hyphenScrubbed)
	}

	t.Run("NewTab", func(t *testing.T) {
		client, runner := newTestClient(t)
		runner.Register([]string{"zellij", "--session", "s", "action", "new-tab"}, "9\n", 0)
		if _, err := client.NewTab(hyphenWitness, ""); err != nil {
			t.Fatalf("NewTab: %v", err)
		}
		assertNameIsAttachedToItsFlag(t, onlyCall(t, runner, "zellij", "--session", "s", "action", "new-tab"), hyphenScrubbed)
	})

	t.Run("NewPane", func(t *testing.T) {
		client, runner := newTestClient(t)
		runner.Register([]string{"zellij", "--session", "s", "action", "new-pane"}, "terminal_12\n", 0)
		if _, err := client.NewPane(5, hyphenWitness, []string{"true"}, "", false); err != nil {
			t.Fatalf("NewPane: %v", err)
		}
		assertNameIsAttachedToItsFlag(t, onlyCall(t, runner, "zellij", "--session", "s", "action", "new-pane"), hyphenScrubbed)
	})

	t.Run("RenamePane", func(t *testing.T) {
		client, runner := newTestClient(t)
		if err := client.RenamePane("terminal_11", hyphenWitness); err != nil {
			t.Fatalf("RenamePane: %v", err)
		}
		assertNameFollowsEndOfFlags(t, onlyCall(t, runner, "zellij", "--session", "s", "action", "rename-pane"), hyphenScrubbed)
	})

	t.Run("RenameTab", func(t *testing.T) {
		client, runner := newTestClient(t)
		if err := client.RenameTab(5, hyphenWitness); err != nil {
			t.Fatalf("RenameTab: %v", err)
		}
		assertNameFollowsEndOfFlags(t, onlyCall(t, runner, "zellij", "--session", "s", "action", "rename-tab"), hyphenScrubbed)
	})

	t.Run("WriteChars", func(t *testing.T) {
		client, runner := newTestClient(t)
		if err := client.WriteChars("terminal_11", hyphenWitness); err != nil {
			t.Fatalf("WriteChars: %v", err)
		}
		assertNameFollowsEndOfFlags(t, onlyCall(t, runner, "zellij", "--session", "s", "action", "write-chars"), hyphenScrubbed)
	})
}

// TestNameThatScrubsToAHyphenIsSentNotRefused is acceptance row 4, and it is
// the constraint the whole fix is shaped around: tracker text is scrubbed,
// never refused. Anyone who can set a bead title influences a pane title, so a
// guard that returned an error for a leading hyphen would let them stop the
// fleet's pane lifecycle — worse than the misparse it prevents.
//
// The two-sided assertion matters: a nil error alone is also satisfied by an
// implementation that quietly SKIPS the call, so each case asserts that zellij
// was actually invoked as well.
func TestNameThatScrubsToAHyphenIsSentNotRefused(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want string
	}{
		{"leading hyphen", hyphenWitness, hyphenScrubbed},
		{"empty after scrubbing", "\x1b", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := term.ScrubName(tc.in); got != tc.want {
				t.Fatalf("ScrubName(%q) = %q, want %q", tc.in, got, tc.want)
			}

			client, runner := newTestClient(t)
			runner.Register([]string{"zellij", "--session", "s", "action", "new-tab"}, "9\n", 0)
			runner.Register([]string{"zellij", "--session", "s", "action", "new-pane"}, "terminal_12\n", 0)

			if got, err := client.NewTab(tc.in, ""); err != nil || got != 9 {
				t.Fatalf("NewTab = %d, %v; want 9, nil", got, err)
			}
			if got, err := client.NewPane(5, tc.in, []string{"true"}, "", false); err != nil || got != "terminal_12" {
				t.Fatalf("NewPane = %q, %v; want terminal_12, nil", got, err)
			}
			if err := client.RenamePane("terminal_11", tc.in); err != nil {
				t.Fatalf("RenamePane: %v", err)
			}
			if err := client.RenameTab(5, tc.in); err != nil {
				t.Fatalf("RenameTab: %v", err)
			}
			for _, action := range []string{"new-tab", "new-pane", "rename-pane", "rename-tab"} {
				if calls := runner.CallsMatching("zellij", "--session", "s", "action", action); len(calls) != 1 {
					t.Fatalf("%s was not called exactly once for %q: %v", action, tc.in, calls)
				}
			}

			// WriteChars keeps its own pre-existing contract, which this
			// change does not touch: a line with no content writes nothing.
			// So it is asserted against that contract, not against "always
			// calls".
			if err := client.WriteChars("terminal_11", tc.in); err != nil {
				t.Fatalf("WriteChars: %v", err)
			}
			wantCalls := 1
			if tc.want == "" {
				wantCalls = 0
			}
			if calls := runner.CallsMatching("zellij", "--session", "s", "action", "write-chars"); len(calls) != wantCalls {
				t.Fatalf("write-chars called %d times for %q, want %d: %v", len(calls), tc.in, wantCalls, calls)
			}
		})
	}
}

// TestTheSessionNameIsNeitherScrubbedNorGuarded is acceptance row 5: a
// regression test that the fix did not creep onto the addressing identifier.
//
// --session is not benign text; it has to match exactly what zellij already
// knows the session as, so rewriting or re-shaping it would risk targeting a
// different session or none. It therefore keeps the standalone flag-and-value
// shape, with its value byte-identical to what the caller configured.
func TestTheSessionNameIsNeitherScrubbedNorGuarded(t *testing.T) {
	const session = "s\x1bx"
	runner := &process.RecordingRunner{}
	client := NewCLI(runner, session, map[string]string{})
	if err := client.RenamePane("terminal_11", "title"); err != nil {
		t.Fatalf("RenamePane: %v", err)
	}
	call := onlyCall(t, runner, "zellij", "--session")
	if !slices.Equal(call[:3], []string{"zellij", "--session", session}) {
		t.Fatalf("argv = %#v, want --session followed by the unscrubbed session %q", call, session)
	}
}

func TestPaneIDFromEnvNormalisesOnlyTheZellijVariable(t *testing.T) {
	cases := []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{EnvPaneID: "3"}, "terminal_3"},
		{map[string]string{EnvPaneID: "plugin_3"}, "plugin_3"},
		{map[string]string{}, ""},
		{map[string]string{EnvPaneID: ""}, ""},
		{map[string]string{"HERDR_PANE_ID": "w1:p3"}, ""},
	}
	for _, tc := range cases {
		if got := PaneIDFromEnv(tc.env); got != tc.want {
			t.Errorf("PaneIDFromEnv(%v) = %q, want %q", tc.env, got, tc.want)
		}
	}
}

func TestResolveSessionPrefersTheGivenSession(t *testing.T) {
	for _, tc := range []struct {
		given string
		env   map[string]string
		want  string
	}{
		{"given", map[string]string{EnvSession: "envS"}, "given"},
		{"", map[string]string{EnvSession: "envS"}, "envS"},
		{"", map[string]string{}, ""},
	} {
		if got := ResolveSession(tc.given, tc.env); got != tc.want {
			t.Errorf("ResolveSession(%q, %v) = %q, want %q", tc.given, tc.env, got, tc.want)
		}
	}
}

func TestPaneIDFromEnvInSession(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     map[string]string
		session string
		want    string
	}{
		{"match, bare", map[string]string{EnvPaneID: "3", EnvSession: "fleet-S"}, "fleet-S", "terminal_3"},
		{"other session", map[string]string{EnvPaneID: "3", EnvSession: "fleet-T"}, "fleet-S", ""},
		{"trailing space", map[string]string{EnvPaneID: "3", EnvSession: "fleet-S "}, "fleet-S", ""},
		{"env lacks session", map[string]string{EnvPaneID: "3"}, "fleet-S", ""},
		{"empty env session", map[string]string{EnvPaneID: "3", EnvSession: ""}, "fleet-S", ""},
		{"empty bound session, env session set", map[string]string{EnvPaneID: "3", EnvSession: "fleet-S"}, "", ""},
		{"empty bound session, env session empty", map[string]string{EnvPaneID: "3", EnvSession: ""}, "", ""},
		{"no pane id", map[string]string{EnvSession: "fleet-S"}, "fleet-S", ""},
	} {
		if got := PaneIDFromEnvInSession(tc.env, tc.session); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
