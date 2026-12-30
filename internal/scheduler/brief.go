// Phase 4: telling live agents what changed underneath them — the
// scheduler's own source, or the instructions they were given — by typing
// one line into every pane that predates the change.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

// briefStalePanes tells live agents what changed underneath them —
// supervisor, or orders.
//
// `reload` re-execs the loop into edited code and deliberately never
// restarts a worker pane — that would kill a live agent mid-run. So the new
// scheduler types one line into each pane that predates it, generic because
// a fingerprint says THAT something changed and never WHAT — the pane is
// pointed at the text and re-reads it.
//
// TWO INDEPENDENT FACTS, one line. The supervisor's own source may have
// moved (config.ReloadNotice's fingerprint), or the pane's INSTRUCTIONS may
// have (PromptNotice's). Neither implies the other, so they are stamped
// separately — one notice must not silence the other — but sent together,
// because a pane that needs both told deserves one interruption rather than
// two.
func (s *Scheduler) briefStalePanes(board model.Board, report *TickReport) error {
	unfinished := board.Unfinished()
	sortRuns(unfinished)
	for _, run := range unfinished {
		// A parked run (blocked or exhausted) is not being briefed: the park
		// phase culls its pane earlier in this same tick, but the run is only
		// marked lost on the NEXT tick, so this board still shows PaneID set.
		// Typing into that just-closed pane (and stamping the journal) would
		// be a lie. If the cull was refused the pane stays, but its agent is
		// not working; and a revived run gets a fresh spawn prompt anyway.
		if run.BlockedOrExhausted() {
			continue
		}
		sourceStale := run.NeedsBriefing(s.SourceFingerprint)
		promptStale := run.NeedsPromptBriefing(s.Prompts.Worker)
		if !sourceStale && !promptStale {
			continue
		}
		if s.keptOutsideWorkerTabs(run.RunID) {
			continue // its pane is in a tab this fleet does not own; briefed once back in place
		}
		notices := make([]string, 0, 2)
		if sourceStale {
			notices = append(notices, config.ReloadNotice)
		}
		if promptStale {
			notices = append(notices, PromptNotice)
		}
		text := strings.Join(notices, " ")
		paneID := ""
		if run.PaneID != nil {
			paneID = *run.PaneID
		}
		if err := s.deliverPaneMessage(run, paneID, steerKindBrief, text); err != nil {
			// Never fatal. A pane that vanished between the snapshot and
			// now is the common case, and it is about to be marked lost
			// anyway.
			report.Errors = append(report.Errors, run.RunID+": could not brief pane: "+err.Error())
			continue
		}
		data := map[string]any{"text": text}
		// Only the fingerprints this notice actually covered. Stamping the
		// other one as well would mark a pane told about something nobody
		// said to it, and it is the NEXT change to that fact that would
		// then go unreported.
		if sourceStale {
			data["fingerprint"] = s.SourceFingerprint
		}
		if promptStale {
			data["prompt_fingerprint"] = s.Prompts.Worker
		}
		if _, err := s.Store.Record(run.RunID, events.RunBriefed, data, events.ActorScheduler); err != nil {
			return err
		}
		report.Add("briefed", run.RunID, briefReason(sourceStale, promptStale, run.PaneID))
	}
	return nil
}
