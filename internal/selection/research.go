package selection

import (
	"fmt"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/config"
)

// The ResearchVeto refusals, in check order. The status one is a format.
// researchNoFleet is transitional residue for the former domain check.
const (
	researchNotOpenOrBlockedFormat = "is not open or blocked (status %q)"
	researchNoNeedsSpec            = "does not carry " + NeedsSpecLabel
	researchMolecule               = "is a molecule bead"
	researchHasRun                 = "already has a run"
	researchPending                = "already has a pending research request"
	researchHasRoot                = "already has a Research root"
	researchNoFleet                = "carries no domain label a registered fleet serves"
)

// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains.
// ResearchOwner returns the fleet that owns a research request for c: the
// first of domains, in sorted order, whose domain label c carries (either
// spelling MatchesDomain accepts), or "" when none does. Sorted so the answer
// does not depend on the order fleets registered in.
func ResearchOwner(c Candidate, cfg config.Selection, domains []string) string {
	sorted := slices.Clone(domains)
	slices.Sort(sorted)
	for _, domain := range sorted {
		// A blank domain names no fleet; MatchesDomain would read it as the
		// bare label "" and could match a blank label.
		if strings.TrimSpace(domain) == "" {
			continue
		}
		if MatchesDomain(c, cfg.DomainDimension, domain) {
			return domain
		}
	}
	return ""
}

// ResearchVeto is THE research eligibility predicate: "" when Research may be
// requested for (and dispatched on) c, otherwise the first failing check's
// reason. The console calls it at request time and the scheduler at dispatch
// time, both on a fresh tracker read, so the two cannot drift.
//
// The checks, in order:
//
//  1. status open or blocked (trimmed, lower-cased): `is not open or blocked
//     (status "<status>")`;
//  2. carries needs-spec, bare or as either half of a dimension:value label:
//     `does not carry needs-spec`;
//  3. not a molecule-shaped id: `is a molecule bead`;
//  4. not in taken, the beads of active runs: `already has a run`;
//  5. not in pending, the beads with a pending request: `already has a
//     pending research request`;
//  6. not in roots, the goal beads of every Research root, open or closed:
//     `already has a Research root`;
//
// An epic is NOT refused for being an epic, and a tracker-blocked needs-spec
// bead is admissible: Research plans the work a blocked bead is waiting on.
// A nil set is empty.
// The cfg and domains parameters are TRANSITIONAL — removed by follow-up to shachar-epic-only-drains.
func ResearchVeto(c Candidate, _ config.Selection, _ []string, taken, pending, roots map[string]struct{}) string {
	switch strings.ToLower(strings.TrimSpace(c.Status)) {
	case "open", "blocked":
	default:
		return fmt.Sprintf(researchNotOpenOrBlockedFormat, c.Status)
	}
	if !carriesNeedsSpec(c) {
		return researchNoNeedsSpec
	}
	if IsMoleculeID(c.BeadID) {
		return researchMolecule
	}
	if _, ok := taken[c.BeadID]; ok {
		return researchHasRun
	}
	if _, ok := pending[c.BeadID]; ok {
		return researchPending
	}
	if _, ok := roots[c.BeadID]; ok {
		return researchHasRoot
	}
	return ""
}

// carriesNeedsSpec reports whether any of c's labels yields the needs-spec
// token (LabelTokens: the label itself, or either half of dimension:value).
func carriesNeedsSpec(c Candidate) bool {
	for _, label := range c.Labels {
		if _, ok := LabelTokens(label)[NeedsSpecLabel]; ok {
			return true
		}
	}
	return false
}
