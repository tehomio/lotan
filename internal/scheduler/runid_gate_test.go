package scheduler

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
)

// TestStartRejectsABeadIDThatIsNotASinglePathComponent pins the scheduler's
// half of the run-id path gate: a bead id from bd that would make
// config.RunDir leave or collapse onto runs/ is rejected before the claim,
// leaves no journal behind, and costs the spawn budget nothing, so the
// well-formed bead after it still starts.
func TestStartRejectsABeadIDThatIsNotASinglePathComponent(t *testing.T) {
	w := newWorld(t)
	w.Beads.ReadyBeads = []beads.Record{
		agenticBead("..", "escapes runs/"),
		agenticBead("tevel-x/y", "nests under runs/"),
		agenticBead("tevel-a1", "ordinary"),
	}

	w.S.Config.Selection.Mode = config.SelectionModeDrains
	w.Beads.Records["epic"] = beads.Bead("epic", "root", beads.WithField("issue_type", "epic"))
	w.Beads.ChildrenByParent["epic"] = w.Beads.ReadyBeads
	w.drain("epic", false)

	report := w.tick()

	// Fixture honesty: the malformed ids must survive selection, or the
	// absences below would pass without reaching the gate.
	if report.ReadyCandidates != 3 {
		t.Fatalf("ReadyCandidates = %d, want 3", report.ReadyCandidates)
	}
	if got := w.Beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Errorf("Claimed = %v, want [tevel-a1]", got)
	}
	rejected := map[string]bool{}
	for _, rejection := range report.Rejections {
		rejected[rejection["bead"]] = true
	}
	for _, id := range []string{"..", "tevel-x/y"} {
		if !rejected[id] {
			t.Errorf("Rejections = %v, want one naming %q", report.Rejections, id)
		}
	}
	runsDir := w.S.Config.RunsDir()
	for _, path := range []string{
		filepath.Join(filepath.Dir(runsDir), "journal.jsonl"),
		filepath.Join(runsDir, "tevel-x"),
	} {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("stat %s: err = %v, want IsNotExist", path, err)
		}
	}
}
