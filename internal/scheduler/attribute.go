// Phase 0: naming this fleet the owner of an unattributed run whose pane is
// plainly ours.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
)

// attribute names this fleet the owner of the unattributed runs that are
// plainly ours.
//
// Runs journalled before ownership existed carry no domain, and a run owned
// by nobody is acted on by nobody — so without this, adding ownership would
// strand every run already on the board. The evidence is the pane, and
// nothing else is safe to conclude: a live run whose pane sits in one of OUR
// worker tabs is ours. Anything else is REPORTED, never seized; guessing is
// the bug this change removes.
func (s *Scheduler) attribute(
	board model.Board, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo, owns string, report *TickReport,
) error {
	if owns == "" {
		return nil // un-scoped: this fleet owns everything and stamps nothing
	}
	for _, run := range board.Unattributed() {
		paneID := ""
		if run.PaneID != nil {
			paneID = *run.PaneID
		}
		pane, found := snapshot.Pane(paneID)
		switch {
		case found && inWorkerTab(tabs, pane.TabID):
			if _, err := s.Store.Record(run.RunID, events.RunAttributed, map[string]any{
				"domain": owns, "source": "pane in our slaves tab",
			}, events.ActorScheduler); err != nil {
				return err
			}
			report.Add("attributed", run.RunID, fmt.Sprintf("owned by %s (pane %s)", owns, pane.PaneID))
		case found:
			// Live, and in somebody else's tab. It is not ours to attribute
			// and emphatically not ours to hand back: an agent is working in
			// that pane right now, and `release` would take its bead away.
			report.UnattributedRuns = append(report.UnattributedRuns,
				unattributedRunSummary(run, &pane, report.SlavesTab))
		default:
			report.UnattributedRuns = append(report.UnattributedRuns,
				unattributedRunSummary(run, nil, report.SlavesTab))
		}
	}
	return nil
}
