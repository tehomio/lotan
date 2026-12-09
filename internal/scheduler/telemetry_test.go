package scheduler

// End-to-end telemetry seams of one scheduler, driven only through Tick: the
// tick span's counts and links against the run spans finishSession exports
// from the reap, dead-worker and park paths.

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// e2eDeadWorkerQuiet is comfortably past the default dead-worker grace.
const e2eDeadWorkerQuiet = 10 * time.Minute

// e2eSpawn ticks the given beads into panes and returns their latest claim traces.
func e2eSpawn(t *testing.T, w *world, ids ...string) []trace.TraceID {
	t.Helper()
	var ready []beads.Record
	for _, id := range ids {
		ready = append(ready, agenticBead(id, id))
	}
	w.ready(ready...)
	report := w.tick()
	w.Beads.ReadyBeads = nil
	if got := countActions(report, SpawnedKind); got != len(ids) {
		t.Fatalf("fixture: spawned %d, want %d (actions %v, errors %v)", got, len(ids), report.Actions, report.Errors)
	}
	tids := make([]trace.TraceID, len(ids))
	for i, id := range ids {
		tids[i] = sinkClaimedTrace(t, w, id)
	}
	return tids
}

// e2eNewTickSpans are the tick spans exported after the first `before`.
func e2eNewTickSpans(rec *telemetrytest.Recorder, before int) tracetest.SpanStubs {
	all := tickTelSpans(rec, "tick")
	if len(all) <= before {
		return nil
	}
	return all[before:]
}

// e2eAssertUniqueSpanIDs fails on any (trace id, span id) exported twice.
func e2eAssertUniqueSpanIDs(t *testing.T, rec *telemetrytest.Recorder) {
	t.Helper()
	seen := map[[2]string]string{}
	for _, sp := range rec.Spans.GetSpans() {
		key := [2]string{sp.SpanContext.TraceID().String(), sp.SpanContext.SpanID().String()}
		if prev, dup := seen[key]; dup {
			t.Errorf("span %s/%s exported twice (%q then %q)", key[0], key[1], prev, sp.Name)
		}
		seen[key] = sp.Name
	}
}

// e2eKillWorker records the current wrapper exiting with exit 1 and moves the
// scheduler clock past the dead-worker grace.
func e2eKillWorker(w *world, runID string) {
	w.record(runID, events.WorkerFinished,
		map[string]any{"exit_code": 1, "spawn": w.run(runID).SpawnToken}, events.ActorWorker)
	w.advance(e2eDeadWorkerQuiet)
}

// Acceptance 1.
func TestIdleTickProducesNoTraceAndActingTickLinksSessions(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)

	w.tick()
	if got := rec.Spans.GetSpans(); len(got) != 0 {
		t.Fatalf("idle tick exported %d spans (%v), want none", len(got), got)
	}

	tids := e2eSpawn(t, w, "tevel-a1", "tevel-b1")
	traceA, traceB := tids[0], tids[1]
	before := len(tickTelSpans(rec, "tick"))

	w.Beads.WorkerCloses("tevel-a1")
	report := w.tick()
	if !hasAction(report, "archived") {
		t.Fatalf("fixture: A not reaped: actions %v errors %v", report.Actions, report.Errors)
	}

	ticks := e2eNewTickSpans(rec, before)
	if len(ticks) != 1 || ticks[0].Name != "tick" {
		t.Fatalf("reap tick spans = %v, want exactly [tick]", ticks)
	}
	tickTelAssertCounts(t, ticks[0], "0", "1", "0", "0")
	tickTelAssertLinksTo(t, ticks[0], traceA)

	runsA := tickTelRunSpans(rec, traceA)
	if len(runsA) != 1 || tickTelAttr(runsA[0], "tevel.session.outcome") != "reaped" {
		t.Fatalf("A run spans = %v, want exactly one with outcome reaped", runsA)
	}
	// B is still active and traced (its stage spans are flowing) but finished nothing.
	if !w.run("tevel-b1").Active() {
		t.Fatal("fixture: B is no longer active")
	}
	if got := tickTelRunSpans(rec, traceB); len(got) != 0 {
		t.Errorf("B run spans = %v, want none while B is still running", got)
	}
	bTraced := false
	for _, sp := range rec.Spans.GetSpans() {
		if sp.SpanContext.TraceID() == traceB {
			bTraced = true
		}
	}
	if !bTraced {
		t.Error("fixture: B exported no span at all, so 'no link to B' proves nothing")
	}
	e2eAssertUniqueSpanIDs(t, rec)
}

// E1: a real dead-worker release through Tick.
func TestDeadWorkerReleaseThroughTickLinksTheReleasedRunOnce(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	tid := e2eSpawn(t, w, "tevel-a1")[0]
	before := len(tickTelSpans(rec, "tick"))

	e2eKillWorker(w, "tevel-a1")
	report := w.tick()
	if !hasAction(report, "released-dead-worker") || !hasAction(report, "archived") {
		t.Fatalf("fixture: not released and archived: actions %v errors %v", report.Actions, report.Errors)
	}

	ticks := e2eNewTickSpans(rec, before)
	if len(ticks) != 1 || ticks[0].Name != "tick" {
		t.Fatalf("release tick spans = %v, want exactly [tick]", ticks)
	}
	tickTelAssertCounts(t, ticks[0], "0", "0", "1", "0")
	tickTelAssertLinksTo(t, ticks[0], tid)

	runs := tickTelRunSpans(rec, tid)
	if len(runs) != 1 {
		t.Fatalf("run spans = %d, want exactly one", len(runs))
	}
	if got := tickTelAttr(runs[0], "tevel.session.outcome"); got != "released" {
		t.Errorf("tevel.session.outcome = %q, want released", got)
	}
	if got := tickTelAttr(runs[0], "tevel.session.release_reason"); got != "dead_worker" {
		t.Errorf("tevel.session.release_reason = %q, want dead_worker", got)
	}

	exported := len(rec.Spans.GetSpans())
	for i := 0; i < 3; i++ {
		w.advance(time.Minute)
		w.tick()
	}
	if got := len(tickTelRunSpans(rec, tid)); got != 1 {
		t.Errorf("run spans after three more ticks = %d, want still 1", got)
	}
	if got := len(rec.Spans.GetSpans()); got != exported {
		t.Errorf("spans exported by three idle ticks after the release = %d, want 0", got-exported)
	}
	e2eAssertUniqueSpanIDs(t, rec)
}

// E2: a parked session whose bead then closes is reaped without a second run span.
func TestParkedThenReapedEmitsOneRunSpanAndTheReapTickLinksIt(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	tid := e2eSpawn(t, w, "tevel-a1")[0]
	token := w.run("tevel-a1").SpawnToken

	w.record("tevel-a1", events.RunBlocked, map[string]any{"reason": "needs a human"}, events.ActorWorker)
	w.record("tevel-a1", events.WorkerFinished, map[string]any{"exit_code": 0, "spawn": token}, events.ActorWorker)
	w.tick()
	runs := tickTelRunSpans(rec, tid)
	if len(runs) != 1 || tickTelAttr(runs[0], "tevel.session.outcome") != "parked" {
		t.Fatalf("run spans after the park = %v, want exactly one parked", runs)
	}
	parkedSpan := runs[0].SpanContext.SpanID()
	before := len(tickTelSpans(rec, "tick"))

	w.Beads.WorkerCloses("tevel-a1")
	report := w.tick()
	if !hasAction(report, "archived") {
		t.Fatalf("fixture: parked run not reaped: actions %v errors %v", report.Actions, report.Errors)
	}

	ticks := e2eNewTickSpans(rec, before)
	if len(ticks) != 1 || ticks[0].Name != "tick" {
		t.Fatalf("reap tick spans = %v, want exactly [tick]", ticks)
	}
	tickTelAssertCounts(t, ticks[0], "0", "1", "0", "0")
	tickTelAssertLinksTo(t, ticks[0], tid)
	if ticks[0].Links[0].SpanContext.SpanID() != parkedSpan {
		t.Errorf("reap tick links %v, want the parked run span %s", ticks[0].Links[0].SpanContext.SpanID(), parkedSpan)
	}

	runs = tickTelRunSpans(rec, tid)
	if len(runs) != 1 || tickTelAttr(runs[0], "tevel.session.outcome") != "parked" {
		t.Fatalf("run spans after the reap = %v, want still exactly the parked one", runs)
	}
	if got := len(sinkRunSpans(t, rec)); got != 1 {
		t.Errorf("run spans in total = %d, want 1", got)
	}
	w.tick()
	if got := len(sinkRunSpans(t, rec)); got != 1 {
		t.Errorf("run spans after a further tick = %d, want 1", got)
	}
	e2eAssertUniqueSpanIDs(t, rec)
}

// E3 probe: the dead-worker release finishes the session, then the archive
// fails (a FILE where the archive root should be: ENOTDIR for any uid) and the
// run stays in runs/. Later ticks — idle ones, and one that re-claims the same
// bead into the same run directory — must not re-emit the released session.
func TestDeadWorkerArchiveFailureDoesNotReEmitTheReleasedSession(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	first := e2eSpawn(t, w, "tevel-a1")[0]
	if err := os.WriteFile(w.S.Config.ArchiveDir(), []byte("not a directory"), 0o644); err != nil {
		t.Fatalf("seed the archive root as a file: %v", err)
	}

	e2eKillWorker(w, "tevel-a1")
	report := w.tick()
	if !hasAction(report, "released-dead-worker") || !hasError(report, "could not archive the dead run's journal") {
		t.Fatalf("fixture: want a release with a failed archive: actions %v errors %v", report.Actions, report.Errors)
	}
	if _, err := os.Stat(w.Store.JournalPath("tevel-a1")); err != nil {
		t.Fatalf("fixture: the released run's journal left runs/: %v", err)
	}
	if lc := w.run("tevel-a1").Lifecycle; model.IsActiveLifecycle(lc) {
		t.Fatalf("fixture: the released run folds to active lifecycle %q", lc)
	}
	runs := tickTelRunSpans(rec, first)
	if len(runs) != 1 || tickTelAttr(runs[0], "tevel.session.release_reason") != "dead_worker" {
		t.Fatalf("run spans after the release = %v, want exactly one dead_worker release", runs)
	}

	exported := len(rec.Spans.GetSpans())
	for i := 0; i < 3; i++ {
		w.advance(time.Minute)
		w.tick()
	}
	if got := len(rec.Spans.GetSpans()); got != exported {
		t.Errorf("idle ticks after the failed archive exported %d spans, want 0", got-exported)
	}

	// The bead was handed back, so it is ready again; the claim lands in the
	// run directory the failed archive left behind.
	w.advance(time.Minute)
	second := e2eSpawn(t, w, "tevel-a1")[0]
	if second == first {
		t.Fatalf("re-claim reused trace %s", first)
	}
	w.record("tevel-a1", events.WorkerStarted, map[string]any{"spawn": w.run("tevel-a1").SpawnToken}, events.ActorWorker)
	for i := 0; i < 3; i++ {
		w.advance(time.Minute)
		w.tick()
	}
	if got := len(tickTelRunSpans(rec, first)); got != 1 {
		t.Errorf("first session run spans = %d, want still 1", got)
	}
	secondSpans := 0
	for _, sp := range rec.Spans.GetSpans()[exported:] {
		switch sp.SpanContext.TraceID() {
		case first:
			t.Errorf("first session re-emitted %q (%s) after its release", sp.Name, sp.SpanContext.SpanID())
		case second:
			secondSpans++
		}
	}
	// The ticks did observe the re-used run directory: the new session flows.
	if secondSpans == 0 {
		t.Error("the re-claimed session exported no span, so the ticks never folded that journal")
	}
	if got := len(tickTelSpans(rec, "stage spawn_to_agent")); got != 2 {
		t.Errorf("stage spawn_to_agent spans = %d, want one per session", got)
	}
	e2eAssertUniqueSpanIDs(t, rec)
}

// A manual archive followed by the next tick's spawn never presents an absent
// run to pruning. Both incremental and final folds must export the new trace.
func TestReclaimedRunExportsEarlySpansWithoutAbsentBoard(t *testing.T) {
	for _, final := range []bool{false, true} {
		t.Run(map[bool]string{false: "incremental", true: "final"}[final], func(t *testing.T) {
			rec := telemetrytest.Install(t)
			w := newWorld(t)
			const id = "tevel-a1"
			first := e2eSpawn(t, w, id)[0]
			w.record(id, events.WorkerStarted, map[string]any{"spawn": w.run(id).SpawnToken}, events.ActorWorker)
			w.tick()
			// Raise the old watermark beyond the replacement's first stage.
			for i := 0; i < 8; i++ {
				w.record(id, events.WorkerStarted, map[string]any{"spawn": w.run(id).SpawnToken}, events.ActorWorker)
			}
			w.tick()
			w.Zellij.RemovePane(paneOrEmpty(w.run(id).PaneID))
			if err := os.RemoveAll(filepath.Dir(w.Store.JournalPath(id))); err != nil {
				t.Fatal(err)
			}
			var second trace.TraceID
			if final {
				// The replacement can reach a final fold before it is observed.
				second = pruneTID(t, "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
				w.record(id, events.RunClaimed, map[string]any{"trace_id": second.String()}, events.ActorWorker)
				w.record(id, events.RunSpawned, nil, events.ActorWorker)
				w.record(id, events.WorkerStarted, map[string]any{"spawn": "new"}, events.ActorWorker)
				w.S.finishSession(id, sessiontrace.OutcomeReleased, "", &TickReport{})
			} else {
				second = e2eSpawn(t, w, id)[0]
				w.record(id, events.WorkerStarted, map[string]any{"spawn": w.run(id).SpawnToken}, events.ActorWorker)
				w.tick()
				w.tick()
			}
			if first == second {
				t.Fatal("replacement reused trace")
			}
			count := 0
			for _, sp := range tickTelSpans(rec, "stage spawn_to_agent") {
				if sp.SpanContext.TraceID() == second {
					count++
				}
			}
			if count != 1 {
				t.Errorf("replacement spawn_to_agent spans = %d, want 1", count)
			}
			e2eAssertUniqueSpanIDs(t, rec)
		})
	}
}
