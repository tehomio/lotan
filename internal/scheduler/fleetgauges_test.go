package scheduler

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// fleetGaugePoint is one collected gauge data point.
type fleetGaugePoint struct {
	value float64
	attrs attribute.Set
}

// fleetGaugeCollect gathers every tevel.host.* and tevel.focus.* gauge series by metric name.
func fleetGaugeCollect(t *testing.T, rec *telemetrytest.Recorder) map[string][]fleetGaugePoint {
	t.Helper()
	out := map[string][]fleetGaugePoint{}
	rm := rec.Collect(t)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if !strings.HasPrefix(m.Name, "tevel.host.") && !strings.HasPrefix(m.Name, "tevel.focus.") {
				continue
			}
			switch g := m.Data.(type) {
			case metricdata.Gauge[float64]:
				for _, p := range g.DataPoints {
					out[m.Name] = append(out[m.Name], fleetGaugePoint{p.Value, p.Attributes})
				}
			case metricdata.Gauge[int64]:
				for _, p := range g.DataPoints {
					out[m.Name] = append(out[m.Name], fleetGaugePoint{float64(p.Value), p.Attributes})
				}
			default:
				t.Fatalf("%s data is %T", m.Name, m.Data)
			}
		}
	}
	return out
}

// fleetGaugeWantHost fails unless all four host gauges carry exactly the pinned snapshot
// values and no tevel.domain attribute.
func fleetGaugeWantHost(t *testing.T, got map[string][]fleetGaugePoint, want map[string]float64) {
	t.Helper()
	for name, v := range want {
		pts := got[name]
		if len(pts) != 1 || pts[0].value != v {
			t.Fatalf("%s = %v, want exactly one point of %v", name, pts, v)
		}
		if _, has := pts[0].attrs.Value("tevel.domain"); has {
			t.Fatalf("%s carries tevel.domain: %v", name, pts[0].attrs)
		}
	}
	for name := range got {
		if strings.HasPrefix(name, "tevel.host.") {
			if _, ok := want[name]; !ok {
				t.Fatalf("unexpected host series %s", name)
			}
		}
	}
}

func fleetGaugeFloat(v float64) *float64 { return &v }

func TestSetFleetWideGaugesSetsHostAndFocus(t *testing.T) {
	rec := telemetrytest.Install(t)
	live := SharedLive(telemetry.Current())
	live.SetRuns("", nil)
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = t.TempDir()
	base := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	st := store.New(cfg, func() time.Time { base = base.Add(time.Second); return base })
	now := base.Add(time.Minute)
	snap := &pressure.Snapshot{
		AvailableMB: fleetGaugeFloat(2048), TotalMB: fleetGaugeFloat(16384),
		SomeAvg10: fleetGaugeFloat(1.5), FullAvg10: fleetGaugeFloat(0.25),
	}
	allHost := map[string]float64{
		telemetry.MetricHostMemoryAvailableMB: 2048, telemetry.MetricHostMemoryTotalMB: 16384,
		telemetry.MetricHostMemoryPressureSomeAvg10: 1.5, telemetry.MetricHostMemoryPressureFullAvg10: 0.25,
	}

	if _, err := st.Record(config.SchedulerRunID, events.FocusSet, map[string]any{"epic": "tevel-epic"}, events.ActorHuman); err != nil {
		t.Fatal(err)
	}
	SetFleetWideGauges(live, st, snap, now)
	got := fleetGaugeCollect(t, rec)
	fleetGaugeWantHost(t, got, allHost)
	active := got[telemetry.MetricFocusActive]
	if len(active) != 1 || active[0].value != 1 {
		t.Fatalf("focus.active = %v", active)
	}
	if v, _ := active[0].attrs.Value(attribute.Key(telemetry.AttrFocusEpic)); v.AsString() != "tevel-epic" {
		t.Fatalf("focus epic attr = %v", active[0].attrs)
	}
	if len(got[telemetry.MetricFocusAgeSeconds]) != 1 {
		t.Fatalf("focus age = %v", got[telemetry.MetricFocusAgeSeconds])
	}

	// NaN reading: that gauge is absent, the others stay.
	nan := *snap
	nan.SomeAvg10 = fleetGaugeFloat(math.NaN())
	nan.FullAvg10 = fleetGaugeFloat(math.Inf(1))
	SetFleetWideGauges(live, st, &nan, now)
	partial := map[string]float64{
		telemetry.MetricHostMemoryAvailableMB: 2048, telemetry.MetricHostMemoryTotalMB: 16384,
	}
	fleetGaugeWantHost(t, fleetGaugeCollect(t, rec), partial)

	// -Inf reading: dropped like +Inf and NaN.
	ninf := *snap
	ninf.AvailableMB = fleetGaugeFloat(math.Inf(-1))
	SetFleetWideGauges(live, st, &ninf, now)
	fleetGaugeWantHost(t, fleetGaugeCollect(t, rec), map[string]float64{
		telemetry.MetricHostMemoryTotalMB:           16384,
		telemetry.MetricHostMemoryPressureSomeAvg10: 1.5, telemetry.MetricHostMemoryPressureFullAvg10: 0.25,
	})

	// Cleared focus: the series disappears.
	if _, err := st.Record(config.SchedulerRunID, events.FocusCleared, map[string]any{"epic": "tevel-epic"}, events.ActorHuman); err != nil {
		t.Fatal(err)
	}
	SetFleetWideGauges(live, st, snap, now)
	got = fleetGaugeCollect(t, rec)
	if len(got[telemetry.MetricFocusActive]) != 0 || len(got[telemetry.MetricFocusAgeSeconds]) != 0 {
		t.Fatalf("focus series survived the clear: %v", got)
	}
	fleetGaugeWantHost(t, got, allHost)

	// nil snapshot: no host series.
	SetFleetWideGauges(live, st, nil, now)
	fleetGaugeWantHost(t, fleetGaugeCollect(t, rec), map[string]float64{})
}

func TestFleetGaugesPerDrain(t *testing.T) {
	rec := telemetrytest.Install(t)
	live := SharedLive(telemetry.Current())
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = t.TempDir()
	base := time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC)
	st := store.New(cfg, func() time.Time { base = base.Add(time.Second); return base })

	if _, err := st.Record(config.SchedulerRunID, events.FocusSet, map[string]any{"epic": "tevel-ea"}, events.ActorHuman); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Record(config.SchedulerRunID, events.FocusSet,
		map[string]any{"epic": "tevel-eb", events.FocusSetModeKey: events.FocusSetModeAdd}, events.ActorHuman); err != nil {
		t.Fatal(err)
	}
	SetFleetWideGauges(live, st, nil, base.Add(time.Minute))

	active := fleetGaugeCollect(t, rec)[telemetry.MetricFocusActive]
	if len(active) != 2 {
		t.Fatalf("focus.active = %v, want one series per drain", active)
	}
	epics := map[string]bool{}
	for _, p := range active {
		v, _ := p.attrs.Value(attribute.Key(telemetry.AttrFocusEpic))
		epics[v.AsString()] = true
	}
	if !epics["tevel-ea"] || !epics["tevel-eb"] {
		t.Errorf("epic attrs = %v, want tevel-ea and tevel-eb", epics)
	}
}
