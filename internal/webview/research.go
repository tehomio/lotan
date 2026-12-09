package webview

import (
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
)

// ResearchEligibility is shared by the snapshot and the fresh POST check.
type ResearchEligibility struct {
	cfg                   config.Selection
	names                 []string
	taken, pending, roots map[string]struct{}
}

// NewResearchEligibility captures veto inputs from the current board and tracker.
func NewResearchEligibility(board model.Board, goals map[string]string, cfg config.Selection, reg *fleets.Registration) ResearchEligibility {
	e := ResearchEligibility{cfg: cfg, taken: map[string]struct{}{}, pending: map[string]struct{}{}, roots: map[string]struct{}{}}
	if reg != nil {
		e.names = []string{reg.Domain}
	}
	for _, r := range board.Runs {
		if r.Active() {
			e.taken[r.BeadID] = struct{}{}
		}
	}
	for _, r := range board.ResearchRequests {
		e.pending[r.Bead] = struct{}{}
	}
	for goal := range goals {
		e.roots[goal] = struct{}{}
	}
	return e
}

// Refusal returns the admission reason, or empty when Research may be requested.
func (e ResearchEligibility) Refusal(c selection.Candidate) string {
	registered := len(e.names) != 0
	if reason := selection.ResearchVeto(c, e.cfg, e.names, e.taken, e.pending, e.roots); reason == "" && registered {
		return ""
	}
	// The legacy veto still checks domain ownership. Admission's single-fleet
	// predicate retains the independent vetoes and removes just that gate.
	reason := selection.ResearchVetoSingleFleet(c, e.cfg, registered, e.taken, e.pending, e.roots)
	if reason == "" && !registered {
		// Require a real enrollment even once admission drops the legacy check.
		return "no fleet is registered"
	}
	return reason
}
