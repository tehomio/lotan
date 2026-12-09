// Admission: the one place that turns a batch of ready beads into a
// selection.Selection under the configured regime — the drain list in drains
// mode, today's focus-or-backlog selection in legacy mode — shared by the
// spawn phase and the claim retry so both judge a bead by the same policy.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
)

// drainSet is the drain entries one tick resolved (resolveTickScopes).
type drainSet struct {
	entries []selection.DrainScope
}

// resolveTickScopes is the tick's single drain resolution, run outside the
// free-slot and pause checks because it closes finished epics, ends drains and
// fills the report's drain entries. Legacy mode returns resolveDrains' scopes
// unchanged. Drains mode resolves the prioritized entries once and keeps them
// on the scheduler for selectBatch, so neither the spawn phase nor a claim
// retry resolves (and so ends or reports) a drain a second time; it returns no
// FocusScope, which drains-mode selection never reads.
func (s *Scheduler) resolveTickScopes(
	full model.Board, listing *beads.Listing, closes epicCloseOutcome, report *TickReport,
) ([]selection.FocusScope, error) {
	if !s.Config.DrainsMode() {
		return s.resolveDrains(full, listing, closes, report)
	}
	entries, err := s.resolveDrainEntries(full, listing, closes, report)
	if err != nil {
		return nil, err
	}
	s.tickDrains = &drainSet{entries: entries}
	return nil, nil
}

// selectBatch is the one admission call of the spawn phase and the claim
// retry. In drains mode the drain list is the only source of work: it returns
// selection.SelectDrains over the tick's drain entries (resolved once by
// resolveTickScopes; resolved here through drainScopes when selectBatch is
// reached without a tick) and the tiers, each drain entry id mapped to that
// entry's priority this tick. In legacy mode the tiers are nil and selection
// is selection.Select under the focus scopes the caller resolved for the tick
// (opts.Focuses), unchanged. The only errors are drain or focus resolution's,
// returned unchanged with a zero Selection and nil tiers.
func (s *Scheduler) selectBatch(
	batch []beads.Record, full model.Board, report *TickReport, opts selection.Options,
) (selection.Selection, map[string]int, error) {
	if s.Config.DrainsMode() {
		var drains []selection.DrainScope
		if s.tickDrains != nil {
			drains = s.tickDrains.entries
		} else {
			var err error
			drains, err = s.drainScopes(full, report)
			if err != nil {
				return selection.Selection{}, nil, err
			}
		}
		tiers := make(map[string]int, len(drains))
		for _, d := range drains {
			tiers[d.Scope.Epic] = d.Priority
		}
		return selection.SelectDrains(batch, drains, opts), tiers, nil
	}
	// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains.
	return selection.Select(batch, s.Config.Selection, opts), nil, nil
}
