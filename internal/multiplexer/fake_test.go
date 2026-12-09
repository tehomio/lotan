package multiplexer

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
)

var testArgv = []string{"w", "--linger"}

func snap(t *testing.T, f *Fake) Snapshot {
	t.Helper()
	s, err := f.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// tabPanes is every pane of tab in the snapshot, candidate or not (PanesInTab
// leaves out a grouped tab's unclaimed root).
func tabPanes(t *testing.T, f *Fake, tab TabID) []PaneInfo {
	t.Helper()
	var out []PaneInfo
	for _, p := range snap(t, f).Panes {
		if p.TabID == tab {
			out = append(out, p)
		}
	}
	return out
}

// must unwraps a (value, error) pair; an error aborts the test by panic.
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestFakeClosesATabWithItsLastPane(t *testing.T) {
	for _, flag := range []bool{true, false} {
		name := "flag false"
		if flag {
			name = "flag true"
		}
		t.Run(name, func(t *testing.T) {
			f := NewFake()
			f.Shape = Layout{Grouped: true, WorkersPerTab: 2, TabsCloseWithLastWorker: flag}
			tab := must(f.NewTab("g1", "w-1", "/r"))
			p1 := must(f.NewPane(tab, "a", testArgv, "/w", true))
			p2 := must(f.NewPane(tab, "b", testArgv, "/w", true))
			if err := f.ClosePane(p1, "g1:p1"); err != nil {
				t.Fatal(err)
			}
			if _, ok := snap(t, f).Tab(tab); !ok {
				t.Fatal("tab should survive while a pane remains")
			}
			if err := f.ClosePane(p2, ""); err != nil {
				t.Fatal(err)
			}
			s := snap(t, f)
			_, ok := s.Tab(tab)
			if ok != !flag {
				t.Errorf("tab present = %v, want %v", ok, !flag)
			}
			if len(s.PanesInTab(tab)) != 0 {
				t.Error("panes remain in tab")
			}
			if _, ok := s.Tab("g1:t1"); !ok {
				t.Error("home tab vanished")
			}
			if len(f.FocusCalls) != 0 {
				t.Errorf("FocusCalls = %v, want none", f.FocusCalls)
			}
			if !reflect.DeepEqual(f.Closed, []string{p1, p2}) {
				t.Errorf("Closed = %v", f.Closed)
			}

			tab2 := must(f.NewTab("g1", "w-2", "/r"))
			q := must(f.NewPane(tab2, "q", testArgv, "/w", true))
			other := must(f.NewPane(tab2, "o", testArgv, "/w", false))
			f.SignalExit(other)
			if _, ok := f.Pane(other); !ok {
				t.Error("SignalExit removed a pane not in CloseOnExit")
			}
			f.SignalExit(q)
			if _, ok := f.Pane(q); ok {
				t.Error("SignalExit(q) left the pane")
			}
			f.SignalExit(other)
			f.RemovePane(other)
			_, ok = snap(t, f).Tab(tab2)
			if ok != !flag {
				t.Errorf("tab2 present = %v, want %v", ok, !flag)
			}
		})
	}
}

func TestFakeNewPaneClaimsTheFreshRootPane(t *testing.T) {
	f := NewFake()
	f.Shape = Layout{Grouped: true, WorkersPerTab: 2, TabsCloseWithLastWorker: true}
	tab := must(f.NewTab("g1", "w-1", "/r"))
	ps := tabPanes(t, f, tab)
	if len(ps) != 1 || ps[0].Title != "" {
		t.Fatalf("fresh tab panes = %v", ps)
	}
	root := ps[0].PaneID
	argv := []string{"w", "--linger"}
	id := must(f.NewPane(tab, "build: tevel-x", argv, "/wt", true))
	if id != root {
		t.Errorf("first NewPane = %q, want root %q", id, root)
	}
	ps = snap(t, f).PanesInTab(tab)
	if len(ps) != 1 || ps[0].Title != "build: tevel-x" {
		t.Errorf("after claim panes = %v", ps)
	}
	id2 := must(f.NewPane(tab, "second", argv, "/wt", false))
	if id2 == id || len(snap(t, f).PanesInTab(tab)) != 2 {
		t.Errorf("second pane id=%q", id2)
	}
	argv[0] = "mutated"
	want := Spawn{PaneID: id, TabID: tab, Argv: []string{"w", "--linger"}, Cwd: "/wt", CloseOnExit: true}
	if !reflect.DeepEqual(f.Spawns[0], want) {
		t.Errorf("Spawns[0] = %#v, want %#v", f.Spawns[0], want)
	}
	if _, ok := f.CloseOnExit[id]; !ok {
		t.Error("CloseOnExit lacks id")
	}
	if _, ok := f.CloseOnExit[id2]; ok {
		t.Error("CloseOnExit has id2")
	}

	g := must(f.NewGroup("Rust", "/r"))
	gtab := snap(t, f).TabsInGroup(g)
	if len(gtab) != 1 {
		t.Fatalf("group root tabs = %v", gtab)
	}
	groot := tabPanes(t, f, gtab[0].TabID)[0].PaneID
	if got := must(f.NewPane(gtab[0].TabID, "x", argv, "/wt", false)); got != groot {
		t.Errorf("group root not claimed: %q vs %q", got, groot)
	}

	n := len(f.Spawns)
	_, err := f.NewPane("g9:t9", "x", argv, "/wt", false)
	if !errors.Is(err, errs.ErrHerdr) || len(f.Spawns) != n {
		t.Errorf("unknown tab (grouped): err=%v spawns %d->%d", err, n, len(f.Spawns))
	}

	z := NewFake()
	pid, err := z.NewPane("t99", "x", argv, "/wt", false)
	if err != nil || pid == "" {
		t.Fatalf("phantom: %q %v", pid, err)
	}
	if _, ok := snap(t, z).Pane(pid); ok {
		t.Error("phantom pane is in the snapshot")
	}
	if len(z.Spawns) != 1 {
		t.Error("phantom spawn not recorded")
	}
}

func TestFakeIdsAreNeverReused(t *testing.T) {
	f := NewFake()
	f.Shape = Layout{Grouped: true, WorkersPerTab: 2, TabsCloseWithLastWorker: true}
	seen := map[string]bool{}
	note := func(id string) string {
		if seen[id] {
			t.Errorf("id %q reused", id)
		}
		seen[id] = true
		return id
	}
	eq := func(got, want string) {
		t.Helper()
		note(got)
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
	g := must(f.NewGroup("x", ""))
	eq(string(g), "g2")
	if s := snap(t, f); len(s.TabsInGroup(g)) != 1 || s.TabsInGroup(g)[0].TabID != "g2:t2" ||
		tabPanes(t, f, "g2:t2")[0].PaneID != "g2:p2" {
		t.Errorf("g2 root: %v", s)
	}
	t3 := must(f.NewTab("g1", "a", ""))
	eq(string(t3), "g1:t3")
	if tabPanes(t, f, t3)[0].PaneID != "g1:p3" {
		t.Error("root pane not g1:p3")
	}
	eq(must(f.NewPane(t3, "p", nil, "", false)), "g1:p3")
	p4 := must(f.NewPane(t3, "p", nil, "", false))
	eq(p4, "g1:p4")
	if err := f.ClosePane(p4, ""); err != nil {
		t.Fatal(err)
	}
	eq(must(f.NewPane(t3, "p", nil, "", false)), "g1:p5")
	f.RemoveTab(t3)
	eq(string(must(f.NewTab("g1", "a", ""))), "g1:t4")

	// Switching to the zellij shape keeps the global counters running.
	f.Shape = Layout{}
	id := must(f.NewTab("ignored", "z", ""))
	eq(string(id), "t5")
	if tb, _ := f.Tab(id); tb.Group != "" {
		t.Errorf("ungrouped tab has group %q", tb.Group)
	}
}

func TestFakeRenameHomeFollowsTheLayout(t *testing.T) {
	f := NewFake()
	f.Shape = Layout{Grouped: true}
	if err := f.RenameHome("g1:p1", "Agentic"); err != nil {
		t.Fatal(err)
	}
	if g, _ := f.Group("g1"); g.Name != "Agentic" {
		t.Errorf("group name %q", g.Name)
	}
	p, _ := snap(t, f).Pane("g1:p1")
	if p.HomeName != "Agentic" || p.TabName != "" {
		t.Errorf("grouped pane = %#v", p)
	}
	err := f.RenameHome("nope", "x")
	if !errors.Is(err, errs.ErrHerdr) || errors.Is(err, errs.ErrZellij) {
		t.Errorf("grouped unknown-pane err = %v, want KindHerdr", err)
	}
	if g, _ := f.Group("g1"); g.Name != "Agentic" {
		t.Errorf("refused RenameHome changed the group: %q", g.Name)
	}

	z := NewFake()
	if err := z.RenameHome("g1:p1", "Tabby"); err != nil {
		t.Fatal(err)
	}
	p, _ = snap(t, z).Pane("g1:p1")
	if p.HomeName != "Tabby" || p.TabName != "Tabby" {
		t.Errorf("ungrouped pane = %#v", p)
	}
	if g, _ := z.Group("g1"); g.Name != "" {
		t.Error("ungrouped RenameHome touched the group")
	}
	err = z.RenameHome("nope", "Other")
	if !errors.Is(err, errs.ErrZellij) || errors.Is(err, errs.ErrHerdr) {
		t.Errorf("ungrouped unknown-pane err = %v, want KindZellij", err)
	}
	if tb, _ := z.Tab("g1:t1"); tb.Name != "Tabby" {
		t.Errorf("unknown-pane RenameHome changed a tab: %q", tb.Name)
	}
}

func TestFakeRenameHomeRefusesAPaneThatLeftTheSession(t *testing.T) {
	cases := []struct {
		name    string
		grouped bool
		kind    error
		other   error
		msg     string
	}{
		{name: "grouped", grouped: true, kind: errs.ErrHerdr, other: errs.ErrZellij,
			msg: HerdrUnknownHomePane},
		{name: "ungrouped", grouped: false, kind: errs.ErrZellij, other: errs.ErrHerdr,
			msg: ZellijUnknownHomePane},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := NewFake()
			f.Shape = Layout{Grouped: tc.grouped}
			tab := must(f.NewTab("g1", "w", "/r"))
			pane := must(f.NewPane(tab, "worker", testArgv, "/w", false))
			if _, ok := snap(t, f).Pane(pane); !ok {
				t.Fatalf("setup: %s not in snapshot", pane)
			}
			if err := f.ClosePane(pane, ""); err != nil {
				t.Fatal(err)
			}
			if _, ok := snap(t, f).Pane(pane); ok {
				t.Fatalf("setup: %s still in snapshot", pane)
			}
			before := snap(t, f)

			err := f.RenameHome(pane, "Renamed")
			if !errors.Is(err, tc.kind) || errors.Is(err, tc.other) {
				t.Fatalf("err = %v, want only %v", err, tc.kind)
			}
			if want := fmt.Sprintf(tc.msg, pane); err.Error() != want {
				t.Errorf("err = %q, want %q", err.Error(), want)
			}
			if after := snap(t, f); !reflect.DeepEqual(after, before) {
				t.Errorf("refused RenameHome changed the session:\nbefore %#v\nafter  %#v", before, after)
			}
			// The empty id is never a pane either, and is refused the same way.
			err = f.RenameHome("", "Renamed")
			if !errors.Is(err, tc.kind) || errors.Is(err, tc.other) {
				t.Fatalf(`RenameHome("") err = %v, want only %v`, err, tc.kind)
			}
			if want := fmt.Sprintf(tc.msg, ""); err.Error() != want {
				t.Errorf(`RenameHome("") err = %q, want %q`, err.Error(), want)
			}
			if after := snap(t, f); !reflect.DeepEqual(after, before) {
				t.Errorf("refused RenameHome(\"\") changed the session:\nbefore %#v\nafter  %#v", before, after)
			}
		})
	}
}

func TestFakeDumpScreenModelsVanishedAndCycles(t *testing.T) {
	f := NewFake()
	f.DumpErrors["g1:p1"] = struct{}{}
	if _, err := f.DumpScreen("g1:p1"); !errors.Is(err, errs.ErrHerdr) {
		t.Errorf("err = %v", err)
	}
	if len(f.Dumped) != 0 {
		t.Error("errored dump recorded")
	}
	delete(f.DumpErrors, "g1:p1")
	f.Vanished["g1:p1"] = struct{}{}
	if s, err := f.DumpScreen("g1:p1"); s != "" || err != nil {
		t.Errorf("vanished = %q, %v", s, err)
	}
	if s, err := f.DumpScreen("zzz"); s != "" || err != nil {
		t.Errorf("unknown = %q, %v", s, err)
	}
	delete(f.Vanished, "g1:p1")
	f.Screens["g1:p1"] = []string{"a", "b"}
	for _, want := range []string{"a", "b", "a"} {
		if s, _ := f.DumpScreen("g1:p1"); s != want {
			t.Errorf("got %q want %q", s, want)
		}
	}
	delete(f.Screens, "g1:p1")
	if s, _ := f.DumpScreen("g1:p1"); s != "g1:p1: frozen" {
		t.Errorf("frozen = %q", s)
	}
}

func TestFakeDumpScreenLadderOrder(t *testing.T) {
	f := NewFake()
	// Rung 1 beats rung 3: an erroring id that is also Vanished errors and
	// is not recorded.
	f.DumpErrors["g1:p1"] = struct{}{}
	f.Vanished["g1:p1"] = struct{}{}
	if _, err := f.DumpScreen("g1:p1"); !errors.Is(err, errs.ErrHerdr) {
		t.Errorf("error should win over Vanished: %v", err)
	}
	if len(f.Dumped) != 0 {
		t.Errorf("errored dump recorded: %v", f.Dumped)
	}
	// Rung 3 beats rung 4: Vanished wins over scripted Screens.
	delete(f.DumpErrors, "g1:p1")
	f.Screens["g1:p1"] = []string{"alive"}
	if s, err := f.DumpScreen("g1:p1"); s != "" || err != nil {
		t.Errorf("Vanished should beat Screens: %q, %v", s, err)
	}
	if s, err := f.DumpScreen("nope"); s != "" || err != nil {
		t.Errorf("unknown = %q, %v", s, err)
	}
	delete(f.Vanished, "g1:p1")
	if s, _ := f.DumpScreen("g1:p1"); s != "alive" {
		t.Errorf("screen = %q", s)
	}
	f.DumpErrors["x"] = struct{}{}
	_, _ = f.DumpScreen("x")
	want := []string{"g1:p1", "nope", "g1:p1"}
	if !reflect.DeepEqual(f.Dumped, want) {
		t.Errorf("Dumped = %q, want %q", f.Dumped, want)
	}
}

func TestFakeNewGroupUngroupedShapeBuildsRootTabAndPane(t *testing.T) {
	f := NewFake()
	if f.Shape.Grouped {
		t.Fatal("seed should be ungrouped")
	}
	before := must(f.Snapshot())
	g := must(f.NewGroup("W", ""))
	after := must(f.Snapshot())
	if len(after.Groups) != len(before.Groups)+1 {
		t.Fatalf("groups %d -> %d", len(before.Groups), len(after.Groups))
	}
	var tabs []TabInfo
	for _, tb := range after.Tabs {
		if tb.Group == g {
			tabs = append(tabs, tb)
		}
	}
	if len(tabs) != 1 || len(after.Tabs) != len(before.Tabs)+1 {
		t.Fatalf("group tabs = %v (total %d -> %d)", tabs, len(before.Tabs), len(after.Tabs))
	}
	var roots []PaneInfo
	for _, p := range after.Panes {
		if p.TabID == tabs[0].TabID {
			roots = append(roots, p)
		}
	}
	if len(roots) != 1 || len(after.Panes) != len(before.Panes)+1 {
		t.Fatalf("root panes = %v (total %d -> %d)", roots, len(before.Panes), len(after.Panes))
	}
	pid := must(f.NewPane(tabs[0].TabID, "claimed", nil, "", false))
	if pid != roots[0].PaneID {
		t.Errorf("NewPane = %q, want root %q", pid, roots[0].PaneID)
	}
	if p, _ := f.Pane(pid); p.Title != "claimed" {
		t.Errorf("title = %q", p.Title)
	}
	if got := len(must(f.Snapshot()).Panes); got != len(after.Panes) {
		t.Errorf("claim added a pane: %d -> %d", len(after.Panes), got)
	}
}

func TestFakeWriteCharsSkipsContentFreeText(t *testing.T) {
	f := NewFake()
	for _, s := range []string{"  \n\t", "\x1b"} {
		if err := f.WriteChars("p", s); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.Written) != 0 {
		t.Errorf("recorded %v", f.Written)
	}
	_ = f.WriteChars("p", "hello\n  world")
	if !reflect.DeepEqual(f.Written, [][2]string{{"p", "hello\n  world"}}) {
		t.Errorf("Written = %q", f.Written)
	}
}

func TestFakeNewTabUnknownGroupWhenGrouped(t *testing.T) {
	f := NewFake()
	f.Shape = Layout{Grouped: true}
	nTabs, nPanes := len(f.Tabs), len(f.Panes)
	id, err := f.NewTab("g9", "x", "")
	if !errors.Is(err, errs.ErrHerdr) || id != "" {
		t.Fatalf("NewTab(g9) = %q, %v", id, err)
	}
	if !strings.Contains(err.Error(), "workspace") || !strings.Contains(err.Error(), "not found") {
		t.Errorf("message = %q", err.Error())
	}
	if len(f.Tabs) != nTabs || len(f.Panes) != nPanes {
		t.Error("failed NewTab left state behind")
	}
}

func TestFakePositionsAreAssigned(t *testing.T) {
	f := NewFake()
	f.Shape = Layout{Grouped: true}
	g2 := must(f.NewGroup("B", ""))
	g3 := must(f.NewGroup("C", ""))
	for g, want := range map[GroupID]int64{"g1": 1, g2: 2, g3: 3} {
		if gi, _ := f.Group(g); gi.Position != want {
			t.Errorf("group %s position %d, want %d", g, gi.Position, want)
		}
	}
	// Roots are position 1 in their own group; later tabs count up per group.
	t2 := must(f.NewTab("g1", "a", ""))
	t3 := must(f.NewTab("g1", "b", ""))
	o := must(f.NewTab(g2, "c", ""))
	for id, want := range map[TabID]int64{"g1:t1": 1, t2: 2, t3: 3, o: 2} {
		if tb, _ := f.Tab(id); tb.Position != want {
			t.Errorf("tab %s position %d, want %d", id, tb.Position, want)
		}
	}
	// A gap in group positions is skipped over: max+1, not count+1.
	f.PutGroup(GroupInfo{Group: "g1", Position: 10})
	g4 := must(f.NewGroup("D", ""))
	if gi, _ := f.Group(g4); gi.Position != 11 {
		t.Errorf("position after gap = %d, want 11", gi.Position)
	}
	// Ungrouped: all tabs share group "" so positions count across them.
	z := NewFake()
	a := must(z.NewTab("", "a", ""))
	if tb, _ := z.Tab(a); tb.Position != 1 {
		t.Errorf("ungrouped first tab position %d, want 1", tb.Position)
	}
	b := must(z.NewTab("", "b", ""))
	if tb, _ := z.Tab(b); tb.Position != 2 {
		t.Errorf("ungrouped second tab position %d, want 2", tb.Position)
	}
}

func TestFakeSnapshotReturnsCopies(t *testing.T) {
	f := NewFake()
	s := snap(t, f)
	s.Panes[0].Title = "mutated"
	s.Tabs[0].Name = "mutated"
	s.Groups[0].Name = "mutated"
	s.Panes = append(s.Panes[:0], PaneInfo{PaneID: "zz"})
	s.Tabs = s.Tabs[:0]
	s.Groups = s.Groups[:0]
	if p, _ := f.Pane("g1:p1"); p.Title != "" {
		t.Error("pane mutation leaked")
	}
	if tb, _ := f.Tab("g1:t1"); tb.Name != "" {
		t.Error("tab mutation leaked")
	}
	if g, _ := f.Group("g1"); g.Name != "" {
		t.Error("group mutation leaked")
	}
	again := snap(t, f)
	if len(again.Panes) != 1 || len(again.Tabs) != 1 || len(again.Groups) != 1 {
		t.Errorf("fake lost state: %v", again)
	}
	empty := &Fake{}
	es := must(empty.Snapshot())
	if es.Panes == nil || es.Tabs == nil || es.Groups == nil {
		t.Error("empty snapshot slices should be non-nil")
	}
}

func TestFakeCloseOnExitOnAPhantomPane(t *testing.T) {
	z := NewFake()
	pid := must(z.NewPane("t99", "x", testArgv, "/w", true))
	if _, ok := z.CloseOnExit[pid]; !ok {
		t.Fatal("phantom pane missing from CloseOnExit")
	}
	before := snap(t, z)
	z.SignalExit(pid)
	if _, ok := z.CloseOnExit[pid]; ok {
		t.Error("SignalExit left the phantom in CloseOnExit")
	}
	after := snap(t, z)
	if !reflect.DeepEqual(before, after) {
		t.Errorf("SignalExit on a phantom changed the snapshot: %v -> %v", before, after)
	}
	if len(z.Spawns) != 1 || !z.Spawns[0].CloseOnExit || z.Spawns[0].TabID != "t99" {
		t.Errorf("Spawns = %#v", z.Spawns)
	}
	// Not closeOnExit: not recorded.
	q := must(z.NewPane("t99", "y", testArgv, "/w", false))
	if _, ok := z.CloseOnExit[q]; ok {
		t.Error("non-closeOnExit phantom recorded")
	}
}

func herdrShapedFake() *Fake {
	f := NewFake()
	f.Shape = Layout{Grouped: true, WorkersPerTab: 2, TabsCloseWithLastWorker: true, TypesLaunchIntoShell: true}
	return f
}

func paneInSnapshot(t *testing.T, f *Fake, id string) PaneInfo {
	t.Helper()
	for _, p := range snap(t, f).Panes {
		if p.PaneID == id {
			return p
		}
	}
	t.Fatalf("pane %s not in snapshot", id)
	return PaneInfo{}
}

func TestFakeGroupedUnclaimedRootIsNotACandidateUntilClaimed(t *testing.T) {
	f := herdrShapedFake()
	g := must(f.NewGroup("g1", "/r"))
	tab := must(f.NewTab(g, "t", "/r"))
	root := f.Panes[len(f.Panes)-1].PaneID

	if paneInSnapshot(t, f, root).IsWorkerCandidate {
		t.Error("unclaimed root is a candidate in Snapshot")
	}
	if n := len(snap(t, f).PanesInTab(tab)); n != 0 {
		t.Errorf("PanesInTab = %d, want 0", n)
	}
	if stored, _ := f.Pane(root); !stored.IsWorkerCandidate {
		t.Error("stored pane was mutated")
	}

	pid := must(f.NewPane(tab, "bead-1", testArgv, "/r", false))
	if pid != root {
		t.Fatalf("claimed %s, want root %s", pid, root)
	}
	got := paneInSnapshot(t, f, root)
	if !got.IsWorkerCandidate || got.Title != "bead-1" {
		t.Errorf("claimed pane = %+v", got)
	}
	if n := len(snap(t, f).PanesInTab(tab)); n != 1 {
		t.Errorf("PanesInTab = %d, want 1", n)
	}
}

func TestFakeGroupedNewGroupRootIsCandidateOnceRenamed(t *testing.T) {
	f := herdrShapedFake()
	must(f.NewGroup("g1", "/r"))
	root := f.Panes[len(f.Panes)-1].PaneID
	if paneInSnapshot(t, f, root).IsWorkerCandidate {
		t.Fatal("NewGroup root is a candidate")
	}
	if err := f.RenamePane(root, "console"); err != nil {
		t.Fatal(err)
	}
	if !paneInSnapshot(t, f, root).IsWorkerCandidate {
		t.Error("renamed root is not a candidate")
	}
}

func TestFakeUngroupedFreshRootStaysACandidate(t *testing.T) {
	f := NewFake()
	tab := must(f.NewTab("", "t", "/r"))
	for _, p := range snap(t, f).PanesInTab(tab) {
		if !p.IsWorkerCandidate {
			t.Errorf("zellij-shaped root %s is not a candidate", p.PaneID)
		}
	}
	if len(snap(t, f).PanesInTab(tab)) != 1 {
		t.Error("root missing from PanesInTab")
	}
}

func TestFakeRemovingFreshRootLeavesNoNonCandidate(t *testing.T) {
	f := herdrShapedFake()
	g := must(f.NewGroup("g1", "/r"))
	tab := must(f.NewTab(g, "t", "/r"))
	root := f.Panes[len(f.Panes)-1].PaneID
	f.RemovePane(root)
	for _, p := range snap(t, f).Panes {
		if p.TabID == tab {
			t.Errorf("pane %s survived removal", p.PaneID)
		}
	}
	if _, ok := f.fresh[tab]; ok {
		t.Error("fresh record survived removal")
	}
}
