// Phase 10: cull and archive finished runs, releasing their panes.
//
// Releasing a pane is terminating its wrapper, NOT closing the pane:
// close-pane acts on the requesting client's focused pane and does nothing
// at all when no client is attached, so a pane whose lifetime is tied to
// its wrapper (--close-on-exit) is released by killing that wrapper and is
// gone by the NEXT snapshot rather than by the time the call returns. The
// focus dance in closeRunPane remains only as the fallback for a pane with
// no wrapper pid on record. Deliberately kept on phase 9's snapshot rather
// than taking a third: a run phase 9 released is no longer reapable, and a
// pane that is already gone is skipped.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"maps"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/audit"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/sessiontrace"
)

// reap culls and archives every reapable run — the runs whose bead is
// closed and whose pane is still held.
//
// Every store write and archiveRun call below is UNCAUGHT: the bead is already
// closed and the work is done, so a failure here is let propagate as this
// method's error return rather than folded the way releaseDeadWorker's
// dead-run archive is — a claim still needs stranding-protection; a closed
// bead does not.
//
// The fold of the run's leftover worker-usage.json is the exception: it is
// best-effort telemetry, so a failure is a report.Errors entry, not a return.
//
// A run held by an off-workflow block (offWorkflowHeld) is not accepted as
// done ("Off-workflow parked run is not accepted as done"): it is skipped with
// a report line, and neither run.reaped nor the archive is journaled while the
// block stands. Once a person clears it with run.unblocked, the run is reaped
// as any other, after journalRunSummary writes the run.summary that
// recordBeadClosed held back (a no-op when one exists).
//
// A Build run's goal bead closes in Phase 8, before deploy, issue comment and
// report. So a reapable run whose pane is still working (live pane id, worker
// not exited, no worker.completed) and which declared a molecule bd does not
// show closed is skipped with a reap-held line — no pane signal, no run.reaped,
// no worktree removal, no archive — until the molecule reads closed, the pane
// reports done, its worker exits, reconcile marks it lost, or it has been quiet
// (quietFor) for its spawn budget (reapHoldBudget). On that last exit it is
// reaped with a reap-hold-expired line, run.reaped carries hold_expired,
// open_molecule, quiet_seconds and budget_seconds, and dropWorktree keeps its
// worktree. The spawn-budget backstop, park and the stall marker all exempt
// bead-closed runs, so this bound is the hold's only one.
func (s *Scheduler) reap(
	board model.Board, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo,
	homePaneID *string, report *TickReport,
) error {
	for _, run := range board.Reapable() {
		if offWorkflowHeld(run) {
			report.Add(offWorkflowReapHeldKind, run.RunID,
				"bead closed, but held by its off-workflow block; not culled until a person clears it")
			continue
		}
		if msg := s.prGateUnmet(run, report); msg != "" {
			report.Errors = append(report.Errors, msg)
			continue
		}
		held, expiry := s.moleculeHold(board, run, report)
		if held {
			continue
		}
		// A signalled worker's agent writes its usage file during its own
		// shutdown. Wait until that file appears or the wrapper journals
		// worker.finished/worker.failed for this spawn (at most usageWaitPolls
		// x usageWaitPollSeconds), then fold any leftover before
		// run.reaped and the session fold.
		if s.closeRunPane(run, snapshot, tabs, homePaneID, report) {
			s.awaitWorkerUsage(run)
		}
		s.foldLeftoverUsage(run, report)
		if run.OffWorkflowParked {
			if err := s.journalRunSummary(run); err != nil {
				return err
			}
		}
		reason := reapedReason(run)
		data := map[string]any{"reason": reason}
		maps.Copy(data, expiry)
		if _, err := s.Store.Record(
			run.RunID, events.RunReaped, data, events.ActorScheduler,
		); err != nil {
			return err
		}
		harnessName := run.WorkerHarness
		if harnessName == "" {
			harnessName = s.Config.Worker.Harness
		}
		s.recordFleetOp("reap", harnessName, run.Provider, "ok", reason)
		s.auditFleet(audit.Event{
			Category: audit.CategoryFleet,
			Action:   "fleet.reap",
			Outcome:  audit.OutcomeOK,
			RunID:    run.RunID,
			BeadID:   run.BeadID,
			Harness:  harnessName,
			Provider: run.Provider,
			Reason:   reason,
		})
		if isAcceptanceRun(run) {
			// Capture <runDir>/acceptance-report.json (capped at 64 KiB) BEFORE
			// dropWorktree / archiveRun moves <runDir> into archive/.
			rawReport, readErr := readAcceptanceReport(acceptanceReportPath(s.Config, run.RunID))
			if s.hubWorker != nil {
				var leaseReason string
				if readErr != nil {
					leaseReason = fmt.Sprintf("acceptance report unreadable: %v", readErr)
				} else if formatted, ferr := acceptance.FormatLeaseReason(rawReport); ferr != nil {
					leaseReason = fmt.Sprintf("acceptance report invalid: %v", ferr)
				} else {
					leaseReason = formatted
				}
				s.hubWorker.markAcceptanceReaped(run, leaseReason)
			} else {
				s.completeAcceptance(run, rawReport, readErr, report)
			}
		} else if s.hubWorker != nil {
			s.hubWorker.markReaped(run)
		}
		// The ledger a Research run's record counts lives in the worktree
		// dropWorktree may remove.
		s.captureResearch(run, report)
		s.dropWorktree(board, run, report)
		// Finish the session BEFORE the archive, which moves the journal
		// finishSession reads out of runs/. Finishing after would mean
		// re-finding the file under a timestamped archive name, and a run whose
		// archive failed would silently stop being traced at all.
		s.finishSession(run.RunID, sessiontrace.OutcomeReaped, "", report)
		if _, err := s.archiveRun(run.RunID, report, nil); err != nil {
			return err
		}
	}
	return nil
}

// prGateUnmet is the reap hold message for a closed-bead run whose pull
// request does not yet satisfy reap.require_pr_merged, or "" when it may be
// culled. The condition follows the run's resolved terminal gate:
//
//	merged-pr  the pull request merged
//	ready-pr   a pull request exists and is merged, or open, not draft and
//	           with CI not failing
//	draft-pr   a pull request exists
//	commit     no pull request is required
//
// A run whose claim recorded no gate (a legacy journal, an adopted pane)
// resolves it from the declaration without labels. With no lifecycle wired, or
// one that does not resolve (reported), the gate is merged-pr, the condition
// reap always enforced. A research run opens no pull request — Research
// publishes through its own path, so the condition would hold it forever.
func (s *Scheduler) prGateUnmet(run model.RunState, report *TickReport) string {
	if !s.Config.Reap.RequirePRMerged || run.IsResearch() || isAcceptanceRun(run) {
		return ""
	}
	gate := run.TerminalGate
	if gate == "" {
		gate = gateMergedPR
		if eff, ok, err := s.resolveLifecycle(nil); err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf(
				"%s: %v; reaping as if its gate were merged-pr", run.RunID, err))
		} else if ok {
			gate = eff.TerminalGate.Value
		}
	}
	pr := run.PR
	hasPR := pr != nil && pr.Number != 0
	switch gate {
	case "commit":
		return ""
	case "draft-pr":
		if hasPR {
			return ""
		}
	case "ready-pr":
		if run.Merged() || (hasPR && pr.State == model.PrOpen && !pr.IsDraft && pr.CI != model.CiFailure) {
			return ""
		}
	default:
		if run.Merged() {
			return ""
		}
		gate = gateMergedPR
	}
	if gate == gateMergedPR {
		return fmt.Sprintf(
			"%s: bead is closed but its pull request is not merged; not culling "+
				"(reap.require_pr_merged)", run.RunID)
	}
	return fmt.Sprintf(
		"%s: bead is closed but its pull request does not satisfy the %s gate; not culling "+
			"(reap.require_pr_merged)", run.RunID, gate)
}

// gateMergedPR is the lifecycle terminal gate token that requires a merge.
const gateMergedPR = "merged-pr"

// offWorkflowReapHeldKind is the report action of a reapable run reap skips:
// because its off-workflow block still stands, or because its pane is still
// working an open build molecule (moleculeHold).
const offWorkflowReapHeldKind = "reap-held"

// closedByPaneReapedReason is the run.reaped reason of every run that is not
// a research run: its pane closed its bead.
const closedByPaneReapedReason = "bead closed by its pane"

// reapedReason picks the run.reaped reason by the run's workflow: a research
// run ended by handing its goal bead back, every other run by closing it.
func reapedReason(run model.RunState) string {
	if run.IsResearch() {
		return ResearchReapedReason
	}
	if isAcceptanceRun(run) {
		return AcceptanceReapedReason
	}
	return closedByPaneReapedReason
}
