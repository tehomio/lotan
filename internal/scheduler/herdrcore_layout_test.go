package scheduler

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/multiplexer"
)

// herdr-core worker-tab packing, proven two ways: over multiplexer.Fake whose
// Shape is the herdrcore adapter's own Layout (so the pin cannot drift from
// the adapter), and over the real *herdrcore.CLI on one herdrcore.FakeHC.
// The placement logic is backend-neutral (it branches only on Layout), so
// these rows mirror herdr_tick_test.go's layout rows under herdr-core's shape.

// herdrCorePanesPerTab is [multiplexer] panes_per_tab for every row here.
const herdrCorePanesPerTab = 2

// herdrCoreShape is the Layout the herdrcore adapter answers for
// herdrCorePanesPerTab, taken from the adapter itself, never written out.
func herdrCoreShape() multiplexer.Layout {
	return herdrcore.NewCLI(herdrcore.NewFakeHC(), map[string]string{}, herdrCorePanesPerTab, nil).Layout()
}

// herdrCoreConfig sets the knobs every herdr-core row shares: the fleet cap
// and panes_per_tab.
func herdrCoreConfig(maxPanes int) worldOption {
	return worldConfig(func(c *config.Config) {
		c.Zellij.MaxPanes = maxPanes
		c.Multiplexer.PanesPerTab = herdrCorePanesPerTab
	})
}

// newHerdrCoreWorld is newHerdrWorld whose fake presents the herdr-core
// Layout (grouped, tabs close with their last worker, argv exec'd rather than
// typed into a shell).
func newHerdrCoreWorld(t *testing.T, opts ...worldOption) *world {
	t.Helper()
	w := newHerdrWorld(t, opts...)
	w.Mux.Shape = herdrCoreShape()
	return w
}

// herdrCoreBeadIDs is tevel-a1..tevel-aN.
func herdrCoreBeadIDs(n int) []string {
	ids := make([]string, 0, n)
	for i := 1; i <= n; i++ {
		ids = append(ids, fmt.Sprintf("tevel-a%d", i))
	}
	return ids
}

func TestHerdrCoreLayoutSpawnsTwoPerTabAndBackfills(t *testing.T) {
	w := newHerdrCoreWorld(t, herdrCoreConfig(5))
	w.ready(herdrBeads(herdrCoreBeadIDs(5)...)...)

	w.tick()

	tabs := []multiplexer.TabInfo{
		herdrTabNamed(t, w, herdrSlaves1), herdrTabNamed(t, w, herdrSlaves2), herdrTabNamed(t, w, herdrSlaves3),
	}
	for i, want := range []int{2, 2, 1} {
		if got := len(herdrWorkers(t, w, tabs[i].TabID)); got != want {
			t.Errorf("tab %q holds %d worker panes, want %d", tabs[i].Name, got, want)
		}
	}
	if _, ok := w.Mux.TabNamed(worldHomeTabName + "-slaves-4"); ok {
		t.Errorf("a fourth worker tab was created; tabs = %v", herdrTabNames(w))
	}

	// Free a slot in -1 by closing the bead of its first pane; the next bead
	// backfills -1 rather than opening a tab.
	var victim string
	for _, id := range herdrCoreBeadIDs(5) {
		if herdrTabOfBead(t, w, id).TabID == tabs[0].TabID {
			victim = id
			break
		}
	}
	herdrWrapAndClose(t, w, victim, 5001)
	w.ready(herdrBeads("tevel-a6")...)

	w.tick()

	if got := herdrTabOfBead(t, w, "tevel-a6"); got.TabID != tabs[0].TabID {
		t.Errorf("tevel-a6 landed in %q, want %q (backfill)", got.Name, herdrSlaves1)
	}
	if _, ok := w.Mux.TabNamed(worldHomeTabName + "-slaves-4"); ok {
		t.Errorf("a new tab was created for a backfill; tabs = %v", herdrTabNames(w))
	}
}

func TestHerdrCoreLayoutCreatesATabOnlyWhenEveryTabIsFull(t *testing.T) {
	w := newHerdrCoreWorld(t, herdrCoreConfig(5))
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

func TestHerdrCoreLayoutRespectsMaxPanesAndBudget(t *testing.T) {
	// max_panes caps the fleet whatever the tab arithmetic could hold.
	a := newHerdrCoreWorld(t, herdrCoreConfig(3))
	a.ready(herdrBeads(herdrCoreBeadIDs(5)...)...)
	a.tick()
	if got := len(a.Mux.Spawns); got != 3 {
		t.Fatalf("spawns under max_panes=3 = %d, want 3", got)
	}
	if got := len(herdrWorkers(t, a, herdrTabNamed(t, a, herdrSlaves1).TabID)); got != 2 {
		t.Errorf("-1 holds %d, want 2", got)
	}
	if got := len(herdrWorkers(t, a, herdrTabNamed(t, a, herdrSlaves2).TabID)); got != 1 {
		t.Errorf("-2 holds %d, want 1", got)
	}

	// A conductor spawn budget of 1 under max_panes=2: one worker, then the
	// second in the same tab, then none.
	b := newHerdrCoreWorld(t, herdrCoreConfig(2))
	one := 1
	b.ready(herdrBeads(herdrCoreBeadIDs(3)...)...)
	b.tickAs(nil, &one)
	if got := len(b.Mux.Spawns); got != 1 {
		t.Fatalf("spawns after the first budgeted tick = %d, want 1", got)
	}
	b.ready(herdrBeads(herdrCoreBeadIDs(3)[1:]...)...)
	b.tickAs(nil, &one)
	if got := len(b.Mux.Spawns); got != 2 {
		t.Fatalf("spawns after the second budgeted tick = %d, want 2", got)
	}
	first := herdrTabNamed(t, b, herdrSlaves1)
	if got := len(herdrWorkers(t, b, first.TabID)); got != 2 {
		t.Errorf("-1 holds %d workers, want both in the same tab", got)
	}
	b.ready(herdrBeads(herdrCoreBeadIDs(3)[2:]...)...)
	b.tickAs(nil, &one)
	if got := len(b.Mux.Spawns); got != 2 {
		t.Errorf("spawns at max_panes = %d, want still 2", got)
	}
	if _, ok := b.Mux.TabNamed(herdrSlaves2); ok {
		t.Errorf("a -2 tab was created at max_panes; tabs = %v", herdrTabNames(b))
	}
}

func TestHerdrCoreLastWorkerReapedClosesTheTab(t *testing.T) {
	w := newHerdrCoreWorld(t, herdrCoreConfig(3))
	w.ready(herdrBeads(herdrCoreBeadIDs(3)...)...)
	w.tick()
	w.Beads.ReadyBeads = nil
	t1, t2 := herdrTabNamed(t, w, herdrSlaves1), herdrTabNamed(t, w, herdrSlaves2)
	last := herdrWorkers(t, w, t2.TabID)
	if len(last) != 1 {
		t.Fatalf("-2 holds %d workers, want 1", len(last))
	}
	var bead string
	for _, id := range herdrCoreBeadIDs(3) {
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

// TestHerdrCoreLayoutPassesArgvWithoutShellVetting: herdr-core execs argv
// itself (TypesLaunchIntoShell false), so a title carrying a control byte,
// which a shell-typed launch line would refuse, reaches NewPane unchanged.
func TestHerdrCoreLayoutPassesArgvWithoutShellVetting(t *testing.T) {
	w := newHerdrCoreWorld(t, herdrCoreConfig(2), worldConfig(func(c *config.Config) {
		c.Worker.Command = []string{"pi", controlByteCommand}
	}))
	if w.Mux.Layout().TypesLaunchIntoShell {
		t.Fatal("fixture: the herdr-core layout must not type into a shell")
	}
	w.ready([]beads.Record{agenticBead("tevel-a1", "bad\x15title")}...)

	report := w.tick()

	if !hasAction(report, "spawned") {
		t.Fatalf("no spawned action: %v / %q", report.Actions, report.Errors)
	}
	if len(w.Mux.Spawns) != 1 {
		t.Fatalf("spawns = %d, want 1", len(w.Mux.Spawns))
	}
	if !slices.ContainsFunc(w.Mux.Spawns[0].Argv, func(a string) bool { return strings.Contains(a, "bad\x15title") }) {
		t.Errorf("argv %q lacks the raw title", w.Mux.Spawns[0].Argv)
	}
	if countEvents(w.journal("tevel-a1"), events.RunSpawned) != 1 {
		t.Errorf("want one %s event", events.RunSpawned)
	}
}

// -- operator wording -------------------------------------------------------

// groupedMessages are the three grouped-path operator messages that name the
// backend and its group noun, each produced by the failure it reports.
type groupedMessages struct {
	// changed: measureAround, the server instance moved under an operation.
	changed string
	// unmeasured: findGroup, an existing labelled group whose server instance
	// could not be measured.
	unmeasured string
	// unproven: ensureGroup, a group just created whose instance could not be
	// measured.
	unproven string
	// group is the id of the group the unmeasured message names, created is
	// the id of the one the unproven message names.
	group, created multiplexer.GroupID
}

// withDisplay rebuilds w's scheduler through New with the same wiring and the
// two display fields supplied as Options, the way cmd-wiring supplies them, so
// a row proves New carries them rather than the test assigning them after.
func withDisplay(w *world, muxName, groupNoun string) *world {
	old := w.S
	w.S = New(Options{
		Config: old.Config, Mux: old.Mux, Beads: old.Beads, Forge: old.Forge,
		Store: old.Store, Runner: old.Runner, MuxEndpoint: old.MuxEndpoint,
		MuxName: muxName, MuxGroupNoun: groupNoun,
		Clock: old.Clock, Sleep: old.Sleep, OpenProcess: old.OpenProcess, Tied: old.Tied,
	})
	return w
}

// collectGroupedMessages drives each of the three failures on a world from
// newW (headless, so the group is found or created by label) and returns the
// text it produced. newW is called once per failure and must build the
// scheduler, display fields included.
func collectGroupedMessages(t *testing.T, newW func() *world) groupedMessages {
	t.Helper()
	var m groupedMessages

	// changed: the instance moves while the op runs.
	w := newW()
	got, err := w.S.measureAround("the op ran", func() error {
		w.Mux.Instance = restartedInstance
		return nil
	})
	if err != nil || got.err == nil {
		t.Fatalf("measureAround = %+v, %v; want the changed-while error", got, err)
	}
	m.changed = got.err.Error()

	// unmeasured: a workspace already exists and the instance cannot be read.
	w = newW()
	w.ready(rustBead()...)
	w.tickAs(rustContext(), nil)
	tab := herdrTabNamed(t, w, "Rust-slaves-1")
	m.group = tab.Group
	w.Mux.AddPane(tab.TabID, ownerOrphanTitle)
	w.Mux.InstanceErr = errors.New("boom")
	w.ready(newBead("tevel-r2")...)
	report := w.tickAs(rustContext(), nil)
	for _, e := range report.Errors {
		if strings.Contains(e, "could not identify") && strings.Contains(e, "to check who created") {
			m.unmeasured = e
		}
	}
	if m.unmeasured == "" {
		t.Fatalf("errors = %q, want the could-not-identify report of an existing group", report.Errors)
	}

	// unproven: the group is created while the instance cannot be read.
	w = newW()
	w.Mux.InstanceErr = errors.New("boom")
	var created TickReport
	id, err := w.S.newPlacer(herdrSnapshot(t, w), "", "Rust", "Rust-slaves").ensureGroup(&created)
	if err != nil || id == "" || len(created.Errors) != 1 {
		t.Fatalf("ensureGroup = %q, %v, errors %q; want a created group and one report", id, err, created.Errors)
	}
	m.created, m.unproven = id, created.Errors[0]
	return m
}

// TestGroupedServerMessagesNameTheConfiguredBackend: on herdr-core the three
// messages name herdr-core and its fleet group, and never say herdr or
// workspace.
func TestGroupedServerMessagesNameTheConfiguredBackend(t *testing.T) {
	m := collectGroupedMessages(t,
		func() *world {
			w := withDisplay(newHerdrCoreWorld(t, worldHeadless(), herdrCoreConfig(2)), "herdr-core", "fleet group")
			if w.S.MuxName != "herdr-core" || w.S.MuxGroupNoun != "fleet group" {
				t.Fatalf("New dropped the Options display fields: %q, %q", w.S.MuxName, w.S.MuxGroupNoun)
			}
			return w
		})

	for _, row := range []struct{ got, want string }{
		{m.changed, "the herdr-core server changed while the op ran"},
		{m.unmeasured, fmt.Sprintf(
			`could not identify the herdr-core server instance to check who created fleet group "Rust" (id %s): boom`, m.group)},
		{m.unproven, fmt.Sprintf(
			`could not identify the herdr-core server instance that created fleet group "Rust" (id %s), `+
				`so it is never proven and no orphan pane in it is adopted; `+
				`close it and the next placement re-creates it: boom`, m.created)},
	} {
		if row.got != row.want {
			t.Errorf("message = %q, want %q", row.got, row.want)
		}
		// The backend is herdr-core: once its own name is set aside, the bare
		// word herdr must not be left standing, nor the herdr noun.
		rest := strings.ReplaceAll(row.got, "herdr-core", "")
		if strings.Contains(rest, "herdr") || strings.Contains(rest, "workspace") {
			t.Errorf("message %q still says herdr or workspace", row.got)
		}
	}
}

// TestGroupedServerMessagesDefaultToHerdrWording: with MuxName and
// MuxGroupNoun empty every message is byte for byte what herdr always said.
func TestGroupedServerMessagesDefaultToHerdrWording(t *testing.T) {
	m := collectGroupedMessages(t,
		func() *world {
			w := withDisplay(newHerdrWorld(t, worldHeadless()), "", "")
			if w.S.MuxName != "" || w.S.MuxGroupNoun != "" {
				t.Fatalf("fixture: wording fields = %q, %q, want both empty", w.S.MuxName, w.S.MuxGroupNoun)
			}
			return w
		})

	if want := "the herdr server changed while the op ran"; m.changed != want {
		t.Errorf("changed = %q, want %q", m.changed, want)
	}
	if want := fmt.Sprintf(
		`could not identify the herdr server instance to check who created workspace "Rust" (id %s): boom`, m.group); m.unmeasured != want {
		t.Errorf("unmeasured = %q, want %q", m.unmeasured, want)
	}
	if want := fmt.Sprintf(`could not identify the herdr server instance that created workspace "Rust" (id %s), `+
		`so it is never proven and no orphan pane in it is adopted; `+
		`close it and the next placement re-creates it: boom`, m.created); m.unproven != want {
		t.Errorf("unproven = %q, want %q", m.unproven, want)
	}

	// Each field defaults on its own: a name alone keeps the herdr noun, a
	// noun alone keeps the herdr name.
	named := collectGroupedMessages(t,
		func() *world { return withDisplay(newHerdrWorld(t, worldHeadless()), "herdr-core", "") })
	if !strings.Contains(named.unmeasured, "herdr-core server instance to check who created workspace ") {
		t.Errorf("name only: %q, want herdr-core and the default noun workspace", named.unmeasured)
	}
	noun := collectGroupedMessages(t,
		func() *world { return withDisplay(newHerdrWorld(t, worldHeadless()), "", "fleet group") })
	if !strings.Contains(noun.unmeasured, "the herdr server instance to check who created fleet group ") {
		t.Errorf("noun only: %q, want the default name herdr and fleet group", noun.unmeasured)
	}
}

// -- the real adapter -------------------------------------------------------

// newRealHerdrCoreWorld is a world whose scheduler drives a real
// *herdrcore.CLI over hc, with home as its home terminal (an hc terminal
// labelled shachar.fleet=<the fleet name>). Each call builds a fresh store,
// bead fake and CLI, so a second call over the same hc is a restarted
// scheduler that remembers nothing but what hc holds.
func newRealHerdrCoreWorld(t *testing.T, hc *herdrcore.FakeHC, home string, opts ...worldOption) *world {
	t.Helper()
	w := newHerdrWorld(t, opts...)
	env := map[string]string{herdrcore.EnvTerminalID: home}
	w.S.Mux = herdrcore.NewCLI(hc, env, herdrCorePanesPerTab, nil)
	w.S.MuxEndpoint = herdrcore.Endpoint(env)
	w.Mux = nil // the neutral fake is not this world's multiplexer
	return w
}

// newHcHome seeds hc with the scheduler's home terminal and returns its address.
func newHcHome(hc *herdrcore.FakeHC) string {
	return hc.AddTerminal("", map[string]string{herdrcore.LabelFleet: worldHomeTabName})
}

// hcWorkers are hc's live fleet workers (terminals carrying shachar.bead), in
// creation order.
func hcWorkers(hc *herdrcore.FakeHC) []herdrcore.FakeTerminal {
	var out []herdrcore.FakeTerminal
	for _, term := range hc.Terminals() {
		if _, worker := term.Labels[herdrcore.LabelBead]; worker && term.Alive {
			out = append(out, term)
		}
	}
	return out
}

// hcTab is one herdr.tab group of hc's live workers.
type hcTab struct {
	id      string
	name    string
	workers []string // terminal addresses
}

// hcTabs groups hc's live workers by their herdr.tab label, oldest tab
// (shachar.tab_seq) first. It reads hc's terminals directly, so it checks what
// the adapter wrote rather than what the adapter reports back.
func hcTabs(t *testing.T, hc *herdrcore.FakeHC) []hcTab {
	t.Helper()
	byID := map[string]*hcTab{}
	seq := map[string]int{}
	var order []string
	for _, term := range hcWorkers(hc) {
		id := term.Labels[herdrcore.LabelTab]
		if id == "" {
			t.Fatalf("worker %s carries no %s label: %v", term.Address, herdrcore.LabelTab, term.Labels)
		}
		if _, ok := byID[id]; !ok {
			byID[id] = &hcTab{id: id, name: term.Labels[herdrcore.LabelTabName]}
			n, err := strconv.Atoi(term.Labels[herdrcore.LabelTabSeq])
			if err != nil {
				t.Fatalf("worker %s tab_seq %q: %v", term.Address, term.Labels[herdrcore.LabelTabSeq], err)
			}
			seq[id] = n
			order = append(order, id)
		}
		byID[id].workers = append(byID[id].workers, term.Address)
	}
	slices.SortFunc(order, func(a, b string) int { return seq[a] - seq[b] })
	out := make([]hcTab, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out
}

// hcTabShape renders tabs as "name:count" in order.
func hcTabShape(tabs []hcTab) []string {
	out := make([]string, 0, len(tabs))
	for _, tab := range tabs {
		out = append(out, fmt.Sprintf("%s:%d", tab.name, len(tab.workers)))
	}
	return out
}

// hcTerminal is the terminal at address, failing the test when hc has none.
func hcTerminal(t *testing.T, hc *herdrcore.FakeHC, address string) herdrcore.FakeTerminal {
	t.Helper()
	for _, term := range hc.Terminals() {
		if term.Address == address {
			return term
		}
	}
	t.Fatalf("hc holds no terminal %s", address)
	return herdrcore.FakeTerminal{}
}

// hcTerminalOfBead is the live worker whose shachar.bead title names beadID.
func hcTerminalOfBead(t *testing.T, hc *herdrcore.FakeHC, beadID string) herdrcore.FakeTerminal {
	t.Helper()
	for _, term := range hcWorkers(hc) {
		if strings.Contains(term.Labels[herdrcore.LabelBead], beadID) {
			return term
		}
	}
	t.Fatalf("hc holds no live worker for %s", beadID)
	return herdrcore.FakeTerminal{}
}

// beadOfTerminal is the one of ids whose title the live worker at address
// carries.
func beadOfTerminal(t *testing.T, hc *herdrcore.FakeHC, address string, ids []string) string {
	t.Helper()
	title := hcTerminal(t, hc, address).Labels[herdrcore.LabelBead]
	for _, id := range ids {
		if strings.Contains(title, id) {
			return id
		}
	}
	t.Fatalf("terminal %s (title %q) names none of %v", address, title, ids)
	return ""
}

// hcRuns counts the `hc run` calls made so far.
func hcRuns(hc *herdrcore.FakeHC) int {
	n := 0
	for _, call := range hc.Calls() {
		if len(call) > 1 && call[0] == herdrcore.Bin && call[1] == "run" {
			n++
		}
	}
	return n
}

// TestHerdrCoreRealAdapterLifecycle: the scheduler over the real adapter packs
// 2/2/1 (i), backfills a freed slot (ii), and releases a tab's last worker so
// both its terminal and the tab are gone (iv).
func TestHerdrCoreRealAdapterLifecycle(t *testing.T) {
	hc := herdrcore.NewFakeHC()
	home := newHcHome(hc)
	w := newRealHerdrCoreWorld(t, hc, home, herdrCoreConfig(5))
	ids := herdrCoreBeadIDs(5)
	w.ready(herdrBeads(ids...)...)

	// (i) five ready beads: <base>-slaves-1..3 holding 2, 2, 1.
	w.tick()
	tabs := hcTabs(t, hc)
	want := []string{herdrSlaves1 + ":2", herdrSlaves2 + ":2", herdrSlaves3 + ":1"}
	if got := hcTabShape(tabs); !slices.Equal(got, want) {
		t.Fatalf("hc worker tabs = %v, want %v", got, want)
	}
	for _, term := range hcWorkers(hc) {
		if term.Labels[herdrcore.LabelFleet] != worldHomeTabName || !term.NoParent || term.Notify {
			t.Errorf("worker %s = labels %v, no-parent %v, notify %v; want fleet %q, detached and silent",
				term.Address, term.Labels, term.NoParent, term.Notify, worldHomeTabName)
		}
	}

	// (iv) the last worker of tab 3 is released: terminal gone, tab gone.
	lone := tabs[2].workers[0]
	loneBead := beadOfTerminal(t, hc, lone, ids)
	w.Beads.ReadyBeads = nil
	w.Beads.WorkerCloses(loneBead)
	report := w.tick()
	if !hasAction(report, "pane-released") {
		t.Errorf("no pane-released action: %v", report.Actions)
	}
	for _, term := range hc.Terminals() {
		if term.Address == lone {
			t.Errorf("terminal %s survived its release", lone)
		}
	}
	snap, err := w.S.Mux.Snapshot()
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	if _, ok := snap.Tab(multiplexer.TabID(tabs[2].id)); ok {
		t.Errorf("tab %s (%s) is still in the snapshot after its last worker left", tabs[2].id, tabs[2].name)
	}
	if got, want := hcTabShape(hcTabs(t, hc)), []string{herdrSlaves1 + ":2", herdrSlaves2 + ":2"}; !slices.Equal(got, want) {
		t.Fatalf("hc worker tabs after the release = %v, want %v", got, want)
	}

	// (ii) a slot frees in tab 1: the next bead backfills it, no tab is made.
	w.Beads.WorkerCloses(beadOfTerminal(t, hc, tabs[0].workers[0], ids))
	w.ready(herdrBeads("tevel-a6")...)
	w.tick()
	if got := hcTerminalOfBead(t, hc, "tevel-a6").Labels[herdrcore.LabelTab]; got != tabs[0].id {
		t.Errorf("tevel-a6 landed in tab %s, want %s (%s) by backfill", got, tabs[0].id, herdrSlaves1)
	}
	if got, want := hcTabShape(hcTabs(t, hc)), []string{herdrSlaves1 + ":2", herdrSlaves2 + ":2"}; !slices.Equal(got, want) {
		t.Errorf("hc worker tabs after the backfill = %v, want %v", got, want)
	}
}

// TestHerdrCoreRealAdapterRestartAdopts: a scheduler started over the same hc
// with no journal adopts every live worker by its shachar.fleet and
// shachar.bead labels and spawns nothing, though the beads are still ready.
func TestHerdrCoreRealAdapterRestartAdopts(t *testing.T) {
	hc := herdrcore.NewFakeHC()
	home := newHcHome(hc)
	first := newRealHerdrCoreWorld(t, hc, home, herdrCoreConfig(5))
	ids := herdrCoreBeadIDs(5)
	first.ready(herdrBeads(ids...)...)
	first.tick()
	before := hc.Terminals()
	runs := hcRuns(hc)
	if len(hcWorkers(hc)) != 5 {
		t.Fatalf("fixture: %d workers after the first tick, want 5", len(hcWorkers(hc)))
	}

	second := newRealHerdrCoreWorld(t, hc, home, herdrCoreConfig(5))
	second.ready(herdrBeads(ids...)...)
	report := second.tick()

	if got := countActions(report, "adopted"); got != 5 {
		t.Errorf("adopted actions = %d, want 5: %v / %q", got, report.Actions, report.Errors)
	}
	if hasAction(report, "spawned") || hcRuns(hc) != runs {
		t.Errorf("the restarted scheduler spawned: actions %v, hc run calls %d -> %d", report.Actions, runs, hcRuns(hc))
	}
	if !slices.EqualFunc(before, hc.Terminals(), func(a, b herdrcore.FakeTerminal) bool {
		return a.Address == b.Address && a.Alive == b.Alive && maps.Equal(a.Labels, b.Labels)
	}) {
		t.Errorf("hc's terminals changed across the restart:\n before %+v\n after  %+v", before, hc.Terminals())
	}
	for _, id := range ids {
		term := hcTerminalOfBead(t, hc, id)
		run := second.run(id)
		if run.PaneID == nil || *run.PaneID != term.Address {
			t.Errorf("%s is attached to pane %v, want its terminal %s", id, run.PaneID, term.Address)
		}
		if got := countEvents(second.journal(id), events.RunAdopted); got != 1 {
			t.Errorf("%s journalled %d %s events, want 1", id, got, events.RunAdopted)
		}
	}
}

// journalTabID is the tab_id of the single event of kind in beadID's journal
// that names paneID, which must be a JSON string.
func journalTabID(t *testing.T, w *world, beadID, kind, paneID string) string {
	t.Helper()
	for _, ev := range w.journal(beadID) {
		if ev.Event != kind || ev.Data["pane_id"] != paneID {
			continue
		}
		got, ok := ev.Data["tab_id"].(string)
		if !ok {
			t.Fatalf("%s %s: tab_id = %#v (%T), want a JSON string", beadID, kind, ev.Data["tab_id"], ev.Data["tab_id"])
		}
		return got
	}
	t.Fatalf("%s has no %s event for pane %s", beadID, kind, paneID)
	return ""
}

// TestHerdrCoreJournalTabIDStrings: run.spawned, run.revived and run.adopted
// journal tab_id as the adapter's own tab id, as a JSON string (an hc tab id
// is "tab-<hex>", never a decimal, which the journal would write as an integer).
func TestHerdrCoreJournalTabIDStrings(t *testing.T) {
	hc := herdrcore.NewFakeHC()
	home := newHcHome(hc)
	w := newRealHerdrCoreWorld(t, hc, home, herdrCoreConfig(5))
	w.ready(herdrBeads("tevel-a1", "tevel-a2", "tevel-a3")...)

	// run.spawned
	w.tick()
	for _, id := range []string{"tevel-a1", "tevel-a2", "tevel-a3"} {
		term := hcTerminalOfBead(t, hc, id)
		got := journalTabID(t, w, id, events.RunSpawned, term.Address)
		if got != term.Labels[herdrcore.LabelTab] || !strings.HasPrefix(got, "tab-") {
			t.Errorf("%s run.spawned tab_id = %q, want the adapter's tab id %q", id, got, term.Labels[herdrcore.LabelTab])
		}
	}

	// run.revived: the worker's terminal dies, the run is respawned.
	old := hcTerminalOfBead(t, hc, "tevel-a1")
	hc.Finish(old.Address)
	w.Beads.ReadyBeads = nil
	if report := w.tick(); !hasAction(report, "revived") {
		t.Fatalf("no revived action: %v / %q", report.Actions, report.Errors)
	}
	revived := hcTerminalOfBead(t, hc, "tevel-a1")
	if revived.Address == old.Address {
		t.Fatalf("tevel-a1 still runs in the dead terminal %s", old.Address)
	}
	if got := journalTabID(t, w, "tevel-a1", events.RunRevived, revived.Address); got != revived.Labels[herdrcore.LabelTab] {
		t.Errorf("run.revived tab_id = %q, want the adapter's tab id %q", got, revived.Labels[herdrcore.LabelTab])
	}

	// run.adopted: a restarted scheduler takes the live workers back.
	second := newRealHerdrCoreWorld(t, hc, home, herdrCoreConfig(5))
	second.Beads.ReadyBeads = nil
	second.tick()
	for _, id := range []string{"tevel-a1", "tevel-a2", "tevel-a3"} {
		term := hcTerminalOfBead(t, hc, id)
		got := journalTabID(t, second, id, events.RunAdopted, term.Address)
		if got != term.Labels[herdrcore.LabelTab] {
			t.Errorf("%s run.adopted tab_id = %q, want the adapter's tab id %q", id, got, term.Labels[herdrcore.LabelTab])
		}
	}
}

// TestHerdrCoreHeadlessServeAttachesSpaceAndSurfacesAttentionOnTaskLabel proves
// that a headless `serve` conductor (no home terminal) attaches herdr.space
// from LOTAN_HERDR_SPACE and surfaces worker attention states on the hc `task`
// label (and worker tab labels) so operators over SSH herdr-app see them.
func TestHerdrCoreHeadlessServeAttachesSpaceAndSurfacesAttentionOnTaskLabel(t *testing.T) {
	hc := herdrcore.NewFakeHC()
	w := newHerdrWorld(t, worldHeadless(), herdrCoreConfig(3))
	env := map[string]string{herdrcore.EnvSpace: "sp-serve"}
	w.S.Mux = herdrcore.NewCLI(hc, env, herdrCorePanesPerTab, MarkersOf(w.S.Config).Known())
	w.S.MuxEndpoint = herdrcore.Endpoint(env)
	w.Mux = nil
	ctx := headlessContext()

	w.ready(herdrBeads("tevel-a1", "tevel-a2")...)
	w.tickAs(ctx, nil)
	w.Beads.ReadyBeads = nil

	// Both workers land in sp-serve with herdr.tab and a display task label.
	for _, id := range []string{"tevel-a1", "tevel-a2"} {
		term := hcTerminalOfBead(t, hc, id)
		if term.Labels[herdrcore.LabelSpace] != "sp-serve" {
			t.Errorf("%s %s = %q, want sp-serve", id, herdrcore.LabelSpace, term.Labels[herdrcore.LabelSpace])
		}
		if !strings.HasPrefix(term.Labels[herdrcore.LabelTab], "tab-") {
			t.Errorf("%s %s = %q, want tab-<hex>", id, herdrcore.LabelTab, term.Labels[herdrcore.LabelTab])
		}
		if !strings.Contains(term.Labels[herdrcore.LabelTask], id) {
			t.Errorf("%s %s = %q, want it to carry the bead id", id, herdrcore.LabelTask, term.Labels[herdrcore.LabelTask])
		}
	}

	// Needs-input and stalled states surface visibly on the worker's task label
	// even though serve has no home terminal.
	markers := MarkersOf(w.S.Config)
	w.record("tevel-a1", events.InputRequested, map[string]any{"question_id": "q1", "question": "proceed?"}, events.ActorWorker)
	w.tickAs(ctx, nil)
	if got := hcTerminalOfBead(t, hc, "tevel-a1").Labels[herdrcore.LabelTask]; !strings.HasPrefix(got, markers.NeedsInput) {
		t.Errorf("needs-input worker task = %q, want prefix %q", got, markers.NeedsInput)
	}

	w.record("tevel-a1", events.InputAnswered, map[string]any{"question_id": "q1", "answer": "yes"}, events.ActorHuman)
	w.record("tevel-a1", events.WorkerStarted, map[string]any{}, events.ActorWorker)
	w.advance(20 * time.Minute)
	w.tickAs(ctx, nil)
	if got := hcTerminalOfBead(t, hc, "tevel-a1").Labels[herdrcore.LabelTask]; !strings.HasPrefix(got, markers.Stalled) {
		t.Errorf("stalled worker task = %q, want prefix %q", got, markers.Stalled)
	}

	// Blocked and exhausted runs park (freeing their slot) and stamp the
	// surviving worker tab's lotan.tab_name so fleet attention remains visible.
	w.record("tevel-a2", events.RunBlocked, map[string]any{"reason": "waiting on dep"}, events.ActorScheduler)
	w.tickAs(ctx, nil)
	if got := hcTerminalOfBead(t, hc, "tevel-a1").Labels[herdrcore.LabelTabName]; !strings.Contains(got, markers.Blocked) {
		t.Errorf("worker tab_name after peer blocked = %q, want %q", got, markers.Blocked)
	}
	w.record("tevel-a2", events.RunExhausted, map[string]any{"reason": "out of rounds"}, events.ActorWorker)
	w.tickAs(ctx, nil)
	if got := hcTerminalOfBead(t, hc, "tevel-a1").Labels[herdrcore.LabelTabName]; !strings.Contains(got, markers.Exhausted) {
		t.Errorf("worker tab_name after peer exhausted = %q, want %q", got, markers.Exhausted)
	}
}
