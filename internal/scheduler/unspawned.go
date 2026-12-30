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
// (lotan-rmmq.13). The claim of a process that is still alive is left alone:
// it may be spawning the pane right now (claimer.go).
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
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
// claimed (never spawned, adopted or revived), has no pane, and whose claimer
// — the process that journalled its run.claimed (claimer.go) — is gone. A
// claim whose claimer is alive is in flight: the loop journals run.claimed
// seconds before the pane exists, and a hand-run `lotan tick` (outside the
// loop lock, conductor.RotateOnce) or a second loop must not hand it back
// under it. A claim recorded before the claimer was stamped counts as
// stranded, so the first tick after a restart recovers it.
//
// The bead is handed back only while it is workable, re-read now as the
// dead-worker release does: Beads.Release is `bd update --status open`, and in
// hub-worker mode the decorator turns it into a failed LeaseReport, on which
// lotan-server reopens the bead and re-dispatches it. A run whose hub lease
// already has a report queued (`lotan release --run`, or an earlier image's
// own report) touches no bead: the hub holds it and acts on that report. A
// bead already closed or decided otherwise is left as it is and only the
// local run is released; in hub-worker mode its lease is reported completed
// when the bead is closed and parked otherwise, and the hub blocks a bead
// reported parked (so a deferred bead ends up blocked). A tracker that
// cannot answer or refuses the handback leaves the run claimed for the next
// tick to retry, and says so in the report.
func (s *Scheduler) handBackUnspawnedClaims(board model.Board, report *TickReport) error {
	for _, run := range board.Active() {
		if run.Lifecycle != model.LifecycleClaimed || run.Lost || paneOrEmpty(run.PaneID) != "" {
			continue
		}
		records, err := journal.Read(s.Store.JournalPath(run.RunID))
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf(
				"%s: claimed with no pane, but its journal could not be read: %v", run.RunID, err))
			continue
		}
		if claimerAlive(latestClaim(records)) {
			continue
		}
		reported, err := s.leaseReported(records)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf(
				"%s: %s, but the hub lease outbox could not be read: %v", run.RunID, unspawnedReason, err))
			continue
		}
		if reported {
			if err := s.releaseUnspawned(run.RunID, unspawnedReason+"; its hub lease was already reported", report); err != nil {
				return err
			}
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
		if err := s.releaseUnspawned(run.RunID, detail, report); err != nil {
			return err
		}
	}
	return nil
}

// releaseUnspawned journals runID released as an unspawned claim.
func (s *Scheduler) releaseUnspawned(runID, detail string, report *TickReport) error {
	if _, err := s.Store.Record(runID, events.RunReleased,
		map[string]any{"reason": unspawnedReason}, events.ActorScheduler); err != nil {
		return err
	}
	s.recordFleetRelease(runID, runID, "", "", releaseReasonSpawnFailed, detail)
	s.finishSession(runID, sessiontrace.OutcomeReleased, telemetry.ReleaseSpawnFailed, report)
	report.Add(UnspawnedReleasedKind, runID, detail)
	return nil
}

// latestClaim is the data of the latest run.claimed in records; nil if none.
func latestClaim(records []events.Event) map[string]any {
	for i := len(records) - 1; i >= 0; i-- {
		if records[i].Event == events.RunClaimed {
			return records[i].Data
		}
	}
	return nil
}

// leaseReported reports whether the hub lease the run's claim (records) holds
// already has a LeaseReport queued in the scheduler journal: the hub holds
// that bead, and bd would refuse to hand it back.
func (s *Scheduler) leaseReported(records []events.Event) (bool, error) {
	id, _ := claimedLease(records)
	if id == "" {
		return false, nil
	}
	outbox, err := journal.Read(s.Store.JournalPath(config.SchedulerRunID))
	if err != nil {
		return false, err
	}
	for _, r := range outbox {
		if got, _ := r.Data[events.LeaseReportLeaseIDKey].(string); r.Event == events.LeaseReportQueued && got == id {
			return true, nil
		}
	}
	return false, nil
}
