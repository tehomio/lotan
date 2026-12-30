// Phase 13: fetch, and sync the live checkouts that have fallen behind on
// the agent-facing files — plus the journalling and the pane notice one
// moved checkout costs, and the hand-off of a primary checkout that cannot
// be merged deterministically to a `main-sync` pane (mainsync.go).
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/refresh"
	"github.com/tehomio/lotan/internal/refreshhold"
)

// refreshTarget is refresh.Refresh behind a package-level seam, so a test can
// fake the rebase itself without running git fetch/rebase against a live repo.
// Restored by every test that reassigns it.
var refreshTarget = refresh.Refresh

const refreshHoldLockWait = 5 * time.Second

// refreshCheckouts fetches, and rebases the live checkouts that fell behind
// on instructions.
//
// LAST in the tick, and deliberately: nothing else this tick depends on it,
// a worktree spawn has just cut is by definition at the base ref already,
// and fast-forwarding the primary checkout can change this process's own
// source — which reload acts on after the tick returns, so doing it here
// means the restart happens between ticks rather than in the middle of one.
//
// Rate-limited by its own clock rather than by the poll interval: a tick is
// 30 seconds and this is a network round trip. The clock is per FLEET
// (model.Fetch) — one shared clock would gate not just the fetch but the
// per-fleet comparison behind it, and in a two-fleet session the loser of
// that race would never refresh at all. See the refresh package for what
// this refuses to touch and why.
//
// p places a `main-sync` pane when the primary checkout needs one (see
// startMainSync); nil means no pane can be placed this call, which is
// reported rather than fatal.
func (s *Scheduler) refreshCheckouts(board model.Board, owns string, p *placer, report *TickReport) error {
	ready, err := s.prepareRefresh(board, owns, report)
	if err != nil || !ready {
		return err
	}

	for _, target := range refresh.Targets(s.Config, board) {
		// A checkout whose pane reconcile kept this tick is not rebased, because the
		// agent could not be told; it is reconsidered at the next interval its pane is
		// in place. Nothing is reported or journaled for the skip.
		if target.RunID != "" && s.keptOutsideWorkerTabs(target.RunID) {
			continue
		}
		outcome, refreshed := s.refreshOneTarget(target, report)
		if !refreshed {
			continue
		}
		if err := s.applyRefresh(outcome, board, p, report); err != nil {
			return err
		}
	}
	return nil
}

// prepareRefresh checks the per-fleet clock and fetches before targets are visited.
func (s *Scheduler) prepareRefresh(board model.Board, owns string, report *TickReport) (bool, error) {
	cfg := s.Config.Refresh
	if !cfg.Enabled {
		return false, nil
	}
	recorded := board.FetchedAtFor(owns)
	var last *time.Time
	if recorded != "" {
		parsed, ok := events.ParseTS(recorded)
		if !ok {
			// A stamp we cannot read. Declining is not enough on its own:
			// the value would still be there next tick, so the phase would
			// be dead for the life of the fleet AND would say so every 30
			// seconds. So the clock is REPLACED with a readable one and
			// this interval is given up — one stale interval, once,
			// instead of either a fetch every tick or a phase that never
			// runs again.
			if _, err := s.Store.Record(config.SchedulerRunID, events.WorktreesFetched, map[string]any{
				"domain": owns, "base": s.Config.Worktree.BaseRef, "error": "clock reset",
			}, events.ActorScheduler); err != nil {
				return false, err
			}
			report.Errors = append(report.Errors, fmt.Sprintf(
				"unreadable fetch clock %q; reset, refresh deferred", recorded))
			return false, nil
		}
		last = &parsed
	}
	if !refresh.Due(last, s.Clock(), cfg.IntervalSeconds) {
		return false, nil
	}

	result := refresh.Fetch(s.Config, s.Runner)
	data := map[string]any{"domain": owns, "base": s.Config.Worktree.BaseRef}
	if !result.OK() {
		// JournalText, not Describe: the journal escapes the text itself, and
		// the quoted line is for the report below (tevel-cbv5w).
		data["error"] = result.JournalText()
	}
	if _, err := s.Store.Record(config.SchedulerRunID, events.WorktreesFetched, data, events.ActorScheduler); err != nil {
		return false, err
	}
	if !result.OK() {
		// The clock is stamped above regardless, so a remote that is down
		// costs one failed fetch per interval rather than one per tick.
		report.Errors = append(report.Errors, "could not fetch: "+result.Describe())
		return false, nil
	}

	return true, nil
}

// refreshOneTarget keeps the journal check and any move under the same lock.
// The tick's board predates the lock, so it cannot decide whether a run is
// held. The caller applies the outcome after the lock is released.
func (s *Scheduler) refreshOneTarget(target refresh.Target, report *TickReport) (refresh.Outcome, bool) {
	if target.RunID == "" {
		return refreshTarget(s.Config, target, s.Runner), true
	}
	release, err := refreshhold.Lock(s.Config, target.RunID, refreshHoldLockWait)
	if err != nil {
		if errors.Is(err, refreshhold.ErrBusy) {
			report.Errors = append(report.Errors, target.Label+": refresh hold lock busy; refresh deferred")
		} else {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: could not take the refresh hold lock: %v", target.Label, err))
		}
		return refresh.Outcome{}, false
	}
	defer release()
	run, err := s.Store.LoadRun(target.RunID)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: could not read refresh hold from journal: %v", target.Label, err))
		return refresh.Outcome{}, false
	}
	target.Held = run.RefreshHeld
	if target.Held {
		return refresh.HeldOutcome(s.Config, target, s.Runner), true
	}
	return refreshTarget(s.Config, target, s.Runner), true
}

// applyRefresh journals and reports one target's outcome.
//
// Spelled as an exhaustive dispatch with a final return in every arm rather
// than as checks that fall through into the rebase case, so an outcome
// added to the refresh package later cannot arrive here and be silently
// reported as a move that happened.
func (s *Scheduler) applyRefresh(outcome refresh.Outcome, board model.Board, p *placer, report *TickReport) error {
	target := outcome.Target
	switch outcome.Action {
	case refresh.Synced:
		return s.recordSynced(outcome, board, report)
	case refresh.NeedsMainSync:
		if !target.Primary {
			// Defensive: only the primary checkout is merged, so only it can
			// need a main-sync pane.
			report.Errors = append(report.Errors, fmt.Sprintf(
				"%s: could not refresh: %s", target.Label, outcome.Detail))
			return nil
		}
		return s.startMainSync(outcome, board, p, report)
	case refresh.Current:
		// The overwhelmingly common case, and it says nothing at all: a
		// fleet reporting "still current" for every run every interval
		// would drown the tick report it shares with everything a person
		// actually has to act on.
		return nil
	case refresh.Skipped:
		if target.Primary {
			// Silent, unlike a run's. The reasons the primary checkout is
			// passed over — on a branch of its own, carrying its own
			// commits, dirty — are a human's standing choices about their
			// own repository, true for days at a time. A run's are about a
			// pane doing work right now, and change within the hour.
			return nil
		}
		report.Add(RefreshSkippedKind, target.RunID, fmt.Sprintf(
			"%s: %s (%d behind)", target.Label, outcome.Detail, outcome.Commits))
		return nil
	case refresh.Conflicted:
		return s.recordRebaseConflict(outcome, report)
	case refresh.Failed:
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: could not refresh: %s", target.Label, outcome.Detail))
		return nil
	case refresh.Rebased:
		// falls through to the move below
	default:
		// Defensive: unreachable while the refresh package's outcome set
		// is the seven above.
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: unknown refresh outcome %q", target.Label, outcome.Action))
		return nil
	}

	if target.RunID != "" {
		if _, err := s.Store.Record(target.RunID, events.RunRebased, map[string]any{
			"base":    s.Config.Worktree.BaseRef,
			"commits": outcome.Commits,
			"head":    outcome.Head,
		}, events.ActorScheduler); err != nil {
			return err
		}
		// A run the board does not carry is tolerated by notifyRebased's own
		// first clause — so a miss is passed through as nil rather than
		// short-circuited here.
		var run *model.RunState
		if found, ok := board.Runs[target.RunID]; ok {
			run = &found
		}
		if err := s.notifyRebased(run, report); err != nil {
			return err
		}
	}
	report.Add(RebasedKind, target.RunID, fmt.Sprintf("%s: %s", target.Label, outcome.Detail))
	return nil
}

// recordSynced journals and reports a checkout Phase 13 moved.
//
// A worker run's sync is journalled against the run (run.synced) BEFORE its
// pane is told, so a pane that has since vanished cannot cost the record of
// a commit that really landed on the branch. The primary checkout has no
// run to journal against and no agent to tell: it is reported only.
func (s *Scheduler) recordSynced(outcome refresh.Outcome, board model.Board, report *TickReport) error {
	target := outcome.Target
	if target.RunID == "" {
		report.Add(SyncedKind, "", fmt.Sprintf("%s: %s", target.Label, outcome.Detail))
		return nil
	}
	base := target.BaseRef
	if base == "" {
		base = s.Config.Worktree.BaseRef
	}
	data := map[string]any{
		"base":     base,
		"base_sha": outcome.BaseSHA,
		"head":     outcome.Head,
		"updated":  outcome.UpdatedPaths,
	}
	if len(outcome.SkippedPaths) > 0 {
		data["skipped"] = outcome.SkippedPaths
	}
	if _, err := s.Store.Record(target.RunID, events.RunSynced, data, events.ActorScheduler); err != nil {
		return err
	}
	if run, ok := board.Runs[target.RunID]; ok && run.PaneID != nil && *run.PaneID != "" {
		if err := s.tellPane(run, syncNotice(base, outcome), "it was synced", report); err != nil {
			return err
		}
	}
	report.Add(SyncedKind, target.RunID, fmt.Sprintf("%s: %s", target.Label, outcome.Detail))
	return nil
}

// syncNotice renders SyncNotice for one worker sync.
func syncNotice(base string, outcome refresh.Outcome) string {
	skipped := ""
	if len(outcome.SkippedPaths) > 0 {
		skipped = "; skipped " + strings.Join(outcome.SkippedPaths, ", ")
	}
	return strings.NewReplacer(
		"{base}", base,
		"{short_head}", shortSHA(outcome.Head),
		"{updated}", strings.Join(outcome.UpdatedPaths, ", "),
		"{skipped}", skipped,
	).Replace(SyncNotice)
}

// shortSHA abbreviates an object name for notices and reports.
func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// recordRebaseConflict remembers that this run's branch and the base ref
// genuinely disagree.
//
// The only refresh outcome that is journalled other than a move, and the
// reason is that it must not be retried: the same rebase would conflict the
// same way next interval, and each attempt checks the base ref out over a
// working agent's tree before aborting. Recorded once, reported once, and
// the run is not offered to this phase again.
//
// The primary checkout has no run to remember it against; a --ff-only that
// failed there is reported like any other error and reconsidered next
// interval, which is right — nothing was rewritten, and whatever stopped it
// is a human's to clear.
func (s *Scheduler) recordRebaseConflict(outcome refresh.Outcome, report *TickReport) error {
	target := outcome.Target
	report.Errors = append(report.Errors, fmt.Sprintf(
		"%s: rebase conflicted, aborted: %s", target.Label, outcome.Detail))
	if target.RunID == "" {
		return nil
	}
	_, err := s.Store.Record(target.RunID, events.RunRebaseConflicted, map[string]any{
		"base": s.Config.Worktree.BaseRef, "reason": outcome.JournalReason(),
	}, events.ActorScheduler)
	return err
}

// notifyRebased tells the agent its own checkout moved. Never fatal.
//
// Journalled first, then typed: a pane that has since vanished must not
// cost us the record of a rebase that really happened.
//
// Only a scheduler-family error is swallowed, — anything else is a fault in this
// process rather than a pane that went away, and it propagates.
func (s *Scheduler) notifyRebased(run *model.RunState, report *TickReport) error {
	if run == nil || run.PaneID == nil || *run.PaneID == "" {
		return nil
	}
	text := strings.ReplaceAll(RebaseNotice, "{base}", s.Config.Worktree.BaseRef)
	return s.tellPane(*run, text, "it was rebased", report)
}

// tellPane delivers text to a run's pane (deliverPaneMessage: a steer file
// for a live ACP worker). A scheduler-family error (the pane went away) is
// reported as "could not tell the pane <what>" and swallowed; anything else
// is a fault in this process and propagates. The caller has checked that the
// run holds a pane.
func (s *Scheduler) tellPane(run model.RunState, text, what string, report *TickReport) error {
	runID := run.RunID
	if err := s.deliverPaneMessage(run, *run.PaneID, steerKindRefresh, text); err != nil {
		if !errors.Is(err, errs.ErrScheduler) {
			return err
		}
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: could not tell the pane %s: %v", runID, what, err))
	}
	return nil
}
