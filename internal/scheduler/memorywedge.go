// Phase 8: noticing a pane whose memory ceiling has become unsatisfiable.
//
// Unlike the stall check (stalls.go), this is a MEASUREMENT. There is no
// grace and no settle gap because there is nothing to infer — when swap is
// forbidden for a scope and the memory that cannot be reclaimed without swap
// already meets MemoryHigh on its own, no reclaim can bring it under and the
// throttle is permanent. The arithmetic, and specifically why anonymous
// memory counts, lives on limits.MemoryState.Unreclaimable.
//
// It reads and journals: it does not kill the pane, raise its ceiling, or
// delete its scratchpad — what to do about a wedged pane is a judgement
// about work in flight, and this phase's whole job is to make the fact
// legible so somebody can make it.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/limits"
	"github.com/tehomio/lotan/internal/model"
)

// ScopeMemoryFunc reads ONE pane's cgroup memory accounting, found from the
// run it belongs to.
//
// A seam that cannot read a scope says so by returning nil: "unknown" is
// the only failure this phase can act on, so a nil state is the whole of
// the failure vocabulary and an error arm would carry nothing into the
// journal that nil does not. There is no recover() here either, and never
// should be — internal/limits states that rule at apply.go:43-50: a Go seam
// that panics is a CRASHED PROGRAM, not a raised exception. The sibling
// pressure probe bound beside this one in ConductStart declines an error
// arm for the same reason.
type ScopeMemoryFunc func(runID, token string) *limits.MemoryState

// checkMemoryWedges is the phase entry point: for every active run with a
// readable scope, journal the wedge or its recovery.
//
// The wedged/recovered pair is written ONCE PER EPISODE, not once per tick,
// because the journal is re-read under
// a lock to compute each next seq, so an event every tick makes every later
// append more expensive. run.MemoryWedged is the persisted latch
// (model/runstate.go:113) and RunMemoryRecovered retracts it
// (model/fold.go:442).
func (s *Scheduler) checkMemoryWedges(board model.Board, report *TickReport) error {
	if s.ScopeMemory == nil {
		return nil
	}
	active := board.Active()
	sortRuns(active)
	for _, run := range active {
		state := s.ScopeMemory(run.RunID, run.SpawnToken)
		if state == nil {
			// Unreadable is UNKNOWN, never "recovered": retracting on a
			// scope that merely went unreadable would clear the latch on
			// exactly the pane whose cgroup is in the worst shape, and
			// re-arm it next tick, writing the pair over and over.
			continue
		}
		if state.Wedged() {
			if run.MemoryWedged {
				continue
			}
			detail := state.Describe()
			if _, err := s.Store.Record(run.RunID, events.RunMemoryWedged,
				map[string]any{"detail": detail}, events.ActorScheduler); err != nil {
				return err
			}
			report.Add("memory-wedged", run.RunID, detail)
		} else if run.MemoryWedged {
			if _, err := s.Store.Record(run.RunID, events.RunMemoryRecovered,
				map[string]any{}, events.ActorScheduler); err != nil {
				return err
			}
			report.Add("memory-recovered", run.RunID, "its ceiling is satisfiable again")
		}
	}
	return nil
}
