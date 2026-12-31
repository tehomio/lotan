package sessiontrace

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

func subAttrs(persona string) []attribute.KeyValue {
	return []attribute.KeyValue{
		attribute.String("lotan.workflow", "build"),
		attribute.String("lotan.workflow.step", "implement"),
		attribute.String("gen_ai.agent.name", persona),
	}
}

func subEmit(rec *telemetrytest.Recorder, persona string, v float64) {
	Emit(context.Background(), rec.Providers, Emission{Metrics: []Metric{
		{Name: telemetry.MetricRunStepSubagents, Value: v, Attrs: subAttrs(persona)},
	}})
}

// subCollect collects once and returns the subagent Sum (zero value if absent)
// and its points by persona.
func subCollect(t *testing.T, rec *telemetrytest.Recorder) (metricdata.Metrics, map[string]int64) {
	t.Helper()
	got := map[string]int64{}
	var found metricdata.Metrics
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricRunStepSubagents {
				continue
			}
			found = m
			sum, ok := m.Data.(metricdata.Sum[int64])
			if !ok {
				t.Fatalf("subagents data = %T, want Sum[int64]", m.Data)
			}
			for _, dp := range sum.DataPoints {
				v, _ := dp.Attributes.Value("gen_ai.agent.name")
				got[v.AsString()] = dp.Value
			}
		}
	}
	return found, got
}

func TestSubagentSeriesStartAtZero(t *testing.T) {
	rec := telemetrytest.Install(t)
	subEmit(rec, "mid-engineer", 12)

	m, got := subCollect(t, rec)
	sum, ok := m.Data.(metricdata.Sum[int64])
	if !ok || !sum.IsMonotonic || sum.Temporality != metricdata.CumulativeTemporality ||
		m.Unit != "{call}" || len(sum.DataPoints) != 1 {
		t.Fatalf("subagents = %#v", m)
	}
	if got["mid-engineer"] != 0 {
		t.Fatalf("first collection = %d, want 0", got["mid-engineer"])
	}
	set := sum.DataPoints[0].Attributes
	for _, kv := range subAttrs("mid-engineer") {
		if v, ok := set.Value(kv.Key); !ok || v != kv.Value {
			t.Errorf("attr %s missing/wrong in %v", kv.Key, set)
		}
	}
	if v, ok := set.Value(telemetry.AttrLotanVersion); !ok || v.AsString() != telemetrytest.Version {
		t.Errorf("version attr missing in %v", set)
	}
	for i := 2; i <= 3; i++ {
		if _, got := subCollect(t, rec); got["mid-engineer"] != 12 {
			t.Fatalf("collection %d = %d, want 12", i, got["mid-engineer"])
		}
	}
}

func TestSubagentSeriesAccumulateAndSeedIndependently(t *testing.T) {
	rec := telemetrytest.Install(t)
	subEmit(rec, "mid-engineer", 12)
	subCollect(t, rec)
	subCollect(t, rec)
	subEmit(rec, "mid-engineer", 5)
	if _, got := subCollect(t, rec); got["mid-engineer"] != 17 {
		t.Fatalf("accumulated = %v, want 17", got)
	}
	subEmit(rec, "verifier", 3)
	if _, got := subCollect(t, rec); got["verifier"] != 0 || got["mid-engineer"] != 17 {
		t.Fatalf("seed = %v, want verifier 0, mid-engineer 17", got)
	}
	if _, got := subCollect(t, rec); got["verifier"] != 3 || got["mid-engineer"] != 17 {
		t.Fatalf("after seed = %v, want verifier 3", got)
	}
}

func TestSubagentNegativeDropped(t *testing.T) {
	rec := telemetrytest.Install(t)
	subEmit(rec, "mid-engineer", -4)
	for i := 0; i < 2; i++ {
		if _, got := subCollect(t, rec); len(got) != 0 {
			t.Fatalf("collection %d = %v, want no series", i, got)
		}
	}
}

func TestSubagentSeriesCap(t *testing.T) {
	rec := telemetrytest.Install(t)
	c := subagentCounterFor(rec.Providers)
	for i := 0; i <= subagentMaxSeries; i++ {
		c.add(1, []attribute.KeyValue{attribute.Int("n", i)})
	}
	check := func(wantFirst int64) {
		t.Helper()
		m, _ := subCollect(t, rec)
		pts := m.Data.(metricdata.Sum[int64]).DataPoints
		if len(pts) != subagentMaxSeries {
			t.Fatalf("points = %d, want %d", len(pts), subagentMaxSeries)
		}
		for _, dp := range pts {
			if _, ok := dp.Attributes.Value("otel.metric.overflow"); ok {
				t.Fatal("a point carries otel.metric.overflow: the cap exceeds the SDK cardinality limit")
			}
			if v, _ := dp.Attributes.Value("n"); v.AsInt64() == 0 && dp.Value != wantFirst {
				t.Fatalf("series n=0 = %d, want %d", dp.Value, wantFirst)
			}
		}
	}
	check(0) // first collection seeds every series at 0
	check(1)
	// An existing series still accumulates once the cap is reached.
	c.add(4, []attribute.KeyValue{attribute.Int("n", 0)})
	check(5)
}

func TestSubagentDisabledProviders(t *testing.T) {
	p := telemetry.Disabled()
	Emit(context.Background(), p, Emission{Metrics: []Metric{
		{Name: telemetry.MetricRunStepSubagents, Value: 1, Attrs: subAttrs("x")},
	}})
	subagentCounters.mu.Lock()
	defer subagentCounters.mu.Unlock()
	if _, ok := subagentCounters.byProviders[p]; ok {
		t.Fatal("disabled providers got a counter")
	}
}

func TestSubagentCounterPerProviders(t *testing.T) {
	a := telemetrytest.Install(t)
	first := subagentCounterFor(a.Providers)
	if subagentCounterFor(a.Providers) != first {
		t.Fatal("counter not stable per Providers")
	}
	b := telemetrytest.Install(t)
	if subagentCounterFor(b.Providers) == first {
		t.Fatal("distinct Providers share a counter")
	}
}

// The exported counter omits the retired domain and still seeds at zero.
// @spec-ref: openspec/specs/lotan/observability/tracing/spec.md#No fleet domain attribute
func TestEmittedSubagentPointsOmitRetiredDomain(t *testing.T) {
	rec := telemetrytest.Install(t)
	j := foldRich(t, map[string]any{"domain": "alpha"})
	e := foldFinal(j, nil)
	want := 0.0
	for _, m := range e.Metrics {
		if m.Name == telemetry.MetricRunStepSubagents {
			want += m.Value
		}
	}
	if want <= 0 {
		t.Fatalf("fixture honesty: folded subagent total = %v", want)
	}

	collect := func() (total int64, points int) {
		for _, sm := range rec.Collect(t).ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name != telemetry.MetricRunStepSubagents {
					continue
				}
				sum, ok := m.Data.(metricdata.Sum[int64])
				if !ok {
					t.Fatalf("subagents data = %T, want Sum[int64]", m.Data)
				}
				for _, dp := range sum.DataPoints {
					if _, ok := dp.Attributes.Value(attribute.Key("lotan." + "domain")); ok {
						t.Error("emitted point carries retired domain")
					}
					total += dp.Value
					points++
				}
			}
		}
		return total, points
	}

	Emit(context.Background(), rec.Providers, e)
	if total, points := collect(); points == 0 || total != 0 {
		t.Fatalf("first collection: %d points total %d, want series seeded at 0", points, total)
	}
	if total, _ := collect(); total != int64(want) {
		t.Fatalf("second collection total = %d, want %d", total, int64(want))
	}
}
