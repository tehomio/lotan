package sessiontrace

import (
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
)

func TestDrainEpicFold(t *testing.T) {
	for _, tc := range []struct {
		name   string
		opener string
		value  any
		want   string
	}{
		{"claimed", events.RunClaimed, "tevel-e1", "tevel-e1"},
		{"revived", events.RunRevived, "tevel-b7", "tevel-b7"},
		{"absent", events.RunClaimed, nil, ""},
		{"unsafe", events.RunClaimed, "has space", ""},
		{"non-string", events.RunClaimed, 123, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := foldRich(t, nil)
			j.recs[0].Event = tc.opener
			if tc.value != nil {
				j.recs[0].Data["drain_epic"] = tc.value
			}
			// A later record must never provide or override the opener's attribution.
			j.recs[1].Data["drain_epic"] = "tevel-later"
			e := foldFinal(j, nil)
			counts := map[string]int{}
			check := func(label string, attrs []attribute.KeyValue) {
				t.Helper()
				got, exists := foldAttrMap(attrs)[string(telemetry.AttrDrainEpic)]
				if got != tc.want || exists != (tc.want != "") {
					t.Errorf("%s drain = %q present=%v, want %q", label, got, exists, tc.want)
				}
			}
			for _, sp := range e.Spans {
				for _, family := range []string{"run", "stage", "worker", "wait", "workflow", "step"} {
					if sp.Name == family || strings.HasPrefix(sp.Name, family+" ") {
						counts[family]++
					}
				}
				check(sp.Name, sp.Attrs)
			}
			for _, family := range []string{"run", "stage", "worker", "wait", "workflow", "step"} {
				if counts[family] == 0 {
					t.Errorf("missing %s span: %v", family, foldSpanNames(e))
				}
			}
			if len(e.Metrics) == 0 {
				t.Fatal("missing aggregate metrics")
			}
			for _, pt := range e.Metrics {
				check(pt.Name, pt.Attrs)
			}
		})
	}
}

func TestDrainEpicOpenerOnly(t *testing.T) {
	for _, records := range [][]events.Event{nil, {{Event: events.WorkerStarted, Data: map[string]any{"drain_epic": "tevel-e1"}}}} {
		if _, ok := sessionDrainEpic(records); ok {
			t.Fatal("non-opener accepted")
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Live per-active-run gauges (R5)
func TestDrainEpicLiveJournalToGauges(t *testing.T) {
	for _, want := range []string{"tevel-e1", ""} {
		t.Run("drain_"+want, func(t *testing.T) {
			j := newTestJournal(t, "tevel-1")
			data := map[string]any{}
			if want != "" {
				data["drain_epic"] = want
			}
			j.claim(data)
			j.phase("build.implement", "step=tevel-mol-s1 mol=tevel-mol-b1")
			g := RunGaugeFor(model.RunState{BeadID: "tevel-1"}, j.records(), j.base.Add(time.Hour), false)
			if g.DrainEpic != want {
				t.Fatalf("RunGaugeFor DrainEpic = %q, want %q", g.DrainEpic, want)
			}
			l, r := liveNewHarness(t)
			l.SetRuns("", []RunGauge{g})
			got := liveCollect(t, r)
			for _, name := range []string{"lotan.run.active", "lotan.run.step.age_seconds", "lotan.run.step.round", "lotan.run.idle_seconds"} {
				if len(got[name]) != 1 {
					t.Fatalf("%s: want one series, got %v", name, got[name])
				}
				value, ok := got[name][0].attrs[string(telemetry.AttrDrainEpic)]
				if value != want || ok != (want != "") {
					t.Errorf("%s drain = %q present=%v, want %q", name, value, ok, want)
				}
			}
		})
	}
}
