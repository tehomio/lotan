// Resume-first pruning: a bead handed back by a usage-throttle handoff that
// nothing will ever resume leaves the resume-first set.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/model"
)

// Reasons a resume-first entry is dropped without being resumed.
const (
	resumeDroppedClosed  = "bead closed"
	resumeDroppedClaimed = "bead claimed elsewhere"
)

// pruneResume drops resume-first beads nothing will ever resume: a bead that
// closed, or one in_progress with no active run on the board (claimed by a
// person, another tool or another machine — shachar's own spawn journals
// handoff.resumed instead). Each is journaled so the ledger stops folding it,
// and the pruned list is returned for this tick's ordering.
//
// A bead in bd ready is kept without a read. Any other status (open but
// waiting on a dependency, blocked, deferred) is kept too: it may come back,
// and it is still owed. A status that cannot be read is kept; the next tick
// asks again.
func (s *Scheduler) pruneResume(
	full model.Board, ready []beads.Record, resume []string, report *TickReport,
) ([]string, error) {
	if s.Handoffs == nil || len(resume) == 0 {
		return resume, nil
	}
	kept := make([]string, 0, len(resume))
	for _, beadID := range resume {
		reason := s.resumeDropReason(full, ready, beadID)
		if reason == "" {
			kept = append(kept, beadID)
			continue
		}
		if err := s.Handoffs.ResumeDropped(beadID, reason); err != nil {
			return nil, err
		}
		report.Add(HandoffDroppedKind, beadID, reason+"; no longer owed a resume after a usage-throttle handoff")
	}
	return kept, nil
}

// resumeDropReason is why beadID is no longer owed a resume, or "" when it
// still is.
func (s *Scheduler) resumeDropReason(full model.Board, ready []beads.Record, beadID string) string {
	if slices.ContainsFunc(ready, func(r beads.Record) bool { return r.ID == beadID }) {
		return ""
	}
	status, err := s.Beads.StatusOf(beadID)
	if err != nil {
		return ""
	}
	switch strings.ToLower(status) {
	case beads.StatusClosed:
		return resumeDroppedClosed
	case beads.StatusInProgress:
		for _, run := range full.Runs {
			if run.Active() && run.BeadID == beadID {
				return ""
			}
		}
		return resumeDroppedClaimed
	}
	return ""
}
