package selection

import (
	"testing"

	"github.com/tehomio/lotan/internal/beads"
)

// TestFinishedEpicsBlockedStatusIsNotAHold pins that a blocked epic is
// classified by its subtree alone (tevel-gdwbum.14): a childless blocked
// sub-epic is finished, the HoldFunc still sees it, and status alone never
// puts it in Held or Holds.
func TestFinishedEpicsBlockedStatusIsNotAHold(t *testing.T) {
	records := []beads.Record{
		epicBead("tevel-e", ""),
		epicBead("tevel-e.1", "tevel-e", withStatus("blocked")),
	}
	var asked []string
	hold := func(rec beads.Record) (string, bool) {
		asked = append(asked, rec.ID)
		return "", false
	}

	got := FinishedEpics("tevel-e", records, nil, hold)

	assertPlan(t, got, EpicClosePlan{Close: []string{"tevel-e.1", "tevel-e"}, RootFinished: true})
	if !sameIDs(asked, []string{"tevel-e.1", "tevel-e"}) {
		t.Errorf("hold asked = %v, want [tevel-e.1 tevel-e]", asked)
	}
}
