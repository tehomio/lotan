// The human-gate half of parking: the per-tick state parkRuns shares (parkTick) and the reads
// that classify a tick's new parks before anything is written.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"fmt"
	"slices"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
)

// parkTick is one parkRuns call's shared state.
type parkTick struct {
	board      model.Board
	sel        GateSelection
	unreadable map[string]error // named blocker id -> its bd show error this tick
	drainErr   error            // non-nil: focused, and drain membership could not be listed
	waits      []blockerWait    // gated parks whose named blockers may still need a comment
	fresh      []HumanGatedPark // this tick's new human-gated parks (HumanGateNotice)
}

// queueFreshWait records a just-flagged gated park: it joins this tick's HumanGateNotice and, when
// it names blockers and the journal gave a timestamp, the blocker-comment fan-out. A nil gate is a
// park that needs no person.
func (pt *parkTick) queueFreshWait(run model.RunState, gate *model.HumanGate, parkedAt string) {
	if gate == nil {
		return
	}
	pt.fresh = append(pt.fresh, HumanGatedPark{
		RunID: run.RunID, BeadID: run.BeadID, Blockers: append([]string{}, gate.Blockers...),
		Kind: gate.Kind, Action: gate.Action, ParkedAt: parkedAt})
	if len(gate.Blockers) > 0 && parkedAt != "" {
		pt.waits = append(pt.waits, blockerWait{run: run, gate: *gate, parkedAt: parkedAt})
	}
}

// queueFlaggedWait queues an already-flagged run's journaled gate for the blocker-comment fan-out.
// An already-flagged run is never reclassified; its gate is the journaled one.
func (pt *parkTick) queueFlaggedWait(run model.RunState) {
	if run.ParkFlagged && run.HumanGate != nil && len(run.HumanGate.Blockers) > 0 && run.ParkedAt != "" {
		pt.waits = append(pt.waits, blockerWait{
			run: run, gate: *run.HumanGate, parkedAt: run.ParkedAt, commented: run.BlockerCommented})
	}
}

// newParkTick reads, before anything is written, what classifying this tick's new parks needs: the
// labels of every named blocker of a run about to be flagged (a failed bd show is kept per id, and
// defers only the runs naming it) and, under a focus, the drains' membership (one shared listing; a
// failure is reported once by readDrainMembership, plus one "could not flag" entry per deferred run,
// and defers every run with a named blocker). The one
// EffectiveGateSelection call per tick is made here.
func (s *Scheduler) newParkTick(board model.Board, report *TickReport) *parkTick {
	pt := &parkTick{board: board, unreadable: map[string]error{}}
	ids := unflaggedBlockerIDs(board)
	labels := s.readBlockerLabels(pt, ids)
	var drainOf map[string]string
	if len(board.Focuses) > 0 && len(ids) > 0 {
		drainOf = s.readDrainMembership(pt, report)
	}
	pt.sel = EffectiveGateSelection(s.Config.Selection, board.Focuses, labels, drainOf)
	return pt
}

// unflaggedBlockerIDs is every named blocker id of a run about to be flagged, first-seen order.
func unflaggedBlockerIDs(board model.Board) []string {
	var ids []string
	for _, run := range board.Active() {
		if skipPark(run) || !run.BlockedOrExhausted() || run.ParkFlagged {
			continue
		}
		for _, id := range namedBlockers(run, board) {
			if !slices.Contains(ids, id) {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// readBlockerLabels shows each blocker bead and returns its labels by id; a failed show is kept in
// pt.unreadable for that id alone.
func (s *Scheduler) readBlockerLabels(pt *parkTick, ids []string) map[string][]string {
	labels := map[string][]string{}
	for _, id := range ids {
		rec, err := s.Beads.Show(id)
		if err != nil {
			pt.unreadable[id] = err
			continue
		}
		labels[id] = rec.Labels
	}
	return labels
}

// readDrainMembership lists the tracker once and maps each member to its drain epic. A failed
// listing is kept in pt.drainErr, reported, and yields nil.
func (s *Scheduler) readDrainMembership(pt *parkTick, report *TickReport) map[string]string {
	unfinished, err := beads.NewListing(s.Beads).Get()
	if err != nil {
		pt.drainErr = err
		report.Errors = append(report.Errors, fmt.Sprintf(
			"park: cannot list the focused drains' members from bd (%v) — parks with a named blocker are not flagged this tick; retried next tick", err))
		return nil
	}
	return parkDrainOf(pt.board.Focuses, unfinished)
}

// parkDrainOf maps each bead id to the epic of the earliest drain whose membership contains it. This
// is the resolveDrains membership rule without its side effects: no bd call, no journal write, no
// report entry. It does not apply closeDrainEpics' closed/exhausted exclusions. It does not show the
// epics, so an unreadable epic still claims its listed subtree, as resolveDrains' shadow does.
func parkDrainOf(focuses []model.Focus, unfinished []beads.Record) map[string]string {
	ceilings := &ceilingContext{drains: focuses}
	claimed := map[string]struct{}{}
	out := map[string]string{}
	for _, f := range focuses {
		subtree := beads.SubtreeOf(unfinished, f.Epic)
		var members map[string]struct{}
		if f.MaxPriority == nil {
			members = focusMemberSet(f.Epic, subtree)
		} else {
			ceilings.resolve(unfinished)
			plan := selection.PlanCeiling(f.Epic, *f.MaxPriority, subtree, unfinished,
				ceilings.edges, ceilings.elsewhere(f.Epic))
			members = selection.CeilingScope(f.Epic, *f.MaxPriority, plan, subtree, nil).Members
		}
		for id := range claimMembers(members, claimed) {
			out[id] = f.Epic
		}
	}
	return out
}
