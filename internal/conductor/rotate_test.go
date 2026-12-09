// The rotation, driven end to end: the one-fleet service, the foreign
// registration reap, liveness and cadence rows, plus the wiring rows
// this arm owes for the seams the packages before it left dangling.
//
// NO TEST IN THIS FILE MAY CALL t.Parallel(): the package swaps the
// process-global telemetry.Current and startup_test.go calls t.Chdir. See
// harness_test.go's header.
//
// Everything here reuses the frozen harness (buildWorld and its options,
// registerFleet, schedulerEvents, workerPanes, allWorkerPanes, finishRun,
// finishReported, refusingZellij's shape) rather than re-deriving any of it.
// The helpers this file adds for itself are cycle-prefixed.
package conductor

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/limits"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/zellij"
)

// cycleReady explicitly admits the offered records as single-bead drains.
func cycleReady(t *testing.T, cfg *config.Config, w *world, records ...beads.Record) {
	t.Helper()
	cfg.Selection.Mode = config.SelectionModeDrains
	w.config.Selection.Mode = config.SelectionModeDrains
	w.beads.ReadyBeads = records
	for _, r := range records {
		_, err := w.store.Record(config.SchedulerRunID, events.FocusSet, map[string]any{
			"epic": r.ID, "set_by": "test", events.FocusSetModeKey: events.FocusSetModeAdd,
			events.FocusSetDrainKindKey: events.FocusSetDrainKindBead,
		}, events.ActorHuman)
		if err != nil {
			t.Fatalf("set drain %s: %v", r.ID, err)
		}
	}
}

// cycleHomePane is conftest's HOME_PANE — the pane zellij.NewFake seeds the
// session with, spelled through TerminalPanePrefix for the reason that
// constant's own doc comment gives.
var cycleHomePane = zellij.TerminalPanePrefix + "7"

// cycleRepo is a fresh repo root and the config fixture over it.
func cycleRepo(t *testing.T) config.Config {
	t.Helper()
	return newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
}

// cycleBead is one `bd ready` record the one fleet selects: the fixture's
// selection reads a bead's `domain:<fleet name>` label (see testFleet).
func cycleBead(id string) beads.Record {
	return beads.Bead(id, "Do a thing", beads.WithLabels([]any{"auto", "domain:" + testFleet}))
}

// cycleInertPlatform is fake_platform()'s Go spelling: a RecordingRunner with
// nothing registered, so `systemctl --user show -p ControlGroup` answers empty
// and the slice resolves to nothing.
//
// Run must be non-nil or [New] replaces the whole Platform with the real one,
// which would reach the host's systemd from a unit test.
func cycleInertPlatform() worldOption {
	return worldPlatform(limits.Platform{Run: &process.RecordingRunner{}})
}

// cycleDerivedCeiling turns the fixture into one whose ceiling comes off the
// slice: floor(fleetHigh / paneHigh).
func cycleDerivedCeiling(cfg config.Config, paneHigh, fleetHigh string) config.Config {
	cfg.Worker.Limits.Cgroup = true
	cfg.Worker.Limits.MemoryHigh = paneHigh
	cfg.Fleet.MemoryHigh = fleetHigh
	return cfg
}

// cycleConductor is the Conductor a row drives directly, already past
// conduct-start so c.fleet is built.
func cycleConductor(t *testing.T, w *world) *Conductor {
	t.Helper()
	c := New(w.config, w.store, w.seams, false, false)
	if err := c.ConductStart(); err != nil {
		t.Fatalf("ConductStart: %v", err)
	}
	return c
}

// cycleRotate runs one un-paced rotation and fails the test on the
// process-level fail-fast, which no row in this file provokes.
func cycleRotate(t *testing.T, c *Conductor) {
	t.Helper()
	if err := c.Rotate(nil, 0); err != nil {
		t.Fatalf("Rotate: %v", err)
	}
}

// cycleBudgets is the spawn budget each Tick of the world's one fleet was
// handed, in order, paired with the registration name it was handed for.
//
// Reads fleetStub.ticks rather than anything the conductor exposes: the budget
// is the value the ceiling's whole policy arrives at the scheduler through,
// and the only honest observation of it is what the fleet was actually called
// with.
func cycleBudgets(t *testing.T, w *world) []string {
	t.Helper()
	if len(w.fleets) != 1 {
		t.Fatalf("fleets built = %d, want exactly 1", len(w.fleets))
	}
	out := make([]string, 0, len(w.fleets[0].ticks))
	for _, tick := range w.fleets[0].ticks {
		if tick.spawnBudget == nil {
			out = append(out, tick.domain+"=nil")
			continue
		}
		out = append(out, tick.domain+"="+itoa(*tick.spawnBudget))
	}
	return out
}

// itoa keeps cycleBudgets' rendering to one line without pulling strconv into
// every row's imports.
func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	sign := ""
	if n < 0 {
		sign, n = "-", -n
	}
	var digits []byte
	for n > 0 {
		digits = append([]byte{byte('0' + n%10)}, digits...)
		n /= 10
	}
	return sign + string(digits)
}

// cycleRefusingZellij is refusingZellij's worked example applied to this file's
// Acceptance-1 row: the environment must never be consulted for a pane.
//
// It calls t.Errorf rather than returning an error, because an error here is
// SWALLOWED — a tick that fails costs its own episode and the rotation
// carries on, so a refusal expressed as an error would leave the row green with
// nothing reconciled.
type cycleRefusingZellij struct {
	zellij.Client
	t *testing.T
}

func (z cycleRefusingZellij) RequireInside() error {
	z.t.Errorf("the conductor must not reach for the environment's pane (RequireInside)")
	return nil
}

func (z cycleRefusingZellij) HomePaneID() (string, error) {
	z.t.Errorf("the conductor must not reach for the environment's pane (HomePaneID)")
	return "", nil
}

// -- the rotation ------------------------------------------------------------

// TestCycleOneRotationServesTheFleetWithNoHomePane: one fleet, one process,
// nobody attached.
//
// The slaves tab is created and the fleet spawns, in a session whose home pane
// does not exist — and the environment is never consulted for one, which is the
// coupling the conductor exists to have removed. The mutant it kills is a
// Rotate that serves nothing, or one that anchors to a pane.
func TestCycleOneRotationServesTheFleetWithNoHomePane(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldZellij(func(c zellij.Client) zellij.Client {
		return cycleRefusingZellij{Client: c, t: t}
	}))
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	cycleReady(t, &cfg, w, []beads.Record{cycleBead("tevel-a1"), cycleBead("tevel-a2")}...)

	c := cycleConductor(t, w)
	cycleRotate(t, c)

	if c.ExitCode() != 0 {
		t.Errorf("exit code = %d, want 0", c.ExitCode())
	}
	if _, ok := w.zellij.TabNamed(testSlaves); !ok {
		t.Errorf("no %q tab", testSlaves)
	}
	if got := w.beads.Claimed; len(got) != 2 || got[0] != "tevel-a1" || got[1] != "tevel-a2" {
		t.Errorf("claimed = %v, want [tevel-a1 tevel-a2]", got)
	}
	// One document per service, on the conductor's own stdout.
	if got := w.rec.domainsServed(); len(got) != 1 || got[0] != testFleet {
		t.Errorf("domains served = %v, want [%s]", got, testFleet)
	}
	// ...and the same one, fanned out for whoever is following the fleet.
	raw, err := os.ReadFile(ReportsStreamPath(cfg.StateDir, testFleet))
	if err != nil {
		t.Fatalf("read the stream: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) != 1 {
		t.Fatalf("stream has %d lines, want 1", len(lines))
	}
	if !strings.Contains(lines[0], `"domain":"`+testFleet+`"`) {
		t.Errorf("stream line does not name the fleet: %s", lines[0])
	}
}

// TestCycleTheSpawnAllowanceIsMaxSpawnsPerTick: max_spawns_per_tick is the
// per-service ramp, so a budget of one starts one pane however many beads are
// ready.
//
// The mutant it kills is an allowance that is never applied (or applied once
// per bead).
func TestCycleTheSpawnAllowanceIsMaxSpawnsPerTick(t *testing.T) {
	cfg := cycleRepo(t)
	cfg.Guardrails.MaxSpawnsPerTick = 1
	cfg.Zellij.MaxPanes = 4
	// A derived ceiling below max_panes is what routes the service through
	// budget() and makes the allowance observable.
	cfg = cycleDerivedCeiling(cfg, "2G", "6G") // ceiling 3
	w := buildWorld(t, cfg, cycleInertPlatform())
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	cycleReady(t, &cfg, w, []beads.Record{cycleBead("tevel-a1"), cycleBead("tevel-a2")}...)

	cycleRotate(t, cycleConductor(t, w))

	if got := w.beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Errorf("claimed = %v, want [tevel-a1]", got)
	}
	if got := strings.Join(cycleBudgets(t, w), " "); got != testFleet+"=1" {
		t.Errorf("budgets = %q, want one budget of 1", got)
	}
}

// TestCycleTheCeilingAndTheAllowanceBothBoundTheBudget is this arm's own
// wiring row for `min(allowance, ceiling)` and the free room under the
// ceiling, the only channels by which those numbers reach [Conductor.budget].
//
// The shape makes the allowance (3) larger than the derived ceiling (2), which
// is below max_panes (4), and asserts the exact budget every service was
// handed: 2 (the ceiling bounds the allowance), then 0 (the two live panes fill
// the ceiling).
//
// Two mutants die here: passing the allowance alone (budget 3, then 1), and
// ignoring the live panes (budget 2 on the second rotation too).
func TestCycleTheCeilingAndTheAllowanceBothBoundTheBudget(t *testing.T) {
	cfg := cycleDerivedCeiling(cycleRepo(t), "2G", "4G") // ceiling 2
	cfg.Zellij.MaxPanes = 4
	cfg.Guardrails.MaxSpawnsPerTick = 3
	w := buildWorld(t, cfg, cycleInertPlatform())
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	cycleReady(t, &cfg, w, []beads.Record{cycleBead("tevel-a1"), cycleBead("tevel-a2"), cycleBead("tevel-a3")}...)

	c := cycleConductor(t, w)
	cycleRotate(t, c)
	cycleRotate(t, c)

	want := testFleet + "=2 " + testFleet + "=0"
	if got := strings.Join(cycleBudgets(t, w), " "); got != want {
		t.Errorf("budgets = %q, want %q", got, want)
	}
	if n := len(workerPanes(w.zellij, testSlaves)); n != 2 {
		t.Errorf("panes = %d, want 2", n)
	}
}

// TestCycleTheTickThatReapsRefillsTheSlotItJustFreed: the fleet is uncapped
// under the fallback ceiling, so the tick that reaps can refill.
//
// RunState.reapable implies active, so a run whose bead is closed but whose
// pane has not been culled yet still occupies a slot on the board — and the
// board is read BEFORE the tick, while the reap happens inside it. Count those
// runs and the budget is 0, and the slot the reap just freed sits empty until
// the next rotation. The `budget == nil` line is what avoids it.
//
// Driven through three un-paced rotations rather than through the sleep hooks,
// because Rotate(nil, 0) is the shape that proves the nil budget without also
// depending on the cadence.
func TestCycleTheTickThatReapsRefillsTheSlotItJustFreed(t *testing.T) {
	cfg := cycleRepo(t)
	cfg.Guardrails.MaxSpawnsPerTick = 1
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	for n := 1; n <= 3; n++ {
		w.beads.ReadyBeads = append(w.beads.ReadyBeads, cycleBead("tevel-a"+itoa(n)))
	}

	cycleReady(t, &cfg, w, w.beads.ReadyBeads...)
	c := cycleConductor(t, w)
	cycleRotate(t, c) // fills the first slot
	cycleRotate(t, c) // fills the second
	finishRun(w, "tevel-a1")
	cycleRotate(t, c) // the tick that reaps AND must refill

	want := []string{"tevel-a1", "tevel-a2", "tevel-a3"}
	if strings.Join(w.beads.Claimed, ",") != strings.Join(want, ",") {
		t.Errorf("claimed = %v, want %v", w.beads.Claimed, want)
	}
	if got := len(workerPanes(w.zellij, testSlaves)); got != 2 {
		t.Errorf("panes = %d, want 2", got)
	}
	// The nil budget is the mechanism, and it is observable: every service
	// under the fallback ceiling is handed no cap at all.
	for _, budget := range cycleBudgets(t, w) {
		if budget != testFleet+"=nil" {
			t.Fatalf("budgets = %v, want every service uncapped", cycleBudgets(t, w))
		}
	}
}

// -- registrations of another name -------------------------------------------

// TestCycleARegistrationUnderAnotherNameIsReapedWithOneWarning: a registration
// an earlier binary wrote under a tab or domain name belongs to no fleet this
// conductor serves.
//
// It is removed (a clean clear), warned about exactly once however many
// rotations follow, never served, and the registration named for the fleet is
// honoured: served, and left on disk.
func TestCycleARegistrationUnderAnotherNameIsReapedWithOneWarning(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	registerFleet(t, cfg, "agentic", "Agentic", nil, fleets.SourceServe)
	registerFleet(t, cfg, "rust", "Rust", nil, fleets.SourceServe)
	cycleReady(t, &cfg, w, []beads.Record{cycleBead("tevel-a1")}...)

	c := cycleConductor(t, w)
	cycleRotate(t, c)
	cycleRotate(t, c)

	stored, errs := fleets.Scan(cfg.StateDir)
	if len(errs) != 0 {
		t.Fatalf("scan errors = %v, want none", errs)
	}
	if len(stored) != 1 || stored[0].Domain != testFleet {
		t.Fatalf("registry = %+v, want only the %s registration", stored, testFleet)
	}
	for _, name := range []string{"agentic", "rust"} {
		reaped := 0
		for _, note := range w.rec.notes {
			if strings.Contains(note, `reaped "`+name+`" as stale`) {
				reaped++
			}
		}
		if reaped != 1 {
			t.Errorf("%s: %d reap warnings in %v, want exactly one", name, reaped, w.rec.notes)
		}
	}
	if got := w.rec.domainsServed(); len(got) != 2 || got[0] != testFleet || got[1] != testFleet {
		t.Errorf("domains served = %v, want the one fleet twice", got)
	}
	if got := w.beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Errorf("claimed = %v, want [tevel-a1]", got)
	}
}

// TestCycleOnlyARegistrationUnderAnotherNameServesNothingAndCostsATick: with no
// registration of the fleet's name there is nothing to serve, but the rotation
// still consumes one of the caller's ticks (see Rotate).
func TestCycleOnlyARegistrationUnderAnotherNameServesNothingAndCostsATick(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerFleet(t, cfg, "agentic", "Agentic", nil, fleets.SourceServe)
	w.beads.ReadyBeads = []beads.Record{cycleBead("tevel-a1")}

	c := cycleConductor(t, w)
	cycleRotate(t, c)

	if len(w.beads.Claimed) != 0 || len(w.rec.printed) != 0 {
		t.Errorf("claimed = %v, printed = %d; nothing may be served", w.beads.Claimed, len(w.rec.printed))
	}
	if c.Services() != 1 {
		t.Errorf("services = %d, want 1", c.Services())
	}
	if len(c.HealthyOwners()) != 0 {
		t.Errorf("healthy owners = %v, want none", c.HealthyOwners())
	}
}

// TestCycleAForeignRegistrationThatCannotBeRemovedIsStillNotServedAndSaidOnce:
// a registry that refuses the removal costs one warning per episode, not one
// per rotation, and the foreign fleet is not served meanwhile.
func TestCycleAForeignRegistrationThatCannotBeRemovedIsStillNotServedAndSaidOnce(t *testing.T) {
	old := removeRegistration
	t.Cleanup(func() { removeRegistration = old })
	removeRegistration = func(string) error { return errors.New("read-only registry") }

	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerFleet(t, cfg, "agentic", "Agentic", nil, fleets.SourceServe)
	w.beads.ReadyBeads = []beads.Record{cycleBead("tevel-a1")}

	c := cycleConductor(t, w)
	cycleRotate(t, c)
	cycleRotate(t, c)

	warnings := 0
	for _, note := range w.rec.notes {
		if strings.Contains(note, "read-only registry") {
			warnings++
		}
	}
	if warnings != 1 {
		t.Errorf("removal-failure warnings = %d in %v, want exactly one", warnings, w.rec.notes)
	}
	if len(w.beads.Claimed) != 0 {
		t.Errorf("claimed = %v, want nothing served", w.beads.Claimed)
	}
}

// -- liveness ----------------------------------------------------------------

// TestCycleAVanishedSupervisorPaneIsClearedAndItsCompactorDropped: a stamp is a
// claim about the past; the snapshot is the authority.
//
// When the tab watching the fleet closes, the registration is rewritten
// paneless and the fleet carries on headless — with no compactor, because there
// is no longer a supervisor terminal to reset.
func TestCycleAVanishedSupervisorPaneIsClearedAndItsCompactorDropped(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	pane := cycleHomePane
	registerTestFleet(t, cfg, &pane, fleets.SourceAttach)

	c := cycleConductor(t, w)
	cycleRotate(t, c)
	// Between the two rotations, the tab goes away.
	w.zellij.RemovePane(pane)
	cycleRotate(t, c)

	stored, errs := fleets.Scan(cfg.StateDir)
	if len(errs) != 0 {
		t.Fatalf("scan errors = %v, want none", errs)
	}
	if len(stored) != 1 || stored[0].Domain != testFleet || stored[0].HomePaneID != nil {
		t.Fatalf("registry = %+v, want one paneless %s registration", stored, testFleet)
	}
	// Built once, for the rotation that had a pane; the second rotation is
	// headless and never asks for one.
	built := w.compactors[testFleet]
	if len(built) != 1 {
		t.Fatalf("compactors built = %d, want 1", len(built))
	}
	if built[0].homePaneID != pane {
		t.Errorf("compactor pane = %q, want %q", built[0].homePaneID, pane)
	}
	if built[0].ticks != 1 {
		t.Errorf("compactor ticks = %d, want 1", built[0].ticks)
	}
	if _, held := c.compactors[testFleet]; held {
		t.Error("the compactor was kept after its pane vanished")
	}
}

// cycleBlindFleet is a Fleet whose Snapshot fails while its Tick keeps
// delegating — the snapshot-failure branch [Conductor.reconcileLiveness] carries.
//
// A decorator over the world's own stub rather than a second Fleet
// implementation, and installed by wrapping w.seams.MakeScheduler in this file
// (the same composition newStartupWorld uses), because the frozen harness has
// no snapshot-failure option and must not be reopened for one.
type cycleBlindFleet struct {
	Fleet
	err error
}

func (f cycleBlindFleet) Snapshot() (multiplexer.Snapshot, error) {
	return multiplexer.Snapshot{}, f.err
}

// TestCycleASnapshotErrorClearsNoPaneAndSaysSo covers the snapshot-failure branch: a
// snapshot that cannot be read leaves the registration's stamp exactly as it
// is, notifies, and serves the fleet anyway.
//
// The mutant it kills is the obvious reading — "the pane could not be
// confirmed, so clear it" — which on one transient failure would detach the
// attached tab on evidence that says nothing about the pane.
func TestCycleASnapshotErrorClearsNoPaneAndSaysSo(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	blind := errors.New("zellij went away")
	inner := w.seams.MakeScheduler
	w.seams.MakeScheduler = func(
		c config.Config, probe func() *pressure.Snapshot, scopeMemory scheduler.ScopeMemoryFunc,
	) (Fleet, error) {
		fleet, err := inner(c, probe, scopeMemory)
		if err != nil {
			return nil, err
		}
		return cycleBlindFleet{Fleet: fleet, err: blind}, nil
	}
	pane := cycleHomePane
	registerTestFleet(t, cfg, &pane, fleets.SourceAttach)

	cycleRotate(t, cycleConductor(t, w))

	stored, errs := fleets.Scan(cfg.StateDir)
	if len(errs) != 0 {
		t.Fatalf("scan errors = %v, want none", errs)
	}
	if len(stored) != 1 || stored[0].HomePaneID == nil || *stored[0].HomePaneID != pane {
		t.Fatalf("registry = %+v, want the stamp left alone", stored)
	}
	found := false
	for _, note := range w.rec.notes {
		if strings.Contains(note, blind.Error()) {
			found = true
		}
	}
	if !found {
		t.Errorf("notes = %v, want one naming the snapshot failure", w.rec.notes)
	}
	// And the fleet was still served, with the pane it still claims.
	if got := w.rec.domainsServed(); len(got) != 1 || got[0] != testFleet {
		t.Errorf("domains served = %v, want [%s]", got, testFleet)
	}
	if len(w.compactors[testFleet]) != 1 {
		t.Errorf("compactors built = %d, want 1 — the fleet is still attached",
			len(w.compactors[testFleet]))
	}
}

// -- cadence -----------------------------------------------------------------

// TestCycleAnEmptyRegistryConsumesATickAndPacesItself is the other half of the
// serves-nothing arm: no registrations at all.
//
// Both mutants matter. Dropping the services++ makes a bounded run against an
// empty registry spin forever; dropping the sleep makes it spin at full speed,
// rescanning the registry as fast as the process can, which is what an
// unregistered `loop` waiting for its first fleet would do.
func TestCycleAnEmptyRegistryConsumesATickAndPacesItself(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)

	c := cycleConductor(t, w)
	interval := 30.0
	if err := c.Rotate(&interval, 0); err != nil {
		t.Fatalf("Rotate: %v", err)
	}

	if c.Services() != 1 {
		t.Errorf("services = %d, want 1", c.Services())
	}
	if len(w.rec.slept) != 1 || w.rec.slept[0] != 30.0 {
		t.Errorf("slept = %v, want [30] — the whole interval", w.rec.slept)
	}
}

// TestCycleAPacedServiceSleepsTheWholeInterval pins the cadence: a rotation
// takes one interval, the service and then the sleep.
//
// The mutant it kills is dividing the interval by something, which would speed
// the fleet's cadence up.
func TestCycleAPacedServiceSleepsTheWholeInterval(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)

	c := cycleConductor(t, w)
	interval := 30.0
	if err := c.Rotate(&interval, 0); err != nil {
		t.Fatalf("Rotate: %v", err)
	}

	if len(w.rec.slept) != 1 || w.rec.slept[0] != 30.0 {
		t.Errorf("slept = %v, want [30]", w.rec.slept)
	}
}

// TestCycleReachingMaxTicksStopsBeforeTheReloadCheckAndTheSleep pins the
// early return's POSITION: after the counter, before the reload check and
// before the sleep.
//
// The mutant it kills is checking Reached after the sleep: a --max-ticks 1
// `loop` would exit one cadence late for no work.
func TestCycleReachingMaxTicksStopsBeforeTheReloadCheckAndTheSleep(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)

	c := cycleConductor(t, w)
	interval := 30.0
	if err := c.Rotate(&interval, 1); err != nil {
		t.Fatalf("Rotate: %v", err)
	}

	if got := w.rec.domainsServed(); len(got) != 1 || got[0] != testFleet {
		t.Errorf("domains served = %v, want [%s] only", got, testFleet)
	}
	if len(w.rec.slept) != 0 {
		t.Errorf("slept = %v, want nothing after the last counted service", w.rec.slept)
	}
}

// TestCycleTheFailFastEndsTheRotationImmediately pins the one error Rotate
// returns: [Conductor.serve]'s process-level fail-fast.
//
// A conductor whose fleet never worked is unstartable, and spinning loudly
// forever reconciling nothing is the outcome the fail-fast exists to prevent.
// It takes health.UnhealedTickLimit consecutive failures with nothing ever
// having succeeded, so the first two rotations here are survived and the third
// is not — which is also what shows the return is the FAIL-FAST and not merely
// "a tick threw".
//
// The mutant it kills is a Rotate that swallows serve's error the way it
// (correctly) swallows the failure that produced a nil twice already: the
// process would keep spinning forever.
func TestCycleTheFailFastEndsTheRotationImmediately(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	w.failing[testFleet] = true

	c := cycleConductor(t, w)
	cycleRotate(t, c) // survived: one failure, nothing unhealed yet
	cycleRotate(t, c)
	err := c.Rotate(nil, 0)

	if err == nil {
		t.Fatal("Rotate() = nil; a conductor whose fleet never worked must die")
	}
	if !strings.Contains(err.Error(), testFleet+" tick exploded") {
		t.Errorf("error = %v, want the tick's own", err)
	}
	if got := len(w.fleets[0].ticks); got != 3 {
		t.Errorf("ticks = %d, want 3", got)
	}
	// The counter is NOT advanced past the fatal service: the return is taken
	// before it, so the process dies rather than reporting a completed tick.
	if c.Services() != 2 {
		t.Errorf("services = %d, want 2 (the two survived rotations only)", c.Services())
	}
}

// TestCycleAThrownTickCostsTheEpisodeAndNotTheRotation is the fail-fast's
// complement, and THE reason a caller must read c.lastFailed rather than
// Rotate's error: once the fleet has worked, a tick that throws is swallowed
// and serve returns nil.
//
// The mutant it kills is a Rotate that unwinds on any serve error — PR #609's
// defect shape in reverse — which would take the whole conductor down for a
// flapping fleet.
func TestCycleAThrownTickCostsTheEpisodeAndNotTheRotation(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)

	c := cycleConductor(t, w)
	cycleRotate(t, c) // the fleet works once, so the process has started
	if got := c.HealthyOwners(); len(got) != 1 {
		t.Fatalf("healthy owners after a good service = %v, want one", got)
	}
	w.failing[testFleet] = true
	cycleRotate(t, c)

	if c.Services() != 2 {
		t.Errorf("services = %d, want 2 — the failure is still a service", c.Services())
	}
	if !c.lastFailed[testFleet] {
		t.Errorf("lastFailed = %v, want the fleet", c.lastFailed)
	}
	if c.ExitCode() != 1 {
		t.Errorf("exit code = %d, want 1", c.ExitCode())
	}
	if got := c.HealthyOwners(); len(got) != 0 {
		t.Errorf("healthy owners = %v, want none", got)
	}
}
