// CEILING — focus.go's priority ceiling for one drain. Like focus.go's, this
// is a FILE comment, separated from the package clause by a blank line, so
// selection.go keeps the package's only doc comment.
//
// PlanCeiling splits a drain's subtree by own priority: Within is the work at
// or above the ceiling; PulledIn is every unfinished bead transitively
// blocking it, wherever it lives, so the drain can actually finish that work;
// Outside is the part of PulledIn beyond the subtree, which the CLI preview
// and the tick report list; AboveCeiling counts what the ceiling leaves
// untouched. Rank lets a pulled-in blocker jump the queue as far as the work
// it unblocks.
//
// The walk stops at `elsewhere`, every other active drain's own subtree: a bead
// there belongs to that drain whatever order the drains were set in, so a
// ceiling drain never claims it, never works it and never walks through it.

package selection

import (
	"fmt"
	"slices"

	"github.com/tehomio/lotan/internal/beads"
)

// CeilingPlan is what a priority ceiling makes of one drain's subtree. See
// PlanCeiling.
type CeilingPlan struct {
	// Within holds the subtree's non-container beads whose own priority is at
	// most the ceiling, in subtree (listing) order.
	Within []string
	// PulledIn holds every unfinished bead that transitively blocks a Within
	// bead and is not itself Within, in breadth-first discovery order.
	PulledIn []string
	// Outside is the part of PulledIn that is not in the subtree, sorted by id.
	Outside []string
	// AboveCeiling counts the subtree's non-container beads above the
	// ceiling that are not pulled in.
	AboveCeiling int
	// Rank holds, for each PulledIn bead only, the minimum of its own priority
	// and the priority of every Within bead it transitively blocks.
	Rank map[string]int
}

// PlanCeiling works out which beads a drain of epic with priority ceiling
// works. It is pure: no I/O, and no map ranging whose order reaches the result.
//
// subtree is the epic's unfinished subtree (beads.SubtreeOf over unfinished);
// unfinished is the tracker-wide unfinished listing; edges maps a bead to its
// unsatisfied blockers (beads.BlockingEdges); elsewhere holds the beads under
// every other active drain.
//
// A container is an epic by issue_type (IsEpic): it is never Within and never
// counted above the ceiling, so a sub-epic's own priority never gates the beads
// beneath it. A bead with no priority ranks 99, above every ceiling.
//
// The pull-in walk runs breadth-first over edges from the Within beads in
// order. It follows a blocker only when the blocker is in unfinished (an absent
// one is satisfied), not Within, and not in elsewhere, where the walk stops
// without traversing through it. A seen-set makes it cycle-safe.
//
// Rank walks each Within bead's blocker closure under the same unfinished and
// elsewhere stops, passing through other Within beads, so a pulled-in bead
// inherits the priority of every Within bead it transitively blocks. A
// pulled-in blocker is therefore never ranked worse than its own priority.
func PlanCeiling(
	epic string, ceiling int, subtree, unfinished []beads.Record,
	edges map[string][]string, elsewhere map[string]struct{},
) CeilingPlan {
	priority := make(map[string]int, len(unfinished))
	for _, r := range unfinished {
		priority[r.ID] = priorityOf(r)
	}
	inSubtree := make(map[string]struct{}, len(subtree))
	within := []string{}
	for _, r := range subtree {
		inSubtree[r.ID] = struct{}{}
		if isWorkInSubtree(r, epic) && priorityOf(r) <= ceiling {
			within = append(within, r.ID)
		}
	}

	// follow is the stop rule both walks share.
	follow := func(id string) bool {
		if _, listed := priority[id]; !listed {
			return false
		}
		_, other := elsewhere[id]
		return !other
	}

	pulled := []string{}
	isPulled := map[string]struct{}{}
	walkBlockers(within, edges, follow, func(id string) {
		pulled = append(pulled, id)
		isPulled[id] = struct{}{}
	})

	return CeilingPlan{
		Within:       within,
		PulledIn:     pulled,
		Outside:      outsideOf(pulled, inSubtree),
		AboveCeiling: len(aboveCeiling(epic, ceiling, subtree, isPulled)),
		Rank:         inheritRanks(within, pulled, priority, edges, follow),
	}
}

// inheritRanks ranks each pulled-in bead at the minimum of its own priority and
// the priority of every Within bead whose blocker closure reaches it.
func inheritRanks(
	within, pulled []string, priority map[string]int, edges map[string][]string, follow func(string) bool,
) map[string]int {
	rank := make(map[string]int, len(pulled))
	for _, id := range pulled {
		rank[id] = priority[id]
	}
	for _, w := range within {
		inherited := priority[w]
		walkBlockers([]string{w}, edges, follow, func(id string) {
			if own, ok := rank[id]; ok && inherited < own {
				rank[id] = inherited
			}
		})
	}
	return rank
}

// outsideOf returns the pulled-in beads not in the subtree, sorted by id.
func outsideOf(pulled []string, inSubtree map[string]struct{}) []string {
	outside := []string{}
	for _, id := range pulled {
		if _, ok := inSubtree[id]; !ok {
			outside = append(outside, id)
		}
	}
	slices.Sort(outside)
	return outside
}

// CeilingScope builds a ceiling drain's FocusScope in one place: Members is the
// epic plus Within plus PulledIn, Rank is plan.Rank, Above holds the subtree
// beads above the ceiling that are not pulled in, and Ceiling is ceiling.
// subtree must be the one plan was made from.
func CeilingScope(
	epic string, ceiling int, plan CeilingPlan, subtree []beads.Record, allowed map[string]struct{},
) FocusScope {
	members := make(map[string]struct{}, 1+len(plan.Within)+len(plan.PulledIn))
	members[epic] = struct{}{}
	isPulled := make(map[string]struct{}, len(plan.PulledIn))
	for _, id := range plan.Within {
		members[id] = struct{}{}
	}
	for _, id := range plan.PulledIn {
		members[id] = struct{}{}
		isPulled[id] = struct{}{}
	}
	above := map[string]struct{}{}
	for _, id := range aboveCeiling(epic, ceiling, subtree, isPulled) {
		above[id] = struct{}{}
	}
	return FocusScope{
		Epic:    epic,
		Members: members,
		Allowed: allowed,
		Ceiling: &ceiling,
		Rank:    plan.Rank,
		Above:   above,
	}
}

// walkBlockers walks edges breadth-first from starts, calling visit once per
// blocker it reaches, in discovery order. A blocker follow refuses is neither
// visited nor walked through; starts are never visited, though a walk may pass
// through one. A seen-set makes the walk cycle-safe.
func walkBlockers(starts []string, edges map[string][]string, follow func(string) bool, visit func(string)) {
	seen := make(map[string]struct{}, len(starts))
	for _, id := range starts {
		seen[id] = struct{}{}
	}
	queue := slices.Clone(starts)
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		for _, blocker := range edges[current] {
			if _, dup := seen[blocker]; dup {
				continue
			}
			seen[blocker] = struct{}{}
			if !follow(blocker) {
				continue
			}
			visit(blocker)
			queue = append(queue, blocker)
		}
	}
}

// ceilingReason words a bead the scope's ceiling leaves out. Only called with
// a non-nil Ceiling.
func (f FocusScope) ceilingReason() string {
	return fmt.Sprintf("above drain %s's ceiling P%d", f.Epic, *f.Ceiling)
}

// aboveCeiling lists, in subtree order, the subtree's non-container beads above
// the ceiling that are not pulled in.
func aboveCeiling(epic string, ceiling int, subtree []beads.Record, isPulled map[string]struct{}) []string {
	out := []string{}
	for _, r := range subtree {
		if !isWorkInSubtree(r, epic) || priorityOf(r) <= ceiling {
			continue
		}
		if _, ok := isPulled[r.ID]; ok {
			continue
		}
		out = append(out, r.ID)
	}
	return out
}

// isWorkInSubtree reports whether a subtree record is a non-container bead
// other than the drained epic itself.
func isWorkInSubtree(r beads.Record, epic string) bool {
	return r.ID != "" && r.ID != epic && !IsEpic(ParseBead(r))
}

// priorityOf is the record's priority as ParseBead reads it: nil ranks 99.
func priorityOf(r beads.Record) int { return ParseBead(r).Priority }
