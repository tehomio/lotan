package scheduler

import (
	"errors"
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/selection"
)

const proseRefusal = `names unfinished prerequisite(s) ["tevel-b"] in its description with no blocking dependency on them — add each with bd dep add`

func proseDependent() beads.Record {
	return drainBead("tevel-a", "x",
		beads.WithField("description", "## Depends on\n- tevel-b\n"))
}

// runProseSpawn runs one spawn over ready with the given listing/closed and
// returns the fake and report.
func runProseSpawn(
	t *testing.T, ready []beads.Record, unfinished []beads.Record, useListing bool, closed map[string]struct{},
) (*beads.Fake, *TickReport) {
	t.Helper()
	return runProseSpawnErr(t, ready, unfinished, useListing, closed, nil)
}

// runProseSpawnErr is runProseSpawn with the fake's ReadError set, so the
// shared listing's Get (Unfinished) fails while Ready still answers.
func runProseSpawnErr(
	t *testing.T, ready []beads.Record, unfinished []beads.Record, useListing bool, closed map[string]struct{},
	readErr error,
) (*beads.Fake, *TickReport) {
	t.Helper()
	s, _, _ := newTestScheduler(t)
	worldDrainsConfig(&s.Config)
	// The dependent and its ready-batch prerequisite are each admitted through a
	// one-bead drain; a prerequisite held only in the listing is not a candidate.
	setTickDrains(s, selection.BeadScope("tevel-a"), selection.BeadScope("tevel-b"))
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = false
	s.Config.Guardrails.RequireWorktree = false

	fb := mustFakeBeads(t, s)
	fb.ReadyBeads = ready
	if unfinished != nil {
		fb.ChildrenByParent = map[string][]beads.Record{"tevel-p0": unfinished}
	}
	fb.ReadError = readErr
	var listing *beads.Listing
	if useListing {
		listing = beads.NewListing(fb)
	}
	report := &TickReport{}
	err := s.spawn(model.Board{}, singleTabPlacer(s, multiplexer.TabID("2")), 3,
		Fleet{}, nil, nil, listing, closed, report)
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	return fb, report
}

func assertProseRefused(t *testing.T, fb *beads.Fake, report *TickReport) {
	t.Helper()
	if len(fb.Claimed) != 0 {
		t.Errorf("Claimed = %v, want none", fb.Claimed)
	}
	if report.ReadyCandidates != 0 {
		t.Errorf("ReadyCandidates = %d, want 0", report.ReadyCandidates)
	}
	want := map[string]string{"bead": "tevel-a", "reason": proseRefusal}
	if len(report.Rejections) != 1 || !reflect.DeepEqual(report.Rejections[0], want) {
		t.Errorf("Rejections = %v, want [%v]", report.Rejections, want)
	}
}

func assertClaimedA(t *testing.T, fb *beads.Fake, report *TickReport) {
	t.Helper()
	if !reflect.DeepEqual(fb.Claimed, []string{"tevel-a"}) {
		t.Errorf("Claimed = %v, want [tevel-a]; rejections %v", fb.Claimed, report.Rejections)
	}
}

func proseUnfinished() []beads.Record { return []beads.Record{beads.Bead("tevel-b", "prereq")} }

// S1: a prose-only dependency on an unfinished bead is refused.
func TestSpawnProseBlockerRefusesDependent(t *testing.T) {
	fb, report := runProseSpawn(t, []beads.Record{proseDependent()}, proseUnfinished(), true, nil)
	assertProseRefused(t, fb, report)
}

// S2: fixture honesty — with the prerequisite finished the same bead is claimed.
func TestSpawnProseBlockerAbsentWhenPrerequisiteFinished(t *testing.T) {
	fb, report := runProseSpawn(t, []beads.Record{proseDependent()}, nil, true, nil)
	assertClaimedA(t, fb, report)
}

// S3: a nil listing falls back to the ready batch as the universe.
func TestSpawnProseBlockerNilListingFallsBackToReadyBatch(t *testing.T) {
	fb, report := runProseSpawn(t, []beads.Record{proseDependent()}, proseUnfinished(), false, nil)
	assertClaimedA(t, fb, report)

	both := []beads.Record{proseDependent(), drainBead("tevel-b", "prereq")}
	fb, report = runProseSpawn(t, both, nil, false, nil)
	if len(fb.Claimed) != 1 || fb.Claimed[0] != "tevel-b" {
		t.Errorf("Claimed = %v, want [tevel-b]", fb.Claimed)
	}
	want := map[string]string{"bead": "tevel-a", "reason": proseRefusal}
	found := false
	for _, r := range report.Rejections {
		if reflect.DeepEqual(r, want) {
			found = true
		}
	}
	if !found {
		t.Errorf("Rejections = %v, want to contain %v", report.Rejections, want)
	}
}

// S5: an epic closed this tick is removed from the stale shared listing.
func TestSpawnProseBlockerIgnoresPrerequisiteClosedThisTick(t *testing.T) {
	fb, report := runProseSpawn(t, []beads.Record{proseDependent()}, proseUnfinished(), true,
		map[string]struct{}{"tevel-b": {}})
	assertClaimedA(t, fb, report)
}

// S7: a listing whose Get fails falls back to the ready batch as the universe
// and spawn still returns nil (runProseSpawnErr fails the test on any error).
func TestSpawnProseBlockerListingErrorFallsBackToReadyBatch(t *testing.T) {
	boom := errors.New("bd list down")

	// A ready-batch prerequisite still refuses the dependent: exactly the one
	// prose rejection, and the prerequisite itself is claimed.
	both := []beads.Record{proseDependent(), drainBead("tevel-b", "prereq")}
	fb, report := runProseSpawnErr(t, both, proseUnfinished(), true, nil, boom)
	if !reflect.DeepEqual(fb.Claimed, []string{"tevel-b"}) {
		t.Errorf("Claimed = %v, want [tevel-b]", fb.Claimed)
	}
	want := []map[string]string{{"bead": "tevel-a", "reason": proseRefusal}}
	if !reflect.DeepEqual(report.Rejections, want) {
		t.Errorf("Rejections = %v, want %v", report.Rejections, want)
	}

	// A prerequisite only in the (unreadable) unfinished listing is not known,
	// so the dependent is claimed with no rejection at all.
	fb, report = runProseSpawnErr(t, []beads.Record{proseDependent()}, proseUnfinished(), true, nil, boom)
	assertClaimedA(t, fb, report)
	if len(report.Rejections) != 0 {
		t.Errorf("Rejections = %v, want none", report.Rejections)
	}

	// Fixture honesty: the same non-ready prerequisite with a readable listing refuses.
	fb, report = runProseSpawnErr(t, []beads.Record{proseDependent()}, proseUnfinished(), true, nil, nil)
	assertProseRefused(t, fb, report)
}
