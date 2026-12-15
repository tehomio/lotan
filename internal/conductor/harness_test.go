// THE CONDUCTOR TEST WORLD: the fake session, the bound Seams, and the
// helpers every suite in this package builds on — as one reusable harness.
//
// SURFACE CONTRACT. This file is FROZEN once the package lands. Later suite
// arms extend it BY COMPOSITION — their own helper files wrapping buildWorld —
// never by editing this one, so everything here is documented and deliberately
// small:
//
//   - newTestConfig(t, repo) — the config fixture, with NO selection.domain
//     pin (see its own comment for why that matters here and nowhere else).
//   - buildWorld(t, cfg, opts...) *world — the world and the Seams bound to
//     it. Options: worldAttached, worldPlatform, worldCgroupRoot,
//     worldFleetSetup, worldZellij, worldSchedulerFails, worldCompactorFails.
//   - w.rec — everything the conductor said, and to which stream.
//   - w.fleets — every fleetStub MakeScheduler handed out, in order.
//   - w.scopeMemories — the scopeMemory argument each MakeScheduler call
//     received, in order.
//   - w.compactors — domain -> every fakeCompactor MakeCompactor built for it
//     (each counts its AfterTick ticks and AlertHumanGated alerts).
//   - w.compactorAttempts — every domain MakeCompactor was CALLED for, built
//     or refused, in order.
//   - w.failing — mutate to make a domain's tick throw. Live for the whole
//     run: the stub holds this very map, so mutating it AFTER the fleet is
//     built — which is when every episode row wants to — still takes effect.
//   - w.fingerprint — the source fingerprint the NEXT scheduler is stamped with.
//   - w.advance(d) — move the scheduler's clock (NOT the store's).
//   - registerFleet / schedulerEvents / workerPanes / allWorkerPanes /
//     finishRun / finishReported
//
// NO TEST IN THIS PACKAGE MAY CALL t.Parallel(). telemetrytest.Install swaps
// the process-global telemetry.Current for the duration of a test (restoring it
// on cleanup), and scheduler.SharedLive caches one Live per Providers, so
// parallel tests would observe each other's providers and gauges; separately,
// startup_test.go calls t.Chdir, which Go refuses in a parallel test. That is
// a property of the package rather than of any one row, so it is stated here
// once instead of being rediscovered once per arm.
//
// WHERE fleetStub SITS, and why. Two shapes are wanted across this suite: a
// tick that really reconciles (the rotation, fairness and ceiling rows are only
// honest if the panes, journals and board actually move), and a tick whose
// report is dictated (the rows about what the conductor DOES with a report —
// rendering, fan-out, compaction, budget accounting — want a report without
// building a board that produces it). fleetStub is the delegating shape BY
// DEFAULT: it holds a real *scheduler.Scheduler over this world's fakes and
// forwards every Tick to it, which lets a test fail or replace a tick without
// reimplementing the scheduler. The dictated shape is the same stub with its
// `canned` hook set — one field, checked first, replacing the delegation
// wholesale. A suite reaches it either through worldFleetSetup (canned from the
// very first tick) or by assigning w.fleets[0].canned mid-run. Nothing
// downstream needs a second Fleet implementation, and nothing downstream needs
// to reopen this file to get one.
//
// Several helpers below have no caller until a later arm lands. That is
// intended and must not be tidied away: this file is the contract those arms
// are specified against, and an unused FUNCTION is legal Go.
package conductor

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/compact"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/limits"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/zellij"
)

// The seeded session zellij.NewFake builds, named so an assertion reads in
// terms of the fixture.
const (
	harnessHomeTabID = int64(2)
	// harnessSlavesSuffix is the "-slaves" tab-name suffix the worker-pane
	// helper matches on literally. Kept as a literal because the helper takes
	// no config, and the suffix is the fixture's, not the world's.
	harnessSlavesSuffix = "-slaves"
)

// harnessNow is the instant both clocks start at.
var harnessNow = time.Date(2026, 7, 28, 12, 0, 0, 0, time.UTC)

// harnessClock is a settable clock: it stands still until a test moves it,
// which is how "this pane has been silent for ten minutes" is expressed.
type harnessClock struct{ now time.Time }

func (c *harnessClock) at() time.Time { return c.now }

// newTestConfig is the shared test config. It leaves Selection untouched:
// config.DefaultSelection already carries no selection.domain pin.
func newTestConfig(t *testing.T, repo string) config.Config {
	t.Helper()
	if err := os.MkdirAll(repo, 0o755); err != nil {
		t.Fatalf("make repo root %s: %v", repo, err)
	}
	cfg := config.DefaultConfig(repo)
	cfg.StateDir = filepath.Join(repo, ".scheduler")
	cfg.Zellij.MaxPanes = 2
	cfg.Worker.Command = []string{"pi", "/build {bead}"}
	cfg.Worktree.Enabled = true
	cfg.Worktree.Root = filepath.Join(filepath.Dir(repo), "wt")
	// Most rows are about the rotation rather than the per-tick spawn ramp,
	// so the base fixture is unthrottled.
	cfg.Guardrails.MaxSpawnsPerTick = 10
	return cfg
}

// testFleet is the name the one fleet is registered under in every row: the
// conductor serves the registration named for the resolved single-fleet
// identity, which for the fixture config is this binary's own name. testTab is
// the tab base it registers with, and testSlaves the slaves tab it spawns in.
//
// The fixture config is the plain default one, whose selection is still the
// legacy label match — which reads a bead's `domain:<fleet name>` label — so
// the rows that spawn label their beads with testFleet (cycleBead). What is
// under test is the conductor, not admission.
const (
	testFleet  = config.FleetRegistryName
	testTab    = "Shachar"
	testSlaves = testTab + "-slaves"
)

// registerTestFleet writes the one fleet's registration under its own name.
func registerTestFleet(t *testing.T, cfg config.Config, pane *string, source string) fleets.Registration {
	t.Helper()
	return registerFleet(t, cfg, testFleet, testTab, pane, source)
}

// printedDoc is one call to the emit seam: the JSON payload, the text, and
// which of the two the caller asked for.
type printedDoc struct {
	payload any
	text    string
	asJSON  bool
}

// recorder is everything the conductor said, and to which stream.
type recorder struct {
	printed []printedDoc
	notes   []string
	slept   []float64
	reports []scheduler.TickReport
	// hooks is called on every sleep, in order; a test uses it to change the
	// world between services the way the passage of time would.
	hooks []func()
}

func (r *recorder) emit(payload any, text string, asJSON bool) {
	r.printed = append(r.printed, printedDoc{payload: payload, text: text, asJSON: asJSON})
}

func (r *recorder) notify(message string) { r.notes = append(r.notes, message) }

func (r *recorder) sleep(seconds float64) {
	r.slept = append(r.slept, seconds)
	if len(r.hooks) > 0 {
		hook := r.hooks[0]
		r.hooks = r.hooks[1:]
		hook()
	}
}

func (r *recorder) render(report scheduler.TickReport, _ bool) string {
	r.reports = append(r.reports, report)
	return "report:" + fleetLabel(report)
}

// fleetLabel names the fleet a report was ticked for. The single fleet stamps
// no domain on its report, so tests tell fleets apart by the tab the report was
// ticked in, which the registration names (the lower-cased testTab is testFleet).
func fleetLabel(report scheduler.TickReport) string {
	return strings.ToLower(report.HomeTab)
}

// domainsServed is the order domains were printed in, derived from the text
// render stamped rather than from the reports slice: a report the conductor
// built but never printed is exactly the bug this reads around.
func (r *recorder) domainsServed() []string {
	served := make([]string, 0, len(r.printed))
	for _, doc := range r.printed {
		served = append(served, strings.TrimPrefix(doc.text, "report:"))
	}
	return served
}

// fakeCompactor is a supervisor-pane reset that only records that it was
// asked to act.
type fakeCompactor struct {
	homePaneID string
	domain     string
	ticks      int
	alerts     int
}

func (f *fakeCompactor) AfterTick(_ *scheduler.TickReport) *compact.Outcome {
	f.ticks++
	return nil
}

// AlertHumanGated records that the home-pane alert was asked for and, like
// AfterTick, does nothing.
func (f *fakeCompactor) AlertHumanGated(_ *scheduler.TickReport) *compact.AlertOutcome {
	f.alerts++
	return nil
}

// fleetTick is one call to fleetStub.Tick, recorded in order.
type fleetTick struct {
	domain      string
	spawnBudget *int
}

// fleetStub is the Fleet the world hands out — see this file's header for the
// delegate-versus-canned split it embodies.
type fleetStub struct {
	sched *scheduler.Scheduler
	// failing is shared with world.failing: a domain named in it makes Tick
	// return an error instead of reconciling.
	failing map[string]bool
	// canned, when non-nil, REPLACES the delegation entirely — the dictated
	// shape. Checked after `failing`, so a test can still make a canned
	// fleet's domain throw.
	canned func(context *scheduler.FleetContext, spawnBudget *int) (scheduler.TickReport, error)
	// ticks records every Tick, in order, whichever shape served it.
	ticks []fleetTick
}

func (f *fleetStub) Tick(context *scheduler.FleetContext, spawnBudget *int) (scheduler.TickReport, error) {
	domain := ""
	if context != nil {
		domain = context.Domain
	}
	f.ticks = append(f.ticks, fleetTick{domain: domain, spawnBudget: spawnBudget})
	if context != nil && f.failing[context.Domain] {
		return scheduler.TickReport{}, fmt.Errorf("%s tick exploded", context.Domain)
	}
	if f.canned != nil {
		return f.canned(context, spawnBudget)
	}
	return f.sched.Tick(context, spawnBudget)
}

func (f *fleetStub) Snapshot() (multiplexer.Snapshot, error) { return f.sched.Mux.Snapshot() }

// world is the fake session, the store over it, and the Seams bound to both.
type world struct {
	t      *testing.T
	config config.Config
	store  *store.Store
	zellij *zellij.Fake
	beads  *beads.Fake
	github *github.Fake
	rec    *recorder
	seams  Seams
	// compactors is domain -> every fakeCompactor MakeCompactor built for it,
	// in order. A rebuild appends rather than replaces, so a test can see
	// that a re-attached fleet got a NEW compactor.
	compactors map[string][]*fakeCompactor
	// compactorAttempts is every domain MakeCompactor was CALLED for, in
	// order, whether the build succeeded or worldCompactorFails refused it.
	// The refusal rows read this, having no built compactor to read.
	compactorAttempts []string
	// fleets is every fleetStub MakeScheduler handed out, in order. A
	// conductor builds exactly one per conduct-start.
	fleets []*fleetStub
	// scopeMemories is the scopeMemory argument each MakeScheduler call
	// received, in order — nil included. What proves ConductStart bound one,
	// rather than merely accepting the parameter.
	scopeMemories []scheduler.ScopeMemoryFunc
	// failing is the set of domains whose tick throws. Mutated by a test.
	failing map[string]bool
	// fingerprint is the source fingerprint the NEXT scheduler this world
	// builds is stamped with. Mutable so a reload row can change versions
	// between conduct-starts.
	fingerprint string

	schedClock *harnessClock
}

// worldSetup is what a worldOption may adjust before the world is wired.
type worldSetup struct {
	headless     bool
	platform     limits.Platform
	cgroupRoot   string
	fleetSetup   func(*fleetStub)
	zellijWrap   func(zellij.Client) zellij.Client
	schedulerErr error
	compactorErr map[string]error
	mux          multiplexer.Client
}

type worldOption func(*worldSetup)

// worldMux builds the world's scheduler over m instead of the zellij fake
// (w.zellij is still built and seeded, but nothing ticks it).
func worldMux(m multiplexer.Client) worldOption { return func(s *worldSetup) { s.mux = m } }

// worldAttached leaves the home tab open: somebody IS attached to this
// session. The default is the opposite — see buildWorld.
func worldAttached() worldOption {
	return func(s *worldSetup) { s.headless = false }
}

// worldPlatform injects the limits.Platform the fleet slice is imposed
// through.
func worldPlatform(p limits.Platform) worldOption {
	return func(s *worldSetup) { s.platform = p }
}

// worldCgroupRoot points the conductor's cgroup reads at a fake tree under a
// tmpdir instead of the real /sys/fs/cgroup — Seams.CgroupRoot, the
// injection point startup.go's cgroupRoot() documents.
func worldCgroupRoot(root string) worldOption {
	return func(s *worldSetup) { s.cgroupRoot = root }
}

// worldZellij decorates the zellij client the world's scheduler is built over,
// leaving w.zellij as the *zellij.Fake a test seeds the session through.
//
// It exists for the one capability the fake deliberately does not have: a
// client that REFUSES. zellij.Fake's RequireInside never refuses and its
// HomePaneID always answers, which is right for a fake session and useless for
// the property this package exists to establish — that a conductor never
// consults the environment for a pane. A downstream arm wraps the client in its
// own refusing decorator, in its own file, and any consultation of either
// method becomes a loud failure instead of a silent success.
//
// A DECORATOR rather than a plain client, because the wrapper has to be built
// over THIS world's fake: handing buildWorld a foreign client would leave
// w.zellij seeding a session nothing ticks, and re-deriving buildWorld to get
// one would lose w.fleets recording, the fingerprint stamping, the sleep stub
// and the two clocks. The wrap is applied once; the result is what
// scheduler.New — and therefore fleetStub.Snapshot — sees.
func worldZellij(wrap func(zellij.Client) zellij.Client) worldOption {
	return func(s *worldSetup) { s.zellijWrap = wrap }
}

// worldSchedulerFails makes MakeScheduler return err instead of a fleet.
// No stub is recorded because none
// was handed out: the caller asserts the error propagates out of conduct-start,
// which is the whole of what a conductor can do when it cannot build the one
// scheduler it serves every fleet through.
func worldSchedulerFails(err error) worldOption {
	return func(s *worldSetup) { s.schedulerErr = err }
}

// worldCompactorFails makes MakeCompactor refuse for ONE domain — the pane
// going between the snapshot and the build — while every other domain keeps
// building and recording normally.
//
// An option rather than "reassign w.seams.MakeCompactor", because a
// replacement seam loses w.compactors, which is exactly the bookkeeping a row
// about serving a fleet WITHOUT a compactor needs: that none was built for the
// refused domain and that the other fleet's still was. The refused attempt is
// recorded in w.compactorAttempts, so "it was asked, and it said no" is
// assertable rather than inferred from the absence of a build.
func worldCompactorFails(domain string, err error) worldOption {
	return func(s *worldSetup) {
		if s.compactorErr == nil {
			s.compactorErr = map[string]error{}
		}
		s.compactorErr[domain] = err
	}
}

// worldFleetSetup runs against every fleetStub as it is built, before the
// conductor sees it — the hook that turns the default delegating stub into a
// canned one from its very first tick.
func worldFleetSetup(fn func(*fleetStub)) worldOption {
	return func(s *worldSetup) { s.fleetSetup = fn }
}

// buildWorld wires the world and the Seams over it.
//
// HEADLESS BY DEFAULT: the home tab is closed, taking the home pane with it,
// so nobody is attached to this session. That is the deployment this module
// exists for, and defaulting to it means a regression that quietly re-anchors
// the conductor to a pane fails loudly instead of passing in a suite that
// always had one.
func buildWorld(t *testing.T, cfg config.Config, opts ...worldOption) *world {
	t.Helper()
	setup := worldSetup{headless: true}
	for _, opt := range opts {
		opt(&setup)
	}

	// Two clocks, two objects, exactly as conftest's store_clock is separate
	// from the scheduler's own: "this pane has been silent for an hour" is
	// expressed by advancing the SCHEDULER's clock while leaving the store's
	// where the worker's last record landed.
	storeClock := &harnessClock{now: harnessNow}
	schedClock := &harnessClock{now: harnessNow}

	zf := zellij.NewFake()
	if setup.headless {
		zf.CloseTab(harnessHomeTabID) // takes the home pane with it
	}
	// The client the SCHEDULER is built over: the fake itself unless a row
	// wrapped it. w.zellij stays the fake either way — a session is SEEDED
	// through the fake and OBSERVED through the client.
	client := zellij.Client(zf)
	if setup.zellijWrap != nil {
		client = setup.zellijWrap(client)
	}
	w := &world{
		t:          t,
		config:     cfg,
		store:      store.New(cfg, storeClock.at),
		zellij:     zf,
		beads:      beads.NewFake(),
		github:     github.NewFake(),
		rec:        &recorder{},
		compactors: map[string][]*fakeCompactor{},
		failing:    map[string]bool{},
		schedClock: schedClock,
	}

	w.seams = Seams{
		MakeScheduler: func(
			c config.Config,
			memoryProbe func() *pressure.Snapshot,
			scopeMemory scheduler.ScopeMemoryFunc,
		) (Fleet, error) {
			w.scopeMemories = append(w.scopeMemories, scopeMemory)
			if setup.schedulerErr != nil {
				return nil, setup.schedulerErr
			}
			mux := multiplexer.Client(zellij.Adapt(client))
			if setup.mux != nil {
				mux = setup.mux
			}
			s := scheduler.New(scheduler.Options{
				Config: c,
				Mux:    mux,
				Beads:  w.beads,
				Github: w.github,
				Store:  w.store,
				Runner: &process.RecordingRunner{},
				Clock:  schedClock.at,
				// No row may really sleep through a settle gap.
				Sleep:       func(float64) {},
				MemoryProbe: memoryProbe,
				ScopeMemory: scopeMemory,
			})
			s.SourceFingerprint = w.fingerprint
			stub := &fleetStub{sched: s, failing: w.failing}
			if setup.fleetSetup != nil {
				setup.fleetSetup(stub)
			}
			w.fleets = append(w.fleets, stub)
			return stub, nil
		},
		MakeCompactor: func(_ config.Config, _ *store.Store, homePaneID, owns string) (Compactor, error) {
			// The single fleet owns every run and is handed no ownership
			// domain, so the world books its compactor under its registration's
			// name, testFleet.
			domain := owns
			if domain == "" {
				domain = testFleet
			}
			w.compactorAttempts = append(w.compactorAttempts, domain)
			if err, refused := setup.compactorErr[domain]; refused {
				return nil, err
			}
			built := &fakeCompactor{homePaneID: homePaneID, domain: domain}
			w.compactors[domain] = append(w.compactors[domain], built)
			return built, nil
		},
		Render:     w.rec.render,
		Emit:       w.rec.emit,
		Sleep:      w.rec.sleep,
		Notify:     w.rec.notify,
		Platform:   setup.platform,
		CgroupRoot: setup.cgroupRoot,
	}
	return w
}

// registerFleet writes one registration through the real registry.
func registerFleet(t *testing.T, cfg config.Config, domain, tabBase string, pane *string, source string) fleets.Registration {
	t.Helper()
	now := events.FormatTS(events.Utcnow())
	registered, err := fleets.Register(cfg.StateDir, fleets.Registration{
		Domain:       domain,
		TabBase:      tabBase,
		HomePaneID:   pane,
		Source:       source,
		RegisteredAt: now,
		UpdatedAt:    now,
	})
	if err != nil {
		t.Fatalf("register fleet %s: %v", domain, err)
	}
	return registered
}

// schedulerEvents is the data of every record of one event name on the
// scheduler's own journal.
func schedulerEvents(t *testing.T, st *store.Store, name string) []map[string]any {
	t.Helper()
	records, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("read scheduler journal: %v", err)
	}
	var found []map[string]any
	for _, record := range records {
		if record.Event == name {
			found = append(found, record.Data)
		}
	}
	return found
}

// workerPanes are the panes in one named tab that are not its console.
func workerPanes(z *zellij.Fake, tabName string) []zellij.PaneInfo {
	var tabID int64
	var seen bool
	for _, tab := range z.Tabs {
		if tab.Name == tabName {
			tabID, seen = tab.TabID, true
			break
		}
	}
	if !seen {
		return nil
	}
	var panes []zellij.PaneInfo
	for _, pane := range z.Panes {
		if pane.TabID == tabID && pane.Title != scheduler.ConsolePaneName {
			panes = append(panes, pane)
		}
	}
	return panes
}

// allWorkerPanes are the worker panes of EVERY fleet's slaves tab — what a
// conductor row asserting a fleet-wide ceiling counts.
func allWorkerPanes(z *zellij.Fake) []zellij.PaneInfo {
	var panes []zellij.PaneInfo
	for _, pane := range z.Panes {
		if strings.HasSuffix(pane.TabName, harnessSlavesSuffix) && pane.Title != scheduler.ConsolePaneName {
			panes = append(panes, pane)
		}
	}
	return panes
}

// finishRun is a run completing: the bead closes in the tracker, and nothing
// is journalled.
//
// Deliberately the UN-REPORTED completion, because that is the common one.
// worker.completed is written only by the `done` subcommand, which the agent
// in the pane has to volunteer and nothing enforces — this machine's own
// journals put it at under a quarter of real completions, trending down. The
// scheduler learns a run is finished by asking bd inside its own tick, so the
// pre-tick board a conductor reads shows the run neither closed nor reapable.
// Any behaviour that only works when a pane reported is a behaviour that
// mostly does not work.
func finishRun(w *world, beadID string) {
	w.beads.WorkerCloses(beadID)
	kept := make([]beads.Record, 0, len(w.beads.ReadyBeads))
	for _, record := range w.beads.ReadyBeads {
		if record.ID != beadID {
			kept = append(kept, record)
		}
	}
	w.beads.ReadyBeads = kept
}
