package scheduler

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/multiplexer"
)

// seedUnclaimedTab puts a fresh, unclaimed worker tab into group g1 through
// the fake's own NewTab and returns it with its root pane id.
func seedUnclaimedTab(t *testing.T, w *world) (multiplexer.TabID, string) {
	t.Helper()
	tab, err := w.Mux.NewTab("g1", herdrSlaves1, w.S.Config.RepoRoot)
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	for _, p := range w.Mux.Panes {
		if p.TabID == tab {
			return tab, p.PaneID
		}
	}
	t.Fatal("no root pane")
	return "", ""
}

func assertClaimedRoot(t *testing.T, w *world, report TickReport, tab multiplexer.TabID, root string) {
	t.Helper()
	if len(w.Mux.Spawns) != 1 {
		t.Fatalf("spawns = %d, want 1", len(w.Mux.Spawns))
	}
	if sp := w.Mux.Spawns[0]; sp.TabID != tab || sp.PaneID != root {
		t.Errorf("spawn = tab %s pane %s, want tab %s pane %s", sp.TabID, sp.PaneID, tab, root)
	}
	if hasAction(report, "tab-created") {
		t.Error("a tab was created")
	}
	for _, name := range herdrTabNames(w) {
		if strings.HasSuffix(name, "-slaves-2") {
			t.Errorf("unexpected tab %q", name)
		}
	}
}

func TestUnclaimedRootIsAFreeSlotAtOnePanePerTab(t *testing.T) {
	w := newHerdrWorld(t, worldConfig(func(c *config.Config) {
		c.Multiplexer.PanesPerTab = 1
		c.Zellij.MaxPanes = 4
	}))
	tab, root := seedUnclaimedTab(t, w)
	w.ready(herdrBeads("tevel-a1")...)

	report := w.tick()

	assertClaimedRoot(t, w, report, tab, root)
}

func TestUnclaimedRootIsClaimedBeforeSplittingAtTwoPanesPerTab(t *testing.T) {
	w := newHerdrWorld(t, worldConfig(func(c *config.Config) {
		c.Multiplexer.PanesPerTab = 2
		c.Zellij.MaxPanes = 4
	}))
	tab, root := seedUnclaimedTab(t, w)
	w.Mux.AddPane(tab, herdrFiller)
	w.ready(herdrBeads("tevel-a1")...)

	report := w.tick()

	assertClaimedRoot(t, w, report, tab, root)
}

func TestConsoleRootIsNamedAlthoughNotACandidate(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	w.ready(rustBead()...)

	w.tickAs(rustContext(), nil)

	group, ok := w.Mux.GroupNamed("Rust")
	if !ok {
		t.Fatalf("no workspace Rust; groups = %v", w.Mux.Groups)
	}
	console := herdrSnapshot(t, w).TabsInGroup(group.Group)[0]
	n := 0
	for _, p := range w.Mux.Panes {
		if p.TabID == console.TabID {
			n++
			if p.Title != ConsolePaneName {
				t.Errorf("console pane title = %q, want %q", p.Title, ConsolePaneName)
			}
		}
	}
	if n != 1 {
		t.Errorf("console tab holds %d panes, want 1", n)
	}
}

func TestFailedClaimOnAnUnclaimedRootTabAtOnePanePerTab(t *testing.T) {
	w := newHerdrWorld(t, worldConfig(func(c *config.Config) {
		c.Multiplexer.PanesPerTab = 1
		c.Zellij.MaxPanes = 4
	}))
	tab, _ := seedUnclaimedTab(t, w)
	wrap := &failFirstNewPane{Fake: w.Mux}
	w.S.Mux = wrap
	w.ready(herdrBeads("tevel-a1", "tevel-a2")...)

	report := w.tick()

	if !hasError(report, "pane spawn failed") {
		t.Errorf("errors = %q, want the first spawn to fail", report.Errors)
	}
	if got := countActions(report, SpawnedKind); got != 1 {
		t.Errorf("spawned actions = %d, want 1; report = %+v", got, report)
	}
	if len(wrap.targets) != 2 {
		t.Fatalf("NewPane calls = %v, want 2", wrap.targets)
	}
	if wrap.targets[0] != tab {
		t.Errorf("first spawn targeted %s, want the unclaimed-root tab %s", wrap.targets[0], tab)
	}
	if wrap.targets[1] == tab {
		t.Fatalf("second spawn was sent to the dead tab %s", tab)
	}
	snap := herdrSnapshot(t, w)
	info, ok := snap.Tab(wrap.targets[1])
	if !ok {
		t.Fatalf("second spawn targeted %s, absent from the snapshot", wrap.targets[1])
	}
	if info.Name != herdrSlaves2 {
		t.Errorf("second spawn tab = %q, want %q (number 1 stays reserved)", info.Name, herdrSlaves2)
	}
	for _, name := range herdrTabNames(w) {
		if name == herdrSlaves1 {
			t.Errorf("tab %q remains; tabs = %v", name, herdrTabNames(w))
		}
	}
}

func TestFailedClaimOnASurvivingUnclaimedRootTabAtOnePanePerTab(t *testing.T) {
	w := newHerdrWorld(t, worldConfig(func(c *config.Config) {
		c.Multiplexer.PanesPerTab = 1
		c.Zellij.MaxPanes = 4
	}))
	tab, root := seedUnclaimedTab(t, w)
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
	if !seen[herdrSlaves1] {
		t.Errorf("seeded tab %q is gone; tabs = %v", herdrSlaves1, herdrTabNames(w))
	}
	found := false
	for _, p := range w.Mux.Panes {
		if p.TabID == tab && p.PaneID == root {
			found = true
		}
	}
	if !found {
		t.Errorf("root pane %s of tab %s is gone", root, tab)
	}
	if len(w.Mux.Spawns) != 1 {
		t.Fatalf("spawns = %d, want 1", len(w.Mux.Spawns))
	}
	spawned, ok := w.Mux.TabNamed(herdrSlaves2)
	if !ok || w.Mux.Spawns[0].TabID != spawned.TabID {
		t.Errorf("spawn = tab %s, want the tab named %q; tabs = %v",
			w.Mux.Spawns[0].TabID, herdrSlaves2, herdrTabNames(w))
	}
}
