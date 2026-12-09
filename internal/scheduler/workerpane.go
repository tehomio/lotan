// The one definition of a worker pane: the only kind of pane the scheduler
// signals or closes on a run's behalf.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/naming"
)

// IsWorkerPane reports whether pane is a worker pane: a worker candidate in
// ANY fleet's worker tab (the single "<base><suffix>" tab, or a numbered
// "<base><suffix>-N" tab), attention markers ignored. It is the name-only check
// the operator commands (`shachar release`, `shachar brief`, via cmd/shachar
// workerPaneIn) use; the scheduler's own automatic cleanup uses the narrower
// isOwnWorkerPane.
func IsWorkerPane(cfg config.Config, pane multiplexer.PaneInfo) bool {
	return pane.IsWorkerCandidate &&
		naming.WorkerTabDomain(pane.TabName, cfg.Zellij.SlavesTabSuffix, MarkersOf(cfg).Known()) != ""
}

// isOwnWorkerPane reports whether pane is a worker pane in THIS fleet: a worker
// candidate in one of tabs, the fleet's own worker tabs (Scheduler.workerTabs —
// the set reconcilePanes judges loss against). An empty tabs never matches.
func isOwnWorkerPane(tabs []multiplexer.TabInfo, pane multiplexer.PaneInfo) bool {
	return pane.IsWorkerCandidate && inWorkerTab(tabs, pane.TabID)
}
