package scheduler

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/multiplexer"
)

// -- helpers ---------------------------------------------------------------

const (
	herdrSlaves1 = worldHomeTabName + "-slaves-1"
	herdrSlaves2 = worldHomeTabName + "-slaves-2"
	herdrSlaves3 = worldHomeTabName + "-slaves-3"
	// herdrFiller titles a seeded non-worker pane; it must not parse as a
	// bead id (scheduler-phantom-run-from-pane-title).
	herdrFiller = "filler"
)

// herdrSnapshot is the fake's snapshot, failing the test on error.
func herdrSnapshot(t *testing.T, w *world) multiplexer.Snapshot {
	t.Helper()
	snap, err := w.Mux.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	return snap
}

// herdrTabNamed is the tab with exactly this name, failing the test if absent.
func herdrTabNamed(t *testing.T, w *world, name string) multiplexer.TabInfo {
	t.Helper()
	tab, ok := w.Mux.TabNamed(name)
	if !ok {
		t.Fatalf("no tab named %q; tabs = %v", name, herdrTabNames(w))
	}
	return tab
}

func herdrTabNames(w *world) []string {
	names := make([]string, 0, len(w.Mux.Tabs))
	for _, tab := range w.Mux.Tabs {
		names = append(names, tab.Name)
	}
	return names
}

// herdrWorkers are the panes of a tab that are not seeded fillers.
func herdrWorkers(t *testing.T, w *world, tab multiplexer.TabID) []multiplexer.PaneInfo {
	t.Helper()
	var out []multiplexer.PaneInfo
	for _, pane := range herdrSnapshot(t, w).PanesInTab(tab) {
		if pane.Title != herdrFiller {
			out = append(out, pane)
		}
	}
	return out
}

// herdrSeedTab puts a worker tab into group g1 with n filler panes.
func herdrSeedTab(w *world, id multiplexer.TabID, name string, position int64, fillers int) {
	w.Mux.PutTab(multiplexer.TabInfo{TabID: id, Name: name, Position: position, Group: "g1"})
	for range fillers {
		w.Mux.AddPane(id, herdrFiller)
	}
}

func herdrBeads(ids ...string) []beads.Record {
	out := make([]beads.Record, 0, len(ids))
	for _, id := range ids {
		out = append(out, agenticBead(id, "Do "+id))
	}
	return out
}

// herdrTabOfBead is the tab holding the pane whose title names beadID.
func herdrTabOfBead(t *testing.T, w *world, beadID string) multiplexer.TabInfo {
	t.Helper()
	pane := herdrPaneOfBead(t, w, beadID)
	tab, ok := herdrSnapshot(t, w).Tab(pane.TabID)
	if !ok {
		t.Fatalf("pane %s has no tab", pane.PaneID)
	}
	return tab
}

func herdrPaneOfBead(t *testing.T, w *world, beadID string) multiplexer.PaneInfo {
	t.Helper()
	for _, pane := range herdrSnapshot(t, w).Panes {
		if strings.Contains(pane.Title, beadID) {
			return pane
		}
	}
	t.Fatalf("no pane for %s", beadID)
	return multiplexer.PaneInfo{}
}

// herdrWrap gives a bead's pane a live wrapper pid the FakeKill honours and
// closes the bead, the way the existing reap rows do.
func herdrWrapAndClose(t *testing.T, w *world, beadID string, pid int) {
	t.Helper()
	pane := herdrPaneOfBead(t, w, beadID)
	w.record(beadID, events.WorkerStarted,
		map[string]any{"pid": pid, "spawn": w.run(beadID).SpawnToken}, events.ActorWorker)
	w.registerWrapper(pid, pane.PaneID)
	w.Beads.WorkerCloses(beadID)
}

// -- layout ----------------------------------------------------------------

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#herdr placement backfills before creating (R3a)
func TestHerdrLayoutSpawnsTwoPerTabAndBackfills(t *testing.T) {
	w := newHerdrWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 4 }))
	w.ready(herdrBeads("tevel-a1", "tevel-a2", "tevel-a3", "tevel-a4")...)

	w.tick()

	t1, t2 := herdrTabNamed(t, w, herdrSlaves1), herdrTabNamed(t, w, herdrSlaves2)
	for _, tab := range []multiplexer.TabInfo{t1, t2} {
		if tab.Group != "g1" {
			t.Errorf("tab %q is in group %q, want g1", tab.Name, tab.Group)
		}
		if got := len(herdrWorkers(t, w, tab.TabID)); got != 2 {
			t.Errorf("tab %q holds %d worker panes, want 2", tab.Name, got)
		}
	}

	// Free a slot in -1: close the bead of its first pane.
	var victim string
	for _, id := range []string{"tevel-a1", "tevel-a2", "tevel-a3", "tevel-a4"} {
		if herdrTabOfBead(t, w, id).TabID == t1.TabID {
			victim = id
			break
		}
	}
	herdrWrapAndClose(t, w, victim, 5001)
	w.ready(herdrBeads("tevel-a5")...)

	w.tick()

	if got := herdrTabOfBead(t, w, "tevel-a5"); got.TabID != t1.TabID {
		t.Errorf("tevel-a5 landed in %q, want %q (backfill)", got.Name, herdrSlaves1)
	}
	if _, ok := w.Mux.TabNamed(herdrSlaves3); ok {
		t.Errorf("a %q tab was created; tabs = %v", herdrSlaves3, herdrTabNames(w))
	}
}

func TestHerdrLayoutCreatesATabOnlyWhenEveryTabIsFull(t *testing.T) {
	w := newHerdrWorld(t)
	before := len(w.Mux.Tabs)

	report := w.tick() // free slots, no ready beads
	if hasAction(report, "tab-created") || len(w.Mux.Tabs) != before {
		t.Fatalf("an idle tick created a tab: %v; tabs = %v", report.Actions, herdrTabNames(w))
	}

	herdrSeedTab(w, "g1:t50", herdrSlaves1, 2, 1)
	before = len(w.Mux.Tabs)
	w.ready(herdrBeads("tevel-a1")...)
	report = w.tick()
	if hasAction(report, "tab-created") || len(w.Mux.Tabs) != before {
		t.Fatalf("a tab was created though -1 had room: %v", report.Actions)
	}
	if got := herdrTabOfBead(t, w, "tevel-a1"); got.Name != herdrSlaves1 {
		t.Fatalf("tevel-a1 landed in %q, want %q", got.Name, herdrSlaves1)
	}

	w.ready(herdrBeads("tevel-a2")...)
	report = w.tick()
	if !hasAction(report, "tab-created") {
		t.Errorf("no tab-created action with -1 full: %v", report.Actions)
	}
	if got := herdrTabOfBead(t, w, "tevel-a2"); got.Name != herdrSlaves2 {
		t.Errorf("tevel-a2 landed in %q, want %q", got.Name, herdrSlaves2)
	}
}

func TestHerdrLayoutRespectsMaxPanesAndBudget(t *testing.T) {
	w := newHerdrWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 3 }))
	w.ready(herdrBeads("tevel-a1", "tevel-a2", "tevel-a3", "tevel-a4", "tevel-a5")...)
	w.tick()
	if got := len(w.Mux.Spawns); got != 3 {
		t.Fatalf("spawns = %d, want 3", got)
	}
	if got := len(herdrWorkers(t, w, herdrTabNamed(t, w, herdrSlaves1).TabID)); got != 2 {
		t.Errorf("-1 holds %d, want 2", got)
	}
	if got := len(herdrWorkers(t, w, herdrTabNamed(t, w, herdrSlaves2).TabID)); got != 1 {
		t.Errorf("-2 holds %d, want 1", got)
	}

	b := newHerdrWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 3 }))
	b.ready(herdrBeads("tevel-a1", "tevel-a2", "tevel-a3", "tevel-a4", "tevel-a5")...)
	one := 1
	b.tickAs(nil, &one)
	if got := len(b.Mux.Spawns); got != 1 {
		t.Errorf("spawns under a budget of 1 = %d, want 1", got)
	}
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#A herdr worker tab lives exactly as long as its workers (R4)
func TestHerdrLastWorkerReapedClosesTheTab(t *testing.T) {
	w := newHerdrWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 3 }))
	w.ready(herdrBeads("tevel-a1", "tevel-a2", "tevel-a3")...)
	w.tick()
	w.Beads.ReadyBeads = nil
	t1, t2 := herdrTabNamed(t, w, herdrSlaves1), herdrTabNamed(t, w, herdrSlaves2)
	last := herdrWorkers(t, w, t2.TabID)
	if len(last) != 1 {
		t.Fatalf("-2 holds %d workers, want 1", len(last))
	}
	var bead string
	for _, id := range []string{"tevel-a1", "tevel-a2", "tevel-a3"} {
		if herdrPaneOfBead(t, w, id).PaneID == last[0].PaneID {
			bead = id
		}
	}
	herdrWrapAndClose(t, w, bead, 5002)

	report := w.tick()

	snap := herdrSnapshot(t, w)
	if _, ok := snap.Pane(last[0].PaneID); ok {
		t.Errorf("pane %s survived the reap", last[0].PaneID)
	}
	if _, ok := snap.Tab(t2.TabID); ok {
		t.Errorf("tab %q survived its last worker", t2.Name)
	}
	if _, ok := snap.Tab(t1.TabID); !ok {
		t.Errorf("tab %q vanished", t1.Name)
	}
	if !hasAction(report, "pane-released") {
		t.Errorf("no pane-released action: %v", report.Actions)
	}
}

func TestHerdrLegacyPaneClosedByIdWithoutFocus(t *testing.T) {
	w := newHerdrWorld(t)
	herdrSeedTab(w, "g1:t50", herdrSlaves1, 2, 0)
	paneID := w.Mux.AddPane("g1:t50", "build: tevel-abc12")

	report := w.tick()
	if !hasAction(report, "adopted") {
		t.Fatalf("the pane was not adopted: %v", report.Actions)
	}
	if w.run("tevel-abc12").WorkerPID != nil {
		t.Fatalf("an adopted pane should have no wrapper pid")
	}

	w.Beads.WorkerCloses("tevel-abc12")
	w.tick()

	if !slices.Contains(w.Mux.Closed, paneID) {
		t.Errorf("closed = %v, want it to contain %s", w.Mux.Closed, paneID)
	}
	if len(w.Mux.FocusCalls) != 0 {
		t.Errorf("focus calls = %v, want none", w.Mux.FocusCalls)
	}
	if _, ok := herdrSnapshot(t, w).Tab("g1:t50"); ok {
		t.Errorf("the tab survived its only pane")
	}
}

// -- workspace -------------------------------------------------------------

func rustContext() *FleetContext { return &FleetContext{Domain: "rust", TabBase: "Rust"} }

func rustBead() []beads.Record { return []beads.Record{domainBead("tevel-r1", "Do r1", "rust")} }

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#Headless herdr serve (R5a)
func TestHerdrHeadlessServeFindsOrCreatesTheWorkspace(t *testing.T) {
	t.Run("creates", func(t *testing.T) {
		w := newHerdrWorld(t, worldHeadless())
		w.ready(rustBead()...)
		report := w.tickAs(rustContext(), nil)
		var detail string
		for _, a := range report.Actions {
			if a.Kind == "workspace-created" {
				detail = a.Detail
			}
		}
		if detail != "Rust" {
			t.Errorf("workspace-created detail = %q, want Rust; actions = %v", detail, report.Actions)
		}
		group, ok := w.Mux.GroupNamed("Rust")
		if !ok {
			t.Fatalf("no workspace Rust; groups = %v", w.Mux.Groups)
		}
		tab := herdrTabNamed(t, w, "Rust-slaves-1")
		if tab.Group != group.Group {
			t.Errorf("tab is in %q, want %q", tab.Group, group.Group)
		}
		if got := len(herdrWorkers(t, w, tab.TabID)); got != 1 {
			t.Errorf("workers in the tab = %d, want 1", got)
		}
		assertHerdrConsoleTab(t, w, group.Group)
	})
	for _, name := range []string{"Rust " + config.DefaultConfig("x").Zellij.NeedsInputMarker, "rust"} {
		t.Run("finds "+name, func(t *testing.T) {
			w := newHerdrWorld(t, worldHeadless())
			w.Mux.PutGroup(multiplexer.GroupInfo{Group: "g9", Name: name, Position: 9})
			groups := len(w.Mux.Groups)
			w.ready(rustBead()...)
			report := w.tickAs(rustContext(), nil)
			if hasAction(report, "workspace-created") || len(w.Mux.Groups) != groups {
				t.Errorf("a workspace was created: %v", report.Actions)
			}
			if tab := herdrTabNamed(t, w, "Rust-slaves-1"); tab.Group != "g9" {
				t.Errorf("tab is in %q, want g9", tab.Group)
			}
		})
	}
}

// assertHerdrConsoleTab checks that group's root tab is the scheduler
// console: the tab and its one pane are both named ConsolePaneName, it is
// never a worker tab, and nothing was spawned into it.
func assertHerdrConsoleTab(t *testing.T, w *world, group multiplexer.GroupID) {
	t.Helper()
	snap := herdrSnapshot(t, w)
	var consoles []multiplexer.TabInfo
	for _, tab := range snap.TabsInGroup(group) {
		if tab.Name == ConsolePaneName {
			consoles = append(consoles, tab)
		}
	}
	if len(consoles) != 1 {
		t.Fatalf("console tabs in %s = %d, want 1; tabs = %v", group, len(consoles), herdrTabNames(w))
	}
	console := consoles[0]
	panes := snap.PanesInTab(console.TabID)
	if len(panes) != 1 || panes[0].Title != ConsolePaneName {
		t.Errorf("console tab panes = %+v, want one titled %q", panes, ConsolePaneName)
	}
	for _, spawn := range w.Mux.Spawns {
		if spawn.TabID == console.TabID {
			t.Errorf("a worker was spawned into the console tab: %+v", spawn)
		}
	}
	for _, tab := range snap.TabsInGroup(group) {
		if tab.TabID != console.TabID && tab.Name == "" {
			t.Errorf("an unnamed tab is left in the workspace: %+v", tab)
		}
	}
}

// failRename fails every RenameTab and RenamePane.
type failRename struct{ *multiplexer.Fake }

func (failRename) RenameTab(multiplexer.TabID, string) error {
	return errs.Herdrf("tab rename refused")
}

func (failRename) RenamePane(string, string) error {
	return errs.Herdrf("pane rename refused")
}

func TestHerdrHeadlessConsoleRenameFailureStillPlaces(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	w.S.Mux = failRename{w.Mux}
	w.ready(rustBead()...)

	report := w.tickAs(rustContext(), nil)

	if !hasAction(report, "workspace-created") {
		t.Fatalf("no workspace-created: %v", report.Actions)
	}
	if !slices.ContainsFunc(report.Errors, func(e string) bool {
		return strings.Contains(e, "console") && strings.Contains(e, "tab rename refused")
	}) {
		t.Errorf("errors = %q, want the console rename failure", report.Errors)
	}
	if len(w.Mux.Spawns) != 1 {
		t.Errorf("spawns = %d, want 1: the worker is still placed", len(w.Mux.Spawns))
	}
}

func TestHerdrDuplicateWorkspaceLabelsPickLowestPosition(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	w.Mux.PutGroup(multiplexer.GroupInfo{Group: "g5", Name: "Rust", Position: 5})
	w.Mux.PutGroup(multiplexer.GroupInfo{Group: "g3", Name: "Rust", Position: 3})
	w.ready(rustBead()...)

	report := w.tickAs(rustContext(), nil)

	want := `workspace "Rust" is labelled on 2 workspaces; using g3`
	if len(report.Errors) != 1 || report.Errors[0] != want {
		t.Errorf("errors = %q, want exactly [%q]", report.Errors, want)
	}
	if tab := herdrTabNamed(t, w, "Rust-slaves-1"); tab.Group != "g3" {
		t.Errorf("tab is in %q, want g3", tab.Group)
	}
}

func TestHerdrHomeBaseIsTheWorkspaceLabel(t *testing.T) {
	w := newHerdrWorld(t)
	w.Mux.PutGroup(multiplexer.GroupInfo{
		Group: "g1", Name: worldHomeTabName + " " + w.S.Config.Zellij.BlockedMarker, Position: 1,
	})

	report := w.tick()

	if report.HomeTab != worldHomeTabName || report.Domain != "" {
		t.Errorf("home tab / domain = %q / %q, want %q / the single fleet's empty domain",
			report.HomeTab, report.Domain, worldHomeTabName)
	}
	group, _ := w.Mux.Group("g1")
	if group.Name != worldHomeTabName {
		t.Errorf("workspace label = %q, want %q", group.Name, worldHomeTabName)
	}
	if tab, _ := w.Mux.Tab("g1:t1"); tab.Name != "" {
		t.Errorf("home tab was renamed to %q", tab.Name)
	}
}

func TestHerdrAdoptionIsRestrictedToOwnWorkerTabs(t *testing.T) {
	const title = "build: tevel-abc12"
	cases := []struct {
		name    string
		seed    func(w *world)
		adopted bool
	}{
		{"own worker tab", func(w *world) {
			herdrSeedTab(w, "g1:t50", herdrSlaves2, 2, 0)
			w.Mux.AddPane("g1:t50", title)
		}, true},
		{"non-worker tab", func(w *world) {
			herdrSeedTab(w, "g1:t50", "notes", 2, 0)
			w.Mux.AddPane("g1:t50", title)
		}, false},
		{"another group", func(w *world) {
			w.Mux.PutGroup(multiplexer.GroupInfo{Group: "g2", Name: "Other", Position: 2})
			w.Mux.PutTab(multiplexer.TabInfo{TabID: "g2:t50", Name: herdrSlaves1, Position: 1, Group: "g2"})
			w.Mux.AddPane("g2:t50", title)
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := newHerdrWorld(t)
			tc.seed(w)
			report := w.tick()
			got := false
			for _, a := range report.Actions {
				if a.Kind == "adopted" && a.RunID == "tevel-abc12" {
					got = true
				}
			}
			if got != tc.adopted {
				t.Errorf("adopted = %v, want %v; actions = %v", got, tc.adopted, report.Actions)
			}
		})
	}
}

func TestHerdrRefusesToStartInsideAWorkerTab(t *testing.T) {
	w := newHerdrWorld(t)
	w.Mux.PutTab(multiplexer.TabInfo{TabID: "g1:t1", Name: herdrSlaves1, Position: 1, Active: true, Group: "g1"})

	_, err := w.tickErr(nil, nil)

	if !errors.Is(err, errs.ErrScheduler) {
		t.Fatalf("err = %v, want an errs.ErrScheduler", err)
	}
	want := `the scheduler is running inside its own slaves tab ("Agentic-slaves-1"); start it from the home tab instead`
	if err.Error() != want {
		t.Errorf("err = %q, want %q", err.Error(), want)
	}
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#Journal tab_id (R8)
func TestHerdrSpawnJournalsStringTabID(t *testing.T) {
	w := newHerdrWorld(t)
	w.ready(herdrBeads("tevel-a1")...)
	w.tick()

	for _, ev := range w.journal("tevel-a1") {
		if ev.Event != events.RunSpawned {
			continue
		}
		if got, ok := ev.Data["tab_id"].(string); !ok || got != "g1:t2" {
			t.Errorf("tab_id = %#v, want the string \"g1:t2\"", ev.Data["tab_id"])
		}
		return
	}
	t.Fatalf("no %s event", events.RunSpawned)
}

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#herdr worker tabs (R3)
func TestHerdrNewTabTakesSmallestUnusedNumber(t *testing.T) {
	w := newHerdrWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 8 }))
	herdrSeedTab(w, "g1:t50", herdrSlaves1, 2, 2)
	herdrSeedTab(w, "g1:t51", herdrSlaves3, 3, 2)
	w.ready(herdrBeads("tevel-a1")...)

	w.tick()

	if got := herdrTabOfBead(t, w, "tevel-a1"); got.Name != herdrSlaves2 {
		t.Errorf("tevel-a1 landed in %q, want %q; tabs = %v", got.Name, herdrSlaves2, herdrTabNames(w))
	}
}

func TestHerdrWorkflowRenameIsOverwrittenNextTick(t *testing.T) {
	w := newHerdrWorld(t)
	w.ready(herdrBeads("tevel-a1")...)
	w.tick()
	w.Beads.ReadyBeads = nil
	pane := herdrPaneOfBead(t, w, "tevel-a1")
	rendered := pane.Title

	if err := w.Mux.RenamePane(pane.PaneID, "build: tevel-a1"); err != nil {
		t.Fatal(err)
	}
	report := w.tick()

	if got := herdrPaneOfBead(t, w, "tevel-a1").Title; got != rendered {
		t.Errorf("title = %q, want it restored to %q", got, rendered)
	}
	if !hasAction(report, "retitled") {
		t.Errorf("no retitled action: %v", report.Actions)
	}
}

const controlByteCommand = "/build {bead} {title}"

// @spec-ref: openspec/specs/lotan/worker/multiplexer/spec.md#herdr refuses control bytes in a worker launch (R6a)
func TestHerdrControlByteTitleCreatesNoTab(t *testing.T) {
	w := newHerdrWorld(t, worldConfig(func(c *config.Config) {
		c.Worker.Command = []string{"pi", controlByteCommand}
	}))
	herdrSeedTab(w, "g1:t50", herdrSlaves1, 2, 2)
	w.ready([]beads.Record{agenticBead("tevel-a1", "bad\x15title")}...)
	before := herdrSnapshot(t, w)

	report := w.tick()

	if !hasError(report, "pane spawn failed") {
		t.Fatalf("errors = %q, want a pane spawn failed entry", report.Errors)
	}
	after := herdrSnapshot(t, w)
	if fmt.Sprint(tabIDs(before), paneIDs(before)) != fmt.Sprint(tabIDs(after), paneIDs(after)) {
		t.Errorf("the session changed: tabs %v -> %v, panes %v -> %v",
			tabIDs(before), tabIDs(after), paneIDs(before), paneIDs(after))
	}
	if len(w.Mux.Spawns) != 0 {
		t.Errorf("spawns = %v, want none", w.Mux.Spawns)
	}
}

// TestHerdrRelativeCwdCreatesNoTab: herdr NewPane refuses a relative cwd, so
// the pre-placement check must refuse it too. Otherwise the placer creates a
// workspace and tab whose root shell is then never claimed (tevel-mmt3jw.25).
func TestHerdrRelativeCwdCreatesNoTab(t *testing.T) {
	w := newHerdrWorld(t, worldConfig(func(c *config.Config) {
		c.Worktree.Enabled = false
		c.Guardrails.RequireWorktree = false
		c.RepoRoot = "relative/repo"
	}))
	w.ready(herdrBeads("tevel-a1")...)
	before := herdrSnapshot(t, w)
	groups := len(w.Mux.Groups)

	report := w.tick()

	if !hasError(report, "pane spawn failed") {
		t.Fatalf("errors = %q, want a pane spawn failed entry", report.Errors)
	}
	if hasAction(report, "workspace-created") || hasAction(report, "tab-created") {
		t.Errorf("actions = %v, want neither workspace-created nor tab-created", report.Actions)
	}
	after := herdrSnapshot(t, w)
	if fmt.Sprint(tabIDs(before), paneIDs(before)) != fmt.Sprint(tabIDs(after), paneIDs(after)) {
		t.Errorf("the session changed: tabs %v -> %v, panes %v -> %v",
			tabIDs(before), tabIDs(after), paneIDs(before), paneIDs(after))
	}
	if got := len(w.Mux.Groups); got != groups {
		t.Errorf("groups = %d, want %d", got, groups)
	}
	if len(w.Mux.Spawns) != 0 {
		t.Errorf("spawns = %v, want none", w.Mux.Spawns)
	}
}

// TestUntypedGroupedLaunchSkipsPrePlacementCheck: the pre-placement
// LaunchSafe check follows Layout().TypesLaunchIntoShell, not Grouped. A
// grouped backend that execs argv directly has no shell to type a relative
// cwd into, so the same relative cwd TestHerdrRelativeCwdCreatesNoTab
// refuses is spawned here (tevel-mmt3jw.41).
func TestUntypedGroupedLaunchSkipsPrePlacementCheck(t *testing.T) {
	w := newHerdrWorld(t, worldConfig(func(c *config.Config) {
		c.Worktree.Enabled = false
		c.Guardrails.RequireWorktree = false
		c.RepoRoot = "relative/repo"
	}))
	w.Mux.Shape.TypesLaunchIntoShell = false
	w.ready(herdrBeads("tevel-a1")...)

	report := w.tick()

	if !hasAction(report, "spawned") {
		t.Fatalf("no spawned action: %v / %q", report.Actions, report.Errors)
	}
	if len(w.Mux.Spawns) != 1 || w.Mux.Spawns[0].Cwd != "relative/repo" {
		t.Errorf("spawns = %+v, want one at cwd relative/repo", w.Mux.Spawns)
	}
}

// typedLaunchMux reports an otherwise-unchanged layout as one that types its
// launch line into a shell.
type typedLaunchMux struct{ multiplexer.Client }

func (m typedLaunchMux) Layout() multiplexer.Layout {
	l := m.Client.Layout()
	l.TypesLaunchIntoShell = true
	return l
}

// TestTypedUngroupedLaunchRunsPrePlacementCheck is the converse: an
// ungrouped backend that types its launch line into a shell still gets the
// pre-placement check, so a relative cwd is refused before any pane spawns
// (tevel-mmt3jw.41).
func TestTypedUngroupedLaunchRunsPrePlacementCheck(t *testing.T) {
	w := newWorld(t, worldConfig(func(c *config.Config) {
		c.Worktree.Enabled = false
		c.Guardrails.RequireWorktree = false
		c.RepoRoot = "relative/repo"
	}))
	w.S.Mux = typedLaunchMux{w.S.Mux}
	if w.S.Mux.Layout().Grouped {
		t.Fatal("fixture: the zellij world must stay ungrouped")
	}
	w.ready(herdrBeads("tevel-a1")...)

	report := w.tick()

	if !hasError(report, "pane spawn failed") {
		t.Fatalf("errors = %q, want a pane spawn failed entry", report.Errors)
	}
	if len(w.Zellij.Spawns) != 0 {
		t.Errorf("spawns = %v, want none", w.Zellij.Spawns)
	}
}

func tabIDs(s multiplexer.Snapshot) []multiplexer.TabID {
	var out []multiplexer.TabID
	for _, tab := range s.Tabs {
		out = append(out, tab.TabID)
	}
	return out
}

func paneIDs(s multiplexer.Snapshot) []string {
	var out []string
	for _, pane := range s.Panes {
		out = append(out, pane.PaneID)
	}
	return out
}

func TestZellijControlByteTitleStillSpawns(t *testing.T) {
	w := newWorld(t, worldConfig(func(c *config.Config) {
		c.Worker.Command = []string{"pi", controlByteCommand}
	}))
	w.ready([]beads.Record{agenticBead("tevel-a1", "bad\x15title")}...)

	report := w.tick()

	if !hasAction(report, "spawned") {
		t.Fatalf("no spawned action: %v / %q", report.Actions, report.Errors)
	}
	if countEvents(w.journal("tevel-a1"), events.RunSpawned) != 1 {
		t.Errorf("want one run.spawned event")
	}
	if len(w.Zellij.Spawns) != 1 {
		t.Fatalf("spawns = %d, want 1", len(w.Zellij.Spawns))
	}
	if !slices.ContainsFunc(w.Zellij.Spawns[0].Argv, func(a string) bool { return strings.Contains(a, "bad\x15title") }) {
		t.Errorf("argv %q lacks the raw title", w.Zellij.Spawns[0].Argv)
	}
}

func TestHerdrHeadlessServeCreatesNoWorkspaceWithoutASpawn(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	groupsBefore, tabsBefore := len(w.Mux.Groups), len(herdrSnapshot(t, w).Tabs)

	// No ready beads: the tick places nothing, so nothing may be created.
	report := w.tickAs(rustContext(), nil)
	if _, ok := w.Mux.GroupNamed("Rust"); ok {
		t.Errorf("workspace Rust exists after a tick with no spawn; groups = %v", w.Mux.Groups)
	}
	if hasAction(report, "workspace-created") || hasAction(report, "tab-created") {
		t.Errorf("workspace/tab created without a spawn: %v", report.Actions)
	}
	if got := len(w.Mux.Groups); got != groupsBefore {
		t.Errorf("groups = %d, want %d", got, groupsBefore)
	}
	if got := len(herdrSnapshot(t, w).Tabs); got != tabsBefore {
		t.Errorf("tabs = %d, want %d", got, tabsBefore)
	}

	// A ready bead makes the next tick spawn, and only then is the workspace made.
	w.ready(rustBead()...)
	report = w.tickAs(rustContext(), nil)
	if !hasAction(report, "workspace-created") {
		t.Errorf("no workspace-created on a spawning tick: %v", report.Actions)
	}
	if _, ok := w.Mux.GroupNamed("Rust"); !ok {
		t.Errorf("no workspace Rust after a spawning tick; groups = %v", w.Mux.Groups)
	}
}

// failFirstNewPane fails the first NewPane and, like herdr's abandon of a
// claimed fresh root pane, takes the now-empty tab with it. It also records
// every tab a NewPane was aimed at.
type failFirstNewPane struct {
	*multiplexer.Fake
	failed  bool
	targets []multiplexer.TabID
}

func (f *failFirstNewPane) NewPane(
	tabID multiplexer.TabID, name string, argv []string, cwd string, closeOnExit bool,
) (string, error) {
	f.targets = append(f.targets, tabID)
	if !f.failed {
		f.failed = true
		f.RemoveTab(tabID)
		return "", errs.Herdrf("split failed in %q", string(tabID))
	}
	return f.Fake.NewPane(tabID, name, argv, cwd, closeOnExit)
}

func TestHerdrFailedNewPaneDropsTheClosedTabForTheRestOfTheTick(t *testing.T) {
	w := newHerdrWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 4 }))
	wrap := &failFirstNewPane{Fake: w.Mux}
	w.S.Mux = wrap
	w.ready(herdrBeads("tevel-a1", "tevel-a2")...)

	report := w.tick()

	if !hasError(report, "pane spawn failed") {
		t.Errorf("errors = %q, want exactly the first spawn to fail", report.Errors)
	}
	if got := countActions(report, SpawnedKind); got != 1 {
		t.Errorf("spawned actions = %d, want 1; report = %+v", got, report)
	}
	snap := herdrSnapshot(t, w)
	var live int
	for _, id := range []string{"tevel-a1", "tevel-a2"} {
		for _, pane := range snap.Panes {
			if strings.Contains(pane.Title, id) {
				live++
			}
		}
	}
	if live != 1 {
		t.Errorf("worker panes in the snapshot = %d, want 1", live)
	}
	if len(wrap.targets) != 2 {
		t.Fatalf("NewPane calls = %v, want 2", wrap.targets)
	}
	if wrap.targets[0] == wrap.targets[1] {
		t.Errorf("second spawn was sent to the dead tab %s", wrap.targets[0])
	}
	if _, ok := snap.Tab(wrap.targets[1]); !ok {
		t.Errorf("second spawn targeted %s, absent from the snapshot", wrap.targets[1])
	}
}

// failFirstNewPaneKeepTab fails the first NewPane but leaves its tab open,
// as when herdr's abandon could not close the claimed root pane or NewPane
// refused before claiming it.
type failFirstNewPaneKeepTab struct {
	*multiplexer.Fake
	failed bool
}

func (f *failFirstNewPaneKeepTab) NewPane(
	tabID multiplexer.TabID, name string, argv []string, cwd string, closeOnExit bool,
) (string, error) {
	if !f.failed {
		f.failed = true
		return "", errs.Herdrf("split failed in %q", string(tabID))
	}
	return f.Fake.NewPane(tabID, name, argv, cwd, closeOnExit)
}

func TestHerdrFailedNewPaneWhoseTabSurvivesMintsNoDuplicateName(t *testing.T) {
	w := newHerdrWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 4 }))
	w.S.Mux = &failFirstNewPaneKeepTab{Fake: w.Mux}
	w.ready(herdrBeads("tevel-a1", "tevel-a2")...)

	report := w.tick()

	if got := countActions(report, SpawnedKind); got != 1 {
		t.Fatalf("spawned actions = %d, want 1; report = %+v", got, report)
	}
	seen := map[string]bool{}
	for _, name := range herdrTabNames(w) {
		if seen[name] {
			t.Errorf("duplicate tab name %q; tabs = %v", name, herdrTabNames(w))
		}
		seen[name] = true
	}
}

func TestHerdrRetitleDecoratesEveryWorkerTab(t *testing.T) {
	w := newHerdrWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 8 }))
	herdrSeedTab(w, "g1:t50", herdrSlaves1, 2, 1)
	herdrSeedTab(w, "g1:t51", herdrSlaves3, 3, 1)
	w.ready(herdrBeads("tevel-a1")...)
	w.tick()
	w.record("tevel-a1", events.RunBlocked,
		map[string]any{"reason": "waiting on a human"}, events.ActorScheduler)
	w.Beads.ReadyBeads = nil
	marker := w.S.Config.Zellij.BlockedMarker

	report := w.tick()

	for _, base := range []string{herdrSlaves1, herdrSlaves3} {
		want := base + " " + marker
		if _, ok := w.Mux.TabNamed(want); !ok {
			t.Errorf("no tab named %q; tabs = %v", want, herdrTabNames(w))
		}
		if !slices.ContainsFunc(report.Actions, func(a Action) bool {
			return a.Kind == "retitled-tab" && a.Detail == want
		}) {
			t.Errorf("no retitled-tab action for %q: %v", want, report.Actions)
		}
	}

	// Steady state: nothing is renamed again.
	if again := w.tick(); hasAction(again, "retitled-tab") {
		t.Errorf("already-decorated tabs were retitled: %v", again.Actions)
	}

	// Clear the condition: both go back to their undecorated names.
	w.record("tevel-a1", events.RunUnblocked, map[string]any{}, events.ActorScheduler)
	report = w.tick()
	for _, base := range []string{herdrSlaves1, herdrSlaves3} {
		if _, ok := w.Mux.TabNamed(base); !ok {
			t.Errorf("no tab named %q after clearing; tabs = %v", base, herdrTabNames(w))
		}
	}
	if got := countActions(report, "retitled-tab"); got < 2 {
		t.Errorf("retitled-tab actions = %d, want at least 2: %v", got, report.Actions)
	}
}

// -- revive / placer error and ordering paths --------------------------------

// TestHerdrReviveControlByteRefusalCreatesNoTab drives a LaunchSafe refusal
// through revive rather than a fresh spawn: the lost run's pane took its tab
// with it, so a placement would have to create one, and the refusal must
// happen before it does.
func TestHerdrReviveControlByteRefusalCreatesNoTab(t *testing.T) {
	w := newHerdrWorld(t)
	w.ready(herdrBeads("tevel-a1")...)
	w.tick()
	w.Beads.ReadyBeads = nil
	spawns := len(w.Mux.Spawns)

	// The relaunch line now carries a control byte; the original did not.
	w.S.Config.Worker.Command = []string{"pi", "/build {bead}\x15"}
	w.Mux.RemovePane(herdrPaneOfBead(t, w, "tevel-a1").PaneID)
	if _, ok := w.Mux.TabNamed(herdrSlaves1); ok {
		t.Fatalf("the tab survived its only worker; tabs = %v", herdrTabNames(w))
	}
	before := herdrSnapshot(t, w)

	report := w.tick()

	if !hasError(report, "tevel-a1: revive failed") {
		t.Fatalf("errors = %q, want a revive failed entry for tevel-a1", report.Errors)
	}
	if hasAction(report, "revived") || hasAction(report, "tab-created") {
		t.Errorf("actions = %v, want neither revived nor tab-created", report.Actions)
	}
	after := herdrSnapshot(t, w)
	if fmt.Sprint(tabIDs(before), paneIDs(before)) != fmt.Sprint(tabIDs(after), paneIDs(after)) {
		t.Errorf("the session changed: tabs %v -> %v, panes %v -> %v",
			tabIDs(before), tabIDs(after), paneIDs(before), paneIDs(after))
	}
	if got := len(w.Mux.Spawns); got != spawns {
		t.Errorf("spawns = %d, want %d (no relaunch)", got, spawns)
	}
	if countEvents(w.journal("tevel-a1"), events.RunRevived) != 0 {
		t.Errorf("a refused revive journalled %s", events.RunRevived)
	}
}

// TestHerdrPlacerBackfillsInPositionOrderNotInsertionOrder seeds two worker
// tabs with room, inserted out of Position order: the placer must backfill
// the lowest-positioned one, not whichever the snapshot listed first.
func TestHerdrPlacerBackfillsInPositionOrderNotInsertionOrder(t *testing.T) {
	w := newHerdrWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 8 }))
	herdrSeedTab(w, "g1:t50", herdrSlaves2, 3, 1)
	herdrSeedTab(w, "g1:t51", herdrSlaves1, 2, 1)
	w.ready(herdrBeads("tevel-a1")...)

	report := w.tick()

	if got := herdrTabOfBead(t, w, "tevel-a1"); got.TabID != "g1:t51" {
		t.Errorf("tevel-a1 landed in %q (%s), want %q (g1:t51, the lowest Position)",
			got.Name, got.TabID, herdrSlaves1)
	}
	if hasAction(report, "tab-created") {
		t.Errorf("a tab was created though both had room: %v", report.Actions)
	}
}

// failingPlacement fails the multiplexer's NewTab and/or NewGroup with an
// errs-family (herdr) error, as a real herdr refusal would.
type failingPlacement struct {
	*multiplexer.Fake
	failNewTab, failNewGroup bool
}

func (f *failingPlacement) NewTab(group multiplexer.GroupID, name, cwd string) (multiplexer.TabID, error) {
	if f.failNewTab {
		return "", errs.Herdrf("could not create tab %q", name)
	}
	return f.Fake.NewTab(group, name, cwd)
}

func (f *failingPlacement) NewGroup(name, cwd string) (multiplexer.GroupID, error) {
	if f.failNewGroup {
		return "", errs.Herdrf("could not create workspace %q", name)
	}
	return f.Fake.NewGroup(name, cwd)
}

// assertPlacementAbandoned checks a placement failure released beadID's
// claim as a pane spawn failure, created nothing, and did not fail the tick.
func assertPlacementAbandoned(t *testing.T, w *world, report TickReport, beadID string, groups, tabs int) {
	t.Helper()
	if !hasError(report, beadID+": pane spawn failed") {
		t.Errorf("errors = %q, want a pane spawn failed entry for %s", report.Errors, beadID)
	}
	if hasAction(report, SpawnedKind) || hasAction(report, "tab-created") || hasAction(report, "workspace-created") {
		t.Errorf("actions = %v, want no spawn, tab or workspace", report.Actions)
	}
	if len(w.Mux.Spawns) != 0 {
		t.Errorf("spawns = %v, want none", w.Mux.Spawns)
	}
	if got := len(w.Mux.Groups); got != groups {
		t.Errorf("groups = %d, want %d", got, groups)
	}
	if got := len(w.Mux.Tabs); got != tabs {
		t.Errorf("tabs = %d, want %d", got, tabs)
	}
	if !slices.Contains(w.Beads.Released, beadID) {
		t.Errorf("released = %v, want %s handed back", w.Beads.Released, beadID)
	}
}

func TestHerdrNewTabFailureAbandonsTheSpawnAndRetriesNextTick(t *testing.T) {
	w := newHerdrWorld(t)
	wrap := &failingPlacement{Fake: w.Mux, failNewTab: true}
	w.S.Mux = wrap
	w.ready(herdrBeads("tevel-a1")...)
	groups, tabs := len(w.Mux.Groups), len(w.Mux.Tabs)

	report := w.tick()
	assertPlacementAbandoned(t, w, report, "tevel-a1", groups, tabs)

	wrap.failNewTab = false
	w.ready(herdrBeads("tevel-a1")...)
	report = w.tick()
	if !hasAction(report, SpawnedKind) {
		t.Fatalf("no spawn once NewTab recovered: %v / %q", report.Actions, report.Errors)
	}
	if got := herdrTabOfBead(t, w, "tevel-a1"); got.Name != herdrSlaves1 {
		t.Errorf("tevel-a1 landed in %q, want %q", got.Name, herdrSlaves1)
	}
}

func TestHerdrNewGroupFailureAbandonsTheSpawnAndRetriesNextTick(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	wrap := &failingPlacement{Fake: w.Mux, failNewGroup: true}
	w.S.Mux = wrap
	w.ready(rustBead()...)
	groups, tabs := len(w.Mux.Groups), len(w.Mux.Tabs)

	report := w.tickAs(rustContext(), nil)
	assertPlacementAbandoned(t, w, report, "tevel-r1", groups, tabs)
	if _, ok := w.Mux.GroupNamed("Rust"); ok {
		t.Errorf("workspace Rust exists after NewGroup failed; groups = %v", w.Mux.Groups)
	}

	wrap.failNewGroup = false
	w.ready(rustBead()...)
	report = w.tickAs(rustContext(), nil)
	if !hasAction(report, "workspace-created") || !hasAction(report, SpawnedKind) {
		t.Fatalf("no workspace/spawn once NewGroup recovered: %v / %q", report.Actions, report.Errors)
	}
}
