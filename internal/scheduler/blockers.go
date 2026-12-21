// Phase 2: asking `bd` whether each live run's bead is still workable — a
// dependency added after the claim is otherwise invisible, since a claimed
// bead stays open and the pane stays live regardless of whether `bd` now
// sees a blocker.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
)

// bdStatusBlockedReason is the run.blocked reason of a block the scheduler
// derives from bd reporting status=blocked. It, with an empty blocked_by,
// is the only marker by which refreshBlockers recognises its own block to
// retract; any other reason-only block belongs to a worker or a person.
const bdStatusBlockedReason = "bd status is blocked"

// statusDerivedBlock reports whether the run carries exactly the block
// refreshBlockers journals when bd reports status=blocked.
func statusDerivedBlock(run model.RunState) bool {
	return run.Blocked && run.BlockedReason == bdStatusBlockedReason && len(run.BlockedBy) == 0 &&
		run.BlockedSource == events.ActorScheduler
}

// refreshBlockers asks `bd` whether each live run's bead is still workable.
//
// The spawn path never needs this — `bd ready` already excludes a bead with
// an open blocker — but a claim outlives that answer. Asking here means the
// fact is recorded whether or not the agent inside was still alive to
// report it.
func (s *Scheduler) refreshBlockers(board model.Board, report *TickReport) error {
	for _, run := range board.Active() {
		if offWorkflowHeld(run) {
			// An off-workflow block is not the run's own dependency: it
			// holds the run for a person, and only that person's
			// run.unblocked clears it. Neither replace it with a named
			// dependency block (whose later retraction would clear it too)
			// nor retract it when the bead closes; ordinary refresh resumes
			// once the person has cleared it.
			continue
		}
		if run.BeadClosed {
			// Work that landed cannot be held up. Retract a block it
			// acquired earlier rather than letting the run go out still
			// wearing the marker and still leading the report while reap
			// catches up.
			if run.Blocked {
				if _, err := s.Store.Record(run.RunID, events.RunUnblocked,
					map[string]any{"reason": "the bead closed"}, events.ActorScheduler); err != nil {
					return err
				}
				report.Add("unblocked", run.RunID, "its bead closed")
			}
			continue
		}
		record, err := s.Beads.Show(run.BeadID)
		if err != nil {
			// A failed read is UNKNOWN, not "no dependencies": record
			// nothing, so a block already on the run stands and no new one is
			// guessed at, and say so in the error. The next tick re-asks.
			report.Errors = append(report.Errors,
				fmt.Sprintf("%s: could not read bead dependencies (blocked state left unchanged this tick): %v", run.RunID, err))
			continue
		}
		blockers := s.realBlockers(beads.BlockersOf(record))
		status := strings.ToLower(strings.TrimSpace(record.Status))
		statusBlocked := status == beads.StatusBlocked
		_, workable := beads.WorkableStatuses[status]
		switch {
		case len(blockers) > 0 && !slices.Equal(blockers, run.BlockedBy):
			// Also fires when the *set* changes: a run whose report names
			// a blocker that has since closed sends its investigator to
			// the wrong bead.
			if _, err := s.Store.Record(run.RunID, events.RunBlocked, map[string]any{
				"reason":     fmt.Sprintf("bd reports %d open blocking dependency(s)", len(blockers)),
				"blocked_by": append([]string{}, blockers...),
			}, events.ActorScheduler); err != nil {
				return err
			}
			report.Add("blocked", run.RunID, "blocked by "+strings.Join(blockers, ", "))
		case len(blockers) == 0 && statusBlocked && !run.Blocked:
			// bd says blocked but nothing journaled it (the worker set the
			// status without `lotan blocked`). Journal a block with no
			// blocked_by so Phase 3.5 parkRuns culls the pane and frees the
			// slot; bd's status is never touched.
			if _, err := s.Store.Record(run.RunID, events.RunBlocked, map[string]any{
				"reason":     bdStatusBlockedReason,
				"blocked_by": []string{},
			}, events.ActorScheduler); err != nil {
				return err
			}
			report.Add("blocked", run.RunID, bdStatusBlockedReason)
		case len(blockers) == 0 && workable && statusDerivedBlock(run):
			// Only the block this function derived from bd's status is
			// retracted here, and only once bd reports the bead workable
			// again: a bead closed or deferred in bd stays parked, or the
			// revive phase would respawn a pane onto it. Custom
			// reason-only blocks stand.
			if _, err := s.Store.Record(run.RunID, events.RunUnblocked,
				map[string]any{"reason": "bd status is no longer blocked"}, events.ActorScheduler); err != nil {
				return err
			}
			report.Add("unblocked", run.RunID, "bd status is no longer blocked")
		case len(blockers) == 0 && run.Blocked && len(run.BlockedBy) > 0:
			// When bd itself still reports the bead as status=blocked, never
			// auto-retract an existing run.Blocked even if bd reports zero
			// open "blocks" dependencies — keep the block intact so
			// StallSupersededBy and DeadWorkerExempt continue to honour it.
			if statusBlocked {
				continue
			}
			// Retract only a block that *names beads*, whoever recorded
			// it: that is a claim `bd` can check, and the pane that made
			// it may be long gone. A block naming nothing is not
			// checkable here, and silence from `bd` is not evidence
			// against it; that one stands until its own `blocked --clear`
			// or a human retracts it.
			if _, err := s.Store.Record(run.RunID, events.RunUnblocked,
				map[string]any{"reason": "bd reports no open blocking dependency"}, events.ActorScheduler); err != nil {
				return err
			}
			report.Add("unblocked", run.RunID, "its blocker is gone")
		}
	}
	return nil
}

// realBlockers is blockedBy minus recognizable molecule IDs.
//
// `build` wires `bd dep add <goal-bead> <molecule root> -t tracks` as its
// first act, so every fleet-lane run's bead carries a TRACKING dependency on
// the molecule executing it, not a blocking one — and that edge never
// reaches this filter, because beads.Blockers already keeps only
// blocks-typed dependencies one layer earlier. What this exclusion still
// guards is a genuine blocks-typed dependency that TARGETS a molecule
// bead — another run's still-open step — which would point the driving
// agent at machinery belonging to some other run.
// IgnoredBeads is an admission hint from molecule reports, not evidence that
// a blocks edge is satisfied: a report can include a real Research goal.
func (s *Scheduler) realBlockers(blockedBy []string) []string {
	out := make([]string, 0, len(blockedBy))
	for _, bead := range blockedBy {
		if selection.IsMoleculeID(bead) {
			continue
		}
		out = append(out, bead)
	}
	return out
}
