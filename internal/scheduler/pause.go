package scheduler

import (
	"slices"

	"github.com/tehomio/lotan/internal/model"
)

// pausesFor is the operator pauses in effect for the fleet this tick runs as,
// in journal order; none means admission is open. Legacy mode asks the board
// for the fleet's domain (every fleet-wide pause and the fleet's own). Drains
// mode has one fleet, so every pause on the board holds it: a domain-scoped
// pause an earlier binary journaled is honoured as fleet-wide rather than
// dropped, and `pause clear` lifts it as it always did.
func (s *Scheduler) pausesFor(full model.Board, fleet Fleet) []model.Pause {
	if s.Config.DrainsMode() {
		return slices.Clone(full.Pauses)
	}
	return full.PausesFor(fleet.Selects)
}

// pauseReportPayloads is what a tick tells its reader about each operator
// pause in effect for this fleet, in journal order: whether it covers every
// fleet ("global") or this one only ("domain"), who set it, when, and why.
// tick fills TickReport.Pauses from it; an empty result means admission is
// open.
func pauseReportPayloads(pauses []model.Pause) []map[string]any {
	if len(pauses) == 0 {
		return nil
	}
	out := make([]map[string]any, 0, len(pauses))
	for _, pause := range pauses {
		scope := "domain"
		if pause.Domain == "" {
			scope = "global"
		}
		out = append(out, map[string]any{
			"scope":  scope,
			"domain": pause.Domain,
			"set_by": pause.SetBy,
			"set_at": pause.SetAt,
			"note":   pause.Note,
		})
	}
	return out
}
