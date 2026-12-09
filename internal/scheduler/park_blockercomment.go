// The blocker-comment half of parking: ONE bd comment per gated blocker bead, covering every run
// still waiting on it.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment.

package scheduler

import (
	"fmt"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/term"
)

// blockerWait is one gated park episode's claim on its gated blockers.
type blockerWait struct {
	run       model.RunState
	gate      model.HumanGate
	parkedAt  string
	commented map[string]bool // blockers already named in this episode (nil for a fresh park)
}

// commentGatedBlockers posts ONE bd comment per gated blocker covering every run still waiting on
// it, then journals run.blocker_commented for each of those runs. Comment first, then journal
// (at-least-once): a crash or a failed write after the comment re-posts once on a later tick.
// Journal-first was rejected because a crash would lose the comment forever. A refused comment is
// reported and retried next tick with nothing journaled. A blocker bead is never labelled.
func (s *Scheduler) commentGatedBlockers(pt *parkTick, report *TickReport) error {
	byBlocker := map[string][]blockerWait{}
	for _, w := range pt.waits {
		for _, b := range w.gate.Blockers {
			if w.commented[b] {
				continue
			}
			byBlocker[b] = append(byBlocker[b], w)
		}
	}
	keys := make([]string, 0, len(byBlocker))
	for b := range byBlocker {
		keys = append(keys, b)
	}
	sort.Strings(keys)
	for _, b := range keys {
		ws := byBlocker[b]
		sort.Slice(ws, func(i, j int) bool { return ws[i].run.RunID < ws[j].run.RunID })
		if err := s.Beads.Comment(b, blockerComment(ws)); err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf(
				"%s: could not comment on the human-gated blocker: %v; retried next tick", term.ScrubName(b), err))
			continue
		}
		for _, w := range ws {
			if _, err := s.Store.Record(w.run.RunID, events.RunBlockerCommented,
				map[string]any{"run_id": w.run.RunID, "blocker_id": b, "parked_at": w.parkedAt},
				events.ActorScheduler); err != nil {
				return err
			}
		}
	}
	return nil
}

// blockerComment is the bd comment left on a gated blocker bead.
func blockerComment(ws []blockerWait) string {
	lines := []string{fmt.Sprintf(
		"%s: %d parked run(s) wait on this bead, which this fleet will not work on its own — a person needs to act. No label was added here.",
		config.Program, len(ws))}
	for _, w := range ws {
		lines = append(lines, "- run "+term.ScrubName(w.run.RunID)+" (bead "+term.ScrubName(w.run.BeadID)+"): "+
			term.ScrubName(w.gate.Action))
	}
	return strings.Join(lines, "\n")
}
