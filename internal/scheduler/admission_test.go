// THE WHOLE-TICK ADMISSION (MEMORY PRESSURE) SUITE — the Scheduler-driven
// rows, run against the real Go Scheduler via the `newDrainsWorld` fixture
// (world_test.go). NO production code changes belong in this file: a row
// that fails here is a real defect in the scheduler, not a licence to edit
// the test.
//
// EVERY package-level identifier this file declares is prefixed
// `admission` / `TestAdmission` — three other suites land in this same
// package in parallel (epic-expansion, focus-tick), and an unprefixed name
// collides silently across a clean git merge.
package scheduler

import (
	"os"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/pressure"
)

// -- helpers -----------------------------------------------------------

// admissionThresholds is a worldOption that arms
// the two admission-gate config knobs before the Scheduler is built.
func admissionThresholds(min, maxPressure float64) worldOption {
	return worldConfig(func(c *config.Config) {
		c.Guardrails.MinMemoryAvailableMB = min
		c.Guardrails.MaxMemoryPressure = maxPressure
	})
}

// admissionSnapshot builds a *pressure.Snapshot with AvailableMB set and,
// when a second value is supplied, SomeAvg10 set too. Snapshot's fields are
// *float64 (see pressure.Snapshot's own doc comment: nil is the field's
// ABSENT state, never 0), so this takes the address of its OWN locals
// rather than of a caller's loop variable, which a shared address across
// table rows would silently alias.
func admissionSnapshot(availableMB float64, someAvg10 ...float64) *pressure.Snapshot {
	available := availableMB
	snapshot := &pressure.Snapshot{AvailableMB: &available}
	if len(someAvg10) > 0 {
		some := someAvg10[0]
		snapshot.SomeAvg10 = &some
	}
	return snapshot
}

// admissionCountingProbe is a "must not be
// called" probe that RECORDS its invocations on a counter rather than
// proving itself uncalled by panicking. A panicking probe would have its
// panic reach nothing to swallow it on Go's error-free MemoryProbe seam —
// but more importantly, a call recorder is the right shape and a panicker
// is not: the code under test may legitimately absorb a probe's failure,
// and a probe proving itself via that same failure path passes for the
// wrong reason.
func admissionCountingProbe(snapshot *pressure.Snapshot) (func() *pressure.Snapshot, *int) {
	calls := 0
	probe := func() *pressure.Snapshot {
		calls++
		return snapshot
	}
	return probe, &calls
}

// -- 1: the regression that keeps every other suite green -------------------

// TestAdmissionDefaultThresholdsNeverCallTheProbe pins that with default (zero) thresholds the memory probe is never called, and the bead is still claimed and spawned with no rejections.
//
// NOT a duplicate of TestSpawnPhaseMemorySnapshotSkippedWhenBothThresholdsAreZero
// (spawn_phase_test.go:194): that row calls the unexported memorySnapshot
// directly and proves the guard in isolation. This row proves the guard is
// actually REACHED from Tick() on the ordinary path, and that the tick
// still spawns normally around it — the guard being unreachable from Tick
// at all would pass the unit row and fail only here.
func TestAdmissionDefaultThresholdsNeverCallTheProbe(t *testing.T) {
	w := newDrainsWorld(t)
	probe, calls := admissionCountingProbe(nil)
	w.S.MemoryProbe = probe
	w.ready(drainBead("tevel-a1", "one"))

	report := w.tick()

	if *calls != 0 {
		t.Errorf("probe called %d times, want 0", *calls)
	}
	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Errorf("Claimed = %v, want [tevel-a1]", got)
	}
	if got := len(w.workerPanes(worldSlavesTab)); got != 1 {
		t.Errorf("worker panes = %d, want 1", got)
	}
	if len(report.Rejections) != 0 {
		t.Errorf("Rejections = %v, want none", report.Rejections)
	}
}

// -- 2: held for too little available memory ---------------------------------

// -- 3: a hold is a hold, never a claim-and-release --------------------------

// TestAdmissionAHeldBeadIsNeverClaimed pins that a bead held by the memory gate is never claimed, released, or journaled, after ReadyCandidates proves it reached the gate.
//
// NOT a duplicate of TestSpawnPhaseSpawnHoldsEveryCandidateUnderPressure
// (spawn_phase_test.go:293): that row asserts on Claimed via a fake beads
// double reached by calling s.spawn() directly. This row proves the same
// non-claim through Scheduler.Tick(), and adds the journal-absence check
// (below) that :293 does not make — a hold must leave no trace in the
// Store either, not merely skip the beads-package claim call.
func TestAdmissionAHeldBeadIsNeverClaimed(t *testing.T) {
	w := newDrainsWorld(t, admissionThresholds(1024, 0))
	w.S.MemoryProbe = func() *pressure.Snapshot { return admissionSnapshot(512) }
	w.ready(drainBead("tevel-a1", "one"))

	report := w.tick()

	// THE FIXTURE-HONESTY CHECK (spawn_phase_test.go:322-331's pattern): this
	// row asserts only absences below, which a mutant that drops the
	// candidate before admission — or never reaches the gate at all — would
	// also satisfy vacuously. Pinning ReadyCandidates proves tevel-a1 really
	// survived selection and reached the memory gate.
	if report.ReadyCandidates != 1 {
		t.Fatalf("ReadyCandidates = %d, want 1 — the bead must survive selection for this to test a hold at all", report.ReadyCandidates)
	}
	if len(w.Beads.Claimed) != 0 {
		t.Errorf("Claimed = %v, want none", w.Beads.Claimed)
	}
	if len(w.Beads.Released) != 0 {
		t.Errorf("Released = %v, want none", w.Beads.Released)
	}
	// The store has no journal for the held bead at all.
	if _, err := os.Stat(w.Store.JournalPath("tevel-a1")); !os.IsNotExist(err) {
		t.Errorf("JournalPath(tevel-a1) stat err = %v, want IsNotExist", err)
	}
}

// -- 4: held for pressure -----------------------------------------------------

// TestAdmissionHighPressureHoldsTheSpawn pins that pressure above the threshold (35 vs 20) spawns no pane and yields one rejection whose reason names the pressure and both figures.
func TestAdmissionHighPressureHoldsTheSpawn(t *testing.T) {
	w := newDrainsWorld(t, admissionThresholds(0, 20))
	w.S.MemoryProbe = func() *pressure.Snapshot { return admissionSnapshot(8192, 35) }
	w.ready(drainBead("tevel-a1", "one"))

	report := w.tick()

	if got := len(w.workerPanes(worldSlavesTab)); got != 0 {
		t.Errorf("worker panes = %d, want 0", got)
	}
	if len(report.Rejections) != 1 {
		t.Fatalf("Rejections = %v, want exactly one", report.Rejections)
	}
	reason := report.Rejections[0]["reason"]
	for _, want := range []string{"pressure", "35", "20"} {
		if !strings.Contains(reason, want) {
			t.Errorf("reason %q does not contain %q", reason, want)
		}
	}
}

// -- 5: a healthy machine spawns normally -------------------------------------

// TestAdmissionAHealthyMachineSpawnsNormally pins that with free memory and pressure under both thresholds the bead is claimed, one pane spawns, and nothing is rejected.
// This is the negative control for rows 2 and 4: without it a mutant that holds unconditionally passes
// both of those rows.
func TestAdmissionAHealthyMachineSpawnsNormally(t *testing.T) {
	w := newDrainsWorld(t, admissionThresholds(1024, 20))
	w.S.MemoryProbe = func() *pressure.Snapshot { return admissionSnapshot(8192, 1) }
	w.ready(drainBead("tevel-a1", "one"))

	report := w.tick()

	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Errorf("Claimed = %v, want [tevel-a1]", got)
	}
	if got := len(w.workerPanes(worldSlavesTab)); got != 1 {
		t.Errorf("worker panes = %d, want 1", got)
	}
	if len(report.Rejections) != 0 {
		t.Errorf("Rejections = %v, want none", report.Rejections)
	}
}

// -- 6: CRITERION 10 — a hold never disturbs a running pane ------------------

// TestAdmissionAHoldNeverTouchesARunningPane pins that holding a second bead under low memory leaves the first tick's claim, running pane, and its title untouched, with no release or block.
//
// THE MOST VALUABLE ROW IN THIS PACKAGE, and the one with no unit twin: it
// is multi-tick and it is about what a hold must NOT do.
//
// The stalled assertion at the end is load-bearing: the stall check runs
// EARLIER in the same tick that later
// holds the new candidate, so a regression that marked the in-flight run
// stalled while holding the new one would be invisible without asserting
// it directly here.
func TestAdmissionAHoldNeverTouchesARunningPane(t *testing.T) {
	w := newDrainsWorld(t, admissionThresholds(1024, 0))
	w.S.MemoryProbe = func() *pressure.Snapshot { return admissionSnapshot(8192) }
	w.ready(drainBead("tevel-a1", "one"))

	w.tick()

	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Fatalf("Claimed after tick 1 = %v, want [tevel-a1]", got)
	}
	runningPanes := w.workerPanes(worldSlavesTab)
	if len(runningPanes) != 1 {
		t.Fatalf("worker panes after tick 1 = %d, want 1", len(runningPanes))
	}
	runningPaneID := runningPanes[0].PaneID
	runningTitleBefore := runningPanes[0].Title

	w.S.MemoryProbe = func() *pressure.Snapshot { return admissionSnapshot(64) }
	w.ready(drainBead("tevel-b2", "two"))

	report := w.tick()

	heldB2 := false
	for _, rejection := range report.Rejections {
		if rejection["bead"] == "tevel-b2" {
			heldB2 = true
		}
	}
	if !heldB2 {
		t.Errorf("Rejections = %v, want a hold naming tevel-b2", report.Rejections)
	}
	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Errorf("Claimed after tick 2 = %v, want still [tevel-a1] — the hold claimed nothing new", got)
	}
	stillThere, ok := w.Zellij.Pane(runningPaneID)
	if !ok {
		t.Fatalf("pane %s vanished from Zellij.Panes after the hold", runningPaneID)
	}
	if stillThere.Title != runningTitleBefore {
		t.Errorf("pane %s title = %q, want unchanged %q", runningPaneID, stillThere.Title, runningTitleBefore)
	}
	if len(w.Beads.Released) != 0 {
		t.Errorf("Released = %v, want none", w.Beads.Released)
	}
	if len(w.Beads.Blocked) != 0 {
		t.Errorf("Blocked = %v, want none", w.Beads.Blocked)
	}
	if run := w.run("tevel-a1"); run.Stalled {
		t.Errorf("tevel-a1.Stalled = true, want false — a hold on a new candidate must not mark the in-flight run stalled")
	}
}

// -- 7: an unmeasurable machine is not a machine under pressure --------------

// TestAdmissionANoneSnapshotHoldsNothingAndSpawns pins that a probe returning
// a nil snapshot is treated as no signal: the bead is claimed and spawned
// with no rejections or errors.
//
// Go's seam, `MemoryProbe func() *pressure.Snapshot`, HAS NO ERROR RETURN AT
// ALL, so there is no probe-failure row to write: the doc comment on
// memorySnapshot in spawn.go explains why nothing is caught there. The
// "unmeasurable" outcome is what a nil snapshot means, and a panicking seam
// is a crashed program this package does not recover from.
func TestAdmissionANoneSnapshotHoldsNothingAndSpawns(t *testing.T) {
	w := newDrainsWorld(t, admissionThresholds(1024, 20))
	w.S.MemoryProbe = func() *pressure.Snapshot { return nil }
	w.ready(drainBead("tevel-a1", "one"))

	report := w.tick()

	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Errorf("Claimed = %v, want [tevel-a1]", got)
	}
	if got := len(w.workerPanes(worldSlavesTab)); got != 1 {
		t.Errorf("worker panes = %d, want 1", got)
	}
	if len(report.Rejections) != 0 {
		t.Errorf("Rejections = %v, want none", report.Rejections)
	}
	if len(report.Errors) != 0 {
		t.Errorf("Errors = %v, want none", report.Errors)
	}
}

// -- 8: the hold reports the beads the tick would have started ---------------

// TestAdmissionTheHoldReportsTheBeadsThisTickWouldHaveStarted pins that a memory hold rejects exactly the two beads the spawn budget would have started (not the third), with identical reasons and nothing claimed.
func TestAdmissionTheHoldReportsTheBeadsThisTickWouldHaveStarted(t *testing.T) {
	w := newDrainsWorld(t, admissionThresholds(1024, 0))
	w.S.MemoryProbe = func() *pressure.Snapshot { return admissionSnapshot(512) }
	w.ready(
		drainBead("tevel-a1", "one"),
		drainBead("tevel-b2", "two"),
		drainBead("tevel-c3", "three"),
	)

	report := w.tick()

	if got := len(w.workerPanes(worldSlavesTab)); got != 0 {
		t.Errorf("worker panes = %d, want 0", got)
	}
	if len(w.Beads.Claimed) != 0 {
		t.Errorf("Claimed = %v, want none", w.Beads.Claimed)
	}
	// Exactly TWO, not three: the fixture's MaxPanes is 2, so the third
	// candidate was deferred by the spawn budget rather than held by
	// memory.
	if len(report.Rejections) != 2 {
		t.Fatalf("Rejections = %v, want exactly 2", report.Rejections)
	}
	gotIDs := []string{report.Rejections[0]["bead"], report.Rejections[1]["bead"]}
	if gotIDs[0] != "tevel-a1" || gotIDs[1] != "tevel-b2" {
		t.Errorf("rejected ids = %v, want [tevel-a1 tevel-b2]", gotIDs)
	}
	if report.Rejections[0]["reason"] != report.Rejections[1]["reason"] {
		t.Errorf("rejection reasons differ: %q vs %q", report.Rejections[0]["reason"], report.Rejections[1]["reason"])
	}
}

// -- 9: a guardrail-blocked bead does not spend the hold's spawn budget ------

// TestAdmissionAGuardrailBlockedBeadDoesNotSpendTheHoldsSpawnBudget pins that guardrail-blocked beads (destructive) are rejected with their own reason and do not consume the single spawn slot, so the memory hold names the next bead (c3) with the 512 figure.
//
// NOT a duplicate of TestSpawnPhaseHoldEveryCandidateBudgetAndGuardrailSurvival
// (spawn_phase_test.go:257): that row calls holdEveryCandidate directly
// with a hand-built candidate slice. This one proves the same accounting
// survives real selection, the real config, and the real Tick.
func TestAdmissionAGuardrailBlockedBeadDoesNotSpendTheHoldsSpawnBudget(t *testing.T) {
	w := newDrainsWorld(t, admissionThresholds(1024, 0), worldConfig(func(c *config.Config) {
		c.Guardrails.MaxSpawnsPerTick = 1
	}))
	w.S.MemoryProbe = func() *pressure.Snapshot { return admissionSnapshot(512) }
	// "destructive" is a shipped guardrails.NeverUnattended default
	// (config/types.go DefaultGuardrails), not a value this test invents.
	// Each bead is admitted by a one-bead drain (w.ready), so the labels
	// passed here are only the guardrail label under test.
	w.ready(
		drainBead("tevel-a1", "one", beads.WithLabels([]any{"destructive"})),
		drainBead("tevel-b2", "two", beads.WithLabels([]any{"destructive"})),
		drainBead("tevel-c3", "three"),
		drainBead("tevel-d4", "four"),
	)

	report := w.tick()

	if len(report.Rejections) != 3 {
		t.Fatalf("Rejections = %v, want exactly 3", report.Rejections)
	}
	gotIDs := []string{report.Rejections[0]["bead"], report.Rejections[1]["bead"], report.Rejections[2]["bead"]}
	if gotIDs[0] != "tevel-a1" || gotIDs[1] != "tevel-b2" || gotIDs[2] != "tevel-c3" {
		t.Errorf("rejected ids = %v, want [tevel-a1 tevel-b2 tevel-c3]", gotIDs)
	}
	reasons := map[string]string{}
	for _, rejection := range report.Rejections {
		reasons[rejection["bead"]] = rejection["reason"]
	}
	if !strings.Contains(reasons["tevel-a1"], "may not run unattended") {
		t.Errorf("tevel-a1 reason %q does not contain 'may not run unattended'", reasons["tevel-a1"])
	}
	if !strings.Contains(reasons["tevel-b2"], "may not run unattended") {
		t.Errorf("tevel-b2 reason %q does not contain 'may not run unattended'", reasons["tevel-b2"])
	}
	if !strings.Contains(reasons["tevel-c3"], "512") {
		t.Errorf("tevel-c3 reason %q does not contain 512", reasons["tevel-c3"])
	}
	if len(w.Beads.Claimed) != 0 {
		t.Errorf("Claimed = %v, want none", w.Beads.Claimed)
	}
	if got := len(w.workerPanes(worldSlavesTab)); got != 0 {
		t.Errorf("worker panes = %d, want 0", got)
	}
}

// -- 10: a tick that could not have spawned reports no hold at all -----------

// TestAdmissionATickThatCouldNotHaveSpawnedReportsNoHoldAtAll pins that with a zero spawn budget a low-memory tick reports no rejections and claims nothing, since no spawn could have been held.
// One expression owns "how many this tick
// could have started", and there is deliberately no second boolean
// restating the loop's entry condition.
func TestAdmissionATickThatCouldNotHaveSpawnedReportsNoHoldAtAll(t *testing.T) {
	w := newDrainsWorld(t, admissionThresholds(1024, 0), worldConfig(func(c *config.Config) {
		c.Guardrails.MaxSpawnsPerTick = 0
	}))
	w.S.MemoryProbe = func() *pressure.Snapshot { return admissionSnapshot(512) }
	w.ready(drainBead("tevel-a1", "one"), drainBead("tevel-b2", "two"))

	report := w.tick()

	// THE FIXTURE-HONESTY CHECK (spawn_phase_test.go:322-331's pattern): both
	// assertions below are absences, which a mutant that drops both
	// candidates before selection — or that never reaches the admission gate
	// at all — would also satisfy vacuously. Pinning ReadyCandidates proves
	// both beads really survived selection, so "no hold" here means the
	// budget-is-zero guard fired, not that selection produced nothing.
	if report.ReadyCandidates != 2 {
		t.Fatalf("ReadyCandidates = %d, want 2 — both beads must survive selection for this to test the zero-budget guard at all", report.ReadyCandidates)
	}
	if len(report.Rejections) != 0 {
		t.Errorf("Rejections = %v, want none", report.Rejections)
	}
	if len(w.Beads.Claimed) != 0 {
		t.Errorf("Claimed = %v, want none", w.Beads.Claimed)
	}
	if got := len(w.workerPanes(worldSlavesTab)); got != 0 {
		t.Errorf("worker panes = %d, want 0", got)
	}
}

// -- 11: a manual bead still reports its own reason while the machine is held

// -- 12: the candidates gauge ---------------------------------------------------

// TestAdmissionATickWithNoReadyCandidatesNeverProbesOrMeasures pins that with no ready candidates the tick reports zero ReadyCandidates and never calls the memory probe.
// Reason: on a fleet ticking every 30 seconds an unguarded
// probe here would mean a /proc read plus a `candidates: 0` metric line on
// every idle tick.
//
// Identical subject to TestSpawnPhaseMemorySnapshotSkippedWhenThereAreNoCandidates
// (spawn_phase_test.go:211), which proves s.memorySnapshot(nil) skips the
// probe in isolation. This row is not a duplicate: it proves the empty-tick
// path is actually reached from Tick() with a real (empty) candidate list
// off real selection.
func TestAdmissionATickWithNoReadyCandidatesNeverProbesOrMeasures(t *testing.T) {
	w := newDrainsWorld(t, admissionThresholds(1024, 0))
	probe, calls := admissionCountingProbe(nil)
	w.S.MemoryProbe = probe
	w.Beads.ReadyBeads = nil

	report := w.tick()

	// Unlike the fixture-honesty pins elsewhere in this file, here the zero
	// itself IS the row's subject (no ready candidates at all), so pinning
	// it strengthens the row rather than merely proving the fixture reached
	// the gate.
	if report.ReadyCandidates != 0 {
		t.Errorf("ReadyCandidates = %d, want 0 — the row's subject is an empty ready list", report.ReadyCandidates)
	}
	if *calls != 0 {
		t.Errorf("probe called %d times, want 0", *calls)
	}
}
