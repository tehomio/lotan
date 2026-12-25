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

// PostMergeChoreLabel marks a non-blocking post-merge chore (for example a
// diagram sync): like PostMergeLabel it is withheld until the parent epic's
// integration branch merges, but it never holds the parent epic open once that
// merge lands. Matched via LabelTokens (bare post-merge-chore or
// dimension:post-merge-chore, case-insensitive). A bead carrying both labels is
// a blocking post-merge bead.
const PostMergeChoreLabel = "post-merge-chore"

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

// IsPostMergeChore reports whether c carries the post-merge-chore label — bare,
// or either half of a dimension:value label (LabelTokens), case-insensitive.
// It says nothing about the blocking post-merge label: use PostMergeChoreSet
// to apply the precedence of a bead carrying both.
func IsPostMergeChore(c Candidate) bool {
	for _, label := range c.Labels {
		if _, ok := LabelTokens(label)[PostMergeChoreLabel]; ok {
			return true
		}
	}
	return false
}

// PostMergeSet is every unfinished bead in root's subtree withheld until root's
// integration branch merges: PostMergeBlockingSet united with PostMergeChoreSet.
// Withholding callers use it; callers deciding whether the epic may close use
// the two sets separately.
func PostMergeSet(root string, unfinished []beads.Record) map[string]struct{} {
	pm := PostMergeBlockingSet(root, unfinished)
	for id := range PostMergeChoreSet(root, unfinished) {
		pm[id] = struct{}{}
	}
	return pm
}

// PostMergeBlockingSet computes the closed set of unfinished non-epic and
// sub-epic IDs in root's subtree that belong to the blocking post-merge phase:
//   - directly labelled post-merge / phase:post-merge (case-insensitive), even
//     when also labelled post-merge-chore,
//   - unfinished descendants of any post-merge sub-epic (or parent in the set),
//   - unfinished subtree beads transitively blocked (blocks) by any bead in the
//     set, reading both bd list (beads.BlockingEdges) and bd show
//     (beads.BlockersOf) dependency shapes.
//
// Pure, deterministic, cycle-safe, and O(V + E) in the subtree size.
func PostMergeBlockingSet(root string, unfinished []beads.Record) map[string]struct{} {
	return postMergeClosure(root, unfinished, func(c Candidate) bool { return IsPostMerge(c) })
}

// PostMergeChoreSet computes the closed set of unfinished subtree IDs under
// root that are non-blocking post-merge chores: labelled post-merge-chore
// (without a blocking post-merge label), their unfinished descendants, and the
// subtree beads transitively blocked by them — minus every member of
// PostMergeBlockingSet, which takes precedence. These are withheld until root's
// integration branch merges but never hold root open afterwards.
func PostMergeChoreSet(root string, unfinished []beads.Record) map[string]struct{} {
	chores := postMergeClosure(root, unfinished, func(c Candidate) bool {
		return IsPostMergeChore(c) && !IsPostMerge(c)
	})
	if len(chores) == 0 {
		return chores
	}
	for id := range PostMergeBlockingSet(root, unfinished) {
		delete(chores, id)
	}
	return chores
}

// postMergeClosure returns the closure of the subtree beads for which seed
// holds under containment (descendants) and blocks (dependents) edges.
func postMergeClosure(root string, unfinished []beads.Record, seed func(Candidate) bool) map[string]struct{} {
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
		if seed(ParseBead(rec)) {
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
