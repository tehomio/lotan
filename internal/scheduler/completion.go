// Phase 6: watching for beads the panes have closed. The scheduler never
// closes one itself.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/model"
)

// refreshCompletion watches for beads the panes have closed.
//
// The pane merges its own pull request once CI is green and closes its
// bead afterwards; that close is the completion signal. `bd` is the
// authority — a pane's own worker.completed report is a hint that saves a
// tick, not proof.
//
// A research run ends differently: Research hands its goal bead back rather
// than closing it, so a research run is left alone until its worker has
// exited, and then ends when `bd` no longer shows the bead in_progress. One
// whose worker exited with the bead still in_progress is not ended here —
// the dead-worker phase handles it exactly as it handles a build run.
//
// An acceptance run never closes its bead either: it ends when its agent
// reports done or its worker exits (acceptanceFinished).
func (s *Scheduler) refreshCompletion(board model.Board, report *TickReport) error {
	for _, run := range board.Active() {
		if run.BeadClosed {
			continue
		}
		if isAcceptanceRun(run) {
			if !acceptanceFinished(run) {
				continue
			}
			if err := s.markAcceptanceEnded(run, board, report); err != nil {
				return err
			}
			continue
		}
		if run.IsResearch() && !run.WorkerExited() {
			continue
		}
		status, err := s.Beads.StatusOf(run.BeadID)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: could not read bead status: %v", run.RunID, err))
			continue
		}
		if run.IsResearch() {
			if strings.ToLower(strings.TrimSpace(status)) == beads.StatusInProgress {
				continue
			}
			if err := s.markResearchEnded(run, board, report); err != nil {
				return err
			}
			continue
		}
		if _, satisfied := beads.SatisfiedStatuses[status]; !satisfied {
			continue
		}
		if err := s.markBeadClosed(run, board, "the pane closed its bead", report); err != nil {
			return err
		}
	}
	return nil
}
