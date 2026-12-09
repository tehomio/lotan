package selection

import (
	"github.com/tehomio/lotan/internal/config"
)

// deployEpicReason is why a deploy-labelled epic admits no children.
const deployEpicReason = "is labelled `deploy` — a deploy epic admits no children"

// epicAdmissionBlock reports why this epic would fail expansion's own
// filter set, or "" if it would pass.
//
// Legacy policy order, epic-ness aside: structural first (so a molecule-shaped
// deploy epic reports the molecule reason), then the deploy rule, then policy,
// then — last, as for every non-epic — the epic's own prose-only
// prerequisites (proseBlockedReason). Every structural tell other than
// epic-ness applies unmodified — an epic that is itself parented under a
// molecule (the shape IsMolecule describes as "anything hung off a molecule
// under an id `bd` did not mint itself") is a run some other pane already
// owns, and admits nothing.
//
// An epic whose description names an unfinished prerequisite it has no
// blocking dependency on is not ready, exactly as if a bd blocking edge held
// it, so the completion sweep does not admit it. ParseBead never
// sets ProseBlockers, so a caller that parses a record itself (the
// scheduler's epic-close sweep via EpicAdmitsChildren) is unaffected.
func epicAdmissionBlock(epic Candidate, cfg config.Selection, domain string, k Cutoff) string {
	if structural := StructuralVeto(epic, EpicNessAside); structural != "" {
		return structural
	}
	if IsDeployBead(epic) {
		return deployEpicReason
	}
	if policy := policyVeto(epic, cfg, domain, k); policy != "" {
		return policy
	}
	return proseBlockedReason(epic)
}

// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains.
// EpicAdmitsChildren reports whether this epic would have passed every
// filter, but for being an epic.
//
// The scheduler's transitional backlog completion sweep uses this legacy
// policy to decide which finished epics it may close. It does not dispatch work.
func EpicAdmitsChildren(epic Candidate, cfg config.Selection, domain string) bool {
	return epicAdmits(epic, cfg, domain, GlobalCutoff(cfg))
}

// epicAdmits is EpicAdmitsChildren under an explicit cutoff.
func epicAdmits(epic Candidate, cfg config.Selection, domain string, k Cutoff) bool {
	if !IsEpic(epic) {
		return false
	}
	return epicAdmissionBlock(epic, cfg, domain, k) == ""
}
