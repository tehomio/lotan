// Phase 9: release a run whose worker exited while zellij kept its pane on
// screen, and block its bead once that has happened too often.
//
// zellij outlives the command it was given. When a `build` agent's wrapper
// exits without closing its bead — the harness died, the machine was
// suspended, the agent hit a wall and stopped talking — the pane sits there
// looking exactly like a working one, and the run holds its slot and its
// claim forever. Nothing else in the tick notices: the pane exists, so
// reconcile does not lose it; the bead is open, so completion does not
// finish it; the journal has a recent line, so the stall check does not
// flag it.
//
// The whole phase is biased toward the FALSE NEGATIVE, built out of states
// and durations, never event order. Missing a dead worker for one more tick
// costs a slot for thirty seconds; releasing a live one takes a bead away
// from an agent that is mid-sentence.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/telemetry"
)

// checkDeadWorkers walks board.Active(), in runSort order, and hands any dead
// worker to releaseDeadWorker.
//
// The decision-time re-read asks whether the bead is still WORKABLE, not
// merely whether it is unfinished (beads.WorkableStatuses): a release is
// `bd update --status open`, so any other status is a decision somebody
// already made, and going ahead would revert it.
//
// Returns an error only for the one write this phase lets propagate —
// releaseDeadWorker's own store writes and markBeadClosed's, which propagate uncaught.
func (s *Scheduler) checkDeadWorkers(
	board model.Board, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo,
	homePaneID *string, report *TickReport,
) error {
	grace := UsableGrace(s.Config.Guardrails.DeadWorkerGraceSeconds)
	if grace == nil {
		return nil
	}
	active := board.Active()
	sortRuns(active)
	for _, run := range active {
		if run.Lost || run.PaneID == nil || *run.PaneID == "" {
			// A pane that is gone — or that moved out of our slaves tab —
			// is already `lost` from reconcile, and revive owns it. This
			// clause keeps a SIGHUP'd pane awaiting respawn out of this
			// phase entirely, so its exit code is never counted as a
			// failure of the bead.
			continue
		}
		if _, ok := snapshot.Pane(*run.PaneID); !ok {
			continue
		}
		if !run.WorkerExited() {
			continue
		}
		if DeadWorkerExempt(run) != "" {
			continue
		}
		if isAcceptanceRun(run) {
			if err := s.markAcceptanceEnded(run, board, report); err != nil {
				return err
			}
			continue
		}
		quiet := s.quietSinceExit(run)
		if quiet == nil || *quiet < *grace {
			continue
		}
		// The last moment before an irreversible act, so ask `bd` again
		// even though completion asked a few phases ago. The only window
		// left is between two phases of one tick, and the re-read costs
		// one `bd show` per candidate — and candidates only exist when
		// something has actually died.
		status, err := s.Beads.StatusOf(run.BeadID)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf(
				"%s: could not confirm the bead is still open before releasing it: %v",
				run.RunID, err))
			continue
		}
		normalised := strings.ToLower(strings.TrimSpace(status))
		if run.IsResearch() && normalised != beads.StatusInProgress {
			// The same ending refreshCompletion gives a research run whose
			// bead was handed back (closed on publish or an amendment, open
			// on abandon); the race is that it landed after that phase ran.
			// Routing it here keeps the published epic's enrolment from
			// being skipped.
			if err := s.markResearchEnded(run, board, report); err != nil {
				return err
			}
			continue
		}
		if _, satisfied := beads.SatisfiedStatuses[normalised]; satisfied {
			if err := s.markBeadClosed(
				run, board, "confirmed closed before release; reap will cull it", report,
			); err != nil {
				return err
			}
			continue
		}
		if _, workable := beads.WorkableStatuses[normalised]; !workable {
			// Somebody has already decided something about this bead —
			// `blocked`, `in_review`, anything a person or a later `bd`
			// introduces. The release's whole mechanism is
			// `bd update --status open`, so going ahead would silently
			// overturn that decision. The run is still stranded, so this
			// is loud rather than an action: it needs a person, and the
			// report says which command ends it.
			report.Errors = append(report.Errors, fmt.Sprintf(
				"%s: its worker exited but the bead is %q, not open — the scheduler will "+
					"not hand back a bead somebody else parked. Clear it, or %s release "+
					"--run %s --keep-bead",
				run.RunID, status, config.Program, run.RunID))
			continue
		}
		if err := s.releaseDeadWorker(run, board, snapshot, tabs, homePaneID, report); err != nil {
			return err
		}
	}
	return nil
}

// quietSinceExit is seconds since the pane's wrapper last spoke, or nil if
// unreadable.
//
// worker.finished / worker.failed are the last ACTOR_WORKER events a pane
// whose command has exited can produce, so once run.WorkerExited() holds,
// this clock IS the exit clock. The clock is moved by ANY worker event,
// including one from a wrapper this run no longer has — unlike
// WorkerExited, which is gated on the current wrapper's identity. That is
// deliberate rather than an oversight: a stale wrapper speaking restarts
// the grace, which delays a release and never causes one.
func (s *Scheduler) quietSinceExit(run model.RunState) *float64 {
	stamp, ok := events.ParseTS(run.LastWorkerEventTS)
	if !ok {
		return nil
	}
	quiet := s.Clock().Sub(stamp).Seconds()
	if quiet < 0 {
		quiet = 0
	}
	return &quiet
}

// releaseDeadWorker culls, hands the bead back — or blocks it — and only
// then archives.
//
// ORDER. The `bd` handback comes BEFORE the archive because the archive is
// the point of no return: it moves the run's journal out of runs/, and a
// bead left in_progress behind a journal that is no longer there is
// invisible to every later tick. So a `bd` call that fails stops the
// sequence where it stands, with the journal in place and the run still
// active: the next tick sees a run whose pane is gone, marks it lost, and
// revive puts a fresh agent on the bead it still holds.
//
// THE TWO `bd` PATHS DO NOT SHARE THAT POLICY. It is right for a HANDBACK —
// a retry is what the handback was asking for anyway. It is exactly wrong
// for a BLOCK, where the retry is the outcome the breaker was added to
// stop: the run would be lost, revived, and killed again with the tally
// frozen, because the tally is written after the `bd` step that just
// failed. So a refused block marks the RUN blocked instead
// (strandUnblockableRun), which is the flag both revive and
// DeadWorkerExempt already honour, and the run keeps its claim and its
// evidence until a person clears it.
//
// FAILURE POLICY for the other steps matches the reap path, not
// releaseDeadWorker's own bd steps: once the pane is culled, stopping half
// way is what leaves a claim with nothing alive behind it, so the cull and
// the archive each report what went wrong and the sequence continues.
//
// The two journal writes below (RunReleased, then BeadAttemptFailed) are
// the deliberate exception: a store that cannot be written is not a
// partial failure the tick can route around, so both propagate as this
// method's own error return.
func (s *Scheduler) releaseDeadWorker(
	run model.RunState, board model.Board, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo,
	homePaneID *string, report *TickReport,
) error {
	attempt := board.AttemptsFor(run.BeadID) + 1
	threshold := s.Config.Guardrails.DeadWorkerAttempts

	// %q: run.Failure is free text a pane wrote, newlines included, and
	// this reason is rendered into the tick report's action and error
	// lines — quoting it keeps it one escaped token that cannot leave its
	// own line.
	var reason string
	if run.ExitCode != nil {
		reason = fmt.Sprintf("its worker exited (exit code %d) with the bead still open", *run.ExitCode)
	} else {
		reason = fmt.Sprintf("its worker failed (%q) with the bead still open", run.Failure)
	}

	s.closeRunPane(run, snapshot, tabs, homePaneID, report)

	// Named before it is written, because the block note points a human at
	// it and that note has to reach the bead before the `bd` step it is
	// part of. archiveRun is what the move itself resolves, and both are
	// given the same `when`, so the two cannot disagree. Uncaught: a Plan
	// failure on this naming path propagates as this method's error return.
	when := s.Clock()
	planned, err := archive.Plan(s.Config.ArchiveDir(), run.RunID, when)
	if err != nil {
		return err
	}

	blocking := attempt >= threshold
	if blocking {
		committed, err := s.blockBead(run, attempt, reason, planned, board, report)
		if err != nil {
			return err
		}
		if !committed {
			// The note reached the bead even though the status change did
			// not — Client.Block writes it first, deliberately — and this
			// path then falsifies it twice: nothing is archived below,
			// and its remedy does not work for a run the next line
			// strands. Correcting it is part of the same step, not an
			// afterthought.
			s.retractTheRefusedBlock(run, planned, report)
			return s.strandUnblockableRun(run, reason, attempt, report)
		}
	} else {
		if !s.handBack(run, reason, attempt, threshold, report) {
			// Nothing irreversible has happened yet, and nothing else
			// may: leaving the journal in runs/ is what keeps the run
			// visible to the tick that will retry it.
			return nil
		}
	}

	if _, err := s.Store.Record(
		run.RunID, events.RunReleased, map[string]any{"reason": reason}, events.ActorScheduler,
	); err != nil {
		return err
	}
	s.recordFleetRelease(run.RunID, run.BeadID, run.WorkerHarness, run.Provider, releaseReasonDeadWorker, reason)
	// Before the archive, exactly as in reap: a released run is one of the
	// more interesting shapes in the log, and it is the shape that
	// disappears if the session is finished after the journal has moved.
	s.finishSession(run.RunID, sessiontrace.OutcomeReleased, telemetry.ReleaseDeadWorker, report)
	archivePath := s.archiveDeadRun(run.RunID, report, when)
	// AFTER the archive, because the path is part of the fact — and on the
	// scheduler journal, because the line above just moved this run's own
	// journal out of runs/. A tally kept there would be destroyed by the
	// very event that creates it.
	if _, err := s.Store.Record(config.SchedulerRunID, events.BeadAttemptFailed, map[string]any{
		"bead":      run.BeadID,
		"attempt":   attempt,
		"reason":    reason,
		"exit_code": run.ExitCode,
		"run":       run.RunID,
		"archive":   archivePath,
	}, events.ActorScheduler); err != nil {
		return err
	}
	if blocking {
		// AFTER the tally above, which the fold would otherwise re-count,
		// and only once the note has been composed from it.
		if err := s.clearAttemptsAfterBlock(run, report); err != nil {
			return err
		}
	}
	if blocking && archivePath == Unarchived {
		s.retractTheArchiveClaim(run, planned, report)
	}
	return nil
}

// strandUnblockableRun marks the RUN blocked when `bd` refused to block its
// bead.
//
// The breaker has decided this bead is hopeless, and the one mechanism
// that takes it out of the queue has just failed. Doing nothing more would
// restart the exact loop the breaker exists to stop: the pane is already
// culled, so the next tick loses the run and revive respawns it — revive
// refuses only merged, blocked and exhausted runs, none of which this is.
// The tally cannot save us either; it is written after the `bd` call that
// failed, so it stays frozen and every death is attempt N forever.
//
// `blocked` on the RUN is a different fact from `blocked` on the bead, and
// it is the one this scheduler can still write: it is journalled locally,
// revive honours it, and DeadWorkerExempt honours it, so the run keeps its
// claim and its journal instead of being fed to a fresh agent. It names no
// blocking bead deliberately — `bd` has nothing to say about this one. That
// is why the detail below names a COMMAND rather than a bead.
func (s *Scheduler) strandUnblockableRun(
	run model.RunState, reason string, attempt int, report *TickReport,
) error {
	detail := fmt.Sprintf(
		"the scheduler could not set the bead blocked after %d failed run(s) (%s); the run "+
			"keeps its claim so nothing respawns onto it — block the bead by hand to keep it "+
			"out of the queue, or `%s release --run %s` to hand it back and let the fleet "+
			"retry it (unless a %s label was already on the bead, which release leaves for "+
			"you to remove)",
		attempt, reason, config.Program, run.RunID, ParkLabel)
	if _, err := s.Store.Record(
		run.RunID, events.RunBlocked, map[string]any{"reason": detail}, events.ActorScheduler,
	); err != nil {
		return err
	}
	report.Add("blocked", run.RunID, detail)
	return nil
}

// clearAttemptsAfterBlock voids the tally the block was decided from — the
// breaker has fired.
//
// The note this block writes tells a human to fix the cause and
// `bd update <bead> --status open`. A tally that survived the block would
// make that instruction a trap: the next death is attempt N+1, N+1 < N is
// false, and the bead is blocked again on its FIRST death with a note
// reading "blocked after N+1 run(s)". Unlike clearAttempts this is
// unconditional: the tally it clears includes the death recorded moments
// ago, which the board this tick was read from cannot see.
func (s *Scheduler) clearAttemptsAfterBlock(run model.RunState, report *TickReport) error {
	if _, err := s.Store.Record(config.SchedulerRunID, events.BeadAttemptsCleared,
		map[string]any{"bead": run.BeadID, "reason": "the bead was blocked"}, events.ActorScheduler,
	); err != nil {
		return err
	}
	report.Add("attempts-cleared", run.RunID, "it is blocked; a reopened bead starts from zero")
	return nil
}

// retractTheArchiveClaim tells the bead the journal its note names was
// never written.
//
// The note has to be composed before the move, so the one thing it can get
// wrong is a move that then fails. Left uncorrected it sends whoever clears
// the block to a path that does not exist, which reads as a lost journal
// rather than as one that was never archived.
func (s *Scheduler) retractTheArchiveClaim(run model.RunState, planned string, report *TickReport) {
	s.correctTheBlockNote(run, fmt.Sprintf(
		"scheduler: correction — %s. Nothing was written to %s; the tick that blocked this "+
			"bead reports why.", Unarchived, planned), report)
}

// retractTheRefusedBlock corrects the note a REFUSED block left standing on
// the bead.
//
// `bd` writes the note before the status update, so a refusal coming from
// the status update leaves the bead carrying a note that is wrong twice
// over: it names planned, which this path never writes, and it prescribes
// `bd update <bead> --status open`, which does NOT make this bead
// workable — strandUnblockableRun is about to hold the RUN blocked, and
// that run keeps the claim, so an open bead is selected by nothing and
// revived onto nothing. The remedy named instead is the one that ends the
// strand: `release` archives the run and hands the bead back in one step,
// so the claim goes with the block.
func (s *Scheduler) retractTheRefusedBlock(run model.RunState, planned string, report *TickReport) {
	s.correctTheBlockNote(run, fmt.Sprintf(
		"scheduler: correction — this bead was NOT set blocked (%s: nothing was written to "+
			"%s), and the scheduler is holding run %s blocked so nothing respawns onto it. "+
			"That run still holds the claim, so `bd update %s --status open` on its own will "+
			"NOT make this bead workable — nothing will select it. Fix the cause, then "+
			"`%s release --run %s`, which hands the bead back to `open` and archives the run "+
			"so the fleet can pick it up again (unless a %s label was already on the bead, which "+
			"release leaves for you to remove). To keep it out of the queue instead, set it "+
			"blocked by hand.",
		Unarchived, planned, run.RunID, run.BeadID, config.Program, run.RunID, ParkLabel), report)
}

// correctTheBlockNote writes a correction to a block note, or reports that
// it could not be written.
//
// Every caller is fixing text `bd` has already accepted onto the bead, so a
// failure here is loud rather than fatal: the note stays wrong, and the
// tick says which bead is carrying it.
func (s *Scheduler) correctTheBlockNote(run model.RunState, text string, report *TickReport) {
	if err := s.Beads.Note(run.BeadID, text); err != nil {
		report.Errors = append(report.Errors,
			fmt.Sprintf("%s: could not correct the block note: %v", run.RunID, err))
	}
}

// archiveDeadRun is archiveRun, but a failure to move the directory is not
// fatal.
//
// Reap can afford to let archiveRun raise — the bead is closed and the
// work is done. Here the bead is still claimed and its pane is already
// gone, so propagating would strand it exactly as releaseDeadWorker's own
// doc comment describes. The tally is still written; it just names no
// journal, and a block note that already named the planned path is
// corrected by retractTheArchiveClaim.
//
// Folds EVERY archiveRun failure here, not only the OS-level ones — Go has no
// exception hierarchy to narrow the catch by. archiveRun's steps are
// WriteSummary (a JSON encode ahead of its write), Plan, the journal write, and Move; nothing in the actual payload
// shapes that reach the encoder can fail its encode (traced through
// archive.WriteSummary's encoder, journal.Append's encodeLine, and
// journal.Read's forgiving decoder — none rejects what this package ever
// hands it), so every REACHABLE failure here is still filesystem work, and
// the wider net costs nothing observable and is the safer direction to be
// wrong in.
func (s *Scheduler) archiveDeadRun(runID string, report *TickReport, when time.Time) string {
	path, err := s.archiveRun(runID, report, &when)
	if err != nil {
		report.Errors = append(report.Errors,
			fmt.Sprintf("%s: could not archive the dead run's journal: %v", runID, err))
		return Unarchived
	}
	return path
}

// handBack returns the bead to `open` so the next tick can retry it.
//
// false when `bd` refused, which stops the release before it archives
// anything — see releaseDeadWorker.
func (s *Scheduler) handBack(
	run model.RunState, reason string, attempt, threshold int, report *TickReport,
) bool {
	detail := fmt.Sprintf("%s; bead handed back (attempt %d/%d)", reason, attempt, threshold)
	if err := s.Beads.Release(run.BeadID, fmt.Sprintf(
		"scheduler released this bead: %s (attempt %d of %d)", reason, attempt, threshold),
	); err != nil {
		report.Errors = append(report.Errors,
			fmt.Sprintf("%s: could not hand the bead back: %v", run.RunID, err))
		report.Add("released-dead-worker", run.RunID, fmt.Sprintf(
			"%s; the bead could NOT be handed back (attempt %d/%d) — the run keeps its "+
				"journal so a later tick retries it", reason, attempt, threshold))
		return false
	}
	report.Add("released-dead-worker", run.RunID, detail)
	return true
}

// blockBead is the circuit breaker: stop retrying a bead that keeps
// killing its run.
//
// Without it the self-healing release is a loop — the same bead is
// re-claimed and re-killed every tick, burning a slot each round with
// nothing in the report that reads as a fault. false when `bd` refused the
// block, and then the caller marks the run blocked instead of letting a
// later tick retry it. The question is raised either way; it is the only
// thing that puts [NEEDS INPUT] on the tab names, and a `bd` that will not
// answer is precisely when a person is needed.
//
// The trailing store write (InputRequested) is uncaught and propagates
// here as this method's own error return — the same exception the two
// journal writes in releaseDeadWorker take.
func (s *Scheduler) blockBead(
	run model.RunState, attempt int, reason, archivePath string, board model.Board,
	report *TickReport,
) (bool, error) {
	archives := append(append([]string{}, board.ArchivesFor(run.BeadID)...), archivePath)
	// Quoted when it is the pane's own failure text, for the reason
	// releaseDeadWorker's reason variable is: this reaches both the block
	// note and the console, and only the exit-code branch is a number we
	// wrote.
	var lastExit string
	if run.ExitCode != nil {
		lastExit = strconv.FormatInt(*run.ExitCode, 10)
	} else {
		lastExit = strconv.Quote(run.Failure)
	}
	// Never let this text begin with "-": `bd note` passes it to cobra,
	// which parses a leading hyphen as a flag and fails the whole call.
	// "scheduler:" is a fixed prefix and every interpolation is behind it.
	note := fmt.Sprintf(
		"scheduler: blocked after %d run(s) of this bead died with it still open. "+
			"Last exit: %s. Archived journals: %s. Nothing will pick it up while it is "+
			"blocked (the scheduler only selects `open` beads) — fix the cause, then "+
			"`bd update %s --status open`.",
		attempt, lastExit, strings.Join(archives, ", "), run.BeadID)
	blocked := true
	if err := s.Beads.Block(run.BeadID, note); err != nil {
		report.Errors = append(report.Errors,
			fmt.Sprintf("%s: could not block the bead: %v", run.RunID, err))
		blocked = false
	}
	// The id is DERIVED from the fact, not minted: the fold keys questions
	// by id, so a fresh id per raise would mint a new permanent entry
	// every time, all with identical text, on a journal nothing archives.
	// (bead, attempt) names the fact this question is about, so re-asking
	// it folds onto the same Question and is idempotent.
	if _, err := s.Store.Record(config.SchedulerRunID, events.InputRequested, map[string]any{
		"question_id": blockQuestionID(run.BeadID, attempt),
		"question": fmt.Sprintf(
			"%s has died %d time(s) and is now blocked. Last exit: %s. Read %s and decide "+
				"what to do with it.",
			run.BeadID, attempt, lastExit, strings.Join(archives, ", ")),
		"options": []string{"fix and reopen", "leave it blocked"},
	}, events.ActorScheduler); err != nil {
		return blocked, err
	}
	// Both channels, deliberately: an action says what changed on this
	// tick, and a block is a fault a person has to clear, so it also
	// belongs in the loud channel that makes `tick` exit non-zero.
	report.Add("bead-blocked", run.RunID, fmt.Sprintf("blocked after %d failed run(s)", attempt))
	report.Errors = append(report.Errors,
		fmt.Sprintf("%s: blocked after %d failed run(s) — %s", run.BeadID, attempt, note))
	return blocked, nil
}
