package scheduler

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
)

// A run parked this tick has its pane culled before briefStalePanes reads
// the (pre-cull) board; it must not be briefed into the closed pane, while
// a stale non-parked run in the same tick still is.
func TestParkedStaleRunIsCulledNotBriefed(t *testing.T) {
	parks := map[string]func(w *world){
		"exhausted": parkExhaust,
		"blocked": func(w *world) {
			w.record("tevel-a1", events.RunBlocked, map[string]any{"reason": "needs a human"}, events.ActorWorker)
		},
	}
	for name, park := range parks {
		t.Run(name, func(t *testing.T) { parkedStaleRunIsCulledNotBriefed(t, park) })
	}
}

func parkedStaleRunIsCulledNotBriefed(t *testing.T, park func(w *world)) {
	t.Helper()
	w := newWorld(t)
	w.ready([]beads.Record{agenticBead("tevel-a1", "one"), agenticBead("tevel-b2", "two")}...)
	w.tick()
	w.Beads.ReadyBeads = nil
	var parkedPane, livePane string
	for _, p := range w.workerPanes(worldSlavesTab) {
		if strings.HasPrefix(p.Title, "tevel-a1") {
			parkedPane = p.PaneID
		} else {
			livePane = p.PaneID
		}
	}
	if parkedPane == "" || livePane == "" {
		t.Fatalf("panes: %v", w.paneTitles(worldSlavesTab))
	}
	w.record("tevel-a1", events.WorkerStarted,
		map[string]any{"pid": 4242, "spawn": w.run("tevel-a1").SpawnToken}, events.ActorWorker)
	w.registerWrapper(4242, parkedPane)
	w.record("tevel-b2", events.WorkerStarted,
		map[string]any{"pid": 4343, "spawn": w.run("tevel-b2").SpawnToken}, events.ActorWorker)
	w.registerWrapper(4343, livePane)
	park(w)
	w.S.SourceFingerprint = "src-v2"

	w.tick()

	if _, still := w.Zellij.Pane(parkedPane); still {
		t.Error("the parked run's pane is still open")
	}
	briefed := map[string]bool{}
	for _, wr := range w.Zellij.Written {
		briefed[wr[0]] = true
	}
	if briefed[parkedPane] {
		t.Errorf("parked pane was briefed: %v", w.Zellij.Written)
	}
	if n := countEvents(w.journal("tevel-a1"), events.RunBriefed); n != 0 {
		t.Errorf("parked run has %d briefed records, want 0", n)
	}
	if !briefed[livePane] {
		t.Errorf("non-parked stale run was not briefed: %v", w.Zellij.Written)
	}
	if n := countEvents(w.journal("tevel-b2"), events.RunBriefed); n != 1 {
		t.Errorf("live run briefed records = %d, want 1", n)
	}
}
