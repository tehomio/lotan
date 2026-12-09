package scheduler

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"github.com/tehomio/lotan/internal/throttle"
	"github.com/tehomio/lotan/internal/zellij"
)

const sinkSentinel = "SENTINEL-9f8e7d"

// sinkClaimedTrace returns the trace id carried by runID's latest run.claimed
// or run.revived record in its live journal.
func sinkClaimedTrace(t *testing.T, w *world, runID string) trace.TraceID {
	t.Helper()
	var hex string
	for _, e := range w.journal(runID) {
		if e.Event == events.RunClaimed || e.Event == events.RunRevived {
			hex, _ = e.Data["trace_id"].(string)
		}
	}
	tid, err := trace.TraceIDFromHex(hex)
	if err != nil || !tid.IsValid() {
		t.Fatalf("run %s has no valid trace_id on its claim (%q): %v", runID, hex, err)
	}
	return tid
}

// sinkNoSentinelInAnySpan scans every attribute value (span and span-event)
// of every exported span.
func sinkNoSentinelInAnySpan(t *testing.T, rec *telemetrytest.Recorder) {
	t.Helper()
	for _, sp := range rec.Spans.GetSpans() {
		for _, kv := range sp.Attributes {
			if strings.Contains(kv.Value.String(), sinkSentinel) {
				t.Errorf("span %q attribute %s leaks the free-text reason: %q", sp.Name, kv.Key, kv.Value.String())
			}
		}
		for _, ev := range sp.Events {
			for _, kv := range ev.Attributes {
				if strings.Contains(kv.Value.String(), sinkSentinel) {
					t.Errorf("span %q event %q attribute %s leaks the free-text reason", sp.Name, ev.Name, kv.Key)
				}
			}
		}
	}
}

func TestReleaseReasonIsAReleaseKind(t *testing.T) {
	t.Run("dead worker", func(t *testing.T) {
		rec := telemetrytest.Install(t)
		fb := beads.NewFake()
		s, _, st, snap := lifecycleDeadWorkerFixture(t, fb, nil, sinkSentinel)
		board, err := st.LoadBoard()
		if err != nil {
			t.Fatal(err)
		}
		report := &TickReport{Domain: "rust"}
		if err := s.releaseDeadWorker(board.Runs[lcRunID], board, snap, lcWorkerTabs(), nil, report); err != nil {
			t.Fatalf("releaseDeadWorker: %v", err)
		}
		if !strings.Contains(fb.ReleasedReasons[lcBeadID], sinkSentinel) {
			t.Fatalf("fixture: release reason %q lacks the sentinel", fb.ReleasedReasons[lcBeadID])
		}
		sinkAssertKind(t, rec, "dead_worker")
	})

	t.Run("throttle handoff", func(t *testing.T) {
		rec := telemetrytest.Install(t)
		w, led, _ := throttledWorld(t)
		t0 := w.clock.now
		orders := ThrottleOrders{Level: sinkSentinel, Pct: 91, GraceSeconds: 120,
			RequestHandoff: []HandoffTarget{{RunID: headlessBead, BeadID: headlessBead}}}
		w.tickAs(throttleCtx(orders), nil)
		pend := ThrottleOrders{Level: sinkSentinel, Pct: 91, GraceSeconds: 120,
			Pending: []throttle.PendingHandoff{{RunID: headlessBead, BeadID: headlessBead, RequestedAt: t0}}}
		w.advance(120 * time.Second)
		w.tickAs(throttleCtx(pend), nil)
		if len(led.forced) != 1 {
			t.Fatalf("fixture: handoff not forced: %v", led.forced)
		}
		released := false
		for _, e := range archivedJournal(t, w, headlessBead) {
			if e.Event == events.RunReleased && strings.Contains(e.Data["reason"].(string), sinkSentinel) {
				released = true
			}
		}
		if !released {
			t.Fatal("fixture: run.released reason lacks the sentinel")
		}
		sinkAssertKind(t, rec, "throttle_handoff")
	})

	t.Run("spawn failure", func(t *testing.T) {
		rec := telemetrytest.Install(t)
		s, _, _ := newTestScheduler(t)
		s.Config.Worker.Command = []string{"pi"}
		s.Config.Worktree.Enabled = false
		s.Mux = adaptFake(&spawnFailingZellij{Fake: zellij.NewFake(), err: errs.Zellijf(sinkSentinel)})
		report := &TickReport{}
		ok, err := s.start(selection.Candidate{BeadID: "tevel-a1", Title: "x"}, singleTabPlacer(s, "2"), "rust", report)
		if err != nil || ok {
			t.Fatalf("start = %v, %v; want a caught pane failure", ok, err)
		}
		fb := mustFakeBeads(t, s)
		if !strings.Contains(fb.ReleasedReasons["tevel-a1"], sinkSentinel) {
			t.Fatalf("fixture: release reason %q lacks the sentinel", fb.ReleasedReasons["tevel-a1"])
		}
		sinkAssertKind(t, rec, "spawn_failed")
	})
}

// sinkAssertKind requires exactly one exported run span, released with the
// given release_reason, and no sentinel in any span attribute.
func sinkAssertKind(t *testing.T, rec *telemetrytest.Recorder, kind string) {
	t.Helper()
	spans := sinkRunSpans(t, rec)
	if len(spans) != 1 {
		t.Fatalf("run spans = %d, want 1", len(spans))
	}
	if got := sessCoreAttr(spans[0], "tevel.session.release_reason"); got != kind {
		t.Errorf("tevel.session.release_reason = %q, want %q", got, kind)
	}
	if got := sessCoreAttr(spans[0], "tevel.session.outcome"); got != "released" {
		t.Errorf("tevel.session.outcome = %q, want released", got)
	}
	sinkNoSentinelInAnySpan(t, rec)
}

func TestReleaseArchiveReclaimYieldsLinkedDistinctTraces(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	w.tick()
	w.Beads.ReadyBeads = nil
	first := sinkClaimedTrace(t, w, "tevel-a1")
	firstRoot := telemetry.DeriveSpanID(first, telemetry.IdentityRun)

	// First session ends: the worker dies, the dead-worker path releases and archives.
	w.record("tevel-a1", events.WorkerFinished,
		map[string]any{"exit_code": 1, "spawn": w.run("tevel-a1").SpawnToken}, events.ActorWorker)
	w.advance(10 * time.Minute)
	if report := w.tick(); !hasAction(report, "released-dead-worker") {
		t.Fatalf("first session not released: %v", report.Actions)
	}

	// Claim B again.
	w.advance(10 * time.Minute)
	w.ready([]beads.Record{agenticBead("tevel-a1", "one")}...)
	w.tick()
	w.Beads.ReadyBeads = nil
	if !w.run("tevel-a1").Active() {
		t.Fatal("fixture: the bead was not claimed a second time")
	}
	second := sinkClaimedTrace(t, w, "tevel-a1")
	if second == first {
		t.Fatalf("both claims share trace id %s", first)
	}
	var claimed *events.Event
	for _, e := range w.journal("tevel-a1") {
		if e.Event == events.RunClaimed {
			e := e
			claimed = &e
		}
	}
	if claimed == nil {
		t.Fatal("second claim has no run.claimed")
	}
	if claimed.Data["prev_trace_id"] != first.String() ||
		claimed.Data["prev_span_id"] != firstRoot.String() {
		t.Errorf("second run.claimed prev = %v/%v, want %s/%s",
			claimed.Data["prev_trace_id"], claimed.Data["prev_span_id"], first, firstRoot)
	}

	// Finish the second session: close the bead, reap.
	w.advance(10 * time.Minute)
	w.Beads.WorkerCloses("tevel-a1")
	if report := w.tick(); !hasAction(report, "archived") {
		t.Fatalf("second session not reaped: %v", report.Actions)
	}

	// The first archive's summary names the first trace.
	entries, err := os.ReadDir(w.S.Config.ArchiveDir())
	if err != nil {
		t.Fatal(err)
	}
	summaries := map[string]string{}
	for _, e := range entries {
		raw, err := os.ReadFile(filepath.Join(w.S.Config.ArchiveDir(), e.Name(), "summary.json"))
		if err != nil {
			t.Fatalf("read summary of %s: %v", e.Name(), err)
		}
		for _, id := range []trace.TraceID{first, second} {
			if strings.Contains(string(raw), `"otel_trace_id": "`+id.String()+`"`) ||
				strings.Contains(string(raw), `"otel_trace_id":"`+id.String()+`"`) {
				summaries[id.String()] = e.Name()
			}
		}
	}
	if summaries[first.String()] == "" || summaries[second.String()] == "" || len(entries) != 2 {
		t.Fatalf("archived summaries by trace = %v (entries %d), want one per session", summaries, len(entries))
	}

	firstSpans := sessCoreRunSpans(rec, first)
	secondSpans := sessCoreRunSpans(rec, second)
	if len(firstSpans) != 1 || len(secondSpans) != 1 {
		t.Fatalf("run spans first=%d second=%d, want one each", len(firstSpans), len(secondSpans))
	}
	links := secondSpans[0].Links
	if len(links) != 1 {
		t.Fatalf("second run span links = %d, want 1", len(links))
	}
	if links[0].SpanContext.TraceID() != first || links[0].SpanContext.SpanID() != firstSpans[0].SpanContext.SpanID() {
		t.Errorf("link = %s/%s, want the first run span %s/%s",
			links[0].SpanContext.TraceID(), links[0].SpanContext.SpanID(), first, firstSpans[0].SpanContext.SpanID())
	}
}
