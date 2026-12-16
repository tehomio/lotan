// markBeadClosed and clearAttempts, hoisted here rather than living beside
// either caller: BOTH the watch arm's completion phase (which asks `bd`
// once and finds a bead already closed) and the lifecycle arm's dead-worker
// phase (which asks again, right before the irreversible release, in case
// completion landed between the two phases) call these.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

// markBeadClosed records a bead's closure and forgets the bead's earlier
// deaths.
//
// Neither store write below is caught: a store.Record failure propagates out
// of the phase that called this as a Go error.
func (s *Scheduler) markBeadClosed(run model.RunState, board model.Board, detail string, report *TickReport) error {
	return s.recordBeadClosed(run, board, map[string]any{"reported_by_pane": run.Completed}, detail, report)
}

// markResearchEnded is markBeadClosed's variant for a research run whose
// pane handed its goal bead back: the close is the scheduler's reading of
// `bd`, never the pane's report, so reported_by_pane is false, and the
// record says why under events.BeadClosedReasonKey.
//
// Once the close is journaled it enrols the run's published epic as a drain
// when the pane asked for that (enrollResearchEpic). That step is best-effort
// and never fails the close: run.bead_closed already stands, so a later tick
// does not revisit the run.
func (s *Scheduler) markResearchEnded(run model.RunState, board model.Board, report *TickReport) error {
	if err := s.recordBeadClosed(run, board, map[string]any{
		"reported_by_pane":         false,
		events.BeadClosedReasonKey: ResearchEndedReason,
	}, ResearchEndedReason, report); err != nil {
		return err
	}
	s.enrollResearchEpic(run, report)
	return nil
}

// recordBeadClosed journals run.bead_closed with data, reports it with
// detail, and forgets the bead's earlier deaths.
//
// While an off-workflow block stands (offWorkflowHeld) the close is still
// recorded, but run.summary is not journaled: the run is not accepted as done
// ("Off-workflow parked run is not accepted as done"), and reap journals the
// summary once a person has cleared the block.
func (s *Scheduler) recordBeadClosed(
	run model.RunState, board model.Board, data map[string]any, detail string, report *TickReport,
) error {
	if _, err := s.Store.Record(run.RunID, events.RunBeadClosed, data, events.ActorScheduler); err != nil {
		return err
	}
	report.Add("bead-closed", run.RunID, detail)
	if !offWorkflowHeld(run) {
		if err := s.journalRunSummary(run); err != nil {
			return err
		}
	}
	return s.clearAttempts(board, run, report)
}

// clearAttempts forgets a bead's earlier deaths, because this run of it
// landed.
//
// Without this the circuit breaker counts across unrelated successes, so a
// bead that fails intermittently is eventually blocked on the back of a run
// that went fine. board is this fleet's narrowed board, which is correct:
// BeadAttempts rides through Board.ForDomain unnarrowed precisely because
// the fact is about a BEAD, not a run.
func (s *Scheduler) clearAttempts(board model.Board, run model.RunState, report *TickReport) error {
	if board.AttemptsFor(run.BeadID) == 0 {
		return nil
	}
	if _, err := s.Store.Record(
		config.SchedulerRunID, events.BeadAttemptsCleared,
		map[string]any{"bead": run.BeadID, "reason": "the bead closed"}, events.ActorScheduler,
	); err != nil {
		return err
	}
	report.Add("attempts-cleared", run.RunID, "it completed; earlier deaths no longer count")
	return nil
}
