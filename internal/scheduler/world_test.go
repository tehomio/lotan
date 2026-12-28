// THE WORLD FIXTURE: one Scheduler and the fake world it ticks against —
// the config, store and store-clock fixtures every whole-tick suite in this
// package builds on, and its FakeKill.
//
// SURFACE CONTRACT. Every whole-tick suite in this package builds on this
// file, and other whole-tick suites are expected to extend it BY COMPOSITION —
// their own helpers wrapping newWorld — never by editing it. So the surface here is
// deliberately small and every member of it is documented:
//
//   - newWorld(t, opts...) *world — the fixture. Options adjust the CONFIG
//     before the Scheduler is built (worldConfig) or the session before it
//     is ticked (worldHeadless); anything else a suite needs it composes.
//   - w.tick() / w.tickAs(ctx, budget) — a tick that FAILS the test on
//     error, which is what almost every row assumes.
//   - w.tickErr(ctx, budget) — the same tick, error returned, for the rows
//     that are ABOUT the error.
//   - w.workerPanes() — the panes in the slaves tab that are not its
//     console, matched on the UNDECORATED tab name.
//   - w.run(id) / w.journal(id) — what the journals say afterwards.
//   - w.registerWrapper(pid, pane) / w.terminated() — the FakeKill seam.
//   - w.advance(d) — move the scheduler's clock (NOT the store's).
//   - newDrainsWorld(t, opts...) / newHerdrDrainsWorld — the same fixtures in
//     drains mode (worldDrains, worldDrainsConfig): the drain list is the only
//     source of work. w.drain(id, bead) journals a drain entry, w.ready(recs...)
//     offers records in `bd ready` AND admits each through a one-bead drain, and
//     drainBead builds a record that carries no admission label. newWorld and
//     domainBead are the legacy label-selection fixtures, kept for the suites
//     still on them.
//
// The two clocks are separate objects on purpose: "this pane has been
// silent for an hour" is expressed by advancing the SCHEDULER's clock while
// leaving the store's where the worker's last record landed.
package scheduler

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/naming"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/zellij"
)

// The seeded session the fixture builds.
const (
	worldHomeTabName = "Agentic"
	worldHomeTabID   = int64(2)
	worldSlavesTab   = worldHomeTabName + "-slaves"
	worldDomain      = "agentic"
)

// worldNow is the fixture clocks' start instant.
var worldNow = time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

// worldClock is a settable clock. It deliberately does not tick on its own:
// a clock that advanced a fixed step per call and wrapped would repeat
// earlier readings, and a whole-tick suite makes far more than sixty clock
// reads and would silently compare timestamps that went backwards. A clock
// that stands still until a test moves it has no such problem.
type worldClock struct{ now time.Time }

func (c *worldClock) at() time.Time { return c.now }

// worldOption adjusts the fixture before the Scheduler is built.
type worldOption func(*worldSetup)

// worldSetup is what an option may reach: the config, and whether the
// session starts with a home tab at all.
type worldSetup struct {
	cfg      *config.Config
	headless bool
}

// worldConfig is the one general escape hatch — it runs against the config
// after the shared defaults and before New. Deliberately the ONLY config
// knob, so this file does not grow one option per field as suites arrive.
func worldConfig(adjust func(*config.Config)) worldOption {
	return func(s *worldSetup) { adjust(s.cfg) }
}

// worldHeadless is the session nobody is attached to: the home tab is
// closed, taking the home pane with it. It also changes the config — a conductor's fleets
// are named by their CONTEXTS, and leaving selection.domain pinned would
// collapse all of them onto one domain.
func worldHeadless() worldOption {
	return func(s *worldSetup) {
		s.headless = true
		s.cfg.Selection.Domain = ""
	}
}

// worldDrainsConfig puts a fixture config in drains mode, the way config
// normalisation leaves one: the mode set, and the retired selection keys
// (domain, require_domain, include_labels) cleared, so the one fleet owns every
// run and the drain list is the only source of work. The ramp and pane room
// the base fixture sets stay as they are.
func worldDrainsConfig(c *config.Config) {
	c.Selection.Mode = config.SelectionModeDrains
	c.Selection.Domain = ""
	c.Selection.RequireDomain = false
	c.Selection.IncludeLabels = nil
}

// worldDrains is the option form of worldDrainsConfig.
func worldDrains() worldOption { return worldConfig(worldDrainsConfig) }

// newDrainsWorld is newWorld in drains mode.
func newDrainsWorld(t *testing.T, opts ...worldOption) *world {
	t.Helper()
	return newWorld(t, append([]worldOption{worldDrains()}, opts...)...)
}

// newHerdrDrainsWorld is newHerdrWorld in drains mode.
func newHerdrDrainsWorld(t *testing.T, opts ...worldOption) *world {
	t.Helper()
	return newHerdrWorld(t, append([]worldOption{worldDrains()}, opts...)...)
}

// drain journals a drain entry the way `drain add` does: an epic, or with
// bead set a one-bead drain over a non-epic bead. A bead already drained is
// left alone, so a test may name the same bead twice.
func (w *world) drain(id string, bead bool) {
	w.t.Helper()
	board, err := w.Store.LoadBoard()
	if err != nil {
		w.t.Fatalf("load board: %v", err)
	}
	for _, f := range board.Focuses {
		if f.Epic == id {
			return
		}
	}
	data := map[string]any{"epic": id, "set_by": "aaron", events.FocusSetModeKey: events.FocusSetModeAdd}
	if bead {
		data[events.FocusSetDrainKindKey] = events.FocusSetDrainKindBead
	}
	w.record(config.SchedulerRunID, events.FocusSet, data, events.ActorHuman)
}

// ready makes records the ready batch AND admits each through a one-bead
// drain, in order. It enables drains mode for this fixture. A test that needs the bead admitted by an epic
// drain journals that itself with drain.
func (w *world) ready(records ...beads.Record) {
	w.t.Helper()
	w.S.Config.Selection.Mode = config.SelectionModeDrains
	w.Beads.ReadyBeads = records
	for _, r := range records {
		w.drain(r.ID, true)
	}
}

// fakesBehind remembers the *zellij.Fake behind each adapted multiplexer, so a
// test that built a scheduler through the helpers can still reach the fake
// (the adapter hides it from a type assertion).
var (
	fakesBehindMu sync.Mutex
	fakesBehind   = map[multiplexer.Client]*zellij.Fake{}
)

// adaptFake wraps a zellij client (usually a *zellij.Fake, or a wrapper that
// embeds one) as the scheduler's multiplexer, remembering the fake itself.
func adaptFake(c zellij.Client) multiplexer.Client {
	m := zellij.Adapt(c)
	if f, ok := c.(*zellij.Fake); ok {
		fakesBehindMu.Lock()
		fakesBehind[m] = f
		fakesBehindMu.Unlock()
	}
	return m
}

// fakeOf is the *zellij.Fake that s's multiplexer was adapted from.
func fakeOf(t *testing.T, s *Scheduler) *zellij.Fake {
	t.Helper()
	fakesBehindMu.Lock()
	defer fakesBehindMu.Unlock()
	f, ok := fakesBehind[s.Mux]
	if !ok {
		t.Fatalf("s.Mux is %T, which was not built from a *zellij.Fake by adaptFake", s.Mux)
	}
	return f
}

// world is one scheduler and the fake world it ticks against.
type world struct {
	t *testing.T
	S *Scheduler
	// Zellij is the zellij world's fake; nil in the herdr world.
	Zellij *zellij.Fake
	// Mux is the herdr world's neutral fake; nil in the zellij world.
	Mux    *multiplexer.Fake
	Beads  *beads.Fake
	Github *github.Fake
	Store  *store.Store
	// Runner is the scripted process.Runner every `git` call goes through
	// — a bare RecordingRunner by default, replaceable via worldConfig's
	// sibling on the Scheduler itself (w.S.Runner = ...).
	Runner *process.RecordingRunner
	Kill   *fakeKill
	clock  *worldClock
	// store is the clock the journal stamps with (see the header).
	storeClock *worldClock
}

// newWorld builds the fixture: a config (max_panes 2, a
// domain-pinned `agentic` fleet, a bound worker command, worktrees on under
// a tmp root, an unthrottled spawn ramp), a real Store over t.TempDir, and
// the three fakes.
func newWorld(t *testing.T, opts ...worldOption) *world {
	t.Helper()
	return buildWorld(t, false, opts)
}

// newHerdrWorld is newWorld over a grouped, multi-tab multiplexer.Fake: the
// home pane g1:p1 sits in workspace "Agentic" (group g1), PanesPerTab comes
// from the config, and a tab closes with its last pane. Headless removes the
// home pane (and with it tab g1:t1), leaving group g1 in place.
func newHerdrWorld(t *testing.T, opts ...worldOption) *world {
	t.Helper()
	return buildWorld(t, true, opts)
}

// buildWorld is the one builder behind newWorld and newHerdrWorld.
// worldMuxEndpoint is the multiplexer endpoint every world scheduler is bound to.
const worldMuxEndpoint = "session:world"

func buildWorld(t *testing.T, herdr bool, opts []worldOption) *world {
	t.Helper()
	tmp := t.TempDir()
	// A private HOME: the lifecycle and tier layers resolve under ~/.lotan,
	// never the developer's own.
	home := filepath.Join(tmp, "home")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatalf("make home: %v", err)
	}
	t.Setenv("HOME", home)
	repo := filepath.Join(tmp, "repo")
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("make repo root: %v", err)
	}
	cfg := config.DefaultConfig(repo)
	cfg.Zellij.MaxPanes = 2
	cfg.Selection.Domain = worldDomain
	cfg.Worker.Command = []string{"pi", "/build {bead}"}
	cfg.Worktree.Enabled = true
	cfg.Worktree.Root = filepath.Join(tmp, "wt")
	// Most rows are about the reconcile loop rather than the per-tick spawn
	// ramp, so the base fixture is unthrottled.
	cfg.Guardrails.MaxSpawnsPerTick = 10
	// The interval tracker commit is off in the shared fixture: it would shell
	// out to bd on any test that advances the clock. trackerphase_test.go opts in.
	cfg.Tracker.CommitIntervalSeconds = 0

	setup := worldSetup{cfg: &cfg}
	for _, opt := range opts {
		opt(&setup)
	}

	// Two clocks, two objects — see this file's own header.
	storeClock := &worldClock{now: worldNow}
	schedClock := &worldClock{now: worldNow}
	st := store.New(cfg, storeClock.at)
	var (
		zf     *zellij.Fake
		mf     *multiplexer.Fake
		mux    multiplexer.Client
		remove func(paneID string)
	)
	if herdr {
		mf = multiplexer.NewFake()
		mf.Shape = multiplexer.Layout{
			Grouped: true, WorkersPerTab: cfg.Multiplexer.PanesPerTab, TabsCloseWithLastWorker: true,
			TypesLaunchIntoShell: true,
		}
		mf.PutGroup(multiplexer.GroupInfo{Group: "g1", Name: worldHomeTabName, Position: 1})
		if setup.headless {
			mf.RemovePane("g1:p1") // takes tab g1:t1 with it; group g1 stays
		}
		mux, remove = mf, mf.SignalExit
	} else {
		zf = zellij.NewFake()
		if setup.headless {
			zf.CloseTab(worldHomeTabID) // takes the home pane with it
		}
		mux, remove = zellij.Adapt(zf), zf.RemovePane
	}
	kill := &fakeKill{remove: remove}
	runner := &process.RecordingRunner{}
	gh := github.NewFake()
	s := New(Options{
		Config: cfg,
		Mux:    mux,
		Beads:  beads.NewFake(),
		Github: gh,
		Store:  st,
		Runner: runner,
		// Zellij ignores it; herdr worlds bind adoption proof to it.
		MuxEndpoint: worldMuxEndpoint,
		Clock:       schedClock.at,
		// No suite may really sleep through a settle gap.
		Sleep:       func(float64) {},
		OpenProcess: terminate.KillGroupOpener(kill.kill, kill.getpgid),
		// fakeKill models the wrapper; the tie is proven in release_tie_test.go.
		Tied: func(int64, string) bool { return true },
	})
	return &world{
		t: t, S: s, Zellij: zf, Mux: mf,
		Beads:  s.Beads.(*beads.Fake),
		Github: gh,
		Store:  st, Runner: runner, Kill: kill, clock: schedClock, storeClock: storeClock,
	}
}

// tick is an anchored tick with no spawn budget. It FAILS the test on
// error, which is what every row that is not about an error assumes.
func (w *world) tick() TickReport {
	w.t.Helper()
	return w.tickAs(nil, nil)
}

// tickAs is tick with a FleetContext and/or a spawn budget. Fails the test on error.
func (w *world) tickAs(context *FleetContext, spawnBudget *int) TickReport {
	w.t.Helper()
	report, err := w.S.Tick(context, spawnBudget)
	if err != nil {
		w.t.Fatalf("tick: %v", err)
	}
	return report
}

// tickErr is the same tick with the error returned — for the rows that are
// ABOUT the refusal (a scheduler started outside zellij, say).
func (w *world) tickErr(context *FleetContext, spawnBudget *int) (TickReport, error) {
	w.t.Helper()
	return w.S.Tick(context, spawnBudget)
}

// advance moves the SCHEDULER's clock forward, leaving the store's where it
// was — how "this pane has been silent for ten minutes" is expressed.
func (w *world) advance(d time.Duration) { w.clock.now = w.clock.now.Add(d) }

// advanceBoth moves the store's clock too, so a stamp the tick journals
// (the refresh fetch clock) lands at the time the scheduler sees.
func (w *world) advanceBoth(d time.Duration) {
	w.clock.now = w.clock.now.Add(d)
	w.storeClock.now = w.storeClock.now.Add(d)
}

// workerPanes are the panes in the slaves tab that are not its console.
//
// Matched on the UNDECORATED tab name rather than by enumerating which
// markers the tab might be carrying: the combinations are a powerset, and a
// helper that forgets one silently reports "no worker panes" instead of
// failing.
func (w *world) workerPanes(slavesTab string) []zellij.PaneInfo {
	known := naming.DefaultMarkers.Known()
	target := naming.StripMarkers(slavesTab, known)
	var found *zellij.TabInfo
	for _, tab := range w.Zellij.Tabs {
		if naming.StripMarkers(tab.Name, known) == target {
			copied := tab
			found = &copied
			break
		}
	}
	if found == nil {
		return nil
	}
	var panes []zellij.PaneInfo
	for _, pane := range w.Zellij.Panes {
		if pane.TabID == found.TabID && pane.Title != ConsolePaneName {
			panes = append(panes, pane)
		}
	}
	return panes
}

// paneTitles is workerPanes' titles, joined — the shape most
// assertions want ("is tevel-c3 in there, and tevel-a1 not").
func (w *world) paneTitles(slavesTab string) string {
	titles := make([]string, 0, 4)
	for _, pane := range w.workerPanes(slavesTab) {
		titles = append(titles, pane.Title)
	}
	return strings.Join(titles, " ")
}

// run is the folded state of one run, failing the test if it cannot be
// read.
func (w *world) run(runID string) model.RunState {
	w.t.Helper()
	run, err := w.Store.LoadRun(runID)
	if err != nil {
		w.t.Fatalf("load run %s: %v", runID, err)
	}
	return run
}

// journal is every event recorded against one run.
func (w *world) journal(runID string) []events.Event {
	w.t.Helper()
	return readJournal(w.t, w.S, runID)
}

// record writes one event into a run's journal, failing the test on error.
func (w *world) record(runID, event string, data map[string]any, actor string) {
	w.t.Helper()
	if _, err := w.Store.Record(runID, event, data, actor); err != nil {
		w.t.Fatalf("record %s on %s: %v", event, runID, err)
	}
}

// registerWrapper tells the FakeKill that pid is the live wrapper behind
// pane — so signalling it takes the pane with it, the way
// `--close-on-exit` does.
func (w *world) registerWrapper(pid int, paneID string) {
	w.Kill.register(pid, paneID)
}

// terminated is the pids the tick actually signalled, in order.
func (w *world) terminated() []int { return w.Kill.terminated }

// setPgid makes pid report pgid as its process group — a wrapper that does
// NOT lead its own group when pgid != pid.
func (w *world) setPgid(pid, pgid int) {
	if w.Kill.pgids == nil {
		w.Kill.pgids = map[int]int{}
	}
	w.Kill.pgids[pid] = pgid
}

// groupsSignalled is the group leaders whose process group the tick
// signalled (kill(-leader)), in order.
func (w *world) groupsSignalled() []int { return w.Kill.groups }

// -- doubles ---------------------------------------------------------------

// fakeKill is os.kill, modelling a `--close-on-exit` pane: the signal takes
// the pane.
//
// Behaviour, not calls — the same rule zellij.Fake follows. A REGISTERED
// pid is a live wrapper whose pane vanishes when it is signalled, so a test
// asserts "the pane is gone from the next snapshot" rather than "kill was
// called". An UNREGISTERED pid answers ESRCH, exactly as the real call does
// for a pid nothing holds — which is the legacy pane every suite that never
// registers one models without saying so, and which sends closeRunPane down
// its ClosePane fallback.
//
// Process groups: a registered pid leads its own group unless setPgid says
// otherwise, and getpgid of an unregistered pid answers ESRCH. kill(-leader)
// signals that leader's group: for a registered leader it records the
// leader in groups, takes the pane, and forgets the pid (the leader died
// with its group, so a later kill(leader) is ESRCH); for an unregistered one
// it answers ESRCH. A positive pid behaves exactly as above.
type fakeKill struct {
	remove     func(paneID string)
	panes      map[int]string
	pgids      map[int]int
	terminated []int
	groups     []int
}

func (k *fakeKill) register(pid int, paneID string) {
	if k.panes == nil {
		k.panes = map[int]string{}
	}
	k.panes[pid] = paneID
}

func (k *fakeKill) getpgid(pid int) (int, error) {
	if _, ok := k.panes[pid]; !ok {
		return 0, syscall.ESRCH
	}
	if pgid, ok := k.pgids[pid]; ok {
		return pgid, nil
	}
	return pid, nil
}

func (k *fakeKill) kill(pid int, sig syscall.Signal) error {
	if sig == 0 {
		// kill(pid, 0) is the liveness probe: it signals nothing.
		if _, ok := k.panes[pid]; !ok {
			return syscall.ESRCH
		}
		return nil
	}
	if pid < 0 {
		leader := -pid
		paneID, ok := k.panes[leader]
		if !ok {
			return syscall.ESRCH
		}
		k.groups = append(k.groups, leader)
		k.remove(paneID)
		delete(k.panes, leader)
		return nil
	}
	paneID, ok := k.panes[pid]
	if !ok {
		return syscall.ESRCH
	}
	k.terminated = append(k.terminated, pid)
	k.remove(paneID)
	return nil
}

// drainBead builds one `bd ready` record that carries no admission label: in
// drains mode a bead is admitted by a drain entry (w.drain, w.ready), never by
// a label.
func drainBead(id, title string, opts ...beads.BeadOption) beads.Record {
	return beads.Bead(id, title, append([]beads.BeadOption{beads.WithLabels([]any{})}, opts...)...)
}

// domainBead builds one `bd ready` record carrying the `auto` opt-in label
// plus the `domain:<value>` pair the domain-scoped whole-tick suites need.
func domainBead(id, title, domain string, opts ...beads.BeadOption) beads.Record {
	labels := []any{"auto"}
	if domain != "" {
		labels = append(labels, "domain:"+domain)
	}
	return beads.Bead(id, title, append([]beads.BeadOption{beads.WithLabels(labels)}, opts...)...)
}

// muxTab renders a zellij fake's integer tab id as the scheduler's TabID —
// the decimal string the zellij adapter uses.
func muxTab(id int64) multiplexer.TabID {
	return multiplexer.TabID(strconv.FormatInt(id, 10))
}
