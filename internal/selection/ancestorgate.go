package selection

import "github.com/tehomio/lotan/internal/beads"

// GatedByAncestor returns the ids of records with a strict ancestor for which
// blocked(ancestorID) is true: bd ready's rule that a child of a blocked parent is
// not ready, at any depth. The chain follows Parent through records and evaluates
// one more Parent id that is absent from records (a drain root), then stops.
// Cycle-safe (visited set). Never nil.
func GatedByAncestor(records []beads.Record, blocked func(id string) bool) map[string]struct{} {
	gated := map[string]struct{}{}
	parentOf := make(map[string]string, len(records))
	for _, rec := range records {
		parentOf[rec.ID] = rec.Parent
	}
	verdict := map[string]bool{}
	isBlocked := func(id string) bool {
		v, ok := verdict[id]
		if !ok {
			v = blocked(id)
			verdict[id] = v
		}
		return v
	}
	for _, rec := range records {
		visited := map[string]struct{}{rec.ID: {}}
		for p := rec.Parent; p != ""; {
			if _, seen := visited[p]; seen {
				break
			}
			visited[p] = struct{}{}
			if isBlocked(p) {
				gated[rec.ID] = struct{}{}
				break
			}
			next, inRecords := parentOf[p]
			if !inRecords {
				break
			}
			p = next
		}
	}
	return gated
}
