package selection

import (
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
)

// dispatchBatch covers focused, consent-held and unrelated beads.
func dispatchBatch() []beads.Record {
	return []beads.Record{
		bead("tevel-e1", withIssueType("epic"), withLabels("auto")),
		bead("tevel-e1.1", withNullLabels(), withParent("tevel-e1")),
		bead("tevel-e1.2", withLabels("no-auto"), withParent("tevel-e1")),
		bead("tevel-backlog", withLabels("auto")),
		bead("tevel-mol-abc.step", withLabels("auto")),
	}
}

func TestSelect_WithoutDrainsRejectsEveryBead(t *testing.T) {
	batch := dispatchBatch()
	got := Select(batch, config.DefaultSelection(), Options{ExcludeIDs: []string{"tevel-backlog"}})
	if len(got.Candidates) != 0 || len(got.NeedsConsent) != 0 || len(got.Rejections) != len(batch) {
		t.Fatalf("unexpected selection: %+v", got)
	}
	for i, r := range got.Rejections {
		if r.BeadID != batch[i].ID || r.Reason != "not in any drain (the drain list is empty)" {
			t.Errorf("rejection %d: %+v", i, r)
		}
	}
}

func TestSelect_WithAFocusIsExactlySelectFocused(t *testing.T) {
	batch := dispatchBatch()
	cfg := config.DefaultSelection()
	focus := scope([]string{"tevel-e1.1", "tevel-e1.2", "tevel-mol-abc.step"})
	opts := Options{ExcludeIDs: []string{"tevel-backlog"}, Focuses: focusOn(focus)}

	got := Select(batch, cfg, opts)
	want := selectFocused(parseBeads(batch), []FocusScope{focus}, set(opts.ExcludeIDs...), set())

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Select(Focuses=%+v) = %+v, selectFocused() = %+v", focus, got, want)
	}
	if len(got.Candidates) == 0 || len(got.NeedsConsent) == 0 || len(got.Rejections) == 0 {
		t.Fatalf("fixture produced nothing to compare: %+v", got)
	}
}
