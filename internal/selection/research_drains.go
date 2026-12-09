package selection

import "github.com/tehomio/lotan/internal/config"

const researchNoRegisteredFleet = "no fleet is registered"

// ResearchVetoSingleFleet applies the existing Research checks but requires
// only a registered fleet, not a matching domain label.
func ResearchVetoSingleFleet(c Candidate, cfg config.Selection, registered bool, taken, pending, roots map[string]struct{}) string {
	reason := ResearchVeto(c, cfg, nil, taken, pending, roots)
	if reason == "" && !registered {
		return researchNoRegisteredFleet
	}
	return reason
}
