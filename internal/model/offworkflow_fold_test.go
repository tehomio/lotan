package model

// The fold half of "Off-workflow detection reads the whole run" (contracts
// off-workflow-park and scheduler-package-split): the two off-workflow signs
// (a Build position reported, a molecule declared) and the park flag, each
// folded once per run and never cleared.

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/testutil"
)

// respawnedRun is one run's journal across a respawn: its first pane reports
// phase, is lost, and the run is revived and respawned into a fresh wrapper
// that reports again. first is the phase the first wrapper reports, last the
// one its replacement reports.
func respawnedRun(first, last string) []events.Event {
	return []events.Event{
		evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		evt(events.RunSpawned, d{"pane_id": "terminal_1", "spawn": "w1"}),
		workerEvt(events.WorkerStarted, d{"spawn": "w1"}),
		workerEvt(events.WorkerPhase, d{"phase": first}),
		evt(events.RunLost, d{"reason": "pane closed"}),
		evt(events.RunRevived, d{"pane_id": "terminal_2", "spawn": "w2"}),
		evt(events.RunRespawned, d{"budget_seconds": 60}),
		workerEvt(events.WorkerStarted, d{"spawn": "w2"}),
		workerEvt(events.WorkerPhase, d{"phase": last}),
	}
}

// TestOffWorkflowBuildPositionSurvivesARespawn is at-1: a Build position
// reported by the first wrapper still counts after the run is revived and
// respawned and its replacement reports a non-Build phase, because the run
// keeps one journal across respawns and revives.
func TestOffWorkflowBuildPositionSurvivesARespawn(t *testing.T) {
	for _, position := range []string{"build.implement", "build-direct.hygiene"} {
		state := Replay("tevel-a1", respawnedRun(position, "reviewing"))
		if state.Phase != "reviewing" {
			t.Fatalf("%s: Phase = %q, want the replacement's own reviewing (fixture did not fold)", position, state.Phase)
		}
		if !state.BuildPositionReported {
			t.Errorf("%s reported before a revive and respawn: BuildPositionReported = false, want true", position)
		}
	}

	// Controls: no Build position anywhere, and a phase that merely contains
	// the word without the lane prefix.
	for _, pair := range [][2]string{{"implementing", "reviewing"}, {"build", "rebuild.x"}} {
		if state := Replay("tevel-a1", respawnedRun(pair[0], pair[1])); state.BuildPositionReported {
			t.Errorf("phases %q then %q: BuildPositionReported = true, want false", pair[0], pair[1])
		}
	}

	// Only worker.phase reports a position: worker.started also carries a
	// phase key, and the shared rule counts worker.phase alone.
	started := Replay("tevel-a1", []events.Event{
		evt(events.RunClaimed, d{}),
		workerEvt(events.WorkerStarted, d{"phase": "build.implement"}),
	})
	if started.BuildPositionReported {
		t.Error("worker.started with a build.* phase set BuildPositionReported, want only worker.phase to")
	}
}

// TestOffWorkflowMoleculeDeclaredByThePouringRunOnly is at-2: the board
// answers MoleculeDeclaredBy true for the run a molecule.poured names as
// poured_by and for no other, and a later molecule.forgotten releases the
// molecule's beads without erasing that the run declared it.
func TestOffWorkflowMoleculeDeclaredByThePouringRunOnly(t *testing.T) {
	poured := []events.Event{
		workerEvt(events.MoleculePoured, d{"root": "mol-a", "beads": []any{"mol-a.1"}, "poured_by": "tevel-a"}),
		// A pour naming no pourer, and one naming a pourer but no root: neither
		// declares a molecule for anybody.
		workerEvt(events.MoleculePoured, d{"root": "mol-b", "beads": []any{"mol-b.1"}}),
		workerEvt(events.MoleculePoured, d{"beads": []any{"x"}, "poured_by": "tevel-c"}),
	}
	before := Replay(config.SchedulerRunID, poured)
	after := Replay(config.SchedulerRunID, append(poured, evt(events.MoleculeForgotten, d{"root": "mol-a"})))

	for name, state := range map[string]RunState{"before the forget": before, "after the forget": after} {
		board := Board{}.WithMoleculeDeclarations(state.MoleculeDeclarations)
		if !board.MoleculeDeclaredBy("tevel-a") {
			t.Errorf("%s: MoleculeDeclaredBy(tevel-a) = false, want true", name)
		}
		for _, other := range []string{"tevel-b", "tevel-c", ""} {
			if board.MoleculeDeclaredBy(other) {
				t.Errorf("%s: MoleculeDeclaredBy(%q) = true, want false", name, other)
			}
		}
	}

	// The ignore list keeps its own semantics: the forget released mol-a.
	if got, want := after.IgnoredBeads, []string{"mol-b", "mol-b.1"}; !slices.Equal(got, want) {
		t.Errorf("IgnoredBeads after the forget = %v, want %v", got, want)
	}
	if got, want := before.IgnoredBeads, []string{"mol-a", "mol-a.1", "mol-b", "mol-b.1"}; !slices.Equal(got, want) {
		t.Errorf("IgnoredBeads before the forget = %v, want %v", got, want)
	}

	// The zero board has no history and declares nothing.
	if (Board{}).MoleculeDeclaredBy("tevel-a") {
		t.Error("Board{}.MoleculeDeclaredBy(tevel-a) = true, want false")
	}
}

// TestOffWorkflowMoleculeDeclarationsSurviveForDomain: ForDomain narrows only
// Runs, so the board a single fleet's scheduler reads still answers
// MoleculeDeclaredBy from the whole declaration history — the pourer may
// belong to any fleet, and a narrowed board that dropped the history would
// make every run look undeclared.
func TestOffWorkflowMoleculeDeclarationsSurviveForDomain(t *testing.T) {
	board := Board{}.WithMoleculeDeclarations([]MoleculeDeclaration{{Root: "mol-a", PouredBy: "tevel-a"}})
	for _, domain := range []string{"rust", "infra", ""} {
		narrowed := board.ForDomain(domain)
		if !narrowed.MoleculeDeclaredBy("tevel-a") {
			t.Errorf("ForDomain(%q).MoleculeDeclaredBy(tevel-a) = false, want true", domain)
		}
		if narrowed.MoleculeDeclaredBy("tevel-b") {
			t.Errorf("ForDomain(%q).MoleculeDeclaredBy(tevel-b) = true, want false", domain)
		}
	}
}

// TestOffWorkflowParkSurvivesUnblock is at-3: run.unblocked clears Blocked and
// every blocked field, but not OffWorkflowParked, so the rule fires at most
// once per run.
func TestOffWorkflowParkSurvivesUnblock(t *testing.T) {
	parked := []events.Event{
		evt(events.RunClaimed, d{}),
		evt(events.RunSpawned, d{"pane_id": "terminal_1", "spawn": "w1"}),
		evt(events.RunBlocked, d{"reason": "left its workflow", "off_workflow": true}),
	}
	state := Replay("tevel-a1", parked)
	if !state.Blocked || !state.OffWorkflowParked {
		t.Fatalf("after the off-workflow block: Blocked=%v OffWorkflowParked=%v, want both true",
			state.Blocked, state.OffWorkflowParked)
	}

	unblocked := Replay("tevel-a1", append(parked,
		evt(events.RunUnblocked, nil),
		evt(events.RunLost, d{"reason": "gone"}),
		evt(events.RunRevived, d{"pane_id": "terminal_2", "spawn": "w2"}),
		// A later ordinary block, without the key, does not clear it either.
		workerEvt(events.RunBlocked, d{"reason": "waits on a bead"}),
		evt(events.RunUnblocked, nil),
	))
	if unblocked.Blocked || unblocked.BlockedReason != "" {
		t.Errorf("run.unblocked left Blocked=%v BlockedReason=%q, want cleared", unblocked.Blocked, unblocked.BlockedReason)
	}
	if !unblocked.OffWorkflowParked {
		t.Error("run.unblocked cleared OffWorkflowParked, want it kept for the life of the run")
	}

	// Controls: only a real boolean true marks the block off-workflow.
	for name, value := range map[string]any{"false": false, "string": "true", "one": 1} {
		state := Replay("tevel-a1", []events.Event{evt(events.RunBlocked, d{"off_workflow": value})})
		if state.OffWorkflowParked {
			t.Errorf("off_workflow=%s: OffWorkflowParked = true, want false", name)
		}
	}
	if state := Replay("tevel-a1", []events.Event{evt(events.RunBlocked, d{"reason": "r"})}); state.OffWorkflowParked {
		t.Error("a run.blocked without off_workflow set OffWorkflowParked")
	}
}

// TestOffWorkflowCorpusRunsFoldDeterministically is at-4: the corpus carries
// an off-workflow run (tevel-oo7: parked off-workflow, then unblocked), a run
// that followed its workflow (tevel-pp8: a Build position across a revive, a
// molecule declared and then forgotten), and the scheduler records that
// declare it; their folds are what the goldens pin, and they render the same
// every time.
func TestOffWorkflowCorpusRunsFoldDeterministically(t *testing.T) {
	off := replayCorpusSteps(t, "tevel-oo7")
	if !off.OffWorkflowParked || off.Blocked || off.BuildPositionReported {
		t.Errorf("tevel-oo7: OffWorkflowParked=%v Blocked=%v BuildPositionReported=%v, want true false false",
			off.OffWorkflowParked, off.Blocked, off.BuildPositionReported)
	}
	on := replayCorpusSteps(t, "tevel-pp8")
	if !on.BuildPositionReported || on.OffWorkflowParked {
		t.Errorf("tevel-pp8: BuildPositionReported=%v OffWorkflowParked=%v, want true false",
			on.BuildPositionReported, on.OffWorkflowParked)
	}
	scheduler := replayCorpusSteps(t, config.SchedulerRunID)
	board := Board{}.WithMoleculeDeclarations(scheduler.MoleculeDeclarations)
	if !board.MoleculeDeclaredBy("tevel-pp8") || board.MoleculeDeclaredBy("tevel-oo7") {
		t.Errorf("corpus board: MoleculeDeclaredBy(tevel-pp8)=%v (tevel-oo7)=%v, want true false",
			board.MoleculeDeclaredBy("tevel-pp8"), board.MoleculeDeclaredBy("tevel-oo7"))
	}
	for _, bead := range scheduler.IgnoredBeads {
		if strings.HasPrefix(bead, "tevel-mol-pp8") {
			t.Errorf("IgnoredBeads holds %q after its molecule was forgotten", bead)
		}
	}

	for _, runID := range []string{"tevel-oo7", "tevel-pp8", config.SchedulerRunID} {
		first, second := renderCorpusRun(t, runID), renderCorpusRun(t, runID)
		if first != second {
			t.Errorf("%s renders differently on a second replay", runID)
		}
	}
}

// renderCorpusRun is one corpus run's golden rendering, the same projection
// TestEveryCorpusRunReplaysToItsGolden pins.
func renderCorpusRun(t *testing.T, runID string) string {
	t.Helper()
	state := replayCorpusSteps(t, runID)
	var rendered strings.Builder
	for i, args := range runStateViewArgSets {
		root := "pass[" + strconv.Itoa(i) + "]"
		rendered.WriteString(testutil.RenderPaths(root, testutil.ProjectWithViews(state, args)))
	}
	return rendered.String()
}
