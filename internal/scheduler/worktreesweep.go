// The worktree sweep phase: the loop's own call into the worktree sweeper,
// right after reap. Reap and the dead-worker and throttle-handoff archive
// paths decide what happens to a run's tree at the moment the run ends;
// the sweep is what later removes the trees those paths left behind once
// their bead closes, and saves unmerged work before it does. The sweeper
// owns every decision and every git command; this file only decides WHEN to
// call it and how to word what it did.

package scheduler

import (
	"fmt"
	"time"

	"github.com/tehomio/lotan/internal/worktreesweep"
)

// WorktreeSweeper is the worktree sweep as the tick sees it: one pass that
// classifies every worktree, directory and hidden ref shachar left behind
// and acts on the verdicts. *worktreesweep.Sweeper is the production
// implementation; a test supplies its own.
type WorktreeSweeper interface {
	Apply() (worktreesweep.Report, error)
}

var _ WorktreeSweeper = (*worktreesweep.Sweeper)(nil)

// worktreeSweepInterval is the least time between two sweep passes of one
// Scheduler. A code constant, not a config key: the sweep's own rules (the
// grace and the ref retention) are counted in days, so a pass every quarter
// of an hour is far finer than anything it decides.
const worktreeSweepInterval = 15 * time.Minute

// sweepWorktrees is the worktree sweep phase (10.5): it runs one sweeper
// pass when the phase is enabled and its interval has elapsed, and turns
// each entry of the pass into one report line.
//
// It never fails the tick. A pass that could not run is a report error, and
// a pass that cannot run still waits one interval — lastWorktreeSweep is set
// BEFORE Apply — so a broken git is retried every interval, not every tick.
// A fresh Scheduler (zero lastWorktreeSweep) sweeps on its first tick.
//
// Every removal and every keep is named, one line per entry, so nothing the
// sweep did or declined to do is silent.
func (s *Scheduler) sweepWorktrees(report *TickReport) {
	if s.Sweeper == nil || !s.Config.Worktree.SweepEnabled {
		return
	}
	now := s.Clock()
	if !s.lastWorktreeSweep.IsZero() && now.Sub(s.lastWorktreeSweep) < worktreeSweepInterval {
		return
	}
	s.lastWorktreeSweep = now

	swept, err := s.Sweeper.Apply()
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("worktree sweep could not run: %v", err))
		return
	}
	for _, e := range swept.Entries {
		reportSweepEntry(report, e)
	}
}

// reportSweepEntry words one swept entry: a removal or a keep as an action,
// a failure as a report error.
func reportSweepEntry(report *TickReport, e worktreesweep.Entry) {
	subject := sweepSubject(e)
	switch {
	case e.Outcome == worktreesweep.OutcomeRemoved:
		report.Add(worktreeRemovedKind, subject, removedDetail(e))
	case e.Outcome == worktreesweep.OutcomeFailed:
		report.Errors = append(report.Errors,
			fmt.Sprintf("%s: worktree sweep failed on %s: %s", subject, e.Path, e.Err))
	case isKeptEntry(e):
		report.Add(worktreeKeptKind, subject, keptDetail(e))
	}
}

// sweepSubject names the entry by its run, else its bead, else its kind.
func sweepSubject(e worktreesweep.Entry) string {
	for _, s := range []string{e.RunID, e.BeadID} {
		if s != "" {
			return s
		}
	}
	return e.Kind
}

// isKeptEntry reports whether the entry stayed on disk, by outcome or, when
// no outcome was recorded, by a keep or report verdict.
func isKeptEntry(e worktreesweep.Entry) bool {
	if e.Outcome != "" {
		return e.Outcome == worktreesweep.OutcomeKept
	}
	return e.Verdict == worktreesweep.VerdictKeep || e.Verdict == worktreesweep.VerdictReport
}

// removedDetail words a removal: the path, why, and any saved ref.
func removedDetail(e worktreesweep.Entry) string {
	detail := e.Path
	if e.Reason != "" {
		detail += " (" + e.Reason + "): " + e.Detail
	}
	if e.SavedRef != "" {
		detail += " saved as " + e.SavedRef + " at " + e.SavedHash
	}
	return detail
}

// keptDetail words a keep, or a report-only verdict.
func keptDetail(e worktreesweep.Entry) string {
	if e.Verdict == worktreesweep.VerdictReport {
		return fmt.Sprintf("%s reported only (%s): %s", e.Path, e.Reason, e.Detail)
	}
	return fmt.Sprintf("%s kept (%s): %s", e.Path, e.Reason, e.Detail)
}
