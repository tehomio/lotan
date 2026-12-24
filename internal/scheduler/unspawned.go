// Phase 1.6: hand back a run that journalled run.claimed but never got a
// pane.
//
// A start is claim -> worktree -> pane inside one tick (launchClaimed), and
// every failure on the way hands the bead back. Only a process that ends
// between run.claimed and run.spawned — a `lotan drain restart`, an update's
// re-exec, a crash — leaves a run claimed with no pane and no spawn record.
// Nothing else ever acts on it: reconcile loses only a run whose pane is
// gone, revive revives only a lost run, and the dead-worker check needs a
// pane. So the run held its slot (and, in hub-worker mode, its renewed
// lease) forever while lower-priority beads were spawned past it
// (lotan-rmmq.13).
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/telemetry"
)

// UnspawnedReleasedKind is the action kind of a claimed run handed back
// because no pane was ever spawned for it.
const UnspawnedReleasedKind = "released-unspawned"

// unspawnedReason is the release reason of a claimed run with no pane.
const unspawnedReason = "claimed but no pane was ever spawned (the scheduler stopped between run.claimed and the spawn)"

// handBackUnspawnedClaims hands back every active run of board that is still
// claimed (never spawned, adopted or revived) and has no pane. Every start
// this process makes finishes inside its own tick, so such a run at the top of
// a tick was stranded by an earlier process; the first tick after a restart
// therefore recovers it.
//
// The bead is handed back only while it is workable, re-read now as the
// dead-worker release does: Beads.Release is `bd update --status open`, and in
// hub-worker mode the decorator turns it into a failed LeaseReport, on which
// lotan-server reopens the bead and re-dispatches it. A bead already closed
// (or, in hub-worker mode, its lease reported completed) or decided otherwise
// (blocked: the lease reported parked) is left as it is and only the local run
// is released. A tracker that cannot answer or refuses the handback leaves the
// run claimed for the next tick to retry, and says so in the report.
func (s *Scheduler) handBackUnspawnedClaims(board model.Board, report *TickReport) error {
	for _, run := range board.Active() {
		if run.Lifecycle != model.LifecycleClaimed || run.Lost || paneOrEmpty(run.PaneID) != "" {
			continue
		}
		status, err := s.Beads.StatusOf(run.BeadID)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf(
				"%s: %s, but the bead's status could not be read to hand it back: %v", run.RunID, unspawnedReason, err))
			continue
		}
		normalised := strings.ToLower(strings.TrimSpace(status))
		detail := unspawnedReason + "; bead handed back"
		_, workable := beads.WorkableStatuses[normalised]
		switch {
		case workable:
			if err := s.Beads.Release(run.BeadID, "scheduler released this bead: "+unspawnedReason); err != nil {
				report.Errors = append(report.Errors, fmt.Sprintf(
					"%s: %s, but the bead could not be handed back: %v", run.RunID, unspawnedReason, err))
				continue
			}
		default:
			detail = fmt.Sprintf("%s; the bead is %q and is left as it is", unspawnedReason, status)
			if s.hubWorker != nil {
				outcome := LeaseOutcomeParked
				if _, satisfied := beads.SatisfiedStatuses[normalised]; satisfied {
					outcome = LeaseOutcomeCompleted
				}
				s.hubWorker.end(run.BeadID, outcome, detail)
			}
		}
		if _, err := s.Store.Record(run.RunID, events.RunReleased,
			map[string]any{"reason": unspawnedReason}, events.ActorScheduler); err != nil {
			return err
		}
		s.finishSession(run.RunID, sessiontrace.OutcomeReleased, telemetry.ReleaseSpawnFailed, report)
		report.Add(UnspawnedReleasedKind, run.RunID, detail)
	}
	return nil
}
