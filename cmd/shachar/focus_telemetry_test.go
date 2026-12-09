package main

import (
	"bytes"
	"reflect"
	"regexp"
	"testing"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"go.opentelemetry.io/otel/trace"
)

// focusTelFake seeds epics and swaps the admission beads seam.
func focusTelFake(t *testing.T, epics ...string) {
	t.Helper()
	fake := beads.NewFake()
	for _, e := range epics {
		fake.Records[e] = beads.Bead(e, "Epic "+e, beads.WithField("issue_type", "epic"))
	}
	previous := newAdmissionBeads
	newAdmissionBeads = func(config.Config) beads.Client { return fake }
	t.Cleanup(func() { newAdmissionBeads = previous })
}

func focusTelRun(t *testing.T, opts options, argv ...string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if got := runDrainSubcommand(argv, opts, &out, &errOut); got != exitOK {
		t.Fatalf("drain %v = %d: %q", argv, got, errOut.String())
	}
}

// focusTelClearAll ends every active drain at once (see clearDrains).
func focusTelClearAll(t *testing.T, opts options) {
	t.Helper()
	if code, _, errOut := clearDrains(t, opts, ""); code != exitOK {
		t.Fatalf("clear every drain = %d: %q", code, errOut)
	}
}

func focusTelSpans(rec *telemetrytest.Recorder) tracetest.SpanStubs {
	return rec.Spans.GetSpans()
}

func focusTelDurationPoints(t *testing.T, rec *telemetrytest.Recorder) []metricdata.HistogramDataPoint[float64] {
	t.Helper()
	var pts []metricdata.HistogramDataPoint[float64]
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricFocusDuration {
				continue
			}
			h, ok := m.Data.(metricdata.Histogram[float64])
			if !ok {
				t.Fatalf("%s data = %T", m.Name, m.Data)
			}
			pts = append(pts, h.DataPoints...)
		}
	}
	return pts
}

func TestFocusSetCarriesATraceIDAndClearCarriesKind(t *testing.T) {
	telemetrytest.Install(t)
	opts := admissionOptions(t)
	focusTelFake(t, "epic")
	focusTelRun(t, opts, "add", "epic")
	focusTelClearAll(t, opts)
	records := admissionJournal(t, opts)
	if len(records) != 2 {
		t.Fatalf("records = %#v", records)
	}
	tid, _ := records[0].Data["trace_id"].(string)
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(tid) {
		t.Fatalf("trace_id = %q", tid)
	}
	if parsed, err := trace.TraceIDFromHex(tid); err != nil || !parsed.IsValid() {
		t.Fatalf("trace_id %q invalid: %v", tid, err)
	}
	if records[1].Event != events.FocusCleared || records[1].Data["kind"] != "cleared" {
		t.Fatalf("clear record = %#v", records[1])
	}
}

func TestManualFocusClearEmitsTheFocusSpanOnce(t *testing.T) {
	rec := telemetrytest.Install(t)
	opts := admissionOptions(t)
	focusTelFake(t, "epic")
	focusTelRun(t, opts, "add", "epic")
	if n := len(focusTelSpans(rec)); n != 0 {
		t.Fatalf("a first set closes nothing, got %d spans", n)
	}
	focusTelClearAll(t, opts)
	tid, _ := admissionJournal(t, opts)[0].Data["trace_id"].(string)
	want, _ := trace.TraceIDFromHex(tid)

	spans := focusTelSpans(rec)
	if len(spans) != 1 {
		t.Fatalf("spans = %d, want 1", len(spans))
	}
	sp := spans[0]
	if sp.Name != "focus epic" || sp.SpanContext.TraceID() != want || sp.SpanContext.SpanID() != telemetry.DeriveSpanID(want, "focus") {
		t.Fatalf("span = %q trace %s span %s", sp.Name, sp.SpanContext.TraceID(), sp.SpanContext.SpanID())
	}
	if sp.Parent.IsValid() {
		t.Fatalf("focus span must be a root, parent = %s", sp.Parent.SpanID())
	}
	found := false
	for _, kv := range sp.Attributes {
		if string(kv.Key) == "tevel.focus.outcome" && kv.Value.AsString() == "cleared" {
			found = true
		}
	}
	if !found {
		t.Fatalf("attributes = %v", sp.Attributes)
	}
	pts := focusTelDurationPoints(t, rec)
	if len(pts) != 1 || pts[0].Count != 1 {
		t.Fatalf("duration points = %#v", pts)
	}
	if v, ok := pts[0].Attributes.Value("tevel.focus.outcome"); !ok || v.AsString() != "cleared" {
		t.Fatalf("point attrs = %v", pts[0].Attributes)
	}

	// A second clear finds no focus: it appends nothing and emits nothing.
	focusTelClearAll(t, opts)
	if n := len(focusTelSpans(rec)); n != 1 {
		t.Fatalf("spans after second clear = %d, want 1", n)
	}
	if pts := focusTelDurationPoints(t, rec); len(pts) != 1 || pts[0].Count != 1 {
		t.Fatalf("points after second clear = %#v", pts)
	}
}

func TestAddingASecondFocusEmitsNoFocusSpan(t *testing.T) {
	rec := telemetrytest.Install(t)
	opts := admissionOptions(t)
	focusTelFake(t, "epic-a", "epic-b")
	focusTelRun(t, opts, "add", "epic-a")
	focusTelRun(t, opts, "add", "epic-b")
	if spans := focusTelSpans(rec); len(spans) != 0 {
		t.Fatalf("an add closes nothing, spans = %#v", spans)
	}
}

func TestFocusClearBareEmitsEveryDrainSpan(t *testing.T) {
	rec := telemetrytest.Install(t)
	opts := admissionOptions(t)
	focusTelFake(t, "epic-a", "epic-b")
	focusTelRun(t, opts, "add", "epic-a")
	focusTelRun(t, opts, "add", "epic-b")
	focusTelClearAll(t, opts)
	records := admissionJournal(t, opts)
	if len(records) != 3 || records[2].Event != events.FocusCleared {
		t.Fatalf("records = %#v", records)
	}
	if _, has := records[2].Data["epic"]; has {
		t.Fatalf("bare clear carries an epic key: %#v", records[2].Data)
	}
	spans := focusTelSpans(rec)
	if len(spans) != 2 {
		t.Fatalf("spans = %d, want 2", len(spans))
	}
	seen := map[string]trace.TraceID{}
	for _, sp := range spans {
		seen[sp.Name] = sp.SpanContext.TraceID()
		ok := false
		for _, kv := range sp.Attributes {
			if string(kv.Key) == "tevel.focus.outcome" && kv.Value.AsString() == "cleared" {
				ok = true
			}
		}
		if !ok {
			t.Fatalf("%s attributes = %v", sp.Name, sp.Attributes)
		}
	}
	for i, name := range []string{"focus epic-a", "focus epic-b"} {
		tid, _ := records[i].Data["trace_id"].(string)
		want, _ := trace.TraceIDFromHex(tid)
		if got, ok := seen[name]; !ok || got != want {
			t.Fatalf("span %q trace = %s, want %s", name, got, want)
		}
	}
	if seen["focus epic-a"] == seen["focus epic-b"] {
		t.Fatal("trace ids must be distinct")
	}
}

func TestFocusClearNamedRecordsTheEpicAndEmitsOneSpan(t *testing.T) {
	for _, tc := range []struct{ note, wantReason string }{
		{"done", "done"},
		{"", "cleared by hand"},
	} {
		t.Run("note="+tc.note, func(t *testing.T) {
			rec := telemetrytest.Install(t)
			opts := admissionOptions(t)
			focusTelFake(t, "epic-a", "epic-b")
			focusTelRun(t, opts, "add", "epic-a")
			focusTelRun(t, opts, "add", "epic-b")
			argv := []string{"remove", "epic-a"}
			if tc.note != "" {
				argv = append(argv, "--note", tc.note)
			}
			focusTelRun(t, opts, argv...)
			records := admissionJournal(t, opts)
			if len(records) != 3 || records[2].Event != events.FocusCleared {
				t.Fatalf("records = %#v", records)
			}
			if want := map[string]any{"epic": "epic-a", "reason": tc.wantReason, "kind": "cleared"}; !reflect.DeepEqual(records[2].Data, want) {
				t.Fatalf("clear data = %#v, want %#v", records[2].Data, want)
			}
			tid, _ := records[0].Data["trace_id"].(string)
			want, err := trace.TraceIDFromHex(tid)
			if err != nil {
				t.Fatalf("trace_id %q: %v", tid, err)
			}
			spans := focusTelSpans(rec)
			if len(spans) != 1 {
				t.Fatalf("spans = %d, want 1", len(spans))
			}
			sp := spans[0]
			if sp.Name != "focus epic-a" || sp.SpanContext.TraceID() != want || sp.SpanContext.SpanID() != telemetry.DeriveSpanID(want, "focus") {
				t.Fatalf("span = %q trace %s span %s", sp.Name, sp.SpanContext.TraceID(), sp.SpanContext.SpanID())
			}
			if sp.Parent.IsValid() {
				t.Fatalf("focus span must be a root, parent = %s", sp.Parent.SpanID())
			}
			found := false
			for _, kv := range sp.Attributes {
				if string(kv.Key) == "tevel.focus.outcome" && kv.Value.AsString() == "cleared" {
					found = true
				}
			}
			if !found {
				t.Fatalf("attributes = %v", sp.Attributes)
			}
			pts := focusTelDurationPoints(t, rec)
			if len(pts) != 1 || pts[0].Count != 1 {
				t.Fatalf("duration points = %#v", pts)
			}
			if v, ok := pts[0].Attributes.Value("tevel.focus.outcome"); !ok || v.AsString() != "cleared" {
				t.Fatalf("point attrs = %v", pts[0].Attributes)
			}

			// epic-a's span is not re-emitted by the next named clear.
			focusTelRun(t, opts, "remove", "epic-b")
			spans = focusTelSpans(rec)
			if len(spans) != 2 || spans[1].Name != "focus epic-b" {
				t.Fatalf("spans after second named clear = %#v", spans)
			}
		})
	}
}
