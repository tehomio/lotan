// The release plumbing phases 0.5, 9 and 10 call: letting go of a run's
// pane, dropping its worktree, and moving its journal into the archive.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/worktrees"
)

// closeRunPane releases a run's pane, and turns what terminate.ReleasePane
// did into this tick's report.
//
// The policy — snapshot gate, tie check, terminate, fall back to ClosePane, and
// report only what was DONE rather than what became of the pane — is
// terminate.ReleasePane's, documented there once instead of here too. What
// is left here is the tick's own decisions: (i) the supervisor's home pane
// is PROTECTED (this walks the whole board unattended, every rotation, so
// a run stamped on the home pane would have the fleet reap its own
// supervisor); (ii) a pane that is not one of THIS fleet's worker panes
// (isOwnWorkerPane over tabs, the fleet's own worker tabs) is left open and
// reported as a "pane-kept" action — including a worker pane in ANOTHER
// fleet's worker tab; the scheduler only ever signals or closes a pane it
// could have spawned. Both refusals are paneRefusal's, which a forced handoff
// reads too (handoffPaneKept); and (iii) a ClosePane that errors is an entry
// in report.Errors rather than a line on stderr.
//
// It returns whether SIGTERM was DELIVERED to the run's wrapper — the one
// outcome that takes the pane by itself. false covers everything else: nothing
// attempted (no pane, the protected home pane, a pane that is not a worker
// pane, already gone from the snapshot), or the ClosePane fallback, which
// exits 0 and does nothing when no client is attached. Dead-workers ignores
// it; reap and a forced handoff wait on true for the worker's usage file
// (awaitWorkerUsage), and a forced handoff does not finish on false (see
// closeHandoffPane).
//
// s.tied supplies terminate's tie check (s.Tied when set, else the
// production /proc check); a pid the check declines is not signalled, takes
// the ClosePane fallback and is reported as pane-released "closed pane P
// directly (R)", R being terminate's not-OK reason; the return stays false.
func (s *Scheduler) closeRunPane(
	run model.RunState, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo,
	homePaneID *string, report *TickReport,
) bool {
	paneID := paneOrEmpty(run.PaneID)
	protect := ""
	if homePaneID != nil {
		protect = *homePaneID
	}
	switch _, kind := paneRefusal(run, snapshot, tabs, homePaneID); kind {
	case StuckKindHomePane:
		return false
	case StuckKindNotWorkerPane:
		report.Add("pane-kept", run.RunID, fmt.Sprintf(
			"pane %s is not a worker pane in this fleet (a worker candidate in one of its worker tabs); left open", paneID))
		return false
	}
	outcome, err := terminate.ReleasePane(s.Mux, snapshot, paneID, run.WorkerPID, terminate.ReleaseOptions{
		Protect: protect,
		// Called only on the fallback path (terminate's own contract); an
		// empty result collapses to no-restore.
		HomePaneID: func() string {
			if homePaneID == nil {
				return ""
			}
			return *homePaneID
		},
		OpenProcess: s.OpenProcess,
		Tied:        s.tied,
	})
	if err != nil {
		report.Errors = append(report.Errors,
			fmt.Sprintf("%s: could not close pane %s: %v", run.RunID, paneID, err))
		return false
	}
	if outcome == nil {
		return false
	}
	if outcome.OK {
		report.Add("pane-released", run.RunID, fmt.Sprintf(
			"%s; pane %s goes with it if it was spawned --close-on-exit", outcome.Reason, paneID))
		return true
	}
	report.Add("pane-released", run.RunID, fmt.Sprintf("closed pane %s directly (%s)", paneID, outcome.Reason))
	return false
}

// Stable machine values of a StuckHandoffs entry's "kind", set beside the prose "reason";
// paneRefusal returns them for the two panes closeRunPane refuses.
const (
	StuckKindNotWorkerPane = "not-worker-pane"
	StuckKindHomePane      = "home-pane"
)

// paneRefusal is closeRunPane's refusal rule, stated once: the stable kind of the pane it never
// signals or closes, and that pane as the snapshot shows it (the zero PaneInfo when absent), or
// "" kind when the release may be attempted. StuckKindHomePane is the supervisor's protected
// home pane, whether or not the snapshot shows it; StuckKindNotWorkerPane is a present pane that
// is not one of THIS fleet's worker panes (isOwnWorkerPane over tabs) — including a worker pane
// in a worker tab that is not this fleet's, and every pane while the fleet has no worker tabs.
// No pane, or a non-home pane absent from the snapshot, is "": terminate.ReleasePane then does
// nothing.
// handoffPaneKept reads the same rule, so the two cannot drift.
func paneRefusal(
	run model.RunState, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo, homePaneID *string,
) (multiplexer.PaneInfo, string) {
	paneID := paneOrEmpty(run.PaneID)
	if paneID == "" {
		return multiplexer.PaneInfo{}, ""
	}
	pane, found := snapshot.Pane(paneID)
	if homePaneID != nil && *homePaneID == paneID {
		return pane, StuckKindHomePane
	}
	if found && !isOwnWorkerPane(tabs, pane) {
		return pane, StuckKindNotWorkerPane
	}
	return pane, ""
}

// tied is the predicate closeRunPane hands terminate: s.Tied when set (false
// handed to terminate as terminate.ErrNotTied), else the production /proc
// check against the active backend.
func (s *Scheduler) tied(pid int64, paneID string) error {
	if s.Tied != nil {
		if s.Tied(pid, paneID) {
			return nil
		}
		return terminate.ErrNotTied
	}
	return terminate.TiedVia(terminate.ReadProcEnviron, s.Mux.PaneIDFromEnv)(pid, paneID)
}

// Report actions of dropWorktree: a run's worktree left in place, or taken away.
const (
	// worktreeKeptKind: the worktree stays, because a molecule the run declared
	// is still open or git refused to remove a tree holding uncommitted changes.
	worktreeKeptKind = "worktree-kept"
	// worktreeRemovedKind: the worktree is gone from disk and from git's registry.
	worktreeRemovedKind = "worktree-removed"
)

// gitDirtyTreeRefusal is the phrase git's refusal of a non-forced
// `worktree remove` carries when the tree has modified or untracked files.
const gitDirtyTreeRefusal = "contains modified or untracked files"

// dropWorktree removes a reaped run's worktree only when [worktree]
// remove_on_archive is set, the run has a worktree, and either the path is
// already gone or every molecule the run declared reads closed or no longer
// exists in bd; otherwise it reports worktree-kept and never removes it. It
// never forces: git refuses a tree holding any modified or untracked file at
// the moment of removal, and that refusal is reported as worktree-kept naming
// the uncommitted changes, left for the worktree sweep, which saves them before
// removing the tree. Any other failure with the tree still present is a report
// error. No branch is deleted, so a commit made late stays on the run's branch.
// A path already gone still runs the prune teardown and reports
// worktree-removed.
func (s *Scheduler) dropWorktree(board model.Board, run model.RunState, report *TickReport) {
	if !s.Config.Worktree.RemoveOnArchive || run.Worktree == "" {
		return
	}
	// Present, or a stat that failed otherwise: fail closed.
	if _, err := os.Lstat(run.Worktree); !os.IsNotExist(err) {
		if root, why := s.openMoleculeRoot(board, run); root != "" {
			report.Add(worktreeKeptKind, run.RunID, fmt.Sprintf(
				"%s kept: build molecule %s is still open (%s); "+
					"remove it by hand with `git worktree remove` once that molecule is finished",
				run.Worktree, root, why))
			return
		}
	}
	removed, reason := worktrees.RemoveClean(&s.Config, run.Worktree, s.Runner)
	// A path that is gone after the attempt counts as removed whatever git said
	// (the prune has dropped its registration); any other stat failure does not.
	if _, err := os.Lstat(run.Worktree); removed || os.IsNotExist(err) {
		report.Add(worktreeRemovedKind, run.RunID, run.Worktree)
		return
	}
	if strings.Contains(reason, gitDirtyTreeRefusal) {
		report.Add(worktreeKeptKind, run.RunID, fmt.Sprintf(
			"%s kept: uncommitted changes (%s); left for the worktree sweep, "+
				"which saves them before removing the tree", run.Worktree, reason))
		return
	}
	report.Errors = append(report.Errors,
		fmt.Sprintf("%s: worktree %s could not be removed", run.RunID, run.Worktree))
}

// worktreeStands reports whether the run's worktree is still on disk.
func worktreeStands(run model.RunState) bool {
	if run.Worktree == "" {
		return false
	}
	_, err := os.Lstat(run.Worktree)
	return err == nil
}

// captureResearch captures a Research run's review finding counts into its run
// directory (captureResearchFindings) while its worktree still holds the
// ledger, so the run record finalized at archive reads them from the run
// directory. Any other run, and a run without a worktree, is left alone. A
// failure is a report error and never stops the caller.
func (s *Scheduler) captureResearch(run model.RunState, report *TickReport) {
	if !run.IsResearch() || run.Worktree == "" {
		return
	}
	// A bead the tracker no longer shows leaves an empty record: the change is
	// then read off the molecule roots the run declared.
	rec, err := s.Beads.Show(run.BeadID)
	if err != nil && !errors.Is(err, beads.ErrNotFound) {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: research findings not captured: %v", run.RunID, err))
		return
	}
	if err := s.captureResearchFindings(run, rec); err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: research findings not captured: %v", run.RunID, err))
	}
}

// archiveRun moves a finished run's directory into the archive and returns
// where.
//
// when nil resolves to s.Clock(). A non-nil when is passed by the caller that
// has already named the destination in a `bd` note (releaseDeadWorker): the
// timestamp is what the name is built from, so taking a second reading
// here would move the run somewhere other than where the bead says it
// went.
//
// A parked run's episode ends here (endParking): the label parking added is removed and
// run.unparked journaled before the summary and the move, for every archiving caller.
//
// A failure of the Research capture or of FinalizeRun is caught here and
// reported in report.Errors: it never stops the archive. Every other failure
// (loading the run, ending a parking episode, and writing the summary, naming
// or moving the directory) is returned uncaught. archiveDeadRun folds a
// returned error into UNARCHIVED; reap lets it propagate — see each call
// site's own doc comment for why the two failure policies differ.
func (s *Scheduler) archiveRun(runID string, report *TickReport, when *time.Time) (string, error) {
	return s.archiveRunWith(runID, report, when, false)
}

// archiveRunWith is archiveRun with keepParkLabel: true leaves a parked bead's
// ParkLabel in place (hub-worker park hands the block to the hub and keeps the
// human-attention label on the bead while archiving the local run so a later
// re-dispatch starts afresh).
func (s *Scheduler) archiveRunWith(runID string, report *TickReport, when *time.Time, keepParkLabel bool) (string, error) {
	runDir := s.Config.RunDir(runID)
	run, err := s.Store.LoadRun(runID)
	if err != nil {
		return "", err
	}
	if run.ParkFlagged && !keepParkLabel {
		// Archiving ends the parking episode; once the journal moves, nothing could remove the
		// label later. A refused removal is reported, not raised.
		if err := s.endParking(run, report); err != nil {
			return "", err
		}
		if run, err = s.Store.LoadRun(runID); err != nil {
			return "", err
		}
	}
	// The run's true end: its record is folded once, after any parking episode
	// has ended and before the summary and the move. A failure is reported and
	// never stops the archive.
	if worktreeStands(run) {
		s.captureResearch(run, report)
	}
	for _, err := range FinalizeRun(FinalizeDeps{
		Store: s.Store, RunDir: runDir, Meter: telemetry.Current().Meter(), Now: s.Clock,
	}, runID) {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: run record: %v", runID, err))
	}
	if _, err := archive.WriteSummaryWith(runDir, run, s.sessionSummaryExtras(runID)); err != nil {
		return "", err
	}
	moment := s.Clock()
	if when != nil {
		moment = *when
	}
	target, err := archive.Plan(s.Config.ArchiveDir(), runID, moment)
	if err != nil {
		return "", err
	}
	if _, err := s.Store.Record(
		runID, events.RunArchived, map[string]any{"path": target}, events.ActorScheduler,
	); err != nil {
		return "", err
	}
	// A lease's token file must not be stranded in the archive.
	RemoveRunVaultFiles(runDir)
	result, err := archive.Move(runDir, s.Config.ArchiveDir(), runID, moment)
	if err != nil {
		return "", err
	}
	report.Add("archived", runID, result.Path)
	return result.Path, nil
}
