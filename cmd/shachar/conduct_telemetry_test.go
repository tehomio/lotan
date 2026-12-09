package main

import (
	"bytes"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

func TestDirectTickSetsFleetWideGauges(t *testing.T) {
	rec := telemetrytest.Install(t)
	repo := writeTempRepo(t, minimalSchedulerTOML)
	state := filepath.Join(t.TempDir(), "state")
	cfg := config.DefaultConfig(repo)
	cfg.StateDir = state
	now := time.Now().UTC().Add(-time.Minute)
	st := store.New(cfg, func() time.Time { now = now.Add(time.Second); return now })
	_, err := st.Record(config.SchedulerRunID, events.FocusSet, map[string]any{
		"epic": "tevel-epic", "trace_id": "0123456789abcdef0123456789abcdef",
	}, events.ActorHuman)
	if err != nil {
		t.Fatal(err)
	}

	avail, total := 1234.0, 8192.0
	calls := 0
	old := directHostProbe
	t.Cleanup(func() { directHostProbe = old })
	directHostProbe = func() *pressure.Snapshot {
		calls++
		return &pressure.Snapshot{AvailableMB: &avail, TotalMB: &total}
	}

	var stderr bytes.Buffer
	if got := runTickSubcommand(nil, options{repo: repo, stateDir: state, multiplexer: "invalid-test-backend"}, "", io.Discard, &stderr); got != exitError {
		t.Fatalf("exit = %d, stderr = %s", got, stderr.String())
	}
	if !strings.Contains(stderr.String(), "multiplexer backend must be one of") || !strings.Contains(stderr.String(), "invalid-test-backend") {
		t.Fatalf("unexpected diagnostic: %s", stderr.String())
	}

	if calls != 1 {
		t.Fatalf("directHostProbe called %d times, want 1", calls)
	}
	got := map[string]float64{}
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if !strings.HasPrefix(m.Name, "tevel.host.") && m.Name != telemetry.MetricFocusActive {
				continue
			}
			var pts []metricdata.DataPoint[float64]
			switch g := m.Data.(type) {
			case metricdata.Gauge[float64]:
				pts = g.DataPoints
			case metricdata.Gauge[int64]:
				for _, p := range g.DataPoints {
					pts = append(pts, metricdata.DataPoint[float64]{Attributes: p.Attributes, Value: float64(p.Value)})
				}
			default:
				t.Fatalf("%s data is %T", m.Name, m.Data)
			}
			if len(pts) != 1 {
				t.Fatalf("%s points = %v", m.Name, pts)
			}
			if m.Name == telemetry.MetricFocusActive {
				if v, _ := pts[0].Attributes.Value(telemetry.AttrFocusEpic); v.AsString() != "tevel-epic" {
					t.Fatalf("focus attrs = %v", pts[0].Attributes)
				}
			}
			got[m.Name] = pts[0].Value
		}
	}
	want := map[string]float64{
		telemetry.MetricHostMemoryAvailableMB: 1234,
		telemetry.MetricFocusActive:           1,
	}
	if len(got) != len(want) {
		t.Fatalf("gauges = %v, want %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("gauges = %v, want %v", got, want)
		}
	}
	for _, s := range rec.Spans.GetSpans() {
		if strings.HasPrefix(s.Name, "focus") {
			t.Fatalf("direct tick exported span %q", s.Name)
		}
	}
}

// With a fleet registered the tick routes to the conductor rotation, which owns the
// fleet-wide gauges; the direct path must neither probe the host nor set a gauge.
func TestRegisteredTickDoesNotSetFleetWideGaugesFromTheDirectPath(t *testing.T) {
	rec := telemetrytest.Install(t)
	repo, state := t.TempDir(), t.TempDir()
	cfg := config.DefaultConfig(repo)
	cfg.StateDir = state
	if _, err := fleets.Register(state, conductRegistration("rust", "Rust", nil, fleets.SourceServe)); err != nil {
		t.Fatal(err)
	}
	st := store.New(cfg, nil)
	if _, err := st.Record(config.SchedulerRunID, events.FocusSet, map[string]any{"epic": "tevel-epic"}, events.ActorHuman); err != nil {
		t.Fatal(err)
	}

	calls := 0
	oldProbe, oldRotate, oldSeams := directHostProbe, conductorRotateOnce, seamsFor
	t.Cleanup(func() { directHostProbe, conductorRotateOnce, seamsFor = oldProbe, oldRotate, oldSeams })
	avail := 1234.0
	directHostProbe = func() *pressure.Snapshot { calls++; return &pressure.Snapshot{AvailableMB: &avail} }
	seamsFor = func(config.Config, *store.Store, options, string, bool, reload.Poller) conductor.Seams {
		return conductor.Seams{}
	}
	rotated := 0
	conductorRotateOnce = func(config.Config, *store.Store, conductor.Seams, bool, bool) (conductor.RotationOutcome, error) {
		rotated++
		return conductor.RotationOutcome{}, nil
	}

	if got := runTickSubcommand(nil, options{repo: repo, stateDir: state}, "", io.Discard, io.Discard); got != 0 {
		t.Fatal(got)
	}
	if rotated != 1 {
		t.Fatalf("rotation ran %d times, want 1", rotated)
	}
	if calls != 0 {
		t.Fatalf("directHostProbe called %d times on the registered path", calls)
	}
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if strings.HasPrefix(m.Name, "tevel.host.") || m.Name == telemetry.MetricFocusActive {
				t.Fatalf("registered tick set fleet-wide gauge %s", m.Name)
			}
		}
	}
}
