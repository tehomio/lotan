// The two turn-order functions the rotation no longer calls.
//
// The conductor serves exactly one fleet, so there is no turn to order and no
// per-turn share to cap. Both functions stay, signature unchanged, only because
// internal/balance's starvation simulation (outside this package, in another
// lane) still drives them; nothing in the conductor reads either one.
//
// The blank line below keeps this header out of package-doc position:
// conductor.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package conductor

import (
	"sort"

	"github.com/tehomio/lotan/internal/fleets"
)

// TurnCap is the most one domain may grab in a single turn: the whole ceiling
// for one registration, an equal share of it otherwise.
//
// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains. The
// conductor never calls it; internal/balance's starvation simulation does.
func TurnCap(ceiling, count int) int {
	if count <= 1 {
		return ceiling
	}
	return max(1, ceiling/count)
}

// TurnOrder is longest-since-granted first, with a rotating tie-break. Pure:
// it is parameterised on the clock map and the sweep offset, and the result is
// byte-identical run to run. The tie key is double-modded because Go's `%`
// keeps the sign of its left operand.
//
// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains. The
// conductor never calls it; internal/balance's starvation simulation does.
func TurnOrder(regs []fleets.Registration, grantedAt map[string]float64, sweep int) []fleets.Registration {
	count := len(regs)
	if count == 0 {
		return nil
	}
	start := ((sweep % count) + count) % count

	type entry struct {
		key float64
		tie int
		reg fleets.Registration
	}
	entries := make([]entry, count)
	for index, reg := range regs {
		entries[index] = entry{
			key: grantedAt[reg.Domain],
			tie: ((index-start)%count + count) % count,
			reg: reg,
		}
	}
	sort.SliceStable(entries, func(a, b int) bool {
		if entries[a].key != entries[b].key {
			return entries[a].key < entries[b].key
		}
		return entries[a].tie < entries[b].tie
	})

	ordered := make([]fleets.Registration, count)
	for index, e := range entries {
		ordered[index] = e.reg
	}
	return ordered
}
