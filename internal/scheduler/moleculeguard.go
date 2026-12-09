// The build-molecule guard reap and dropWorktree share: a Build run's goal bead
// closes in Phase 8, before deploy, issue comment and report, so a closed bead no
// longer means the pane has finished. These helpers read the molecule the run
// declared and decide whether to hold the reap and whether to keep the worktree.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments" in
// docs/scheduler-go-internals.md.

package scheduler

import (
	"errors"
	"fmt"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
)

// reapHoldExpiredKind is the report action of a bead-closed run whose molecule
// hold ran out: its pane was quiet for its whole spawn budget, so reap culls it
// and keeps the worktree.
const reapHoldExpiredKind = "reap-hold-expired"

// paneStillWorking reports whether run's pane is believed live (hasLivePaneID)
// and its worker has neither exited (WorkerExited) nor reported done (Completed,
// worker.completed).
func paneStillWorking(run model.RunState) bool {
	return hasLivePaneID(run) && !run.WorkerExited() && !run.Completed
}

// openMoleculeRoot returns the first root in board.MoleculeRootsDeclaredBy(run.RunID)
// that bd does not show closed, and why; "", "" when every declared root reads
// closed or the run declared none. A root bd reports not found (a burned wisp,
// beads.ErrNotFound) counts as finished, like a closed one; any other read
// failure counts as OPEN (fail closed). Phase 8 closes the goal bead before
// deploy, issue comment and report, so a closed bead no longer means the pane
// has finished.
func (s *Scheduler) openMoleculeRoot(board model.Board, run model.RunState) (root, why string) {
	for _, candidate := range board.MoleculeRootsDeclaredBy(run.RunID) {
		record, err := s.Beads.Show(candidate)
		if errors.Is(err, beads.ErrNotFound) {
			continue
		}
		if err != nil {
			return candidate, fmt.Sprintf("bd could not read it: %v", err)
		}
		if _, closed := beads.SatisfiedStatuses[record.Status]; !closed {
			return candidate, fmt.Sprintf("bd shows it %s", record.Status)
		}
	}
	return "", ""
}

// reapHoldBudget is how long, in whole seconds, a bead-closed run's pane may
// stay quiet while reap holds it: the spawn budget its current pane was handed
// (the attach record's spawn_budget_seconds, read as spawnBudgetFactsFrom does),
// else [spawn_budget] default_seconds. Both are finite and above 0, so the hold
// always ends.
func (s *Scheduler) reapHoldBudget(run model.RunState) int64 {
	records, err := journal.Read(s.Store.JournalPath(run.RunID))
	if err == nil {
		if facts := spawnBudgetFactsFrom(records); facts.known {
			return facts.budget
		}
	}
	return wholeBudgetSeconds(s.Config.SpawnBudget.DefaultSeconds)
}

// moleculeHold is reap's verdict on a bead-closed run whose pane may still be
// working its build molecule. held: skip this run this tick (a reap-held line is
// reported). expiry non-nil: the hold ran out this tick (a reap-hold-expired line
// is reported) and these keys go onto run.reaped. (false, nil): reap as before.
func (s *Scheduler) moleculeHold(
	board model.Board, run model.RunState, report *TickReport,
) (held bool, expiry map[string]any) {
	if !paneStillWorking(run) {
		return false, nil
	}
	root, why := s.openMoleculeRoot(board, run)
	if root == "" {
		return false, nil
	}
	budget := s.reapHoldBudget(run)
	quiet := s.quietFor(run)
	if quiet != nil && *quiet < float64(budget) {
		report.Add(offWorkflowReapHeldKind, run.RunID, fmt.Sprintf(
			"bead closed, but its pane is still working build molecule %s (%s); "+
				"not culled until that molecule closes, the pane reports done, its worker exits, "+
				"or it has been quiet %ds (quiet %ds so far)",
			root, why, budget, roundHalfEven(*quiet)))
		return true, nil
	}
	// A nil quiet (no parseable StartedAt, LastWorkerEventTS or PaneAttachedAt)
	// counts as expired: there is no evidence of a working agent, and the hold
	// must stay finite.
	quietS := int64(0)
	if quiet != nil {
		quietS = roundHalfEven(*quiet)
	}
	report.Add(reapHoldExpiredKind, run.RunID, fmt.Sprintf(
		"bead closed and build molecule %s still open (%s), but its pane has been quiet %ds, "+
			"at least its %ds spawn budget; culling the pane and keeping the worktree",
		root, why, quietS, budget))
	return false, map[string]any{
		"hold_expired":   true,
		"open_molecule":  root,
		"quiet_seconds":  quietS,
		"budget_seconds": budget,
	}
}
