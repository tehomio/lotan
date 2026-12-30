// Phase 0.5's forced handoff: hand the bead back, close the pane, journal and
// archive the run (see throttlephase.go for the phase itself).

package scheduler

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/audit"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/telemetry"
)

// forceHandoff retires one run: bead handed back when it is still workable,
// pane closed, journal archived, worktree KEPT (never dropWorktree). pending
// says the handoff is already in the ledger as pending, so an earlier attempt
// may have handed the bead back before its pane close went unconfirmed.
//
// A failed status read or hand-back stops the sequence where it stands, as
// dead-workers' does (deadworkers.go releaseDeadWorker): the error is reported
// and nothing is closed, released, journaled or archived, so the handoff stays
// pending and the next tick retries it. The status read and the hand-back
// therefore come BEFORE the pane is closed — a closed pane behind a run still
// live in the journal is what reconcile marks lost and revive respawns. A bead
// in a non-workable status is only noted, and only AFTER the close is
// confirmed: its status never changes, so a note written before an
// unconfirmed close would be written again on every retry. A failed
// Beads.Note is reported and does not stop the handoff.
//
// Once the close is confirmed, the run's leftover worker-usage.json is folded
// into its journal before run.released, as reap does (reapusage.go): when the
// close delivered SIGTERM the handoff first waits, bounded, for the worker to
// write it. The fold is best-effort telemetry; a failure is a report.Errors
// entry and never stops the handoff.
//
// On the open-bead path, a present pane closeRunPane would refuse
// (handoffPaneKept, checked after the status read and BEFORE the hand-back) is
// neither closed nor handed back: the bead keeps its status (normally
// in_progress, its agent may still be working it) and the handoff stays
// pending, with no error.
// The run is listed once in report.StuckHandoffs, unless the pane is one this
// tick's reconcile marks lost (presentPaneVerdict == paneLost: outside this
// fleet's worker tabs — every pane is, while it has none — and its worker
// reported exiting) —
// nobody has to act on that one, and the next tick finishes the
// handoff without touching the pane. The closed-bead path still calls
// closeHandoffPane, so closeRunPane may refuse there and emit pane-kept; that
// run is dropped, not listed as stuck. The stuck state is also journaled once
// per episode (run.handoff_stuck where a StuckHandoffs entry is listed,
// re-asserted on a kind change; run.handoff_unstuck when the kept-check
// passes, or the bead closed) so `shachar status` can show it; see handoffstuck.go.
func (s *Scheduler) forceHandoff(p *throttlePass, run model.RunState, how string, pending bool) error {
	status, err := s.Beads.StatusOf(run.BeadID)
	if err != nil {
		p.report.Errors = append(p.report.Errors, fmt.Sprintf(
			"%s: could not read the bead's status for the forced handoff (still pending; retried next tick): %v",
			run.RunID, err))
		return nil
	}
	if _, satisfied := beads.SatisfiedStatuses[strings.ToLower(strings.TrimSpace(status))]; satisfied {
		// The run stays live for reap, which closes the pane again if this
		// did not take it.
		if err := s.noteHandoffUnstuck(run, unstuckBeadClosed); err != nil {
			return err
		}
		s.closeHandoffPane(p, run)
		return s.dropClosedHandoff(p, run)
	}
	if pane, kind := s.handoffPaneKept(p, run); kind != "" {
		// Checked BEFORE the hand-back, and side-effect free: a stuck run's bead keeps its
		// status (normally in_progress), because its agent may still be working it. A pane this tick's
		// reconcile marks lost is not listed: nobody has to act, and the next tick finishes
		// the handoff without touching it.
		if s.presentPaneVerdict(run, pane, p.tabs) != paneLost {
			entry := stuckHandoffSummary(run, pane, kind)
			p.report.StuckHandoffs = append(p.report.StuckHandoffs, entry)
			return s.noteHandoffStuck(run, pane, kind)
		}
		return nil
	}
	// The kept-check has passed, so the snapshot no longer shows the run stuck: retract
	// the latch now, before the hand-back, so a refused hand-back cannot leave `shachar
	// status` showing a stale "handoff stuck" and a write failure lands before Release.
	if err := s.retractKeptCheckPassed(p, run); err != nil {
		return err
	}
	resumable, detail, ok := s.handBackForHandoff(p, run, status, how, pending)
	if !ok {
		return nil
	}
	confirmed, signalled := s.closeHandoffPane(p, run)
	if !confirmed {
		p.report.Errors = append(p.report.Errors, fmt.Sprintf(
			"%s: pane %s was not confirmed closed (no wrapper signalled) for the forced handoff "+
				"(still pending; retried next tick)", run.RunID, paneOrEmpty(run.PaneID)))
		return nil
	}
	s.foldHandoffUsage(p, run, signalled)
	if !resumable {
		s.noteLeftAsIs(p, run, status)
	}
	return s.finishHandoff(p, run, resumable, detail)
}

// closeHandoffPane lets go of a forced run's pane and reports whether the
// handoff may finish (confirmed): the run has no pane, the pane is already
// gone from the snapshot, or SIGTERM was delivered to its wrapper — the last
// alone also reported as signalled, the case whose worker may still be
// writing its usage file. Anything else — the ClosePane fallback (a silent
// no-op with no client attached), a ClosePane error, the protected home pane,
// a pane that is not one of this fleet's worker panes (including one moved
// into a worker tab that is not this fleet's) — is unconfirmed. Finishing
// then would archive the run and name the pane in
// run.released, and paneRetiredByHandoff would hide a pane whose agent may
// still be running, untracked, through a halt. Left pending, the next tick
// retries, and its fresh snapshot proves whether the fallback took the pane. On
// the open-bead path forceHandoff does not reach this function for a pane
// closeRunPane would refuse (handoffPaneKept): a refused pane outside this
// fleet's worker tabs (every pane is, while the fleet has none) — in another
// fleet's worker tab or in a tab that is no fleet's worker tab — is marked lost
// only once its worker reports exiting, so until then (or until the pane is
// gone) the run is listed in report.StuckHandoffs each tick and the handoff
// stays pending; once this tick's reconcile marks it lost, it is not listed and
// the next tick finishes the handoff without touching it. A non-candidate pane
// inside a worker tab, or the home pane inside one, is never marked lost: the
// run is listed each tick (one entry, no pane-kept, no error) until the pane is
// gone. While the fleet has no worker tabs, a live pane outside every
// worker-named tab is listed the same way, and a live pane in a worker-named
// tab too, though reconcile also reports that one (paneKept); either is marked
// lost, and no longer listed, once its worker reports exiting. The closed-bead
// path does call this function, and closeRunPane may refuse there and emit
// pane-kept.
func (s *Scheduler) closeHandoffPane(p *throttlePass, run model.RunState) (confirmed, signalled bool) {
	if paneGone(run, p.snapshot) {
		return true, false
	}
	signalled = s.closeRunPane(run, p.snapshot, p.tabs, p.homePaneID, p.report)
	return signalled, signalled
}

// foldHandoffUsage folds a forced run's leftover worker-usage.json, as reap
// does: a signalled worker's agent writes its usage file during its own
// shutdown, so it first waits (bounded) for it, then folds any leftover before
// run.released and the session fold. Without this the archive takes
// worker-usage.json unfolded and the session loses worker.usage.
func (s *Scheduler) foldHandoffUsage(p *throttlePass, run model.RunState, signalled bool) {
	if signalled {
		s.awaitWorkerUsage(run)
	}
	s.foldLeftoverUsage(run, p.report)
}

// dropClosedHandoff is the forced handoff of a run whose bead closed first:
// nothing to hand off, and reap culls the run.
func (s *Scheduler) dropClosedHandoff(p *throttlePass, run model.RunState) error {
	if err := s.markBeadClosed(run, p.board,
		"bead closed before the forced handoff; reap will cull it", p.report); err != nil {
		return err
	}
	if err := s.Handoffs.Dropped(run.RunID, run.BeadID, "bead already closed"); err != nil {
		return err
	}
	p.report.Add(HandoffDroppedKind, run.RunID, "bead already closed; nothing to hand off")
	return nil
}

// handBackForHandoff hands a still-workable bead back to open; any other
// status is left as is (forceHandoff notes it once the pane is closed). It
// returns whether the bead is owed a resume, the detail the handoff is
// reported with, and ok=false when `bd` refused the hand-back — the handoff
// then stays pending (see forceHandoff).
//
// The hand-back is idempotent across retries. A pending handoff whose bead
// already reads "open" was handed back by an earlier attempt whose pane close
// went unconfirmed, so it is treated as handed back without calling Release
// again — which would write the same note every tick. "open" is the whole
// signal: the run is still active on the owned board and the handoff still
// pending, and nothing records the earlier hand-back itself. A bead a person
// reopened during the grace therefore gets no scheduler note; it is open, and
// owed a resume, either way.
func (s *Scheduler) handBackForHandoff(
	p *throttlePass, run model.RunState, status, how string, pending bool,
) (bool, string, bool) {
	normalized := strings.ToLower(strings.TrimSpace(status))
	if _, workable := beads.WorkableStatuses[normalized]; !workable {
		return false, fmt.Sprintf("forced handoff; the bead's status %q was left as is (%s)", status, how), true
	}
	handedBack := "forced handoff; bead handed back to open and queued to resume first (" + how + ")"
	if pending && normalized == beads.StatusOpen {
		return true, handedBack, true
	}
	pct, level := p.orders.levelFor(p.provider)
	note := fmt.Sprintf("scheduler forced a usage-throttle handoff at %.0f%% (level %s) at %s (%s): "+
		"the run's pane is being closed; the bead is handed back to open and will be "+
		"resumed first when admission reopens; worktree %s on branch %s is KEPT",
		pct, level, s.Clock().Format(time.RFC3339), how, run.Worktree, run.Branch)
	if err := s.Beads.Release(run.BeadID, note); err != nil {
		p.report.Errors = append(p.report.Errors, fmt.Sprintf(
			"%s: could not hand the bead back (still pending; retried next tick): %v", run.RunID, err))
		return false, "", false
	}
	return true, handedBack, true
}

// noteLeftAsIs notes a bead in a non-workable status, which a forced handoff
// leaves as is, once its pane is confirmed closed.
func (s *Scheduler) noteLeftAsIs(p *throttlePass, run model.RunState, status string) {
	note := fmt.Sprintf("scheduler closed this run's pane for a usage-throttle handoff; "+
		"the bead's status %s was left as is; worktree %s on branch %s is KEPT",
		status, run.Worktree, run.Branch)
	if err := s.Beads.Note(run.BeadID, note); err != nil {
		p.report.Errors = append(p.report.Errors, fmt.Sprintf("%s: could not note the bead: %v", run.RunID, err))
	}
}

// finishHandoff releases the run in its journal, measures it, journals the
// forced handoff and archives the run.
func (s *Scheduler) finishHandoff(p *throttlePass, run model.RunState, resumable bool, detail string) error {
	pct, level := p.orders.levelFor(p.provider)
	data := map[string]any{
		"reason": fmt.Sprintf("usage throttle handoff at %.0f%% (level %s)", pct, level),
	}
	if run.PaneID != nil && *run.PaneID != "" {
		// The pane this handoff retired; paneRetiredByHandoff reads it back.
		data[handoffPaneKey] = *run.PaneID
	}
	if _, err := s.Store.Record(run.RunID, events.RunReleased, data, events.ActorScheduler); err != nil {
		return err
	}
	s.finishSession(run.RunID, sessiontrace.OutcomeReleased, telemetry.ReleaseThrottleHandoff, p.report)
	// Forced is journaled BEFORE the archive. Once the bead is handed back to
	// open, the ledger's Forced line is the only record that it is owed a
	// resume: written after the archive, a failed archive (or a crash in
	// between) left the handoff pending against a released run, and the next
	// tick DROPPED it, losing resume-first.
	if err := s.Handoffs.Forced(run.RunID, run.BeadID, s.Clock(), resumable, detail); err != nil {
		return err
	}
	// archiveRun's failure propagates, as reap's does: the handoff is already
	// journaled and the bead already handed back, so failing the tick strands
	// nothing. The run stays under runs/ as released (inactive), which no
	// later phase acts on.
	if _, err := s.archiveRun(run.RunID, p.report, nil); err != nil {
		return err
	}
	p.report.Add(HandoffForcedKind, run.RunID, detail)
	s.recordFleetOp("handoff_force", run.WorkerHarness, p.provider, "ok", "usage_throttle")
	s.auditFleet(audit.Event{
		Category: audit.CategoryThrottle,
		Action:   "handoff.force",
		Outcome:  audit.OutcomeOK,
		RunID:    run.RunID,
		BeadID:   run.BeadID,
		Harness:  run.WorkerHarness,
		Provider: p.provider,
		Reason:   "usage_throttle",
		Detail:   detail,
	})
	return nil
}

// handoffPaneKey names, in a forced handoff's run.released, the pane it
// retired.
const handoffPaneKey = "pane_id"

// paneRetiredByHandoff reports whether paneID is a pane a forced handoff
// retired from an archived run of beadID — read off that run's archived
// run.released. Reconcile must never adopt such a pane: the wrapper was
// signalled but the pane lives until it exits, so it can sit in the snapshot
// of the forcing tick (taken before phase 0.5) and of later ones, and
// adopting it would give the handed-back bead a new live run that revive
// respawns in the middle of a halt. An unreadable archive is "no".
func (s *Scheduler) paneRetiredByHandoff(beadID, paneID string) bool {
	root := s.Config.ArchiveDir()
	entries, err := os.ReadDir(root)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if !e.IsDir() || !archive.IsArchiveOf(e.Name(), beadID) {
			continue
		}
		recs, err := journal.Read(filepath.Join(root, e.Name(), journal.JournalFilename))
		if err != nil {
			continue
		}
		for _, r := range recs {
			if r.Event != events.RunReleased {
				continue
			}
			if pane, _ := r.Data[handoffPaneKey].(string); pane == paneID {
				return true
			}
		}
	}
	return false
}

// handoffPaneKept is paneRefusal for a forced run whose pane is still present: the pane and the
// stable kind of a pane closeRunPane never closes, or "" kind when the close may be attempted. A
// run whose pane is already gone (paneGone) is never kept: the handoff then finishes untouched.
func (s *Scheduler) handoffPaneKept(p *throttlePass, run model.RunState) (multiplexer.PaneInfo, string) {
	if paneGone(run, p.snapshot) {
		return multiplexer.PaneInfo{}, ""
	}
	return paneRefusal(run, p.snapshot, p.tabs, p.homePaneID)
}

// stuckHandoffReasons is the prose "reason" of a StuckHandoffs entry, by its kind.
var stuckHandoffReasons = map[string]string{
	StuckKindHomePane:      "it is the supervisor's home pane",
	StuckKindNotWorkerPane: "it is not a worker pane in this fleet (a worker candidate in one of its worker tabs)",
}

// stuckHandoffSummary is one TickReport.StuckHandoffs entry.
func stuckHandoffSummary(run model.RunState, pane multiplexer.PaneInfo, kind string) map[string]any {
	return map[string]any{
		"run": run.RunID, "bead": run.BeadID, "pane": pane.PaneID,
		"tab": pane.TabName, "kind": kind, "reason": stuckHandoffReasons[kind],
	}
}
