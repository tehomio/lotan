package selection

import (
	"slices"
	"sort"

	"github.com/tehomio/lotan/internal/beads"
)

// DrainScope combines a resolved scope with the entry's current priority and active run count.
// A missing entry priority is represented by 99.
type DrainScope struct {
	Scope    FocusScope
	Priority int
	Active   int
}

// BeadScope names and grants consent to exactly one bead.
func BeadScope(beadID string) FocusScope {
	return FocusScope{Epic: beadID, Members: map[string]struct{}{beadID: {}}, Allowed: map[string]struct{}{beadID: {}}}
}

// SelectDrains selects only named drains, in strict priority tiers and fair
// round-robin order within a tier. Options.Domain and Options.MaxPriority are ignored.
func SelectDrains(records []beads.Record, drains []DrainScope, opts Options) Selection {
	parsed := parseBeads(records)
	for i := range parsed {
		if ids := opts.ProseBlockers[parsed[i].BeadID]; len(ids) > 0 {
			parsed[i].ProseBlockers = slices.Clone(ids)
		}
	}
	if len(drains) == 0 {
		var result Selection
		for _, c := range parsed {
			result.Rejections = append(result.Rejections, Rejection{c.BeadID, "not in any drain (the drain list is empty)"})
		}
		return result
	}
	sorted := slices.Clone(drains)
	sort.SliceStable(sorted, func(i, j int) bool {
		if sorted[i].Priority != sorted[j].Priority {
			return sorted[i].Priority < sorted[j].Priority
		}
		return sorted[i].Active < sorted[j].Active
	})
	scopes := make([]FocusScope, len(sorted))
	for i, d := range sorted {
		scopes[i] = d.Scope
	}
	result := selectFocused(parsed, scopes, idSet(opts.ExcludeIDs), idSet(opts.IgnoreIDs))
	result.Candidates = orderDrainCandidates(result.Candidates, sorted)
	return result
}

func orderDrainCandidates(candidates []Candidate, sorted []DrainScope) []Candidate {
	buckets := make(map[string][]Candidate, len(sorted))
	for _, c := range candidates {
		buckets[c.FocusEpic] = append(buckets[c.FocusEpic], c)
	}
	var ordered []Candidate
	for start := 0; start < len(sorted); {
		end := start + 1
		for end < len(sorted) && sorted[end].Priority == sorted[start].Priority {
			end++
		}
		lists := make([][]Candidate, 0, end-start)
		for _, d := range sorted[start:end] {
			lists = append(lists, buckets[d.Scope.Epic])
			delete(buckets, d.Scope.Epic)
		}
		ordered = append(ordered, interleave(lists)...)
		start = end
	}
	return ordered
}
