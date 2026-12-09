// The edge-triggered journal of stuck forced handoffs, so `shachar status` (a
// journal fold) can see what only the tick's snapshot decides.

package scheduler

import (
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
)

// Why a latched run stopped being stuck, journaled in run.handoff_unstuck.
const (
	unstuckPaneGone   = "its pane is gone"
	unstuckWorkerPane = "its pane is one of this fleet's worker panes; the close is attempted"
	unstuckBeadClosed = "the bead closed before the handoff finished; the handoff is dropped"
	unstuckParked     = "the run is parked (blocked or exhausted); the handoff is dropped"
)

// noteHandoffStuck journals run.handoff_stuck for a StuckHandoffs entry, once per episode:
// nothing when the run is already latched with the same kind.
func (s *Scheduler) noteHandoffStuck(run model.RunState, pane multiplexer.PaneInfo, kind string) error {
	if run.HandoffStuck && run.HandoffStuckKind == kind {
		return nil
	}
	_, err := s.Store.Record(run.RunID, events.RunHandoffStuck,
		map[string]any{"kind": kind, "reason": stuckHandoffReasons[kind], "pane_id": pane.PaneID, "tab": pane.TabName},
		events.ActorScheduler)
	return err
}

// noteHandoffUnstuck journals run.handoff_unstuck when the run is latched; nothing otherwise.
func (s *Scheduler) noteHandoffUnstuck(run model.RunState, reason string) error {
	if !run.HandoffStuck {
		return nil
	}
	_, err := s.Store.Record(run.RunID, events.RunHandoffUnstuck,
		map[string]any{"reason": reason}, events.ActorScheduler)
	return err
}

// retractKeptCheckPassed journals run.handoff_unstuck for a forced handoff whose
// kept-check passed: its pane is gone, or is one of this fleet's worker panes.
func (s *Scheduler) retractKeptCheckPassed(p *throttlePass, run model.RunState) error {
	reason := unstuckWorkerPane
	if paneGone(run, p.snapshot) {
		reason = unstuckPaneGone
	}
	return s.noteHandoffUnstuck(run, reason)
}
