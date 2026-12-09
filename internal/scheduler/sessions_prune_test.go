package scheduler

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

func pruneTID(t *testing.T, hex string) trace.TraceID {
	t.Helper()
	tid, err := trace.TraceIDFromHex(hex)
	if err != nil {
		t.Fatal(err)
	}
	return tid
}

func pruneBoard(runs map[string]model.Lifecycle) model.Board {
	b := model.Board{Runs: map[string]model.RunState{}}
	for id, lc := range runs {
		b.Runs[id] = model.RunState{RunID: id, Lifecycle: lc}
	}
	return b
}

// P1: only runs absent from the full board lose their entries.
func TestPruneSessionMapsDropsRunsGoneFromTheBoard(t *testing.T) {
	tidT := pruneTID(t, "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	tidU := pruneTID(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	s := &Scheduler{
		watermarks: map[string]sessionWatermark{"a": {seq: 5}, "b": {seq: 7}},
		finished:   map[string]trace.TraceID{"b": tidT, "c": tidU},
	}
	s.pruneSessionMaps(pruneBoard(map[string]model.Lifecycle{"a": model.LifecycleRunning, "c": model.LifecycleReaped}))
	if want := map[string]sessionWatermark{"a": {seq: 5}}; !reflect.DeepEqual(s.watermarks, want) {
		t.Errorf("watermarks = %v, want %v", s.watermarks, want)
	}
	if want := map[string]trace.TraceID{"c": tidU}; !reflect.DeepEqual(s.finished, want) {
		t.Errorf("finished = %v, want %v", s.finished, want)
	}
}

// P4: a zero-value Scheduler is safe.
func TestPruneSessionMapsOnZeroSchedulerLeavesNonNilMaps(t *testing.T) {
	s := &Scheduler{}
	s.pruneSessionMaps(model.Board{})
	if s.watermarks == nil || s.finished == nil {
		t.Errorf("maps = %v / %v, want both non-nil", s.watermarks, s.finished)
	}
}

// P2/P3 through a real board: a bead-closed run awaiting reap, and a run of
// another domain than the owned board, both keep their watermarks.
func TestPruneSessionMapsKeepsOtherDomainAndClosedRunsOnARealBoard(t *testing.T) {
	telemetrytest.Install(t)
	w := newWorld(t, worldHeadless())
	agentic := &FleetContext{Domain: worldDomain, TabBase: headlessTabBase}
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	w.tickAs(agentic, nil)
	w.ready([]beads.Record{infraBead("tevel-i1")}...)
	w.tickAs(headlessContext(), nil)
	w.Beads.ReadyBeads = nil
	w.S.watermarks["tevel-a1"] = sessionWatermark{seq: 3}
	w.S.watermarks["tevel-i1"] = sessionWatermark{seq: 4}

	full, owned, err := w.S.boards(Fleet{Owns: worldDomain})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := owned.Runs["tevel-i1"]; ok {
		t.Fatalf("setup: infra run is on the agentic owned board")
	}
	w.S.pruneSessionMaps(full)
	if w.S.watermarks["tevel-i1"].seq != 4 || w.S.watermarks["tevel-a1"].seq != 3 {
		t.Errorf("watermarks = %v, want both runs kept", w.S.watermarks)
	}
}

// P5: a run archived by hand between ticks loses its entries on the next tick.
func TestTickPrunesSessionMapsOfAnArchivedRun(t *testing.T) {
	telemetrytest.Install(t)
	w := newWorld(t, worldHeadless())
	ctx := &FleetContext{Domain: worldDomain, TabBase: headlessTabBase}
	w.ready([]beads.Record{agenticBead("tevel-a1", "one"), agenticBead("tevel-a2", "two")}...)
	w.tickAs(ctx, nil)
	w.Beads.ReadyBeads = nil
	w.tickAs(ctx, nil)
	for _, id := range []string{"tevel-a1", "tevel-a2"} {
		if _, ok := w.S.watermarks[id]; !ok {
			t.Fatalf("no watermark for %s after ticks: %v", id, w.S.watermarks)
		}
	}
	// a1 is also a parked session that is then archived.
	w.S.finished["tevel-a1"] = tickTelClaimTrace(t, w, "tevel-a1")

	// `shachar release` closes the pane and removes the run directory; a live
	// pane would make the tick write an event that recreates the directory.
	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-a1").PaneID))
	if err := os.RemoveAll(filepath.Dir(w.Store.JournalPath("tevel-a1"))); err != nil {
		t.Fatal(err)
	}
	w.tickAs(ctx, nil)

	if _, ok := w.S.watermarks["tevel-a1"]; ok {
		t.Errorf("archived run kept its watermark: %v", w.S.watermarks)
	}
	if _, ok := w.S.finished["tevel-a1"]; ok {
		t.Errorf("archived run kept its parked-session entry: %v", w.S.finished)
	}
	if _, ok := w.S.watermarks["tevel-a2"]; !ok {
		t.Errorf("run still on the board lost its watermark: %v", w.S.watermarks)
	}
}

// P6: one Scheduler ticked alternately for two domains never re-emits a stage
// span of the other domain's run.
func TestTickAcrossDomainsDoesNotReEmitStageSpans(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t, worldHeadless())
	agentic := &FleetContext{Domain: worldDomain, TabBase: headlessTabBase}
	infra := headlessContext()
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	w.tickAs(agentic, nil)
	w.ready([]beads.Record{infraBead("tevel-i1")}...)
	w.tickAs(infra, nil)
	w.Beads.ReadyBeads = nil
	w.record("tevel-i1", events.WorkerStarted, map[string]any{"spawn": w.run("tevel-i1").SpawnToken}, events.ActorWorker)
	tid := tickTelClaimTrace(t, w, "tevel-i1")
	stages := func() int {
		n := 0
		for _, sp := range tickTelSpans(rec, "stage ") {
			if sp.SpanContext.TraceID() == tid {
				n++
			}
		}
		return n
	}

	w.tickAs(infra, nil)
	before := stages()
	if before == 0 {
		t.Fatalf("no stage spans emitted for the infra run")
	}
	for i := 0; i < 3; i++ {
		w.tickAs(agentic, nil)
		w.tickAs(infra, nil)
		if got := stages(); got != before {
			t.Fatalf("round %d: infra stage spans %d -> %d, want unchanged", i, before, got)
		}
	}
}
