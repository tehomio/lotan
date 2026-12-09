// Phase 12: the titles describe the world after everything else has run —
// one rename per pane whose desired title has drifted, and one per tab
// whose attention markers have.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/naming"
)

// retitle renames the panes, the home (zellij tab or herdr workspace) and
// every worker tab whose names no longer describe the board.
//
// Diff-then-rename throughout: a rename is a multiplexer round trip, and the
// overwhelming majority of ticks change no title at all.
//
// The home (the zellij tab or the herdr workspace) is retitled only when this
// fleet HAS a home pane in the session — a fleet a conductor serves headlessly
// has none, and only its worker tabs exist to be named.
func (s *Scheduler) retitle(
	board model.Board, snapshot multiplexer.Snapshot, homeBase, slavesName string,
	group multiplexer.GroupID, homePaneID *string, report *TickReport,
) error {
	markers := s.markers()
	for _, run := range board.Active() {
		if run.PaneID == nil {
			continue
		}
		pane, found := snapshot.Pane(*run.PaneID)
		if !found {
			continue
		}
		desired := naming.RenderPaneTitle(run, markers, s.Config.Zellij.TitleMaxLength)
		if desired != pane.Title {
			if err := s.Mux.RenamePane(pane.PaneID, desired); err != nil {
				return err
			}
			report.Add("retitled", run.RunID, desired)
		}
	}

	active := markers.Active(naming.ActiveFlags{
		Exhausted:  board.Exhausted(),
		Blocked:    board.Blocked(),
		NeedsInput: board.NeedsInput(),
		Stalled:    board.Stalled(),
	})
	names := naming.TabNamesFor(homeBase, s.Config.Zellij.SlavesTabSuffix, active, markers)

	// A nil home pane id means no home pane, so no home tab to rename. Looking the id up is what
	// decides it — a fleet whose home pane has since vanished from the
	// session is the same case as one that never had one.
	if homePaneID != nil {
		// The found-check stays on the caller's side: the zellij adapter's
		// RenameHome errors on an unknown pane, the Fake's no-ops
		// (tevel-mmt3jw.15, option a).
		if homePane, found := snapshot.Pane(*homePaneID); found && homePane.HomeName != names.Home {
			if err := s.Mux.RenameHome(homePane.PaneID, names.Home); err != nil {
				return err
			}
			report.Add("retitled-tab", "", names.Home)
		}
	}
	known := markers.Known()
	single := s.Mux.Layout().WorkersPerTab == 0
	for _, tab := range s.workerTabs(snapshot, group, slavesName) {
		desired := names.Slaves
		if !single {
			// ok is always true: workerTabs only returns tabs that parse.
			n, _ := workerTabNumber(tab.Name, slavesName, known)
			desired = naming.DecorateTab(workerTabName(slavesName, n), active, known)
		}
		if tab.Name != desired {
			if err := s.Mux.RenameTab(tab.TabID, desired); err != nil {
				return err
			}
			report.Add("retitled-tab", "", desired)
		}
	}
	return nil
}
