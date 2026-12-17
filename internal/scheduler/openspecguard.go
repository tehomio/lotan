// The OpenSpec change guard: a capability epic without a terminal gate stamp
// or with a merged-pr stamp stays open while its OpenSpec change is active on
// the base ref. The finished-epic classifier (selection.FinishedEpics)
// consults the guard only for an epic it would otherwise close.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/closeout"
	"github.com/tehomio/lotan/internal/selection"
)

// The guard's logic is internal/closeout's, shared with the Hub's
// server-side closeout; these are the Scheduler's names for it.

// safeOpenSpecChange is the change-name shape the guard will read.
var safeOpenSpecChange = closeout.SafeOpenSpecChange

// openSpecChangeOf returns the OpenSpec change rec names; see
// closeout.OpenSpecChangeOf.
func openSpecChangeOf(rec beads.Record) (name string, present bool) {
	return closeout.OpenSpecChangeOf(rec)
}

// openSpecHold returns the OpenSpec change guard as a selection.HoldFunc,
// reading the configured base ref of the repo checkout; see
// closeout.NewOpenSpecGuard for its semantics (it never fetches or writes and
// fails closed). Errors go to report.
func (s *Scheduler) openSpecHold(report *TickReport) selection.HoldFunc {
	guard := s.openSpecGuard(report)
	return func(rec beads.Record) (string, bool) {
		cause, _, held := guard(rec)
		return cause, held
	}
}

// openSpecGuardFunc is openSpecHold's guard with its verdict exposed, so the
// closeout gate can tell an active change from an unreadable or invalid one.
type openSpecGuardFunc = closeout.GuardFunc

// openSpecGuard is openSpecHold with each hold's verdict.
func (s *Scheduler) openSpecGuard(report *TickReport) openSpecGuardFunc {
	return closeout.NewOpenSpecGuard(s.Runner, s.Config.RepoRoot, s.Config.Worktree.BaseRef, func(msg string) {
		if report != nil {
			report.Errors = append(report.Errors, msg)
		}
	})
}
