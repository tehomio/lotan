package conductor

import (
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/limits"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/scheduler"
)

// Ceiling is how many panes the fleet may run at once.
//
// Derived from the slice when it can be: `floor(fleet.memory_high /
// worker.memory_high)` is how many panes fit the slice at their own configured
// ceiling, so the admission number and the memory budget come off the same two
// values instead of a third that can drift from both. That derivation is gated
// on the per-pane cgroup layer being on, because with it off no pane is nested
// under the slice at all and its ceiling describes nothing — sizing the fleet
// off a number that is not even requested would silently shrink it on every
// host without delegation.
//
// This number is a policy this conductor applies, not one the kernel applies
// for it: `MemoryHigh=` throttles via reclaim rather than refusing, so panes
// past the derived ceiling thrash instead of being capped. `zellij.max_panes`
// is the only hard backstop on pane count.
//
// Otherwise `zellij.max_panes`.
//
// The derived value is taken only when [limits.DerivedCeiling] both succeeded
// AND returned a non-zero number: a 0 falls through to the fallback rather
// than capping the fleet at nothing.
//
// THE `derived != 0` HALF IS CURRENTLY UNREACHABLE and is kept deliberately, so
// nobody rediscovers it as an untested branch and deletes it:
// [limits.DerivedCeiling] returns ok=false for every zero or unparseable input
// and clamps its answer to at least 1, so it can never return (0, true). The
// guard costs one comparison; it earns its place as the thing that keeps this
// call site correct if that clamp is ever relaxed.
func (c *Conductor) Ceiling() int {
	if c.Config.Worker.Limits.Cgroup {
		if derived, ok := limits.DerivedCeiling(
			c.Config.Fleet.MemoryHigh, c.Config.Worker.Limits.MemoryHigh,
		); ok && derived != 0 {
			return derived
		}
	}
	return c.Config.Zellij.MaxPanes
}

// budget advances usage policy on the unthrottled ceiling and returns how
// many panes the fleet may start on this service; nil means "no cap".
//
// # A ceiling at least zellij.max_panes is handed no cap at all
//
// and that is the compatibility line rather than an optimisation. A finished
// run still counts as `active` until its pane is culled; the board here is read
// BEFORE the tick and the reap happens inside it, so a saturated fleet computes
// a budget of 0 and scheduler.Scheduler.Tick then treats that 0 as a hard
// ceiling on its OWN post-reap free slots — the slot the reap just freed cannot
// be refilled until the next rotation. An UNCONDUCTED tick — the unregistered
// `tick` route, and the pane-anchored loop this conductor replaced — passes no
// budget, computes `max_panes - len(active)` after the reap, and starts the
// replacement in the same tick.
//
// Passing nil restores that exactly, and loses nothing on the way:
// `max_spawns_per_tick` is enforced inside the spawn phase, by the tick itself,
// not by this caller — so an uncapped tick is still rate-limited, and nil is a
// true no-op against today rather than a loosening. It is precisely the
// no-config default ([Conductor.Ceiling]'s fallback is `max_panes`).
//
// A ceiling BELOW `zellij.max_panes` (a slice-derived ceiling, or the usage
// throttle's cap) keeps the conservative pre-tick count: the budget is the free
// room under the ceiling, at most remaining, and never negative (a ceiling or
// allowance of 0 grants 0, which is how a halted throttle drains its excess
// panes).
func (c *Conductor) budget(reg fleets.Registration, unthrottled, remaining int) *int {
	ceiling := c.throttleCeiling(reg, unthrottled)
	if ceiling >= c.Config.Zellij.MaxPanes {
		return nil
	}
	granted := 0
	if remaining > 0 {
		width := min(unthrottled, c.Config.Zellij.MaxPanes)
		live := c.running(c.boardOrNone(), reg)
		granted = max(0, min(remaining, ceiling-live))
		// Use the same pre-tick count as the grant: reap may free a pane
		// during reconciliation, but does not change this rotation's grant.
		// Name usage only if removing its cap would have granted a slot.
		if c.orders != nil && ceiling <= live && live < width {
			c.orders.AdmissionHold = throttleHold(c.orders, ceiling, width)
		}
	}
	return &granted
}

// running is the live panes this fleet holds — never negative.
//
// This is the PRE-TICK count, and it deliberately includes runs that the tick
// about to run will reap. That costs a freed slot one rotation of latency, and
// only matters under a ceiling below `zellij.max_panes`: the tick's own
// completion phase confirms a closure by asking `bd`, and the only pre-tick
// evidence a run is finishing is `worker.completed`, which the pane's agent must
// volunteer by running `done` (this machine's own journals put it at 18-24% of
// real completions).
//
// A nil board — the board could not be read at all — counts as zero rather than
// as an error, which is what keeps an unreadable journal from stopping the
// fleet reconciling.
//
// Only slot-holding runs count: a parked run (blocked/exhausted with no pane —
// model.RunState.Parked) holds no slot, so it does not shrink the fleet's
// spawn budget.
func (c *Conductor) running(board *model.Board, reg fleets.Registration) int {
	if board == nil {
		return 0
	}
	return len(board.ForDomain(c.owns(reg)).SlotHolders())
}

// owns is the domain this fleet's runs are ATTRIBUTED to, routed through the
// same ladder a tab-anchored scheduler uses (admission-owned).
func (c *Conductor) owns(reg fleets.Registration) string {
	return scheduler.OwningDomain(c.Config, reg.Domain)
}

// boardOrNone is the board, or nil if it cannot be read at all.
//
// A backstop on the one path whose failure would stop the fleet reconciling —
// the same one the pane-anchored loop kept before this module existed. budget
// is that path; retireTargets (throttle.go) is the deliberate second caller,
// because an unreadable board must not stop the rotation there either — it
// requests no handoffs and says so. Not a licence to widen the next one.
//
// journal.Read SKIPS malformed lines rather than failing, so no amount of
// content corruption can make store.LoadBoard return an error at all. Every
// error it can actually report is an I/O one — the runs directory unreadable,
// or a run's own journal unopenable — and every one of them arrives at the
// single return below, which is why one fixture covers the branch.
//
// This still swallows ANY error rather than enumerating them: the point is that
// the rotation continues whatever the read failed on, and a future reader that
// does report a parse failure must not need this function changed to stay
// caught.
func (c *Conductor) boardOrNone() *model.Board {
	board, err := c.Store.LoadBoard()
	if err != nil {
		return nil
	}
	return &board
}
