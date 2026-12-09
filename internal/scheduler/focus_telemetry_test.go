package scheduler

import (
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func focusTelFocusSpans(rec *telemetrytest.Recorder) int {
	n := 0
	for _, sp := range rec.Spans.GetSpans() {
		if len(sp.Name) >= 6 && sp.Name[:6] == "focus " {
			n++
		}
	}
	return n
}

func focusTelDurationCount(t *testing.T, rec *telemetrytest.Recorder) uint64 {
	t.Helper()
	var n uint64
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricFocusDuration {
				continue
			}
			for _, dp := range m.Data.(metricdata.Histogram[float64]).DataPoints {
				n += dp.Count
			}
		}
	}
	return n
}

func TestEndFocusJournalsKindDrainedAndEmitsOneFocusSpan(t *testing.T) {
	rec := telemetrytest.Install(t) // before newWorld: Scheduler.Telemetry defaults to Current
	w := newWorld(t)
	w.Beads.Records["tevel-e1"] = beads.Bead("tevel-e1", "The epic",
		beads.WithLabels(nil), beads.WithField("issue_type", selection.EpicIssueType))
	// No children: the subtree is empty, so the tick drains the focus.
	tid := telemetry.NewTraceID()
	w.record(config.SchedulerRunID, events.FocusSet,
		map[string]any{"epic": "tevel-e1", "set_by": "aaron", "trace_id": tid.String()}, events.ActorHuman)

	w.tick()

	records := w.journal(config.SchedulerRunID)
	var cleared *events.Event
	for i := range records {
		if records[i].Event == events.FocusCleared {
			cleared = &records[i]
		}
	}
	if cleared == nil || cleared.Data["kind"] != "drained" {
		t.Fatalf("focus.cleared = %#v", cleared)
	}
	if got := focusTelFocusSpans(rec); got != 1 {
		t.Fatalf("focus spans = %d, want 1", got)
	}
	found := false
	for _, sp := range rec.Spans.GetSpans() {
		if sp.Name == "focus tevel-e1" {
			found = true
			if sp.SpanContext.TraceID() != tid || sp.SpanContext.SpanID() != telemetry.DeriveSpanID(tid, "focus") || sp.Parent.IsValid() {
				t.Fatalf("span ids = %s/%s parent %v", sp.SpanContext.TraceID(), sp.SpanContext.SpanID(), sp.Parent)
			}
			outcome := ""
			for _, kv := range sp.Attributes {
				if string(kv.Key) == "tevel.focus.outcome" {
					outcome = kv.Value.AsString()
				}
			}
			if outcome != "drained" {
				t.Fatalf("outcome = %q", outcome)
			}
		}
	}
	if !found {
		t.Fatal("no focus tevel-e1 span")
	}
	if got := focusTelDurationCount(t, rec); got != 1 {
		t.Fatalf("duration points = %d, want 1", got)
	}

	// Later ticks (focus is cleared, journal now holds the closure) emit no more.
	w.advance(time.Minute)
	w.tick()
	w.tick()
	if got := focusTelFocusSpans(rec); got != 1 {
		t.Fatalf("focus spans after more ticks = %d, want 1", got)
	}
	if got := focusTelDurationCount(t, rec); got != 1 {
		t.Fatalf("duration points after more ticks = %d, want 1", got)
	}
}
