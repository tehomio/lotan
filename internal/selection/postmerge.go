// POST-MERGE — two-phase epic closeout classification. Like focus.go's, this
// is a FILE comment separated from the package clause by a blank line so
// selection.go keeps the package's only doc comment.

package selection

import (
	"strings"

	"github.com/tehomio/lotan/internal/beads"
)

// PostMergeLabel marks an epic child or sub-epic whose work requires the
// parent epic's integration branch (epic/<id>) to merge to the default branch
// first. Matched via LabelTokens (bare post-merge or dimension:post-merge such
// as phase:post-merge, case-insensitive).
const PostMergeLabel = "post-merge"

// IsPostMerge reports whether c carries the post-merge label — bare, or either
// half of a dimension:value label (LabelTokens), case-insensitive.
func IsPostMerge(c Candidate) bool {
	for _, label := range c.Labels {
		if _, ok := LabelTokens(label)[PostMergeLabel]; ok {
			return true
		}
	}
	return false
}

// PostMergeSet computes the closed set of unfinished non-epic and sub-epic IDs
// in root's subtree that belong to the post-merge phase:
//   - directly labelled post-merge / phase:post-merge (case-insensitive),
//   - unfinished descendants of any post-merge sub-epic (or parent in the set),
//   - unfinished subtree beads transitively blocked (blocks) by any bead in the
//     set, reading both bd list (beads.BlockingEdges) and bd show
//     (beads.BlockersOf) dependency shapes.
//
// Pure, deterministic, cycle-safe, and O(V + E) in the subtree size.
func PostMergeSet(root string, unfinished []beads.Record) map[string]struct{} {
	pm := map[string]struct{}{}
	if root == "" || len(unfinished) == 0 {
		return pm
	}

	live := make([]beads.Record, 0, len(unfinished))
	for _, rec := range unfinished {
		if rec.ID == "" || strings.ToLower(strings.TrimSpace(rec.Status)) == "closed" {
			continue
		}
		live = append(live, rec)
	}

	index := beads.IndexChildren(live)
	subtree := index.Subtree(root)
	if len(subtree) == 0 {
		return pm
	}

	inSubtree := make(map[string]struct{}, len(subtree))
	queue := make([]string, 0)
	for _, rec := range subtree {
		inSubtree[rec.ID] = struct{}{}
		if IsPostMerge(ParseBead(rec)) {
			pm[rec.ID] = struct{}{}
			queue = append(queue, rec.ID)
		}
	}
	if len(queue) == 0 {
		return pm
	}

	// Build blocker -> dependents within the subtree from both bd list and
	// bd show dependency shapes.
	listEdges := beads.BlockingEdges(live)
	dependents := map[string][]string{}
	for _, rec := range subtree {
		seen := map[string]struct{}{}
		for _, blocker := range listEdges[rec.ID] {
			if _, ok := inSubtree[blocker]; !ok {
				continue
			}
			if _, dup := seen[blocker]; dup {
				continue
			}
			seen[blocker] = struct{}{}
			dependents[blocker] = append(dependents[blocker], rec.ID)
		}
		for _, blocker := range beads.BlockersOf(rec) {
			if _, ok := inSubtree[blocker]; !ok {
				continue
			}
			if _, dup := seen[blocker]; dup {
				continue
			}
			seen[blocker] = struct{}{}
			dependents[blocker] = append(dependents[blocker], rec.ID)
		}
	}

	// Propagate downward through containment and forward along blocks edges
	// until a fixed point is reached.
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range index[cur] {
			if _, in := inSubtree[child.ID]; !in {
				continue
			}
			if _, seen := pm[child.ID]; seen {
				continue
			}
			pm[child.ID] = struct{}{}
			queue = append(queue, child.ID)
		}
		for _, dep := range dependents[cur] {
			if _, seen := pm[dep]; seen {
				continue
			}
			pm[dep] = struct{}{}
			queue = append(queue, dep)
		}
	}

	return pm
}
