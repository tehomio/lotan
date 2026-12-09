package scheduler

import (
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
)

// paneRefusal is the one statement of closeRunPane's refusal rule, which handoffPaneKept reads too.
func TestPaneRefusal(t *testing.T) {
	own := []multiplexer.TabInfo{{TabID: "1"}}
	worker := multiplexer.PaneInfo{PaneID: "p", TabID: "1", TabName: "Agentic-slaves", IsWorkerCandidate: true}
	elsewhere := multiplexer.PaneInfo{PaneID: "p", TabID: "9", TabName: "Elsewhere", IsWorkerCandidate: true}
	nonCandidate := multiplexer.PaneInfo{PaneID: "p", TabID: "1", TabName: "Agentic-slaves"}
	home, other, empty := "p", "q", ""
	for name, tc := range map[string]struct {
		pane     *string
		panes    []multiplexer.PaneInfo
		tabs     []multiplexer.TabInfo
		home     *string
		wantKind string
		wantTab  string
	}{
		"no pane":                       {pane: nil, panes: []multiplexer.PaneInfo{worker}, tabs: own},
		"pane absent from the snapshot": {pane: &home, tabs: own},
		"own worker pane":               {pane: &home, panes: []multiplexer.PaneInfo{worker}, tabs: own, home: &other, wantTab: "Agentic-slaves"},
		"home pane":                     {pane: &home, panes: []multiplexer.PaneInfo{worker}, tabs: own, home: &home, wantKind: StuckKindHomePane, wantTab: "Agentic-slaves"},
		"home pane absent":              {pane: &home, tabs: own, home: &home, wantKind: StuckKindHomePane},
		"home pane outside the tabs":    {pane: &home, panes: []multiplexer.PaneInfo{elsewhere}, tabs: own, home: &home, wantKind: StuckKindHomePane, wantTab: "Elsewhere"},
		"empty pane id":                 {pane: &empty, panes: []multiplexer.PaneInfo{worker}, tabs: own, home: &empty},
		"outside the worker tabs":       {pane: &home, panes: []multiplexer.PaneInfo{elsewhere}, tabs: own, wantKind: StuckKindNotWorkerPane, wantTab: "Elsewhere"},
		"non-candidate in a worker tab": {pane: &home, panes: []multiplexer.PaneInfo{nonCandidate}, tabs: own, wantKind: StuckKindNotWorkerPane, wantTab: "Agentic-slaves"},
		"fleet with no worker tabs":     {pane: &home, panes: []multiplexer.PaneInfo{worker}, wantKind: StuckKindNotWorkerPane, wantTab: "Agentic-slaves"},
	} {
		t.Run(name, func(t *testing.T) {
			run := model.RunState{RunID: "r", PaneID: tc.pane}
			pane, kind := paneRefusal(run, multiplexer.Snapshot{Panes: tc.panes}, tc.tabs, tc.home)
			if kind != tc.wantKind || pane.TabName != tc.wantTab {
				t.Errorf("paneRefusal = (%+v, %q), want tab %q kind %q", pane, kind, tc.wantTab, tc.wantKind)
			}
		})
	}
}

// presentPaneVerdict is reconcile's loss rule for a present pane, which forceHandoff reads to skip
// listing a pane this tick's reconcile loses.
func TestPresentPaneVerdict(t *testing.T) {
	w := newWorld(t)
	own := []multiplexer.TabInfo{{TabID: "1"}}
	exit := int64(0)
	live, exited := model.RunState{RunID: "r"}, model.RunState{RunID: "r", ExitCode: &exit}
	inOwn := multiplexer.PaneInfo{PaneID: "p", TabID: "1", TabName: "Agentic-slaves"}
	elsewhere := multiplexer.PaneInfo{PaneID: "p", TabID: "9", TabName: "Elsewhere"}
	ownNamedElsewhere := multiplexer.PaneInfo{PaneID: "p", TabID: "7", TabName: "Agentic" + w.S.Config.Zellij.SlavesTabSuffix}
	otherFleet := multiplexer.PaneInfo{PaneID: "p", TabID: "8", TabName: "Rust" + w.S.Config.Zellij.SlavesTabSuffix}
	for name, tc := range map[string]struct {
		run  model.RunState
		pane multiplexer.PaneInfo
		tabs []multiplexer.TabInfo
		want paneVerdict
	}{
		"in an own worker tab":                        {live, inOwn, own, paneInPlace},
		"fleet with no worker tabs":                   {live, elsewhere, nil, paneInPlace},
		"outside every worker tab, live":              {live, elsewhere, own, paneKept},
		"outside every worker tab, exited":            {exited, elsewhere, own, paneLost},
		"another fleet's worker tab, live":            {live, otherFleet, own, paneKept},
		"another fleet's worker tab, exited":          {exited, otherFleet, own, paneLost},
		"another fleet's worker tab, no tabs":         {live, otherFleet, nil, paneKept},
		"another fleet's worker tab, no tabs, exited": {exited, otherFleet, nil, paneLost},
		"own-named worker tab not in tabs":            {live, ownNamedElsewhere, own, paneKept},
		"own-named worker tab not in tabs, exited":    {exited, ownNamedElsewhere, own, paneLost},
		"outside every worker tab, no tabs, exited":   {exited, elsewhere, nil, paneLost},
	} {
		t.Run(name, func(t *testing.T) {
			if got := w.S.presentPaneVerdict(tc.run, tc.pane, tc.tabs); got != tc.want {
				t.Errorf("presentPaneVerdict = %d, want %d", got, tc.want)
			}
		})
	}
}

// The home pane outside every worker tab follows reconcile's rule like any pane: while its worker
// may still be running the run is kept, so forceHandoff lists it (home-pane) and hands nothing
// back; once its worker reports exiting, this tick's reconcile marks the run lost, so forceHandoff
// neither lists it nor hands the bead back.
func TestForcedHandoffOnAHomePaneOutsideTheWorkerTabs(t *testing.T) {
	for name, tc := range map[string]struct {
		exited    bool
		wantStuck int
	}{
		"live worker":   {false, 1},
		"exited worker": {true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			w, led, pane := throttledWorld(t)
			p, _ := w.Zellij.Pane(pane)
			tabs := tabSet(muxTab(p.TabID))
			w.Zellij.PutPane(moveOutsideWorkerTabs(t, p))
			if tc.exited {
				w.record(headlessBead, events.WorkerFinished,
					map[string]any{"exit_code": 0, "spawn": w.run(headlessBead).SpawnToken}, events.ActorWorker)
			}
			snap, _ := w.S.Mux.Snapshot()
			run := w.run(headlessBead)
			home := pane
			report := TickReport{}
			pass := &throttlePass{orders: &ThrottleOrders{Level: "halted", Pct: 97}, snapshot: snap, tabs: tabs,
				report: &report, homePaneID: &home, owned: map[string]model.RunState{headlessBead: run}}
			if err := w.S.forceHandoff(pass, run, "grace elapsed", true); err != nil {
				t.Fatalf("forceHandoff: %v", err)
			}
			if len(report.StuckHandoffs) != tc.wantStuck ||
				(tc.wantStuck == 1 && report.StuckHandoffs[0]["kind"] != StuckKindHomePane) {
				t.Errorf("stuck = %v, want %d home-pane entries", report.StuckHandoffs, tc.wantStuck)
			}
			if len(report.Errors) != 0 || len(report.Actions) != 0 {
				t.Errorf("errors=%v actions=%v, want none", report.Errors, report.Actions)
			}
			if len(w.Beads.Released) != 0 || len(led.forced) != 0 {
				t.Errorf("released=%v forced=%v, want none", w.Beads.Released, led.forced)
			}
			if _, ok := w.Zellij.Pane(pane); !ok {
				t.Error("home pane closed")
			}
		})
	}
}
