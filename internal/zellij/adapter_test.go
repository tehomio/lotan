package zellij

import (
	"errors"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
)

func TestAdaptRoundTripsTabIDs(t *testing.T) {
	f := NewFake()
	m := Adapt(f)

	tab, err := m.NewTab("ignored-group", "Work", "")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	if tab != "5" {
		t.Fatalf("NewTab returned %q, want %q", tab, "5")
	}

	pane, err := m.NewPane(tab, "worker", []string{"true"}, "", false)
	if err != nil {
		t.Fatalf("NewPane(%q): %v", tab, err)
	}
	snap, err := f.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	p, ok := snap.Pane(pane)
	if !ok {
		t.Fatalf("spawned pane %q not in snapshot", pane)
	}
	if p.TabID != 5 {
		t.Fatalf("spawned pane TabID = %d, want 5", p.TabID)
	}

	before := len(f.Panes)
	spawns := len(f.Spawns)
	_, err = m.NewPane("w1:t2", "x", []string{"true"}, "", false)
	if !errors.Is(err, errs.ErrZellij) {
		t.Fatalf("NewPane(w1:t2) error = %v, want KindZellij", err)
	}
	if len(f.Panes) != before || len(f.Spawns) != spawns {
		t.Fatalf("refused NewPane reached the client: panes %d->%d, spawns %d->%d",
			before, len(f.Panes), spawns, len(f.Spawns))
	}

	err = m.RenameTab("", "x")
	if !errors.Is(err, errs.ErrZellij) {
		t.Fatalf("RenameTab(\"\") error = %v, want KindZellij", err)
	}

	if err := m.RenameTab(tab, "Renamed"); err != nil {
		t.Fatalf("RenameTab(%q): %v", tab, err)
	}
	renamed, ok := f.Tab(5)
	if !ok || renamed.Name != "Renamed" {
		t.Fatalf("tab 5 = %+v (found %v), want Name Renamed", renamed, ok)
	}
}

func TestAdaptRenameHomeRenamesThePanesTab(t *testing.T) {
	f := NewFake()
	m := Adapt(f)

	if err := m.RenameHome("terminal_7", "Fleet"); err != nil {
		t.Fatalf("RenameHome: %v", err)
	}
	snap, err := m.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	tab2, ok := snap.Tab("2")
	if !ok || tab2.Name != "Fleet" {
		t.Fatalf("tab 2 = %+v (found %v), want Name Fleet", tab2, ok)
	}
	pane, ok := snap.Pane("terminal_7")
	if !ok {
		t.Fatal("home pane terminal_7 not in snapshot")
	}
	if pane.HomeName != "Fleet" || pane.TabName != "Fleet" {
		t.Fatalf("home pane HomeName=%q TabName=%q, want both Fleet", pane.HomeName, pane.TabName)
	}
	tab0, ok := snap.Tab("0")
	if !ok || tab0.Name != "Rust" {
		t.Fatalf("tab 0 = %+v (found %v), want still Rust", tab0, ok)
	}

	err = m.RenameHome("terminal_999", "Other")
	if !errors.Is(err, errs.ErrZellij) {
		t.Fatalf("RenameHome(unknown pane) error = %v, want KindZellij", err)
	}
	if want := "home pane terminal_999 is not in this zellij session"; err.Error() != want {
		t.Fatalf("RenameHome(unknown pane) error = %q, want %q", err.Error(), want)
	}
	snap, err = m.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if tab2, _ := snap.Tab("2"); tab2.Name != "Fleet" {
		t.Fatalf("tab 2 after refused RenameHome = %q, want Fleet", tab2.Name)
	}

	err = m.RenameHome("", "Other")
	if !errors.Is(err, errs.ErrZellij) {
		t.Fatalf("RenameHome(\"\") error = %v, want KindZellij", err)
	}
	if want := "home pane  is not in this zellij session"; err.Error() != want {
		t.Fatalf("RenameHome(\"\") error = %q, want %q", err.Error(), want)
	}
}

func TestAdaptSnapshotFiltersWorkerCandidates(t *testing.T) {
	f := NewFake()
	f.PutPane(PaneInfo{
		PaneID:       PluginPanePrefix + "1",
		Title:        "tab-bar",
		TabID:        2,
		TabName:      "Agentic",
		IsPlugin:     true,
		IsSelectable: true,
	})

	snap, err := Adapt(f).Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	plugin, ok := snap.Pane("plugin_1")
	if !ok {
		t.Fatal("plugin_1 not in snapshot")
	}
	if plugin.IsWorkerCandidate {
		t.Fatal("plugin pane reported as a worker candidate")
	}

	home, ok := snap.Pane("terminal_7")
	if !ok {
		t.Fatal("terminal_7 not in snapshot")
	}
	if !home.IsWorkerCandidate || home.TabID != "2" || home.TabName != "Agentic" ||
		home.HomeName != "Agentic" || home.Group != "" || home.Title != "scheduler" {
		t.Fatalf("terminal_7 = %+v", home)
	}

	inTab := snap.PanesInTab("2")
	if len(inTab) != 1 || inTab[0].PaneID != "terminal_7" {
		t.Fatalf("PanesInTab(2) = %+v, want exactly terminal_7", inTab)
	}

	if snap.Groups != nil {
		t.Fatalf("Groups = %+v, want nil", snap.Groups)
	}
	if len(snap.Tabs) != 2 {
		t.Fatalf("len(Tabs) = %d, want 2", len(snap.Tabs))
	}
	want0 := multiplexer.TabInfo{TabID: "0", Name: "Rust", Position: 0, Active: false, Group: ""}
	want1 := multiplexer.TabInfo{TabID: "2", Name: "Agentic", Position: 1, Active: true, Group: ""}
	if snap.Tabs[0] != want0 {
		t.Fatalf("Tabs[0] = %+v, want %+v", snap.Tabs[0], want0)
	}
	if snap.Tabs[1] != want1 {
		t.Fatalf("Tabs[1] = %+v, want %+v", snap.Tabs[1], want1)
	}
}

func TestAdaptNewGroupIsRefused(t *testing.T) {
	g, err := Adapt(NewFake()).NewGroup("ws", "")
	if g != "" {
		t.Fatalf("NewGroup returned %q, want empty", g)
	}
	if !errors.Is(err, errs.ErrZellij) {
		t.Fatalf("NewGroup error = %v, want KindZellij", err)
	}
}

func TestProductionAdapterTiesOnlyTheBoundSessionAndRunsNothing(t *testing.T) {
	same := map[string]string{EnvPaneID: "3", EnvSession: "fleet-S"}
	other := map[string]string{EnvPaneID: "3", EnvSession: "fleet-T"}
	for _, tc := range []struct {
		name    string
		session string
		env     map[string]string
	}{
		{"session given", "fleet-S", map[string]string{}},
		{"session from the client's own env", "", map[string]string{EnvSession: "fleet-S"}},
	} {
		runner := &process.RecordingRunner{}
		m := Adapt(NewCLI(runner, tc.session, tc.env))
		if got := m.PaneIDFromEnv(same); got != "terminal_3" {
			t.Errorf("%s: matching session tied %q, want terminal_3", tc.name, got)
		}
		if got := m.PaneIDFromEnv(other); got != "" {
			t.Errorf("%s: other session tied %q, want \"\"", tc.name, got)
		}
		if len(runner.Calls) != 0 {
			t.Errorf("%s: runner called %v, want no calls", tc.name, runner.Calls)
		}
	}
}

// erroringClient wraps a Fake and fails the calls the adapter passes
// through, so the adapter's error branches can be driven. renameTabCalls
// counts RenameTab, which a failed Snapshot must keep RenameHome from
// reaching.
type erroringClient struct {
	*Fake
	snapshotErr    error
	renameTabCalls int
}

func (c *erroringClient) Snapshot() (Snapshot, error) {
	if c.snapshotErr != nil {
		return Snapshot{}, c.snapshotErr
	}
	return c.Fake.Snapshot()
}

func (c *erroringClient) RenameTab(tabID int64, name string) error {
	c.renameTabCalls++
	return c.Fake.RenameTab(tabID, name)
}

func TestAdaptPassesClientErrorsThroughUnchanged(t *testing.T) {
	boom := errors.New("zellij exploded")

	t.Run("RenameHome", func(t *testing.T) {
		c := &erroringClient{Fake: NewFake(), snapshotErr: boom}
		err := Adapt(c).RenameHome("terminal_7", "Fleet")
		if err != boom {
			t.Fatalf("RenameHome error = %v, want the Snapshot error unchanged", err)
		}
		if c.renameTabCalls != 0 {
			t.Fatalf("RenameTab called %d times after a failed Snapshot, want 0", c.renameTabCalls)
		}
	})
}

func TestBoundSessionReadsTheAdaptedClientsResolvedSession(t *testing.T) {
	r := &process.RecordingRunner{}
	for _, tc := range []struct {
		given string
		env   map[string]string
		want  string
	}{
		{"", map[string]string{EnvSession: "A"}, "A"},
	} {
		got, ok := BoundSession(Adapt(NewCLI(r, tc.given, tc.env)))
		if !ok || got != tc.want {
			t.Errorf("BoundSession(Adapt(NewCLI(%q, %v))) = %q, %v; want %q, true", tc.given, tc.env, got, ok, tc.want)
		}
	}
}

type notAdapted struct{ multiplexer.Client }

func TestBoundSessionRefusesAClientAdaptDidNotBuild(t *testing.T) {
	if got, ok := BoundSession(notAdapted{}); ok || got != "" {
		t.Fatalf("BoundSession(non-zellij) = %q, %v; want \"\", false", got, ok)
	}
}
