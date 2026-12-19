// Phase 1: syncing the board against the panes that actually exist — a run
// whose pane vanished is marked lost (one whose pane moved out of this fleet's
// worker tabs, to any tab, is kept, and reported, until the pane is gone or its
// worker reports exiting), a silent pane is called out, and an orphan pane
// whose title names a bead nobody points at is re-married to it.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/naming"
	"github.com/tehomio/lotan/internal/selection"
)

// totalSeconds is the elapsed time between two instants in seconds:
// float64(d.Nanoseconds())/1e9, a single division, NOT time.Duration's own
// Seconds(). Seconds() is documented as `float64(d/Second) +
// float64(d%Second)/1e9` — a two-part sum that can land up to 1 ULP off the
// correctly-rounded quotient. That ULP is enough to flip a tie boundary, so
// every duration this package computes uses this form instead of calling
// Seconds() at the call site.
func totalSeconds(end, start time.Time) float64 {
	return float64(end.Sub(start).Nanoseconds()) / 1e9
}

// reconcilePanes syncs the board against the panes that actually exist.
//
// Takes the FULL board and narrows it here rather than being handed both
// shapes: losing a run is judged against our own runs, while adopting an
// orphan has to see every fleet's. A run whose pane vanished is marked lost;
// presentPaneVerdict judges a present pane, and a kept one is reported.
// The proven flag, when false (a herdr workspace found by label alone that no
// journal record proves this board created), refuses adoption; losses are
// judged as before.
func (s *Scheduler) reconcilePanes(
	full model.Board, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo, owns string, proven bool,
	report *TickReport,
) error {
	s.keptThisTick = map[string]struct{}{}
	for _, run := range full.ForDomain(owns).Active() {
		if run.PaneID == nil {
			continue
		}
		pane, found := snapshot.Pane(*run.PaneID)
		if !found {
			if _, err := s.Store.Record(run.RunID, events.RunLost,
				map[string]any{"reason": "pane no longer exists"}, events.ActorScheduler); err != nil {
				return err
			}
			report.Add("lost", run.RunID, fmt.Sprintf("pane %s is gone", *run.PaneID))
			continue
		}
		switch s.presentPaneVerdict(run, pane, tabs) {
		case paneKept:
			// Its agent may still be running there, whichever tab it was dragged to: losing
			// the run would let revive start a second agent on the bead, or let a pending
			// forced handoff archive the run under a live agent. Kept until the pane is gone
			// or its worker reports exiting; nothing is typed into it meanwhile.
			s.keptThisTick[run.RunID] = struct{}{}
			report.KeptRunIDs = append(report.KeptRunIDs, run.RunID)
			kept := nonWorkerTabKept
			if s.inAnyWorkerTab(pane) {
				kept = workerTabElsewhereKept
			}
			report.Errors = append(report.Errors, fmt.Sprintf(kept, run.RunID, *run.PaneID, pane.TabName))
		case paneLost:
			if _, err := s.Store.Record(run.RunID, events.RunLost, map[string]any{
				"reason": fmt.Sprintf("pane moved to tab %q", pane.TabName),
			}, events.ActorScheduler); err != nil {
				return err
			}
			report.Add("lost", run.RunID, fmt.Sprintf("pane left the %s tab", report.SlavesTab))
		default:
			s.checkSilentPane(run, report)
		}
	}
	// ORDER RELATIVE TO THE LOSS LOOP ABOVE IS OBSERVABLE, via
	// report.Actions: hoisting this call above the loop would emit
	// adoptOrphans' actions before the loss loop's; the order is the loss
	// loop, then adoption. Loading `full` once covers BOARD STATE either
	// way, but report.Actions' order is itself an output of THIS call. See
	// TestWatchReconcilePanesOrdersTheLossLoopBeforeAdoption, which pins the
	// order.
	if len(tabs) == 0 {
		return nil
	}
	return s.adoptOrphans(full, snapshot, tabs, owns, proven, report)
}

// paneVerdict is how reconcilePanes judges an active run's PRESENT pane.
type paneVerdict int

const (
	// paneInPlace: the pane is in one of the fleet's worker tabs, or the fleet has none and the
	// pane is neither kept nor lost; the run stays (and is checked for silence).
	paneInPlace paneVerdict = iota
	// paneKept: the pane sits outside the fleet's worker tabs — in a worker-named tab
	// (workerTabElsewhereKept) or any other tab (nonWorkerTabKept; only while the fleet has
	// worker tabs) — and its worker has not reported exiting; the run is kept and reported.
	paneKept
	// paneLost: the pane is outside the fleet's worker tabs (every pane is, while the fleet has
	// none) and its worker has reported exiting; the run is marked lost.
	paneLost
)

// presentPaneVerdict is reconcilePanes' loss rule for a pane the snapshot shows, stated once.
// Phase 0.5 reads it too, against the same snapshot and tabs: forceHandoff to know which
// refused panes this tick's reconcile is about to mark lost, requestHandoff to type into
// neither a pane reconcile will keep nor one it will mark lost.
func (s *Scheduler) presentPaneVerdict(
	run model.RunState, pane multiplexer.PaneInfo, tabs []multiplexer.TabInfo,
) paneVerdict {
	switch {
	case inWorkerTab(tabs, pane.TabID):
		return paneInPlace
	case run.WorkerExited():
		// Its wrapper exited, so the pane may now be a plain shell: never typed into, on a
		// fleet with worker tabs or without.
		return paneLost
	case len(tabs) == 0 && !s.inAnyWorkerTab(pane):
		return paneInPlace
	default:
		return paneKept
	}
}

// checkSilentPane calls out a live pane whose wrapper never reported
// starting.
//
// A pane outlives the command it was given: when that command exits — a
// worker command that is not on PATH, an argv the CLI rejects — zellij
// leaves the pane sitting there with the error on screen, and every other
// signal the scheduler has says the run is fine. The wrapper's own
// worker.started is the difference, so its absence long after the spawn is
// the one place this shows up.
func (s *Scheduler) checkSilentPane(run model.RunState, report *TickReport) {
	grace := s.Config.Guardrails.SilentPaneSeconds
	if grace <= 0 || run.WorkerStarted || run.StartedAt == "" {
		return
	}
	started, ok := events.ParseTS(run.StartedAt)
	if !ok {
		return
	}
	silentFor := totalSeconds(s.Clock(), started)
	if silentFor < grace {
		return
	}
	paneID := ""
	if run.PaneID != nil {
		paneID = *run.PaneID
	}
	report.Errors = append(report.Errors, fmt.Sprintf(
		"%s: pane %s has been up for %ds without the worker reporting started — look at the pane; "+
			"its command probably failed to run",
		run.RunID, paneID, int64(silentFor)))
}

// workerTabElsewhereKept is the report for a run whose pane sits in a worker tab that
// is not one of this fleet's worker tabs while its worker has not reported exiting; the
// spelling is pinned by a test.
const workerTabElsewhereKept = "%s: pane %s is in worker tab %q, which is not one of this fleet's worker tabs; " +
	"not marked lost while its agent may still be running — move it into one of this " +
	"fleet's worker tabs, or close it once its agent has exited"

// nonWorkerTabKept is the report for a run whose pane sits in a tab that is no
// fleet's worker tab while its worker has not reported exiting; the spelling is
// pinned by a test.
const nonWorkerTabKept = "%s: pane %s is in tab %q, which is no fleet's worker tab; " +
	"not marked lost while its agent may still be running — move it back to this " +
	"fleet's worker tab, or close it once its agent has exited"

// inAnyWorkerTab reports whether pane sits in a tab NAMED as a worker tab of any fleet,
// this one's included (a duplicate tab name, a second herdr workspace with the same
// label), attention markers ignored (naming.WorkerTabDomain).
func (s *Scheduler) inAnyWorkerTab(pane multiplexer.PaneInfo) bool {
	return naming.WorkerTabDomain(pane.TabName, s.Config.Zellij.SlavesTabSuffix, s.markers().Known()) != ""
}

// keptOutsideWorkerTabs reports whether this tick's reconcile kept runID's run (paneKept)
// with its pane outside this fleet's worker tabs; nothing is typed into such a pane.
func (s *Scheduler) keptOutsideWorkerTabs(runID string) bool {
	_, ok := s.keptThisTick[runID]
	return ok
}

// unprovenWorkspaceRefusal is the report for an orphan pane that adoption
// refused because its workspace is not proven the fleet's own; the spelling
// is pinned by a test.
const unprovenWorkspaceRefusal = "%s: pane %s is in workspace %q (id %s), " +
	"which no scheduler on this board created; not adopted"

// refusedAdoption keys Scheduler.refusedAdoptions.
type refusedAdoption struct {
	pane  string
	group multiplexer.GroupID
}

// adoptOrphans claims back panes in this fleet's own worker tabs (in its own
// group) that no live run points at.
//
// This is the other half of recovery: journals survive a dead scheduler,
// but so do its panes, and the two have to be re-married. A pane's title
// carries the bead id precisely so this can work with nothing else.
// An orphan refused because its workspace is unproven is reported once per
// Scheduler (see reportRefusal), not on every tick.
func (s *Scheduler) adoptOrphans(
	full model.Board, snapshot multiplexer.Snapshot, tabs []multiplexer.TabInfo, owns string, proven bool,
	report *TickReport,
) error {
	for _, tab := range tabs {
		for _, pane := range snapshot.PanesInTab(tab.TabID) {
			beadID, err := s.adoptable(pane, full, snapshot, owns, report)
			if err != nil {
				return err
			}
			if beadID == "" {
				continue
			}
			if !proven {
				s.reportRefusal(beadID, pane, report)
				continue
			}
			run, ok := full.Runs[beadID]
			var existing *model.RunState
			if ok {
				existing = &run
			}
			if err := s.adopt(beadID, pane, existing, owns, report); err != nil {
				return err
			}
		}
	}
	return nil
}

// reportRefusal reports an unproven-workspace refusal of pane unless a
// successful tick of this Scheduler, or the current tick, already reported
// it in that workspace. Tick commits the current tick's refusals only when
// it succeeds, so one that fails reports them again next time.
func (s *Scheduler) reportRefusal(beadID string, pane multiplexer.PaneInfo, report *TickReport) {
	key := refusedAdoption{pane: pane.PaneID, group: pane.Group}
	if _, seen := s.refusedAdoptions[key]; seen {
		return
	}
	if _, seen := s.refusedThisTick[key]; seen {
		return
	}
	if s.refusedThisTick == nil {
		s.refusedThisTick = map[refusedAdoption]struct{}{}
	}
	s.refusedThisTick[key] = struct{}{}
	// On herdr the home tab base IS the workspace label (findGroup looks the
	// workspace up by it), so it names the workspace here, not a tab.
	workspaceLabel := report.HomeTab
	report.Errors = append(report.Errors, fmt.Sprintf(unprovenWorkspaceRefusal,
		beadID, pane.PaneID, workspaceLabel, pane.Group))
}

// adoptable is the bead this orphan pane should be re-attached to, or ""
// to skip it.
//
// Every guard reads the FULL board rather than this fleet's narrowed one: a
// pane belonging to another fleet's live run must never look like an
// orphan.
//
// naming.BeadIDFromTitle returns a Go ERROR only for an uncompilable
// configured pattern. A non-nil error here propagates: it is NOT "no bead id
// found" (that is "", nil — skip the pane), it is a misconfigured scheduler
// the caller must see.
func (s *Scheduler) adoptable(
	pane multiplexer.PaneInfo, full model.Board, snapshot multiplexer.Snapshot, owns string, report *TickReport,
) (string, error) {
	// The console and the primary checkout's main-sync pane (active, or
	// kept open after a failure) are never runs, though "main-sync" matches
	// the default bead-id pattern.
	if title := strings.TrimSpace(pane.Title); title == ConsolePaneName || title == MainSyncPaneName {
		return "", nil
	}
	if ms := full.MainSync; ms != nil && ms.Active && ms.PaneID == pane.PaneID {
		return "", nil
	}
	for _, run := range full.Active() {
		if run.PaneID != nil && *run.PaneID == pane.PaneID {
			// Some live run already points at it, so it is never adopted.
			// When that run is another fleet's, this pane is that fleet's
			// live agent sitting in our tab: report it, as the later
			// foreign-run branch does. Our own or an unattributed run is
			// skipped silently.
			if owns != "" && run.Attributed() && !run.OwnedBy(owns) {
				report.ForeignPanes = append(report.ForeignPanes, foreignPaneSummary(pane, run))
			}
			return "", nil
		}
	}
	beadID, err := naming.BeadIDFromTitle(pane.Title, s.Config.Selection.BeadIDPattern)
	if err != nil {
		return "", err
	}
	if beadID == "" {
		return "", nil
	}
	if selection.IsMoleculeID(beadID) || slices.Contains(full.IgnoredBeads, beadID) {
		// A pane whose title names a molecule step is a workflow's own
		// pane, not a run of ours. Adopting it would make the scheduler
		// the owner of a step whose siblings someone else is executing.
		return "", nil
	}
	run, ok := full.Runs[beadID]
	if !ok {
		if s.paneRetiredByHandoff(beadID, pane.PaneID) {
			// A pane a usage-throttle handoff retired, still waiting for
			// its wrapper to exit; the run was retired by a handoff, not orphaned.
			return "", nil
		}
		return beadID, nil
	}
	if !run.Active() {
		// Reaped, archived or released; the pane is a leftover, not a run.
		return "", nil
	}
	if owns != "" && run.Attributed() && !run.OwnedBy(owns) {
		// Another fleet's LIVE run; its own scheduler revives it. Refusing
		// to adopt was always right; refusing SILENTLY is what let two
		// live agents share one worktree indefinitely with nothing in
		// either fleet's report saying so.
		report.ForeignPanes = append(report.ForeignPanes, foreignPaneSummary(pane, run))
		return "", nil
	}
	runPaneID := ""
	if run.PaneID != nil {
		runPaneID = *run.PaneID
	}
	if _, found := snapshot.Pane(runPaneID); found {
		// The run already has a live pane; this is a duplicate title.
		// Adopting it would repoint the run and orphan the original,
		// which the next tick would adopt back — a permanent flip-flop.
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: pane %s duplicates live pane %s; close one of them", beadID, pane.PaneID, runPaneID))
		return "", nil
	}
	return beadID, nil
}

// adopt re-marries a bead to the pane whose title names it.
func (s *Scheduler) adopt(
	beadID string, pane multiplexer.PaneInfo, run *model.RunState, owns string, report *TickReport,
) error {
	if run == nil {
		claimed := map[string]any{"bead": beadID, "title": titleOf(pane.Title), "domain": owns}
		// An adopted pane was not selected by any drain: no focus attribution.
		maps.Copy(claimed,
			s.claimTelemetry(beadID, beadID, ""))
		if _, err := s.Store.Record(beadID, events.RunClaimed, claimed, events.ActorScheduler); err != nil {
			return err
		}
		report.Add("adopted-unknown", beadID, "no journal existed; created one")
	}
	if _, err := s.Store.Record(beadID, events.RunAdopted, map[string]any{
		"pane_id": pane.PaneID, "tab_id": multiplexer.TabIDJournalValue(pane.TabID), "source": "orphan pane",
	}, events.ActorScheduler); err != nil {
		return err
	}
	if owns != "" && run != nil && !run.Attributed() {
		if _, err := s.Store.Record(beadID, events.RunAttributed, map[string]any{
			"domain": owns, "source": "orphan pane",
		}, events.ActorScheduler); err != nil {
			return err
		}
	}
	report.Add("adopted", beadID, fmt.Sprintf("re-attached to pane %s", pane.PaneID))
	return nil
}
