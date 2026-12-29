package herdrcore

import (
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/multiplexer"
)

// testMarkers is the attention-marker vocabulary the tests hand NewCLI. It is
// deliberately not the scheduler's default set, so nothing here passes by
// accident of a shared default.
var testMarkers = []string{"[!]", "(z)"}

// homeEnv is the explicit environment of a client running inside terminal
// home on socket /run/hc-test.sock. No test reads the process environment.
func homeEnv(home string) map[string]string {
	return map[string]string{EnvTerminalID: home, EnvTerminalSocket: "/run/hc-test.sock"}
}

// headlessEnv is the environment of a client outside any hc terminal.
func headlessEnv() map[string]string { return map[string]string{} }

func newClient(f *FakeHC, env map[string]string) *CLI {
	return NewCLI(f, env, 2, testMarkers)
}

func terminal(t *testing.T, f *FakeHC, address string) FakeTerminal {
	t.Helper()
	for _, term := range f.Terminals() {
		if term.Address == address {
			return term
		}
	}
	t.Fatalf("terminal %q is not in the fake (terminals: %+v)", address, f.Terminals())
	return FakeTerminal{}
}

func hasTerminal(f *FakeHC, address string) bool {
	for _, term := range f.Terminals() {
		if term.Address == address {
			return true
		}
	}
	return false
}

// callsOf returns the recorded calls whose argv starts with prefix.
func callsOf(f *FakeHC, prefix ...string) [][]string {
	var out [][]string
	for _, call := range f.Calls() {
		if len(call) >= len(prefix) && reflect.DeepEqual(call[:len(prefix)], prefix) {
			out = append(out, call)
		}
	}
	return out
}

// spawn creates a tab in group and one worker in it, failing the test on error.
func spawn(t *testing.T, c *CLI, group multiplexer.GroupID, tabName, title string) (multiplexer.TabID, string) {
	t.Helper()
	tab, err := c.NewTab(group, tabName, "/repo")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	pane, err := c.NewPane(tab, title, []string{"pi", "-p", "go"}, "/repo/wt", true)
	if err != nil {
		t.Fatalf("NewPane: %v", err)
	}
	return tab, pane
}

func snapshot(t *testing.T, c *CLI) multiplexer.Snapshot {
	t.Helper()
	snap, err := c.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return snap
}

func assertHerdrCore(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: err = nil, want an errs.ErrHerdrCore error", what)
		return
	}
	if !errors.Is(err, errs.ErrHerdrCore) || errors.Is(err, errs.ErrHerdr) {
		t.Errorf("%s: err = %v, want errs.ErrHerdrCore and never errs.ErrHerdr", what, err)
	}
}

func TestLayoutIsGroupedPackedAndExecs(t *testing.T) {
	for _, perTab := range []int{1, 3} {
		got := NewCLI(NewFakeHC(), headlessEnv(), perTab, nil).Layout()
		want := multiplexer.Layout{
			Grouped: true, WorkersPerTab: perTab, TabsCloseWithLastWorker: true, TypesLaunchIntoShell: false,
		}
		if got != want {
			t.Errorf("Layout() with %d per tab = %+v, want %+v", perTab, got, want)
		}
	}
}

func TestEndpointIsPureAndStable(t *testing.T) {
	sock := map[string]string{EnvTerminalSocket: "/run/hc.sock", EnvTerminalID: "t7"}
	if got := Endpoint(sock); got != "hc:/run/hc.sock" {
		t.Errorf("Endpoint(socket set) = %q, want hc:/run/hc.sock", got)
	}
	// A different terminal of the same core is the same endpoint.
	other := map[string]string{EnvTerminalSocket: "/run/hc.sock", EnvTerminalID: "t9"}
	if Endpoint(other) != Endpoint(sock) {
		t.Errorf("Endpoint differs between two terminals of one core: %q vs %q", Endpoint(other), Endpoint(sock))
	}
	for _, env := range []map[string]string{nil, {}, {EnvTerminalSocket: ""}} {
		if got := Endpoint(env); got != "hc:default" {
			t.Errorf("Endpoint(%v) = %q, want hc:default", env, got)
		}
	}
	if Endpoint(map[string]string{EnvTerminalSocket: "/a"}) == Endpoint(map[string]string{EnvTerminalSocket: "/b"}) {
		t.Error("two sockets share an endpoint")
	}
}

func TestPaneIDFromEnvReadsOnlyHCVariables(t *testing.T) {
	f := NewFakeHC()
	c := newClient(f, homeEnv("t1"))
	cases := []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{EnvTerminalID: "t7", EnvTerminalSocket: "/run/hc-test.sock"}, "t7"},
		{map[string]string{EnvTerminalID: "t7", EnvTerminalSocket: "/run/other.sock"}, ""},
		{map[string]string{EnvTerminalID: "t7"}, ""},
		{map[string]string{
			"HERDR_PANE_ID": "w1:p1", "HERDR_ENV": "1", "ZELLIJ_PANE_ID": "3", "ZELLIJ": "0",
			EnvTerminalSocket: "/run/hc-test.sock",
		}, ""},
		{nil, ""},
	}
	for _, tc := range cases {
		if got := c.PaneIDFromEnv(tc.env); got != tc.want {
			t.Errorf("PaneIDFromEnv(%v) = %q, want %q", tc.env, got, tc.want)
		}
	}
	unbound := newClient(f, map[string]string{EnvTerminalID: "t1"})
	if got := unbound.PaneIDFromEnv(map[string]string{EnvTerminalID: "t7"}); got != "t7" {
		t.Errorf("both sockets unset: PaneIDFromEnv = %q, want t7", got)
	}
	if got := unbound.PaneIDFromEnv(map[string]string{EnvTerminalID: "t7", EnvTerminalSocket: "/x"}); got != "" {
		t.Errorf("client socket unset, env socket set: PaneIDFromEnv = %q, want \"\"", got)
	}
	if n := len(f.Calls()); n != 0 {
		t.Errorf("PaneIDFromEnv ran %d commands, want none", n)
	}
}

func TestInsideIsTerminalIDPresence(t *testing.T) {
	inside := newClient(NewFakeHC(), map[string]string{EnvTerminalID: "t4"})
	if !inside.Inside() || inside.RequireInside() != nil {
		t.Errorf("with %s set: Inside=%v RequireInside=%v, want true, nil", EnvTerminalID, inside.Inside(), inside.RequireInside())
	}
	if id, err := inside.HomePaneID(); id != "t4" || err != nil {
		t.Errorf("HomePaneID = %q, %v; want t4, nil", id, err)
	}
	outside := newClient(NewFakeHC(), map[string]string{"HERDR_ENV": "1", "ZELLIJ": "0", EnvTerminalSocket: "/s"})
	if outside.Inside() {
		t.Error("Inside() = true without HC_TERMINAL_ID")
	}
	assertHerdrCore(t, "RequireInside outside", outside.RequireInside())
	_, err := outside.HomePaneID()
	assertHerdrCore(t, "HomePaneID outside", err)
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#herdr-core worker terminals
func TestNewPaneStartsDetachedLabelledTerminal(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha"})
	c := newClient(f, homeEnv(home))
	title := "tevel-x1: fix = the thing"
	tab, err := c.NewTab("fleet:alpha", "alpha-slaves-1", "/repo")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	argv := []string{"-leading", "--flag value", "x"}
	pane, err := c.NewPane(tab, title, argv, "-cwd", true)
	if err != nil {
		t.Fatalf("NewPane: %v", err)
	}
	worker := terminal(t, f, pane)
	if !worker.Alive || !worker.NoParent || worker.Notify {
		t.Errorf("worker alive=%v noParent=%v notify=%v, want true, true, false", worker.Alive, worker.NoParent, worker.Notify)
	}
	if !reflect.DeepEqual(worker.Argv, argv) || worker.Cwd != "-cwd" {
		t.Errorf("worker argv=%q cwd=%q, want %q and -cwd", worker.Argv, worker.Cwd, argv)
	}
	wantLabels := map[string]string{
		LabelFleet: "alpha", LabelBead: title, LabelTab: string(tab), LabelTabName: "alpha-slaves-1",
		LabelTabSeq: "1", LabelTask: title, LabelCloseOnExit: "1",
	}
	if !reflect.DeepEqual(worker.Labels, wantLabels) {
		t.Errorf("worker labels = %v, want %v", worker.Labels, wantLabels)
	}
	runs := callsOf(f, Bin, "run")
	if len(runs) != 1 {
		t.Fatalf("hc run calls = %q, want exactly one", runs)
	}
	want := []string{
		Bin, "run", "--bg", "--json", "--name=" + worker.Name, "--cwd=-cwd", "--no-parent", "--no-notify",
		"--label=lotan.fleet=alpha", "--label=lotan.bead=" + title, "--label=herdr.tab=" + string(tab),
		"--label=lotan.tab_name=alpha-slaves-1", "--label=lotan.tab_seq=1",
		"--label=task=" + title, "--label=lotan.close_on_exit=1",
		"--", "-leading", "--flag value", "x",
	}
	if !reflect.DeepEqual(runs[0], want) {
		t.Errorf("hc run argv =\n %q\nwant\n %q", runs[0], want)
	}
	// closeOnExit false records nothing.
	second, err := c.NewPane(tab, "tevel-x2: other", []string{"pi"}, "/repo", false)
	if err != nil {
		t.Fatalf("second NewPane: %v", err)
	}
	if v, ok := terminal(t, f, second).Labels[LabelCloseOnExit]; ok {
		t.Errorf("closeOnExit=false still labelled %s=%q", LabelCloseOnExit, v)
	}
	for _, call := range f.Calls() {
		for _, arg := range call {
			if strings.Contains(arg, "--session") {
				t.Errorf("call %q carries --session", call)
			}
		}
	}
	_, err = c.NewPane(tab, "line one\nline two", []string{"pi"}, "/repo", false)
	assertHerdrCore(t, "NewPane with a newline in the title", err)
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#herdr-core herdr-app layout
func TestNewPaneCopiesHomeHerdrSpace(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha", LabelSpace: "spe9", LabelTab: "tbHOME"})
	c := newClient(f, homeEnv(home))
	_, pane := spawn(t, c, "fleet:alpha", "alpha-slaves-1", "tevel-a: one")
	labels := terminal(t, f, pane).Labels
	if labels[LabelSpace] != "spe9" {
		t.Errorf("worker %s = %q, want the home terminal's spe9", LabelSpace, labels[LabelSpace])
	}
	if labels[LabelTab] == "tbHOME" {
		t.Errorf("worker copied the home terminal's %s", LabelTab)
	}
}

func TestNewPaneWithoutHomeTerminalOmitsHerdrSpace(t *testing.T) {
	f := NewFakeHC()
	f.AddTerminal("someone", map[string]string{LabelFleet: "alpha", LabelSpace: "spe9"})
	c := newClient(f, headlessEnv())
	group, err := c.NewGroup("alpha", "/repo")
	if err != nil {
		t.Fatalf("NewGroup: %v", err)
	}
	if group != "fleet:alpha" {
		t.Errorf("NewGroup = %q, want fleet:alpha", group)
	}
	_, pane := spawn(t, c, group, "alpha-slaves-1", "tevel-a: one")
	labels := terminal(t, f, pane).Labels
	if v, ok := labels[LabelSpace]; ok {
		t.Errorf("headless worker carries %s=%q, want none", LabelSpace, v)
	}
	if labels[LabelFleet] != "alpha" {
		t.Errorf("headless worker %s = %q, want alpha (from the group)", LabelFleet, labels[LabelFleet])
	}
	if gets := callsOf(f, Bin, "get"); len(callsOf(f, Bin, "run")) != 1 || len(gets) != 0 {
		t.Errorf("headless NewPane ran gets %q, want none", gets)
	}
}

func TestTerminalNamesAreUniqueWithin32Chars(t *testing.T) {
	f := NewFakeHC()
	c := newClient(f, headlessEnv())
	tab, err := c.NewTab("fleet:alpha", "alpha-slaves-1", "/repo")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	shape := regexp.MustCompile(`^sh-[0-9a-f]{12}$`)
	seen := map[string]bool{}
	for i := 0; i < 25; i++ {
		pane, err := c.NewPane(tab, fmt.Sprintf("tevel-%d: w", i), []string{"pi"}, "/repo", false)
		if err != nil {
			t.Fatalf("NewPane %d: %v", i, err)
		}
		name := terminal(t, f, pane).Name
		if !shape.MatchString(name) || len(name) > 32 || seen[name] {
			t.Errorf("terminal name %q: want unique ^sh-[0-9a-f]{12}$ within 32 chars", name)
		}
		seen[name] = true
	}

	// A name collision is retried once with a fresh name.
	taken := f.AddTerminal("sh-000000000000", nil)
	names := []string{"sh-000000000000", "sh-111111111111"}
	c.newName = func() (string, error) {
		n := names[0]
		names = names[1:]
		return n, nil
	}
	before := len(callsOf(f, Bin, "run"))
	pane, err := c.NewPane(tab, "tevel-r: retry", []string{"pi"}, "/repo", false)
	if err != nil {
		t.Fatalf("NewPane after one collision: %v", err)
	}
	if pane == taken || terminal(t, f, pane).Name != "sh-111111111111" {
		t.Errorf("collision retry made %q named %q, want a new terminal named sh-111111111111", pane, terminal(t, f, pane).Name)
	}
	if got := len(callsOf(f, Bin, "run")) - before; got != 2 {
		t.Errorf("collision retry ran hc run %d times, want 2", got)
	}

	// A second collision is an error, not a third attempt.
	c.newName = func() (string, error) { return "sh-000000000000", nil }
	before = len(callsOf(f, Bin, "run"))
	_, err = c.NewPane(tab, "tevel-r: twice", []string{"pi"}, "/repo", false)
	assertHerdrCore(t, "NewPane after two collisions", err)
	if got := len(callsOf(f, Bin, "run")) - before; got != 2 {
		t.Errorf("two collisions ran hc run %d times, want 2", got)
	}
}

func TestPendingTabAppearsUntilFirstTerminalAndVanishesWithLast(t *testing.T) {
	f := NewFakeHC()
	c := newClient(f, headlessEnv())
	group, err := c.NewGroup("alpha", "/repo")
	if err != nil {
		t.Fatalf("NewGroup: %v", err)
	}
	tab, err := c.NewTab(group, "alpha-slaves-1", "/repo")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	for i := 0; i < 2; i++ {
		snap := snapshot(t, c)
		info, ok := snap.Tab(tab)
		if !ok || info.Name != "alpha-slaves-1" || info.Group != group {
			t.Fatalf("pending tab in snapshot %d = %+v (found %v), want alpha-slaves-1 in %s", i, info, ok, group)
		}
		if len(snap.PanesInTab(tab)) != 0 {
			t.Errorf("pending tab has panes: %+v", snap.Panes)
		}
		if g := snap.Groups; len(g) != 1 || g[0].Group != group || g[0].Name != "alpha" {
			t.Errorf("pending group = %+v, want one fleet:alpha named alpha", g)
		}
	}
	first, err := c.NewPane(tab, "tevel-a: one", []string{"pi"}, "/repo", false)
	if err != nil {
		t.Fatalf("NewPane: %v", err)
	}
	second, err := c.NewPane(tab, "tevel-b: two", []string{"pi"}, "/repo", false)
	if err != nil {
		t.Fatalf("NewPane: %v", err)
	}
	snap := snapshot(t, c)
	if info, ok := snap.Tab(tab); !ok || info.Name != "alpha-slaves-1" {
		t.Fatalf("tab after its first terminals = %+v (found %v)", info, ok)
	}
	if n := len(snap.PanesInTab(tab)); n != 2 {
		t.Fatalf("PanesInTab = %d, want 2", n)
	}
	if err := c.ClosePane(first, ""); err != nil {
		t.Fatalf("ClosePane: %v", err)
	}
	if _, ok := snapshot(t, c).Tab(tab); !ok {
		t.Fatal("tab vanished while it still had a worker")
	}
	f.Finish(second)
	snap = snapshot(t, c)
	if info, ok := snap.Tab(tab); ok {
		t.Errorf("tab %+v outlived its last terminal", info)
	}
	if g := snap.Groups; len(g) != 0 {
		t.Errorf("groups after the last worker = %+v, want none", g)
	}
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#herdr-core worker titles survive a scheduler restart
func TestSnapshotReadsTabNameAndTitleAfterRestart(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha"})
	before := newClient(f, homeEnv(home))
	tab1, _ := spawn(t, before, "fleet:alpha", "alpha-slaves-1", "tevel-a: one")
	tab2, pane2 := spawn(t, before, "fleet:alpha", "alpha-slaves-2", "tevel-b: two")
	if err := before.RenameTab(tab2, "alpha-slaves-2 [!]"); err != nil {
		t.Fatalf("RenameTab: %v", err)
	}
	if err := before.RenamePane(pane2, "tevel-b: renamed"); err != nil {
		t.Fatalf("RenamePane: %v", err)
	}

	after := newClient(f, homeEnv(home))
	snap := snapshot(t, after)
	info1, ok1 := snap.Tab(tab1)
	info2, ok2 := snap.Tab(tab2)
	if !ok1 || !ok2 {
		t.Fatalf("tabs after restart: %+v", snap.Tabs)
	}
	if info1.Name != "alpha-slaves-1" || info2.Name != "alpha-slaves-2 [!]" {
		t.Errorf("tab names after restart = %q, %q", info1.Name, info2.Name)
	}
	if (info1.Position >= info2.Position) || info1.Group != "fleet:alpha" || info2.Group != "fleet:alpha" {
		t.Errorf("tab order/group after restart = %+v, %+v", info1, info2)
	}
	pane, ok := snap.Pane(pane2)
	if !ok || pane.Title != "tevel-b: renamed" || pane.TabID != tab2 || pane.TabName != "alpha-slaves-2 [!]" ||
		pane.Group != "fleet:alpha" || !pane.IsWorkerCandidate {
		t.Errorf("worker after restart = %+v (found %v)", pane, ok)
	}
	// A tab created after the restart sorts after the ones before it.
	tab3, err := after.NewTab("fleet:alpha", "alpha-slaves-3", "/repo")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	info3, _ := snapshot(t, after).Tab(tab3)
	if info3.Position <= info2.Position {
		t.Errorf("new tab position %d does not follow %d", info3.Position, info2.Position)
	}
}

func TestTabIDsAreNotDecimal(t *testing.T) {
	c := newClient(NewFakeHC(), headlessEnv())
	shape := regexp.MustCompile(`^tab-[0-9a-f]+$`)
	seen := map[multiplexer.TabID]bool{}
	for i := 0; i < 50; i++ {
		id, err := c.NewTab("fleet:alpha", fmt.Sprintf("alpha-slaves-%d", i+1), "/repo")
		if err != nil {
			t.Fatalf("NewTab: %v", err)
		}
		if _, decimal := multiplexer.DecimalTabID(id); decimal || !shape.MatchString(string(id)) || seen[id] {
			t.Errorf("tab id %q: want a fresh tab-<hex> id", id)
		}
		if _, ok := multiplexer.TabIDJournalValue(id).(string); !ok {
			t.Errorf("tab id %q journals as %T, want string", id, multiplexer.TabIDJournalValue(id))
		}
		seen[id] = true
	}
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#herdr-core finished and gone terminals
func TestSnapshotIgnoresFinishedTerminals(t *testing.T) {
	f := NewFakeHC()
	c := newClient(f, headlessEnv())
	group, _ := c.NewGroup("alpha", "/repo")
	tab, err := c.NewTab(group, "alpha-slaves-1", "/repo")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	closing, err := c.NewPane(tab, "tevel-a: closes", []string{"pi"}, "/repo", true)
	if err != nil {
		t.Fatal(err)
	}
	staying, err := c.NewPane(tab, "tevel-b: stays", []string{"pi"}, "/repo", false)
	if err != nil {
		t.Fatal(err)
	}
	live, err := c.NewPane(tab, "tevel-c: live", []string{"pi"}, "/repo", true)
	if err != nil {
		t.Fatal(err)
	}
	foreign := f.AddTerminal("foreign", map[string]string{LabelCloseOnExit: "1"})
	f.Finish(closing)
	f.Finish(staying)
	f.Finish(foreign)

	snap := snapshot(t, c)
	for _, gone := range []string{closing, staying, foreign} {
		if p, ok := snap.Pane(gone); ok {
			t.Errorf("finished terminal %s is a pane: %+v", gone, p)
		}
	}
	if _, ok := snap.Pane(live); !ok {
		t.Errorf("live worker %s missing from the snapshot", live)
	}
	if hasTerminal(f, closing) {
		t.Errorf("finished worker %s labelled %s=1 was not removed", closing, LabelCloseOnExit)
	}
	if !hasTerminal(f, staying) {
		t.Errorf("finished worker %s without %s was removed", staying, LabelCloseOnExit)
	}
	if !hasTerminal(f, foreign) {
		t.Errorf("foreign finished terminal %s (no %s/%s) was removed", foreign, LabelFleet, LabelBead)
	}
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#herdr-core release, adoption and server identity
func TestClosePaneKillsAndRemovesTerminal(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha"})
	c := newClient(f, homeEnv(home))
	_, pane := spawn(t, c, "fleet:alpha", "alpha-slaves-1", "tevel-a: one")
	if err := c.ClosePane(pane, home); err != nil {
		t.Fatalf("ClosePane: %v", err)
	}
	if hasTerminal(f, pane) {
		t.Errorf("closed worker %s still exists: %+v", pane, terminal(t, f, pane))
	}
	kills, rms := callsOf(f, Bin, "kill"), callsOf(f, Bin, "rm")
	if len(kills) != 1 || len(rms) != 1 || kills[0][len(kills[0])-1] != pane || rms[0][len(rms[0])-1] != pane {
		t.Errorf("kill calls %q, rm calls %q; want one of each naming %s", kills, rms, pane)
	}
	if order := callsAfter(f, kills[0]); len(order) == 0 || !reflect.DeepEqual(order[0][:2], []string{Bin, "rm"}) {
		t.Errorf("calls after kill = %q, want rm next", order)
	}
	if err := c.ClosePane(pane, ""); err != nil {
		t.Errorf("closing an already-gone terminal: %v, want nil", err)
	}
	if err := c.ClosePane("t999", ""); err != nil {
		t.Errorf("closing a never-existing terminal: %v, want nil", err)
	}
	if focus := callsOf(f, Bin, "focus"); len(focus) != 0 {
		t.Errorf("ClosePane focused: %q", focus)
	}

	// Release never touches a terminal that is not a fleet worker.
	for _, labels := range []map[string]string{
		nil,
		{LabelFleet: "alpha"},
		{LabelBead: "tevel-x: no fleet"},
	} {
		victim := f.AddTerminal("", labels)
		assertHerdrCore(t, fmt.Sprintf("ClosePane of a terminal labelled %v", labels), c.ClosePane(victim, ""))
		if !terminal(t, f, victim).Alive {
			t.Errorf("foreign terminal %v was killed", labels)
		}
	}
	assertHerdrCore(t, "ClosePane of the home terminal", c.ClosePane(home, ""))
	if !terminal(t, f, home).Alive {
		t.Error("the home terminal was killed")
	}
}

// callsAfter is every call recorded after the first one equal to call.
func callsAfter(f *FakeHC, call []string) [][]string {
	all := f.Calls()
	for i, c := range all {
		if reflect.DeepEqual(c, call) {
			return all[i+1:]
		}
	}
	return nil
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#herdr-core fleet identity
func TestRenameHomeWritesFleetAndAttentionLabels(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha"})
	other := f.AddTerminal("", map[string]string{LabelFleet: "gamma", LabelBead: "tevel-g: g", LabelTab: "tab-9"})
	c := newClient(f, homeEnv(home))
	_, worker := spawn(t, c, "fleet:alpha", "alpha-slaves-1", "tevel-a: one")

	if err := c.RenameHome(home, "alpha [!]"); err != nil {
		t.Fatalf("RenameHome: %v", err)
	}
	labels := terminal(t, f, home).Labels
	if labels[LabelFleet] != "alpha" || labels[LabelAttention] != "[!]" {
		t.Errorf("home labels = %v, want %s=alpha %s=[!]", labels, LabelFleet, LabelAttention)
	}
	snap := snapshot(t, c)
	if p, _ := snap.Pane(home); p.HomeName != "alpha [!]" || p.Group != "fleet:alpha" {
		t.Errorf("home pane = %+v, want HomeName \"alpha [!]\" in fleet:alpha", p)
	}
	if g, n := snap.GroupNamed("alpha", testMarkers); n != 1 || g.Name != "alpha [!]" {
		t.Errorf("GroupNamed(alpha) = %+v, %d; want one group named \"alpha [!]\"", g, n)
	}

	// A new base relabels the fleet's workers and clears the attention.
	if err := c.RenameHome(home, "beta"); err != nil {
		t.Fatalf("RenameHome(beta): %v", err)
	}
	labels = terminal(t, f, home).Labels
	if _, ok := labels[LabelAttention]; ok || labels[LabelFleet] != "beta" {
		t.Errorf("home labels after rename = %v, want %s=beta and no %s", labels, LabelFleet, LabelAttention)
	}
	if got := terminal(t, f, worker).Labels[LabelFleet]; got != "beta" {
		t.Errorf("worker %s after base change = %q, want beta", LabelFleet, got)
	}
	if got := terminal(t, f, other).Labels[LabelFleet]; got != "gamma" {
		t.Errorf("another fleet's worker relabelled to %q", got)
	}
	snap = snapshot(t, c)
	if p, _ := snap.Pane(home); p.HomeName != "beta" || p.Group != "fleet:beta" {
		t.Errorf("home pane after rename = %+v", p)
	}
	if p, _ := snap.Pane(worker); p.Group != "fleet:beta" {
		t.Errorf("worker after rename = %+v, want fleet:beta", p)
	}

	assertHerdrCore(t, "RenameHome of a terminal not in the snapshot", c.RenameHome("t999", "beta"))
	assertHerdrCore(t, "RenameHome to markers only", c.RenameHome(home, "[!]"))
}

func TestCustomMarkersRoundTrip(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha"})
	c := NewCLI(f, homeEnv(home), 2, []string{"<m>", "<n>"})
	if err := c.RenameHome(home, "alpha <m>"); err != nil {
		t.Fatalf("RenameHome: %v", err)
	}
	labels := terminal(t, f, home).Labels
	if labels[LabelFleet] != "alpha" || labels[LabelAttention] != "<m>" {
		t.Errorf("labels = %v, want %s=alpha %s=<m>", labels, LabelFleet, LabelAttention)
	}
	if p, _ := snapshot(t, c).Pane(home); p.HomeName != "alpha <m>" {
		t.Errorf("HomeName = %q, want \"alpha <m>\"", p.HomeName)
	}
	if err := c.RenameHome(home, "alpha <m> <n>"); err != nil {
		t.Fatalf("RenameHome: %v", err)
	}
	if p, _ := snapshot(t, c).Pane(home); p.HomeName != "alpha <m> <n>" || terminal(t, f, home).Labels[LabelFleet] != "alpha" {
		t.Errorf("two markers: HomeName = %q, labels %v", p.HomeName, terminal(t, f, home).Labels)
	}
	// A marker outside the vocabulary NewCLI received is part of the base.
	if err := c.RenameHome(home, "alpha [!]"); err != nil {
		t.Fatalf("RenameHome: %v", err)
	}
	if got := terminal(t, f, home).Labels; got[LabelFleet] != "alpha [!]" {
		t.Errorf("unknown marker: labels = %v, want %s=\"alpha [!]\"", got, LabelFleet)
	}
}

func TestHomeWithoutFleetLabelHasEmptyHomeName(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelAttention: "[!]", LabelSpace: "spe1"})
	c := newClient(f, homeEnv(home))
	snap := snapshot(t, c)
	p, ok := snap.Pane(home)
	if !ok {
		t.Fatalf("home terminal %s missing from the snapshot %+v", home, snap.Panes)
	}
	if p.HomeName != "" || p.Group != "" || p.IsWorkerCandidate {
		t.Errorf("unlabelled home pane = %+v, want empty HomeName, no group, not a worker", p)
	}
	if len(snap.Groups) != 0 {
		t.Errorf("groups = %+v, want none", snap.Groups)
	}
}

// TestWorkersAreLabelledLotanAndLegacyTerminalsAreNotAdopted: a worker of a
// lotan.fleet home carries lotan.* labels only, and a terminal carrying only
// the pre-Lotan shachar.* labels is not a fleet terminal.
// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#Multiplexer labels, worktree sweep namespaces, and OS runtime wrappers
func TestWorkersAreLabelledLotanAndLegacyTerminalsAreNotAdopted(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha"})
	legacy := f.AddTerminal("", map[string]string{
		"shachar.fleet": "alpha", "shachar.bead": "tevel-a: old", LabelTab: "tab-1", "shachar.tab_name": "alpha-slaves-1", "shachar.tab_seq": "1",
	})
	c := newClient(f, homeEnv(home))
	_, pane := spawn(t, c, "fleet:alpha", "alpha-slaves-2", "tevel-b: new")

	for label := range terminal(t, f, pane).Labels {
		if strings.HasPrefix(label, "shachar.") {
			t.Errorf("a worker carries legacy label %s", label)
		}
	}
	for _, label := range []string{LabelFleet, LabelBead, LabelTabName, LabelTabSeq, LabelCloseOnExit} {
		if _, ok := terminal(t, f, pane).Labels[label]; !ok {
			t.Errorf("a worker lacks %s: %v", label, terminal(t, f, pane).Labels)
		}
	}

	snap := snapshot(t, c)
	if _, ok := snap.Pane(legacy); ok {
		t.Errorf("a terminal carrying only shachar.* labels is in the snapshot")
	}
	if p, ok := snap.Pane(pane); !ok || !p.IsWorkerCandidate || p.Title != "tevel-b: new" || p.Group != "fleet:alpha" {
		t.Errorf("worker %s = %+v (listed %v), want a fleet:alpha candidate", pane, p, ok)
	}
	if p, _ := snap.Pane(home); p.HomeName != "alpha" {
		t.Errorf("home name = %q, want alpha from lotan.fleet", p.HomeName)
	}

	if err := c.RenamePane(pane, "tevel-b: renamed"); err != nil {
		t.Fatal(err)
	}
	if got := terminal(t, f, pane).Labels[LabelBead]; got != "tevel-b: renamed" {
		t.Errorf("lotan.bead after rename = %q", got)
	}
	if got := terminal(t, f, pane).Labels[LabelTask]; got != "tevel-b: renamed" {
		t.Errorf("task after rename = %q", got)
	}
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#herdr-core release, adoption and server identity
func TestAdoptionSeesOnlyFleetTerminalsWithBead(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha"})
	worker := f.AddTerminal("", map[string]string{LabelFleet: "alpha", LabelBead: "tevel-a: one", LabelTab: "tab-1", LabelTabName: "alpha-slaves-1", LabelTabSeq: "1"})
	noFleet := f.AddTerminal("", map[string]string{LabelBead: "tevel-b: two", LabelTab: "tab-1"})
	noBead := f.AddTerminal("", map[string]string{LabelFleet: "alpha", LabelTab: "tab-1"})
	taskOnly := f.AddTerminal("", map[string]string{LabelTask: "wf: tevel-c"})
	plain := f.AddTerminal("plain", nil)
	c := newClient(f, homeEnv(home))
	snap := snapshot(t, c)
	var candidates []string
	for _, p := range snap.Panes {
		if p.IsWorkerCandidate {
			candidates = append(candidates, p.PaneID)
		}
	}
	if !reflect.DeepEqual(candidates, []string{worker}) {
		t.Errorf("worker candidates = %q, want only %s", candidates, worker)
	}
	for _, foreign := range []string{noFleet, taskOnly, plain} {
		if p, ok := snap.Pane(foreign); ok {
			t.Errorf("terminal %s without %s is in the snapshot: %+v", foreign, LabelFleet, p)
		}
	}
	if p, ok := snap.Pane(noBead); ok && p.IsWorkerCandidate {
		t.Errorf("terminal %s without %s is a worker candidate", noBead, LabelBead)
	}
	if p, _ := snap.Pane(worker); p.Title != "tevel-a: one" || p.TabID != "tab-1" {
		t.Errorf("worker pane = %+v", p)
	}
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#herdr-core release, adoption and server identity
func TestServerInstanceChangesWithCoreRestart(t *testing.T) {
	f := NewFakeHC()
	c := newClient(f, headlessEnv())
	first, err := c.ServerInstance(multiplexer.AskServer)
	if err != nil || first == "" || !strings.Contains(first, "/") {
		t.Fatalf("ServerInstance = %q, %v; want <core.id>/<holder.instance>", first, err)
	}
	again, err := c.ServerInstance(multiplexer.AskServer)
	if err != nil || again != first {
		t.Errorf("same core: ServerInstance = %q, %v; want %q", again, err, first)
	}
	f.RestartCore()
	restarted, err := c.ServerInstance(multiplexer.AskServer)
	if err != nil || restarted == first {
		t.Errorf("after a core restart ServerInstance = %q, %v; want something other than %q", restarted, err, first)
	}
	asks := len(callsOf(f, Bin, "server", "status"))
	if asks != 3 {
		t.Errorf("three AskServer calls ran hc server status %d times", asks)
	}
	reused, err := c.ServerInstance(multiplexer.MayReuse)
	if err != nil || reused != restarted || len(callsOf(f, Bin, "server", "status")) != asks {
		t.Errorf("MayReuse = %q, %v after %d asks; want the cached %q with no new call", reused, err, asks, restarted)
	}
	f.SetDown(true)
	if got, err := c.ServerInstance(multiplexer.AskServer); got != "" || err == nil {
		t.Errorf("unreachable core: ServerInstance = %q, %v; want an error", got, err)
	}
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#herdr-core finished and gone terminals
func TestDumpScreenOfGoneTerminalIsEmpty(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha"})
	c := newClient(f, homeEnv(home))
	_, pane := spawn(t, c, "fleet:alpha", "alpha-slaves-1", "tevel-a: one")
	f.SetScreen(pane, "$ pi\nworking\n")
	if got, err := c.DumpScreen(pane); got != "$ pi\nworking\n" || err != nil {
		t.Errorf("DumpScreen(live) = %q, %v", got, err)
	}
	if err := c.ClosePane(pane, ""); err != nil {
		t.Fatal(err)
	}
	for _, gone := range []string{pane, "t999"} {
		if got, err := c.DumpScreen(gone); got != "" || err != nil {
			t.Errorf("DumpScreen(%s gone) = %q, %v; want \"\", nil", gone, got, err)
		}
	}
}

func TestWriteCharsUsesHCSend(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha"})
	c := newClient(f, homeEnv(home))
	_, pane := spawn(t, c, "fleet:alpha", "alpha-slaves-1", "tevel-a: one")
	if err := c.WriteChars(pane, "-x continue"); err != nil {
		t.Fatalf("WriteChars: %v", err)
	}
	if got := terminal(t, f, pane).Sent; !reflect.DeepEqual(got, []string{"-x continue"}) {
		t.Errorf("sent = %q, want [-x continue]", got)
	}
	if sends := callsOf(f, Bin, "send"); len(sends) != 1 {
		t.Errorf("hc send calls = %q, want one", sends)
	}
	if err := c.FocusPane(pane); err != nil {
		t.Errorf("FocusPane = %v, want nil", err)
	}
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#herdr-core worker tab naming and lifetime
func TestTabNamingSkippedSilentlyWithoutHerdrAppWindow(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha"})
	c := newClient(f, homeEnv(home))
	tab, pane := spawn(t, c, "fleet:alpha", "alpha-slaves-1", "tevel-a: one")
	if !terminal(t, f, pane).Alive {
		t.Fatal("spawn without a window did not start the worker")
	}
	if got := callsOf(f, "herdr-app", "status"); len(got) != 1 {
		t.Errorf("herdr-app status calls = %q, want one (naming was attempted)", got)
	}
	if got := callsOf(f, "herdr-app", "do"); len(got) != 0 {
		t.Errorf("herdr-app do without a window: %q", got)
	}
	if err := c.RenameTab(tab, "alpha-slaves-1 [!]"); err != nil {
		t.Errorf("RenameTab without a window = %v, want nil", err)
	}
	if got := terminal(t, f, pane).Labels[LabelTabName]; got != "alpha-slaves-1 [!]" {
		t.Errorf("RenameTab without a window left %s=%q", LabelTabName, got)
	}

	// With a window the first terminal of a pending tab names it, and
	// RenameTab renames it; a later terminal of the same tab does not.
	f.SetWindow(true)
	tab2, _ := spawn(t, c, "fleet:alpha", "alpha-slaves-2", "tevel-b: two")
	if _, err := c.NewPane(tab2, "tevel-c: three", []string{"pi"}, "/repo", false); err != nil {
		t.Fatal(err)
	}
	if err := c.RenameTab(tab2, "alpha-slaves-2 (z)"); err != nil {
		t.Fatalf("RenameTab: %v", err)
	}
	want := [][]string{
		{"herdr-app", "do", "tab.rename", `{"id":"` + string(tab2) + `","name":"alpha-slaves-2"}`},
		{"herdr-app", "do", "tab.rename", `{"id":"` + string(tab2) + `","name":"alpha-slaves-2 (z)"}`},
	}
	if got := callsOf(f, "herdr-app", "do"); !reflect.DeepEqual(got, want) {
		t.Errorf("herdr-app do calls =\n %q\nwant\n %q", got, want)
	}
}

func TestBackendErrorsAreHerdrCoreKind(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha"})
	c := newClient(f, homeEnv(home))
	tab, pane := spawn(t, c, "fleet:alpha", "alpha-slaves-1", "tevel-a: one")

	_, err := c.NewTab("alpha", "x", "/repo")
	assertHerdrCore(t, "NewTab in a group that is not a fleet", err)
	_, err = c.NewPane("tab-unknown", "tevel-z: z", []string{"pi"}, "/repo", false)
	assertHerdrCore(t, "NewPane in an unknown tab", err)
	_, err = c.NewGroup("", "/repo")
	assertHerdrCore(t, "NewGroup with no name", err)

	f.SetDown(true)
	_, err = c.Snapshot()
	assertHerdrCore(t, "Snapshot", err)
	_, err = c.NewPane(tab, "tevel-b: two", []string{"pi"}, "/repo", false)
	assertHerdrCore(t, "NewPane", err)
	assertHerdrCore(t, "RenamePane", c.RenamePane(pane, "x"))
	assertHerdrCore(t, "RenameTab", c.RenameTab(tab, "x"))
	assertHerdrCore(t, "RenameHome", c.RenameHome(home, "x"))
	assertHerdrCore(t, "WriteChars", c.WriteChars(pane, "x"))
	assertHerdrCore(t, "ClosePane", c.ClosePane(pane, ""))
	_, err = c.DumpScreen(pane)
	assertHerdrCore(t, "DumpScreen", err)
	_, err = c.ServerInstance(multiplexer.AskServer)
	assertHerdrCore(t, "ServerInstance", err)
}

func TestSnapshotWithoutFleetBindingReportsEveryFleet(t *testing.T) {
	f := NewFakeHC()
	seed := func(fleet, tab, tabName, seq, bead string) string {
		return f.AddTerminal("", map[string]string{
			LabelFleet: fleet, LabelBead: bead, LabelTab: tab, LabelTabName: tabName, LabelTabSeq: seq,
		})
	}
	a1 := seed("alpha", "tab-a1", "alpha-slaves-1", "1", "tevel-a: one")
	a2 := seed("alpha", "tab-a2", "alpha-slaves-2", "2", "tevel-b: two")
	b1 := seed("beta", "tab-b1", "beta-slaves-1", "1", "tevel-c: three")
	f.AddTerminal("plain", nil)
	c := newClient(f, headlessEnv())
	snap := snapshot(t, c)

	var groups []string
	for _, g := range snap.Groups {
		groups = append(groups, string(g.Group)+"="+g.Name)
	}
	if want := []string{"fleet:alpha=alpha", "fleet:beta=beta"}; !reflect.DeepEqual(groups, want) {
		t.Errorf("groups = %q, want %q", groups, want)
	}
	wantTabs := map[multiplexer.TabID]multiplexer.GroupID{"tab-a1": "fleet:alpha", "tab-a2": "fleet:alpha", "tab-b1": "fleet:beta"}
	if len(snap.Tabs) != len(wantTabs) {
		t.Errorf("tabs = %+v, want %d", snap.Tabs, len(wantTabs))
	}
	for id, group := range wantTabs {
		if info, ok := snap.Tab(id); !ok || info.Group != group {
			t.Errorf("tab %s = %+v (found %v), want group %s", id, info, ok, group)
		}
	}
	for _, w := range []string{a1, a2, b1} {
		if p, ok := snap.Pane(w); !ok || !p.IsWorkerCandidate {
			t.Errorf("worker %s = %+v (found %v), want a worker candidate", w, p, ok)
		}
	}
	if alpha := snap.TabsInGroup("fleet:alpha"); len(alpha) != 2 || alpha[0].TabID != "tab-a1" {
		t.Errorf("alpha tabs in order = %+v, want tab-a1 then tab-a2", alpha)
	}
}

// mutatingCalls is every recorded hc call that would change hc state.
func mutatingCalls(f *FakeHC) [][]string {
	var out [][]string
	for _, verb := range []string{"run", "label", "kill", "rm", "send"} {
		out = append(out, callsOf(f, Bin, verb)...)
	}
	return out
}

func TestUnwritableValuesAreRefusedBeforeAnyHCCall(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha"})
	c := newClient(f, homeEnv(home))
	tab, pane := spawn(t, c, "fleet:alpha", "alpha-slaves-1", "tevel-a: one")
	pending, err := c.NewTab("fleet:alpha", "alpha-slaves-2", "/repo")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	before := len(mutatingCalls(f))

	_, err = c.NewPane(tab, "", []string{"pi"}, "/repo", false)
	assertHerdrCore(t, "NewPane with an empty title", err)
	assertHerdrCore(t, "RenamePane to an empty title", c.RenamePane(pane, ""))
	for _, name := range []string{"", "alpha\nslaves"} {
		_, err = c.NewTab("fleet:alpha", name, "/repo")
		assertHerdrCore(t, fmt.Sprintf("NewTab named %q", name), err)
		assertHerdrCore(t, fmt.Sprintf("RenameTab of a live tab to %q", name), c.RenameTab(tab, name))
		assertHerdrCore(t, fmt.Sprintf("RenameTab of a pending tab to %q", name), c.RenameTab(pending, name))
	}
	for _, argv := range [][]string{nil, {}} {
		_, err = c.NewPane(tab, "tevel-b: two", argv, "/repo", false)
		assertHerdrCore(t, fmt.Sprintf("NewPane with argv %#v", argv), err)
	}

	if got := mutatingCalls(f)[before:]; len(got) != 0 {
		t.Errorf("refused calls still ran mutating hc commands: %q", got)
	}
	labels := terminal(t, f, pane).Labels
	if labels[LabelBead] != "tevel-a: one" || labels[LabelTabName] != "alpha-slaves-1" {
		t.Errorf("worker labels after refusals = %v, want title and tab name unchanged", labels)
	}
	info, ok := snapshot(t, c).Tab(pending)
	if !ok || info.Name != "alpha-slaves-2" {
		t.Errorf("pending tab after refused renames = %+v (found %v), want alpha-slaves-2", info, ok)
	}
}

func TestRenameRefusesForeignTerminals(t *testing.T) {
	for _, labels := range []map[string]string{
		nil,
		{LabelFleet: "alpha", LabelTab: "tab-foreign", LabelTabName: "foreign"},
		{LabelBead: "tevel-x: no fleet", LabelTab: "tab-foreign", LabelTabName: "foreign"},
		{LabelTab: "tab-foreign", LabelTabName: "foreign"},
	} {
		f := NewFakeHC()
		victim := f.AddTerminal("", labels)
		c := newClient(f, headlessEnv())

		assertHerdrCore(t, fmt.Sprintf("RenamePane of a terminal labelled %v", labels), c.RenamePane(victim, "tevel-y: taken"))
		assertHerdrCore(t, fmt.Sprintf("RenameTab of a tab whose only terminal is labelled %v", labels),
			c.RenameTab("tab-foreign", "taken"))
		if got := mutatingCalls(f); len(got) != 0 {
			t.Errorf("renaming a foreign terminal %v ran mutating hc commands: %q", labels, got)
		}
		if got := terminal(t, f, victim).Labels; !reflect.DeepEqual(got, copyLabels(labels)) {
			t.Errorf("foreign terminal labels = %v, want unchanged %v", got, labels)
		}
	}
}

// Snapshot drops a pending tab record itself once a live terminal carries
// that tab's herdr.tab id, even when the terminal did not come from NewPane
// (which would otherwise have dropped it first).
func TestSnapshotDropsPendingTabOnceATerminalCarriesIt(t *testing.T) {
	f := NewFakeHC()
	c := newClient(f, headlessEnv())
	tab, err := c.NewTab("fleet:alpha", "pending-name", "/repo")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	worker := f.AddTerminal("", map[string]string{
		LabelFleet: "alpha", LabelBead: "tevel-a: one", LabelTab: string(tab),
		LabelTabName: "live-name", LabelTabSeq: "7",
	})

	snap := snapshot(t, c)
	var matches []multiplexer.TabInfo
	for _, info := range snap.Tabs {
		if info.TabID == tab {
			matches = append(matches, info)
		}
	}
	want := multiplexer.TabInfo{TabID: tab, Name: "live-name", Position: 7, Group: "fleet:alpha"}
	if len(matches) != 1 || matches[0] != want {
		t.Errorf("tab %s in snapshot = %+v, want exactly %+v (derived from the terminal)", tab, matches, want)
	}

	// The pending record is gone: once the terminal finishes, the tab does
	// not come back under its pending name.
	f.Finish(worker)
	if info, ok := snapshot(t, c).Tab(tab); ok {
		t.Errorf("tab %+v reappeared after its terminal finished; the pending record was kept", info)
	}
}

// A tab NewPane already used keeps resolving to its fleet after RenameHome
// changes the fleet's base: the next worker in that tab carries the new name.
func TestNewPaneAfterRenameHomeLabelsTheRenamedFleet(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha"})
	c := newClient(f, homeEnv(home))
	tab, first := spawn(t, c, "fleet:alpha", "alpha-slaves-1", "tevel-a: one")

	if err := c.RenameHome(home, "beta"); err != nil {
		t.Fatalf("RenameHome(beta): %v", err)
	}
	second, err := c.NewPane(tab, "tevel-b: two", []string{"pi"}, "/repo", false)
	if err != nil {
		t.Fatalf("NewPane after RenameHome: %v", err)
	}
	for _, pane := range []string{first, second} {
		if got := terminal(t, f, pane).Labels[LabelFleet]; got != "beta" {
			t.Errorf("worker %s %s = %q, want beta", pane, LabelFleet, got)
		}
	}
	if info, ok := snapshot(t, c).Tab(tab); !ok || info.Group != "fleet:beta" {
		t.Errorf("tab %s after RenameHome = %+v, %v; want it in fleet:beta", tab, info, ok)
	}
}

// WriteChars types only into a terminal carrying a non-empty lotan.fleet
// (a worker or a fleet home) or lotan.supervisor, read immediately before the send, and sends to
// the address that read returned.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Deduped non-destructive soft-refresh pane brief
func TestWriteCharsRefusesTerminalsOutsideAnyFleet(t *testing.T) {
	for _, labels := range []map[string]string{
		nil,
		{LabelFleet: "", LabelSupervisor: ""},
		{LabelBead: "tevel-x: no fleet", LabelTab: "tab-foreign"},
		{LabelTab: "tab-foreign", LabelTabName: "foreign"},
	} {
		f := NewFakeHC()
		victim := f.AddTerminal("victim", labels)
		c := newClient(f, headlessEnv())
		for _, ref := range []string{victim, "victim"} {
			assertHerdrCore(t, fmt.Sprintf("WriteChars to %s labelled %v", ref, labels), c.WriteChars(ref, "rm -rf ~"))
		}
		if got := mutatingCalls(f); len(got) != 0 {
			t.Errorf("WriteChars to a foreign terminal %v ran mutating hc commands: %q", labels, got)
		}
		if got := terminal(t, f, victim).Sent; len(got) != 0 {
			t.Errorf("foreign terminal %v received %q", labels, got)
		}
	}

	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha"})
	c := newClient(f, homeEnv(home))
	assertHerdrCore(t, "WriteChars to a gone terminal", c.WriteChars("t999", "x"))
	if err := c.WriteChars("home", "/resume"); err != nil {
		t.Fatalf("WriteChars to the fleet home by name: %v", err)
	}
	if got := terminal(t, f, home).Sent; !reflect.DeepEqual(got, []string{"/resume"}) {
		t.Errorf("home sent = %q, want [/resume]", got)
	}
	want := [][]string{{Bin, "send", "--json", "--", home, "/resume"}}
	if got := callsOf(f, Bin, "send"); !reflect.DeepEqual(got, want) {
		t.Errorf("hc send calls = %q, want %q (the verified address)", got, want)
	}
}

// A terminal an operator's supervisor runs in is typed into once labelled
// lotan.supervisor by SetSupervisorLabel, and refused again once cleared.
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Deduped non-destructive soft-refresh pane brief
func TestWriteCharsAllowsSupervisorLabelledTerminal(t *testing.T) {
	f := NewFakeHC()
	sup := f.AddTerminal("sup", nil)
	c := newClient(f, headlessEnv())
	assertHerdrCore(t, "WriteChars before labelling", c.WriteChars(sup, "hello"))

	if err := c.SetSupervisorLabel(sup, "host:"+sup); err != nil {
		t.Fatalf("SetSupervisorLabel: %v", err)
	}
	if got := terminal(t, f, sup).Labels[LabelSupervisor]; got != "host:"+sup {
		t.Fatalf("%s = %q, want host:%s", LabelSupervisor, got, sup)
	}
	if err := c.WriteChars(sup, "notice"); err != nil {
		t.Fatalf("WriteChars to a supervisor terminal: %v", err)
	}
	if got := terminal(t, f, sup).Sent; !reflect.DeepEqual(got, []string{"notice"}) {
		t.Errorf("supervisor terminal sent = %q, want [notice]", got)
	}

	if err := c.SetSupervisorLabel(sup, ""); err != nil {
		t.Fatalf("SetSupervisorLabel clear: %v", err)
	}
	assertHerdrCore(t, "WriteChars after clearing", c.WriteChars(sup, "again"))
	assertHerdrCore(t, "SetSupervisorLabel newline", c.SetSupervisorLabel(sup, "a\nb"))
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#Interactive supervisor pane launch and close on `herdr-core`
func TestLaunchSupervisorStartsLabelledDetachedTerminal(t *testing.T) {
	f := NewFakeHC()
	c := newClient(f, headlessEnv())
	addr, err := c.LaunchSupervisor("sup-1", "lotan supervisor", []string{"lotan", "supervisor", "run"}, "/repo")
	if err != nil {
		t.Fatalf("LaunchSupervisor: %v", err)
	}
	got := terminal(t, f, addr)
	if got.Labels[LabelSupervisor] != "sup-1" || got.Labels[LabelTask] != "lotan supervisor" {
		t.Errorf("labels = %v, want %s=sup-1 and %s=lotan supervisor", got.Labels, LabelSupervisor, LabelTask)
	}
	if _, fleet := got.Labels[LabelFleet]; fleet {
		t.Errorf("supervisor terminal carries %s: %v", LabelFleet, got.Labels)
	}
	if !got.NoParent || got.Notify || got.Cwd != "/repo" || !reflect.DeepEqual(got.Argv, []string{"lotan", "supervisor", "run"}) {
		t.Errorf("terminal = %+v, want detached, silent, in /repo, running the argv", got)
	}
	assertHerdrCore(t, "empty supervisor id", func() error { _, err := c.LaunchSupervisor("", "n", []string{"x"}, ""); return err }())
	assertHerdrCore(t, "empty argv", func() error { _, err := c.LaunchSupervisor("sup-2", "n", nil, ""); return err }())
}

func TestSupervisorLiveIsTrueOnlyForRunningTerminals(t *testing.T) {
	f := NewFakeHC()
	c := newClient(f, headlessEnv())
	addr, err := c.LaunchSupervisor("sup-1", "sup", []string{"x"}, "/repo")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		step string
		pane string
		want bool
	}{{"running", addr, true}, {"missing", "t999", false}} {
		if live, err := c.SupervisorLive(tc.pane); err != nil || live != tc.want {
			t.Errorf("%s: SupervisorLive = %v, %v; want %v, nil", tc.step, live, err, tc.want)
		}
	}
	f.Finish(addr)
	if live, err := c.SupervisorLive(addr); err != nil || live {
		t.Errorf("finished: SupervisorLive = %v, %v; want false, nil", live, err)
	}
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#Interactive supervisor pane launch and close on `herdr-core`
func TestCloseSupervisorClosesLabelledAndRefusesForeign(t *testing.T) {
	f := NewFakeHC()
	c := newClient(f, headlessEnv())
	addr, err := c.LaunchSupervisor("sup-1", "sup", []string{"x"}, "/repo")
	if err != nil {
		t.Fatal(err)
	}
	if err := c.CloseSupervisor(addr); err != nil {
		t.Fatalf("CloseSupervisor: %v", err)
	}
	if hasTerminal(f, addr) {
		t.Errorf("closed supervisor %s still exists", addr)
	}
	if err := c.CloseSupervisor(addr); err != nil {
		t.Errorf("closing an already-gone supervisor: %v, want nil", err)
	}

	worker := f.AddTerminal("", map[string]string{LabelFleet: "alpha", LabelBead: "tevel-x"})
	plain := f.AddTerminal("", nil)
	for _, victim := range []string{worker, plain} {
		assertHerdrCore(t, "CloseSupervisor of "+victim, c.CloseSupervisor(victim))
		if !terminal(t, f, victim).Alive {
			t.Errorf("foreign terminal %s was killed", victim)
		}
	}

	// ClosePane stays fleet-scoped: it never closes a supervisor terminal.
	other, err := c.LaunchSupervisor("sup-2", "sup", []string{"x"}, "/repo")
	if err != nil {
		t.Fatal(err)
	}
	assertHerdrCore(t, "ClosePane of a supervisor", c.ClosePane(other, ""))
	if !terminal(t, f, other).Alive {
		t.Error("ClosePane killed a supervisor terminal")
	}
}

func TestSpaceResolutionPrecedence(t *testing.T) {
	t.Run("configured space beats home terminal and env", func(t *testing.T) {
		f := NewFakeHC()
		home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha", LabelSpace: "sp-home"})
		env := map[string]string{EnvTerminalID: home, EnvSpace: "sp-env"}
		c := newClient(f, env).WithSpace(" sp-cfg ")
		_, pane := spawn(t, c, "fleet:alpha", "alpha-slaves-1", "lotan-a: one")
		if got := terminal(t, f, pane).Labels[LabelSpace]; got != "sp-cfg" {
			t.Errorf("worker %s = %q, want sp-cfg", LabelSpace, got)
		}
		if gets := callsOf(f, Bin, "get"); len(gets) != 0 {
			t.Errorf("explicit space should skip home lookup, ran gets %q", gets)
		}
	})

	t.Run("live home terminal beats LOTAN_HERDR_SPACE", func(t *testing.T) {
		f := NewFakeHC()
		home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha", LabelSpace: "sp-home"})
		c := newClient(f, map[string]string{EnvTerminalID: home, EnvSpace: "sp-env"})
		_, pane := spawn(t, c, "fleet:alpha", "alpha-slaves-1", "lotan-a: one")
		if got := terminal(t, f, pane).Labels[LabelSpace]; got != "sp-home" {
			t.Errorf("worker %s = %q, want sp-home", LabelSpace, got)
		}
	})

	t.Run("LOTAN_HERDR_SPACE applies when headless or home terminal vanished or unlabeled", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			env  func(f *FakeHC) map[string]string
		}{
			{"headless", func(*FakeHC) map[string]string { return map[string]string{EnvSpace: " sp-env "} }},
			{"vanished home", func(*FakeHC) map[string]string { return map[string]string{EnvTerminalID: "t999", EnvSpace: "sp-env"} }},
			{"unlabeled home", func(f *FakeHC) map[string]string {
				home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha"})
				return map[string]string{EnvTerminalID: home, EnvSpace: "sp-env"}
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := NewFakeHC()
				c := newClient(f, tc.env(f))
				_, pane := spawn(t, c, "fleet:alpha", "alpha-slaves-1", "lotan-a: one")
				if got := terminal(t, f, pane).Labels[LabelSpace]; got != "sp-env" {
					t.Errorf("worker %s = %q, want sp-env", LabelSpace, got)
				}
			})
		}
	})

	t.Run("newline in configured or env space is refused", func(t *testing.T) {
		f := NewFakeHC()
		c1 := newClient(f, headlessEnv()).WithSpace("sp\nbad")
		tab1, _ := c1.NewTab("fleet:alpha", "alpha-slaves-1", "/repo")
		_, err := c1.NewPane(tab1, "lotan-a: one", []string{"pi"}, "/repo", false)
		assertHerdrCore(t, "newline in configured space", err)

		c2 := newClient(f, map[string]string{EnvSpace: "sp\nbad"})
		tab2, _ := c2.NewTab("fleet:alpha", "alpha-slaves-1", "/repo")
		_, err = c2.NewPane(tab2, "lotan-a: one", []string{"pi"}, "/repo", false)
		assertHerdrCore(t, "newline in env space", err)
	})
}

func TestLaunchSupervisorAttachesSpaceAndTabWithoutJoiningFleet(t *testing.T) {
	f := NewFakeHC()
	f.SetWindow(true)
	home := f.AddTerminal("home", map[string]string{LabelFleet: "alpha", LabelSpace: "sp-home", LabelTab: "tab-home"})

	// Home terminal space is inherited when no explicit space is configured.
	c := newClient(f, map[string]string{EnvTerminalID: home, EnvSpace: "sp-env"})
	addr, err := c.LaunchSupervisor("sup-1", "lotan-supervisor", []string{"pi"}, "/repo")
	if err != nil {
		t.Fatalf("LaunchSupervisor: %v", err)
	}
	got := terminal(t, f, addr)
	if got.Labels[LabelSpace] != "sp-home" {
		t.Errorf("supervisor %s = %q, want sp-home", LabelSpace, got.Labels[LabelSpace])
	}
	tabID := got.Labels[LabelTab]
	if !strings.HasPrefix(tabID, "tab-") || tabID == "tab-home" {
		t.Errorf("supervisor %s = %q, want fresh tab-<hex>", LabelTab, tabID)
	}
	if got.Labels[LabelSupervisor] != "sup-1" || got.Labels[LabelTask] != "lotan-supervisor" {
		t.Errorf("supervisor labels = %v, want supervisor=sup-1 and task=lotan-supervisor", got.Labels)
	}
	if _, hasFleet := got.Labels[LabelFleet]; hasFleet {
		t.Errorf("supervisor terminal carries %s: %v", LabelFleet, got.Labels)
	}
	if _, hasBead := got.Labels[LabelBead]; hasBead {
		t.Errorf("supervisor terminal carries %s: %v", LabelBead, got.Labels)
	}
	renames := callsOf(f, "herdr-app", "do")
	wantPayload := fmt.Sprintf(`{"id":%q,"name":"lotan-supervisor"}`, tabID)
	if len(renames) != 1 || !reflect.DeepEqual(renames[0], []string{"herdr-app", "do", "tab.rename", wantPayload}) {
		t.Errorf("herdr-app tab.rename calls = %q, want rename of %s to lotan-supervisor", renames, tabID)
	}

	// Explicit WithSpace overrides home terminal and env.
	cCfg := newClient(f, map[string]string{EnvTerminalID: home, EnvSpace: "sp-env"}).WithSpace("sp-cfg")
	addrCfg, err := cCfg.LaunchSupervisor("sup-2", "lotan-supervisor", []string{"pi"}, "/repo")
	if err != nil {
		t.Fatalf("LaunchSupervisor with explicit space: %v", err)
	}
	if got := terminal(t, f, addrCfg).Labels[LabelSpace]; got != "sp-cfg" {
		t.Errorf("supervisor %s = %q, want sp-cfg", LabelSpace, got)
	}

	// Headless fallback uses LOTAN_HERDR_SPACE.
	cEnv := newClient(f, map[string]string{EnvSpace: "sp-env"})
	addrEnv, err := cEnv.LaunchSupervisor("sup-3", "lotan-supervisor", []string{"pi"}, "/repo")
	if err != nil {
		t.Fatalf("LaunchSupervisor with env space: %v", err)
	}
	if got := terminal(t, f, addrEnv).Labels[LabelSpace]; got != "sp-env" {
		t.Errorf("supervisor %s = %q, want sp-env", LabelSpace, got)
	}

	// Snapshot and ClosePane still ignore every supervisor terminal.
	snap, err := c.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	for _, supAddr := range []string{addr, addrCfg, addrEnv} {
		if _, found := snap.Pane(supAddr); found {
			t.Errorf("Snapshot included supervisor terminal %s", supAddr)
		}
		assertHerdrCore(t, "ClosePane of supervisor "+supAddr, c.ClosePane(supAddr, ""))
	}
	for _, tab := range snap.Tabs {
		if string(tab.TabID) == tabID {
			t.Errorf("Snapshot included supervisor tab %s", tabID)
		}
	}
}

func TestCurrentSpaceIsBestEffort(t *testing.T) {
	f := NewFakeHC()
	home := f.AddTerminal("home", map[string]string{LabelSpace: " sp-live "})
	unlabeled := f.AddTerminal("plain", nil)

	if got := CurrentSpace(f, map[string]string{EnvTerminalID: home}); got != "sp-live" {
		t.Errorf("CurrentSpace(live) = %q, want sp-live", got)
	}
	if got := CurrentSpace(f, map[string]string{EnvTerminalID: unlabeled}); got != "" {
		t.Errorf("CurrentSpace(unlabeled) = %q, want empty", got)
	}
	if got := CurrentSpace(f, map[string]string{EnvTerminalID: "t999"}); got != "" {
		t.Errorf("CurrentSpace(gone) = %q, want empty", got)
	}
	if got := CurrentSpace(f, nil); got != "" {
		t.Errorf("CurrentSpace(nil) = %q, want empty", got)
	}
	f.SetDown(true)
	if got := CurrentSpace(f, map[string]string{EnvTerminalID: home}); got != "" {
		t.Errorf("CurrentSpace(hc down) = %q, want empty", got)
	}
}
