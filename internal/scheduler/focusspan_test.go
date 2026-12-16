package scheduler

import (
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

func TestEmitFocusClosedEmitsEveryClosedDrain(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := newWorld(t)
	tids := map[string]trace.TraceID{}
	var lastSet int64
	for _, e := range []string{"tevel-ea", "tevel-eb"} {
		tids[e] = telemetry.NewTraceID()
		ev, err := w.Store.Record(config.SchedulerRunID, events.FocusSet, map[string]any{
			"epic": e, "set_by": "t", "trace_id": tids[e].String(),
			events.FocusSetModeKey: events.FocusSetModeAdd,
		}, events.ActorHuman)
		if err != nil {
			t.Fatal(err)
		}
		lastSet = ev.Seq
	}
	cl, err := w.Store.Record(config.SchedulerRunID, events.FocusCleared,
		map[string]any{"reason": "by hand", "kind": "cleared"}, events.ActorHuman)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	if !EmitFocusClosed(rec.Providers, w.Store, cl.Seq, now) {
		t.Fatal("EmitFocusClosed = false")
	}
	if got := focusTelFocusSpans(rec); got != 2 {
		t.Fatalf("focus spans = %d, want 2", got)
	}
	seen := map[string]bool{}
	for _, sp := range rec.Spans.GetSpans() {
		if !strings.HasPrefix(sp.Name, "focus ") {
			continue
		}
		epic := strings.TrimPrefix(sp.Name, "focus ")
		if sp.SpanContext.TraceID() != tids[epic] {
			t.Fatalf("%s trace = %s", sp.Name, sp.SpanContext.TraceID())
		}
		for _, kv := range sp.Attributes {
			if string(kv.Key) == "lotan.focus.outcome" && kv.Value.AsString() == "cleared" {
				seen[epic] = true
			}
		}
	}
	if len(seen) != 2 {
		t.Fatalf("cleared outcome seen for %v", seen)
	}
	if EmitFocusClosed(rec.Providers, w.Store, lastSet, now) {
		t.Fatal("a set that closed nothing reported emission")
	}
	if got := focusTelFocusSpans(rec); got != 2 {
		t.Fatalf("focus spans after no-op = %d", got)
	}
}
