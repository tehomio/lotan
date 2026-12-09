// Tests for phase 0.5 (usage handoffs) and resume-first admission, over the
// headless world fixture (a context names the fleet, so the conductor-shaped
// path the throttle really takes is the one exercised).
package scheduler

import (
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"github.com/tehomio/lotan/internal/throttle"
	"github.com/tehomio/lotan/internal/zellij"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

type fakeHandoffs struct {
	requested    []string // run|bead|domain|pct|level
	requestAt    []time.Time
	requestPct   []float64
	requestProv  []string
	forcedDetail []string
	forced       []string // run|bead|resumable
	dropped      []string // run|bead|reason
	resumed      []string // bead|run
	resumeDrop   []string // bead|reason
}

func (f *fakeHandoffs) Requested(r throttle.HandoffRequest) error {
	f.requested = append(f.requested, strings.Join([]string{r.RunID, r.BeadID, r.Domain, r.Level}, "|"))
	f.requestAt = append(f.requestAt, r.At)
	f.requestPct = append(f.requestPct, r.Pct)
	f.requestProv = append(f.requestProv, r.Provider)
	return nil
}

func (f *fakeHandoffs) Forced(runID, beadID string, _ time.Time, resumable bool, detail string) error {
	f.forcedDetail = append(f.forcedDetail, detail)
	r := "false"
	if resumable {
		r = "true"
	}
	f.forced = append(f.forced, runID+"|"+beadID+"|"+r)
	return nil
}

func (f *fakeHandoffs) Dropped(runID, beadID, reason string) error {
	f.dropped = append(f.dropped, runID+"|"+beadID+"|"+reason)
	return nil
}

func (f *fakeHandoffs) Resumed(beadID, runID string) error {
	f.resumed = append(f.resumed, beadID+"|"+runID)
	return nil
}

func (f *fakeHandoffs) ResumeDropped(beadID, reason string) error {
	f.resumeDrop = append(f.resumeDrop, beadID+"|"+reason)
	return nil
}

func throttleCtx(o ThrottleOrders) *FleetContext {
	ctx := headlessContext()
	ctx.Throttle = &o
	return ctx
}

func countKind(r TickReport, kind string) int {
	n := 0
	for _, a := range r.Actions {
		if a.Kind == kind {
			n++
		}
	}
	return n
}

func archivedJournal(t *testing.T, w *world, runID string) []events.Event {
	t.Helper()
	dir := w.S.Config.ArchiveDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read archive dir: %v", err)
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), runID+"-") {
			recs, err := journal.Read(filepath.Join(dir, e.Name(), journal.JournalFilename))
			if err != nil {
				t.Fatalf("read archived journal: %v", err)
			}
			return recs
		}
	}
	t.Fatalf("no archived journal for %s in %v", runID, entries)
	return nil
}

// sinkRunSpans returns the exported run spans (Identity "run", span name
// "run") the recorder holds, in export order.
func sinkRunSpans(t *testing.T, rec *telemetrytest.Recorder) tracetest.SpanStubs {
	t.Helper()
	var out tracetest.SpanStubs
	for _, sp := range rec.Spans.GetSpans() {
		if sp.Name == "run" &&
			sp.SpanContext.SpanID() == telemetry.DeriveSpanID(sp.SpanContext.TraceID(), telemetry.IdentityRun) {
			out = append(out, sp)
		}
	}
	return out
}

// failingZellij / failingBeads inject the errors the fakes cannot produce.
type failingZellij struct {
	zellij.Client
	writeErr error
	// closeNoop makes ClosePane exit 0 and do nothing, as the real CLI does
	// with no client attached.
	closeNoop bool
}

func (f failingZellij) ClosePane(paneID, restoreFocusTo string) error {
	if f.closeNoop {
		return nil
	}
	return f.Client.ClosePane(paneID, restoreFocusTo)
}

func (f failingZellij) WriteChars(paneID, text string) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	return f.Client.WriteChars(paneID, text)
}

type failingBeads struct {
	beads.Client
	statusErr, releaseErr, noteErr error
}

func (f failingBeads) StatusOf(id string) (string, error) {
	if f.statusErr != nil {
		return "", f.statusErr
	}
	return f.Client.StatusOf(id)
}

func (f failingBeads) Release(id, reason string) error {
	if f.releaseErr != nil {
		return f.releaseErr
	}
	return f.Client.Release(id, reason)
}

func (f failingBeads) Note(id, text string) error {
	if f.noteErr != nil {
		return f.noteErr
	}
	return f.Client.Note(id, text)
}

func hasEvent(recs []events.Event, name string) bool { return findEvent(recs, name) != nil }

func removeCalls(w *world) int {
	n := 0
	for _, c := range w.Runner.Calls {
		if strings.Contains(strings.Join(c, " "), "worktree remove") {
			n++
		}
	}
	return n
}

// throttledWorld is a headless world with the ledger wired and one live run.
func throttledWorld(t *testing.T, opts ...worldOption) (*world, *fakeHandoffs, string) {
	t.Helper()
	w := newWorld(t, append([]worldOption{worldHeadless()}, opts...)...)
	led := &fakeHandoffs{}
	w.S.Handoffs = led
	pane := headlessSpawn(t, w, headlessBead)
	return w, led, pane
}

// realLedger swaps the fake for a real throttle.Ledger, so a test can read
// back the State the conductor would fold (Pending, ResumeFirst).
func realLedger(t *testing.T, w *world) *throttle.Ledger {
	t.Helper()
	led := throttle.NewLedger(filepath.Join(t.TempDir(), "usage.jsonl"), nil)
	w.S.Handoffs = led
	return led
}

func loadLedger(t *testing.T, led *throttle.Ledger) throttle.State {
	t.Helper()
	st, err := led.Load()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// assertHandoffStillPending: a tick whose `bd` call failed reported it and
// left everything as it stood — pane alive, run live, bead not handed back,
// nothing forced or archived.
func assertHandoffStillPending(t *testing.T, w *world, led *fakeHandoffs, pane string, r TickReport, errSub string) {
	t.Helper()
	if !reportHasError(r, errSub) || !reportHasError(r, "still pending") {
		t.Errorf("errors = %v, want %q and the retry", r.Errors, errSub)
	}
	if _, ok := w.Zellij.Pane(pane); !ok {
		t.Error("pane closed although the handoff did not complete")
	}
	if len(w.Beads.Released) != 0 || len(led.forced) != 0 || countKind(r, HandoffForcedKind) != 0 {
		t.Errorf("released=%v forced=%v", w.Beads.Released, led.forced)
	}
	if !w.run(headlessBead).Active() || hasEvent(w.journal(headlessBead), events.RunReleased) {
		t.Error("run released although the handoff did not complete")
	}
	if _, err := os.Stat(w.Store.JournalPath(headlessBead)); err != nil {
		t.Errorf("live journal gone: %v", err)
	}
}

// assertHandoffCompleted: the retry handed the bead back resumable and
// archived the run.
func assertHandoffCompleted(t *testing.T, w *world, led *fakeHandoffs, r TickReport) {
	t.Helper()
	if !reflect.DeepEqual(w.Beads.Released, []string{headlessBead}) ||
		!reflect.DeepEqual(led.forced, []string{headlessBead + "|" + headlessBead + "|true"}) {
		t.Errorf("retry: released=%v forced=%v errors=%v", w.Beads.Released, led.forced, r.Errors)
	}
	if countKind(r, HandoffForcedKind) != 1 || !hasEvent(archivedJournal(t, w, headlessBead), events.RunArchived) {
		t.Errorf("retry did not complete: %v", r.Actions)
	}
}

func reportHasError(r TickReport, sub string) bool {
	for _, e := range r.Errors {
		if strings.Contains(e, sub) {
			return true
		}
	}
	return false
}
