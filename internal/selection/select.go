package selection

import (
	"slices"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
)

// Options carries Select's optional arguments.
type Options struct {
	// ExcludeIDs are beads this scheduler already has a run for.
	ExcludeIDs []string
	// IgnoreIDs are beads an agent reported as molecule members — kept
	// separate so a tick can say which of the two it was.
	IgnoreIDs []string
	// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains.
	Domain string
	// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains.
	MaxPriority *int
	// Focuses contains one scope per drain, in pick order. A non-empty slice
	// hands the whole batch to the focused pass.
	Focuses []FocusScope
	// ProseBlockers maps a bead id to the unfinished prerequisites its
	// description names with no blocking dependency on them
	// (beads.ProseBlockers). The focused pass refuses such a bead because
	// the missing bd edge would have kept it out of bd ready. nil refuses nothing.
	ProseBlockers map[string][]string
}

// Select admits only members of the supplied focus scopes. With no scopes,
// every bead is rejected because the drain list is empty.
// The cfg parameter is TRANSITIONAL — removed by follow-up to shachar-epic-only-drains.
func Select(records []beads.Record, _ config.Selection, opts Options) Selection {
	taken := idSet(opts.ExcludeIDs)
	ignored := idSet(opts.IgnoreIDs)
	parsed := parseBeads(records)
	for i := range parsed {
		if ids := opts.ProseBlockers[parsed[i].BeadID]; len(ids) > 0 {
			parsed[i].ProseBlockers = slices.Clone(ids)
		}
	}

	if len(opts.Focuses) > 0 {
		return selectFocused(parsed, opts.Focuses, taken, ignored)
	}
	var result Selection
	for _, c := range parsed {
		result.Rejections = append(result.Rejections, Rejection{c.BeadID, "not in any drain (the drain list is empty)"})
	}
	return result
}

// idSet is a membership lookup
// built once per call rather than a linear scan per bead.
func idSet(ids []string) map[string]struct{} {
	out := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out
}

// parseBeads maps raw `bd --json` records through ParseBead, dropping any
// whose bead id came back empty.
func parseBeads(records []beads.Record) []Candidate {
	out := make([]Candidate, 0, len(records))
	for _, raw := range records {
		c := ParseBead(raw)
		if c.BeadID != "" {
			out = append(out, c)
		}
	}
	return out
}
