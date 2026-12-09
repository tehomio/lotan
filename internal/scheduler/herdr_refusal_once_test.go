package scheduler

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/terminate"
)

// refusalOnceFailingMux fails every Snapshot after the first one of a tick
// while failing is set, so a tick gets past adoption and then fails.
type refusalOnceFailingMux struct {
	multiplexer.Client
	failing bool
	calls   int
}

func (m *refusalOnceFailingMux) Snapshot() (multiplexer.Snapshot, error) {
	m.calls++
	if m.failing && m.calls > 1 {
		return multiplexer.Snapshot{}, errors.New("session went away")
	}
	return m.Client.Snapshot()
}

func refusalOnceFresh(w *world) *Scheduler {
	return New(Options{
		Config:      w.S.Config,
		Mux:         w.Mux,
		Beads:       w.Beads,
		Github:      w.Github,
		Store:       w.Store,
		Runner:      w.Runner,
		Clock:       w.S.Clock,
		Sleep:       func(float64) {},
		OpenProcess: terminate.KillOpener(w.Kill.kill),
	})
}

func TestRefusalOnceReportedOnlyOnFirstTick(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	paneID := ownerSeed(w)
	want := ownerRefusal(paneID, "g9")

	first := w.tickAs(rustContext(), nil)
	if !slices.Equal(first.Errors, []string{want}) {
		t.Fatalf("tick 1 errors = %q, want exactly [%q]", first.Errors, want)
	}
	if ownerAdopted(first) {
		t.Fatalf("tick 1 adopted the pane: %v", first.Actions)
	}
	for n := 2; n <= 3; n++ {
		report := w.tickAs(rustContext(), nil)
		if len(report.Errors) != 0 {
			t.Errorf("tick %d errors = %q, want none", n, report.Errors)
		}
		if ownerAdopted(report) {
			t.Errorf("tick %d adopted the pane: %v", n, report.Actions)
		}
		if len(w.journal("tevel-abc12")) != 0 {
			t.Errorf("tick %d: a refused pane got a run journal", n)
		}
	}
}

func TestRefusalOnceNewPaneIsReportedOnItsOwn(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	ownerSeed(w)
	w.tickAs(rustContext(), nil)

	newPane := w.Mux.AddPane("g9:t50", "build: tevel-def34")
	want := fmt.Sprintf(`tevel-def34: pane %s is in workspace "Rust" (id g9), which no scheduler on this board created; not adopted`, newPane)
	report := w.tickAs(rustContext(), nil)
	if !slices.Equal(report.Errors, []string{want}) {
		t.Errorf("errors = %q, want exactly [%q]", report.Errors, want)
	}
}

func TestRefusalOnceFreshSchedulerReportsAgain(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	paneID := ownerSeed(w)
	w.tickAs(rustContext(), nil)

	w.S = refusalOnceFresh(w)
	want := ownerRefusal(paneID, "g9")
	report := w.tickAs(rustContext(), nil)
	if !slices.Equal(report.Errors, []string{want}) {
		t.Errorf("errors = %q, want exactly [%q]", report.Errors, want)
	}
}

func TestRefusalOnceFailedTickReportsOnTheNextSuccessfulTick(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	paneID := ownerSeed(w)
	want := ownerRefusal(paneID, "g9")
	mux := &refusalOnceFailingMux{Client: w.S.Mux, failing: true}
	w.S.Mux = mux

	if _, err := w.tickErr(rustContext(), nil); err == nil {
		t.Fatal("tick 1 succeeded, want the snapshot error")
	}
	if mux.calls < 2 {
		t.Fatalf("fixture: tick 1 took %d snapshots, want it to fail after adoption", mux.calls)
	}

	mux.failing = false
	report := w.tickAs(rustContext(), nil)
	if !slices.Equal(report.Errors, []string{want}) {
		t.Fatalf("tick 2 errors = %q, want exactly [%q]", report.Errors, want)
	}
	if report := w.tickAs(rustContext(), nil); len(report.Errors) != 0 {
		t.Errorf("tick 3 errors = %q, want none", report.Errors)
	}
}

func TestRefusalOnceSchedulerWithoutNewStillDedupes(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	paneID := ownerSeed(w)
	w.S.refusedAdoptions = nil

	if first := w.tickAs(rustContext(), nil); !slices.Equal(first.Errors, []string{ownerRefusal(paneID, "g9")}) {
		t.Fatalf("tick 1 errors = %q, want the refusal", first.Errors)
	}
	if second := w.tickAs(rustContext(), nil); len(second.Errors) != 0 {
		t.Errorf("tick 2 errors = %q, want none", second.Errors)
	}
}

func TestRefusalOnceWorkspaceLaterProvenIsAdopted(t *testing.T) {
	w := newHerdrWorld(t, worldHeadless())
	ownerSeed(w)
	if first := w.tickAs(rustContext(), nil); ownerAdopted(first) {
		t.Fatalf("tick 1 adopted the pane: %v", first.Actions)
	}

	w.record(config.SchedulerRunID, events.Note, bound("g9", "Rust", ownerEndpoint), events.ActorScheduler)
	report := w.tickAs(rustContext(), nil)
	if !ownerAdopted(report) {
		t.Errorf("tick 2 did not adopt the pane: %v", report.Actions)
	}
	if len(report.Errors) != 0 {
		t.Errorf("tick 2 errors = %q, want none", report.Errors)
	}
}
