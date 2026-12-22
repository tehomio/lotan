// Phase 5.5 — park an off-workflow Build run in the tick that first sees its pull request.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"fmt"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

// offWorkflowReasonFormat is the run.blocked reason of an off-workflow park; %d is the pull
// request number. Its leading "off-workflow" token survives into the park reason.
const offWorkflowReasonFormat = "off-workflow: pull request #%d shows no Build position reported and no molecule declared"

// offWorkflowPark parks every active Build run that shows a pull request — open or already merged,
// whether or not its bead is closed — with neither off-workflow sign: no Build position reported
// (RunState.BuildPositionReported) and no molecule declared (Board.MoleculeDeclaredBy). It
// implements "Off-workflow Build run is parked when its pull request is first seen" and
// "Off-workflow detection reads the whole run".
//
// It runs straight after refreshPullRequests, which is the phase that first records the pull
// request, and before refreshCompletion and reap, so the block already stands when they read the
// run ("Off-workflow parked run is not accepted as done"). parkRuns ran earlier in the tick, so the
// park path is taken here rather than left for the next tick: run.blocked (actor scheduler,
// off_workflow true) is journaled, the run is re-folded from its journal, and parkOne flags it
// needs-human and closes its pane with the tick's pane context. A run already OffWorkflowParked —
// still blocked, or since cleared by a person — is never blocked again.
//
// Nothing here touches the pull request, the branch or the worktree, and it adds no config key.
// LIMIT: a pull request is seen only at a pull-request refresh, so a pane can open and merge one
// between two refreshes; that run is parked here instead of counted as done, and its merge stands.
//
// parkFresh is the human-gated parks parkRuns flagged earlier this tick: the alert
// (report.HumanGateNotice) is rebuilt over them and this phase's own, so neither drops the other.
// Only journal errors are returned; a bd failure is reported and the flag retried next tick.
func (s *Scheduler) offWorkflowPark(
	board model.Board, pane paneCtx, parkFresh []HumanGatedPark, report *TickReport,
) error {
	var pt *parkTick
	for _, run := range board.Active() {
		if !offWorkflowCandidate(run, board) {
			continue
		}
		if _, err := s.Store.Record(run.RunID, events.RunBlocked, map[string]any{
			"reason":                        fmt.Sprintf(offWorkflowReasonFormat, run.PR.Number),
			events.RunBlockedOffWorkflowKey: true,
		}, events.ActorScheduler); err != nil {
			return err
		}
		report.Add("blocked", run.RunID, fmt.Sprintf("off-workflow: pull request #%d", run.PR.Number))
		refolded, err := s.Store.LoadRun(run.RunID)
		if err != nil {
			return err
		}
		if pt == nil {
			pt = s.newParkTick(board, report)
		}
		if err := s.parkOne(refolded, pt, pane, report); err != nil {
			return err
		}
		if s.hubWorker != nil {
			if err := s.releaseParkedHubRun(refolded.RunID, report); err != nil {
				return err
			}
		}
	}
	if pt == nil || len(pt.fresh) == 0 {
		return nil
	}
	report.HumanGateNotice = humanGateNotice(append(append([]HumanGatedPark{}, parkFresh...), pt.fresh...))
	return nil
}

// offWorkflowCandidate reports whether run meets the off-workflow park rule: a Build run with a
// pull request, not already OffWorkflowParked, that never reported a Build position and whose
// molecule declaration the board does not hold.
func offWorkflowCandidate(run model.RunState, board model.Board) bool {
	return isBuildWorkflow(run) && run.PR != nil && !run.OffWorkflowParked &&
		!run.BuildPositionReported && !board.MoleculeDeclaredBy(run.RunID)
}

// offWorkflowHeld reports whether run is held by an off-workflow block that still stands — the
// one predicate (Blocked && OffWorkflowParked, naming no blocker) under which parkRuns keeps
// parking a merged or bead-closed run, refreshBlockers leaves the block alone, recordBeadClosed
// holds back run.summary, and reap skips the run ("Off-workflow parked run is not accepted as
// done"). The off-workflow run.blocked names no blocker, and refreshBlockers never replaces it
// while it stands, so a block naming beads on an OffWorkflowParked run is a dependency block
// recorded after a person cleared the hold, and ordinary dependency refresh owns it. Likewise the
// scheduler's own status-derived block (statusDerivedBlock), recorded after a person cleared the
// hold, is not held: refreshBlockers retracts it once bd reports the bead workable again.
func offWorkflowHeld(run model.RunState) bool {
	return run.Blocked && run.OffWorkflowParked && len(run.BlockedBy) == 0 && !statusDerivedBlock(run)
}
