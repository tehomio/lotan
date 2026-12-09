// Which fleet a tick serves, and the multiplexer containers it owns: reading
// the board fresh for each phase, deriving (or being told) the home pane and
// tab, and the slaves tab's own lifecycle — found, or created with its
// console pane.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/naming"
)

// boards re-reads the journals: (the whole board, the part this fleet
// owns).
//
// Read fresh for every phase rather than mutated in place, because each
// phase writes events the later ones have to see — every phase method in
// this package's sibling files calls this again rather than reusing a
// board an earlier phase returned.
func (s *Scheduler) boards(fleet Fleet) (model.Board, model.Board, error) {
	full, err := s.Store.LoadBoard()
	if err != nil {
		return model.Board{}, model.Board{}, err
	}
	return full, full.ForDomain(fleet.Owns), nil
}

// anchor is (home pane, home tab base) — from the caller, or from the
// environment.
//
// The whole of what a FleetContext replaces. Without one this is the
// original chain, refusals included: a pane id that names nothing in this
// session, or that names a pane sitting in a slaves tab, is a
// misconfigured scheduler and homeTabBase still says so. With one, there is
// nothing to derive and nothing to refuse — the caller named the tab, and a
// home pane it does not have is nil rather than a fault.
func (s *Scheduler) anchor(snapshot multiplexer.Snapshot, context *FleetContext) (*string, string, error) {
	if context != nil {
		return context.HomePaneID, context.TabBase, nil
	}
	homePaneID, err := s.Mux.HomePaneID()
	if err != nil {
		return nil, "", err
	}
	base, err := s.homeTabBase(snapshot, homePaneID)
	if err != nil {
		return nil, "", err
	}
	return &homePaneID, base, nil
}

// fleet is the one fleet every tick runs as — see Fleet. The tab base is
// accepted and ignored: tabs still exist, they just name no domain.
func (s *Scheduler) fleet(_ string) Fleet {
	return Fleet{Selects: "", Owns: "", MaxPriority: nil}
}

// OwningDomain is the domain a run is attributed to: always empty. The single
// fleet owns every run on the board and stamps none, whatever tab base the
// caller judges from and whatever the configuration says. The parameters stay
// so callers that still pass them compile.
func OwningDomain(_ config.Config, _ string) string {
	return ""
}

// ownSlavesTabRefusal is the refusal for a scheduler started inside one of
// its own worker tabs. %q: the tab name is free text, so it renders as one
// escaped token that cannot leave its line.
const ownSlavesTabRefusal = "the scheduler is running inside its own slaves tab (%q); start it from the home tab instead"

// homePaneNotInSessionRefusal is the refusal for a home pane the bound
// session's snapshot does not have. %q: the id can come from the environment
// (HERDR_PANE_ID), so it renders as one escaped token that cannot leave its
// line.
const homePaneNotInSessionRefusal = "home pane %q is not in this multiplexer session — run the scheduler from the pane it should live in"

// HomePane is the snapshot's record of the scheduler's home pane, refusing a
// pane this session does not have. It is THE membership rule: HomeTabBase and
// attach's home-pane check both call it, so they refuse with the same message
// and kind.
func HomePane(snapshot multiplexer.Snapshot, homePaneID string) (multiplexer.PaneInfo, error) {
	pane, ok := snapshot.Pane(homePaneID)
	if !ok {
		return multiplexer.PaneInfo{}, errs.Schedulerf(homePaneNotInSessionRefusal, homePaneID)
	}
	return pane, nil
}

// HomeTabBase is the scrubbed name of the tab the scheduler's home pane
// sits in — refusing a pane this session does not have, or one that turns
// out to be the scheduler's own slaves tab. The membership refusal is
// HomePane's.
func HomeTabBase(cfg config.Config, snapshot multiplexer.Snapshot, homePaneID string) (string, error) {
	pane, err := HomePane(snapshot, homePaneID)
	if err != nil {
		return "", err
	}
	base := naming.StripMarkers(pane.HomeName, MarkersOf(cfg).Known())
	// strings.HasSuffix(base, "") is true for every base — so an operator who configures an
	// EMPTY slaves_tab_suffix makes every home tab read as this
	// scheduler's own slaves tab, and every tick refuses to start. This does
	// not special-case an empty suffix to avoid it.
	if strings.HasSuffix(base, cfg.Zellij.SlavesTabSuffix) {
		return "", errs.Schedulerf(ownSlavesTabRefusal, base)
	}
	// A grouped backend (herdr) names its worker tabs "<slaves>-N", and its
	// home name is the workspace label, so the suffix check above cannot see
	// them: judge the pane's own tab name too. pane.Group != "" stands for
	// "grouped backend", which keeps this signature unchanged; zellij panes
	// have no group, so zellij is unaffected.
	if pane.Group != "" {
		known := MarkersOf(cfg).Known()
		if _, ok := workerTabNumber(pane.TabName, naming.SlavesTabName(base, cfg.Zellij.SlavesTabSuffix), known); ok {
			return "", errs.Schedulerf(ownSlavesTabRefusal, naming.StripMarkers(pane.TabName, known))
		}
	}
	return base, nil
}

// homeTabBase delegates to HomeTabBase so context-less ticks and command
// callers derive the same tab base and receive byte-identical refusals.
func (s *Scheduler) homeTabBase(snapshot multiplexer.Snapshot, homePaneID string) (string, error) {
	return HomeTabBase(s.Config, snapshot, homePaneID)
}

// matchTab finds the tab whose scrubbed name matches slavesName's, ignoring
// every known attention marker on both sides.
func (s *Scheduler) matchTab(snapshot multiplexer.Snapshot, slavesName string) (multiplexer.TabInfo, bool) {
	known := s.markers().Known()
	target := naming.StripMarkers(slavesName, known)
	for _, tab := range snapshot.Tabs {
		if naming.StripMarkers(tab.Name, known) == target {
			return tab, true
		}
	}
	return multiplexer.TabInfo{}, false
}

// findSlavesTab is matchTab narrowed to the id alone, "" when there is no
// match. Production no
// longer calls it (the worker-tab placer, workertabs.go, replaced it); core_test
// still pins it.
func (s *Scheduler) findSlavesTab(snapshot multiplexer.Snapshot, slavesName string) multiplexer.TabID {
	tab, ok := s.matchTab(snapshot, slavesName)
	if !ok {
		return ""
	}
	return tab.TabID
}

// ensureSlavesTab creates the slaves tab if it is missing, with its
// permanent console pane, and journals a NOTE naming it.
func (s *Scheduler) ensureSlavesTab(slavesTabID multiplexer.TabID, slavesName string, report *TickReport) (multiplexer.TabID, error) {
	if slavesTabID != "" {
		return slavesTabID, nil
	}
	tabID, err := s.Mux.NewTab("", slavesName, s.Config.RepoRoot)
	if err != nil {
		return "", err
	}
	report.Add("tab-created", "", slavesName)
	snapshot, err := s.Mux.Snapshot()
	if err != nil {
		return "", err
	}
	for _, pane := range snapshot.PanesInTab(tabID) {
		if err := s.Mux.RenamePane(pane.PaneID, ConsolePaneName); err != nil {
			return "", err
		}
	}
	// %q, as in homeTabBase: one escaped token. This message is
	// JOURNALLED (a durable run.note payload), so the spelling is pinned
	// by a test.
	if _, err := s.Store.Record(config.SchedulerRunID, events.Note, map[string]any{
		"message": fmt.Sprintf("created tab %q (id %s)", slavesName, tabID),
	}, events.ActorScheduler); err != nil {
		return "", err
	}
	return tabID, nil
}
