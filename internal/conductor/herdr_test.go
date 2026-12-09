package conductor

import (
	"path/filepath"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/scheduler"
)

// TestConductorServesAHerdrFleetHeadless: one rotation over a headless grouped
// multiplexer with no home pane creates the workspace and its first worker
// tab lazily, spawns exactly one worker there, and never focuses anything.
func TestConductorServesAHerdrFleetHeadless(t *testing.T) {
	mf := multiplexer.NewFake()
	mf.Shape = multiplexer.Layout{Grouped: true, WorkersPerTab: 2, TabsCloseWithLastWorker: true, TypesLaunchIntoShell: true}
	mf.RemovePane("g1:p1")

	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	w := buildWorld(t, cfg, worldMux(mf))
	registerTestFleet(t, cfg, nil, "serve")
	cycleReady(t, &cfg, w, []beads.Record{cycleBead("tevel-r1")}...)

	w.rec.reports = nil
	if _, err := RotateOnce(w.config, w.store, w.seams, false, false); err != nil {
		t.Fatalf("RotateOnce: %v", err)
	}

	group, ok := mf.GroupNamed(testTab)
	if !ok {
		t.Fatalf("no workspace named %s; groups = %+v", testTab, mf.Groups)
	}
	var tab multiplexer.TabInfo
	found := false
	for _, tb := range mf.Tabs {
		if tb.Group == group.Group && tb.Name == testTab+"-slaves-1" {
			tab, found = tb, true
		}
	}
	if !found {
		t.Fatalf("no tab %s-slaves-1 in group %v; tabs = %+v", testTab, group.Group, mf.Tabs)
	}
	if len(mf.Spawns) != 1 {
		t.Fatalf("spawns = %d, want 1: %+v", len(mf.Spawns), mf.Spawns)
	}
	if mf.Spawns[0].TabID != tab.TabID {
		t.Errorf("spawn tab = %v, want %v", mf.Spawns[0].TabID, tab.TabID)
	}

	var rust *scheduler.TickReport
	for i := range w.rec.reports {
		if fleetLabel(w.rec.reports[i]) == testFleet {
			rust = &w.rec.reports[i]
		}
	}
	if rust == nil {
		t.Fatalf("no %s tick report; reports = %+v", testFleet, w.rec.reports)
	}
	created := false
	for _, a := range rust.Actions {
		if a.Kind == "workspace-created" {
			created = true
		}
	}
	if !created {
		t.Errorf("report has no workspace-created action: %+v", rust.Actions)
	}
	if len(mf.FocusCalls) != 0 {
		t.Errorf("FocusCalls = %v, want none", mf.FocusCalls)
	}
}
