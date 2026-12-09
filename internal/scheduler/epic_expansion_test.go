// Epic drains through a whole tick: an epic is a container and its ready
// descendant is claimed and spawned when the epic is explicitly drained.
package scheduler

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
)

// epicTickRejectionReason returns the reason report.Rejections carries for
// beadID, and whether that bead was rejected at all — the first
// rejection naming it.
func epicTickRejectionReason(report TickReport, beadID string) (string, bool) {
	for _, r := range report.Rejections {
		if r["bead"] == beadID {
			return r["reason"], true
		}
	}
	return "", false
}

// TestEpicTickAReadyEpicIsNeverClaimedAndNoPaneIsSpawned pins that a ready epic
// is neither claimed nor given a pane.
func TestEpicTickAReadyEpicIsNeverClaimedAndNoPaneIsSpawned(t *testing.T) {
	w := newWorld(t)
	w.Beads.ReadyBeads = []beads.Record{
		agenticBead("tevel-e1", "Do a thing", beads.WithField("issue_type", "epic")),
	}

	report := w.tick()

	if len(w.Beads.Claimed) != 0 {
		t.Errorf("Claimed = %v, want none", w.Beads.Claimed)
	}
	if panes := w.workerPanes(worldSlavesTab); len(panes) != 0 {
		t.Errorf("worker panes = %v, want none", panes)
	}
	reason, ok := epicTickRejectionReason(report, "tevel-e1")
	if !ok {
		t.Fatalf("tevel-e1 not present in Rejections: %v", report.Rejections)
	}
	if reason != "not in any drain (the drain list is empty)" {
		t.Errorf("tevel-e1's rejection reason %q does not name the empty drain list", reason)
	}
}

// TestEpicTickAnAdmittedEpicsChildrenAreClaimedAndSpawnedInItsPlace pins
// that a drained epic's children are claimed and spawned instead of the epic.
func TestEpicTickAnAdmittedEpicsChildrenAreClaimedAndSpawnedInItsPlace(t *testing.T) {
	w := newWorld(t)
	w.Beads.ReadyBeads = []beads.Record{
		agenticBead("tevel-e1", "Do a thing", beads.WithField("issue_type", "epic")),
		// The child carries neither auto nor a domain label.
		beads.Bead("tevel-e1.1", "Do a thing",
			beads.WithField("parent", "tevel-e1"),
			beads.WithLabels([]any{"agentic"}),
		),
	}

	w.S.Config.Selection.Mode = config.SelectionModeDrains
	w.Beads.Records["tevel-e1"] = w.Beads.ReadyBeads[0]
	ecTree(w, w.Beads.ReadyBeads[:1], map[string][]beads.Record{"tevel-e1": w.Beads.ReadyBeads[1:]})
	w.drain("tevel-e1", false)

	report := w.tick()

	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-e1.1" {
		t.Errorf("Claimed = %v, want [tevel-e1.1]", got)
	}
	for _, id := range w.Beads.Claimed {
		if id == "tevel-e1" {
			t.Errorf("Claimed = %v, tevel-e1 must never be claimed", w.Beads.Claimed)
		}
	}
	if panes := w.workerPanes(worldSlavesTab); len(panes) != 1 {
		t.Errorf("worker panes = %v, want exactly one", panes)
	}
	// Fixture honesty: the ready child reached the drain selection queue.
	if report.ReadyCandidates != 1 {
		t.Fatalf("ReadyCandidates = %d, want 1 — tevel-e1.1 must survive selection under the epic drain", report.ReadyCandidates)
	}
	reason, ok := epicTickRejectionReason(report, "tevel-e1")
	if !ok {
		t.Fatalf("tevel-e1 not present in Rejections: %v", report.Rejections)
	}
	if !strings.Contains(reason, "epic") {
		t.Errorf("tevel-e1's rejection reason %q does not name the epic container", reason)
	}
}
