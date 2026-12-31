package sessiontrace

import (
	"context"
	"math"
	"reflect"
	"testing"

	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/telemetry"
)

func collectAllMetrics(t *testing.T, r *sdkmetric.ManualReader) map[string][]liveSeries {
	t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string][]liveSeries{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Gauge[int64]:
				for _, p := range d.DataPoints {
					out[m.Name] = append(out[m.Name], liveSeries{liveAttrMap(p.Attributes), float64(p.Value)})
				}
			case metricdata.Gauge[float64]:
				for _, p := range d.DataPoints {
					out[m.Name] = append(out[m.Name], liveSeries{liveAttrMap(p.Attributes), p.Value})
				}
			case metricdata.Sum[int64]:
				for _, p := range d.DataPoints {
					out[m.Name] = append(out[m.Name], liveSeries{liveAttrMap(p.Attributes), float64(p.Value)})
				}
			}
		}
	}
	return out
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Host disk gauges and reclaim counters (R5)
func TestLiveDiskGaugesAndZeroInodeOmission(t *testing.T) {
	l, r := liveNewHarness(t)

	in := []DiskMountSample{
		{
			Mount:          "repo",
			AvailableBytes: 1000,
			TotalBytes:     4000,
			FreeInodes:     50,
			TotalInodes:    200,
			InodesMeasured: true,
			Hold:           false,
		},
		{
			Mount:          "tmp",
			AvailableBytes: 500,
			TotalBytes:     1000,
			FreeInodes:     0,
			TotalInodes:    0,
			InodesMeasured: false,
			Hold:           true,
		},
		// Out-of-set mount labels (such as raw filesystem paths) must be dropped.
		{
			Mount:          "/var/tmp",
			AvailableBytes: 999,
			TotalBytes:     999,
		},
		// Duplicate valid mount: last valid entry wins.
		{
			Mount:          "repo",
			AvailableBytes: 2000,
			TotalBytes:     4000,
			FreeInodes:     60,
			TotalInodes:    200,
			InodesMeasured: true,
			Hold:           false,
		},
	}
	l.SetDisk(in)
	in[3].AvailableBytes = 0 // caller slice must not be retained

	got := collectAllMetrics(t, r)

	// Every disk gauge carries only lotan.disk.mount (no lotan.domain, paths, or session IDs).
	for _, name := range []string{
		telemetry.MetricHostDiskAvailableBytes,
		telemetry.MetricHostDiskTotalBytes,
		telemetry.MetricHostDiskFreeInodes,
		telemetry.MetricHostDiskTotalInodes,
		telemetry.MetricHostDiskHold,
	} {
		for _, s := range got[name] {
			if !reflect.DeepEqual(s.keys(), []string{string(telemetry.AttrDiskMount)}) {
				t.Fatalf("%s keys = %v, want [%s]", name, s.keys(), telemetry.AttrDiskMount)
			}
		}
	}

	byMount := func(name string) map[string]float64 {
		m := map[string]float64{}
		for _, s := range got[name] {
			m[s.attrs[string(telemetry.AttrDiskMount)]] = s.value
		}
		return m
	}

	if avail := byMount(telemetry.MetricHostDiskAvailableBytes); !reflect.DeepEqual(avail, map[string]float64{"repo": 2000, "tmp": 500}) {
		t.Fatalf("available_bytes = %v, want repo=2000 tmp=500", avail)
	}
	if total := byMount(telemetry.MetricHostDiskTotalBytes); !reflect.DeepEqual(total, map[string]float64{"repo": 4000, "tmp": 1000}) {
		t.Fatalf("total_bytes = %v, want repo=4000 tmp=1000", total)
	}
	if hold := byMount(telemetry.MetricHostDiskHold); !reflect.DeepEqual(hold, map[string]float64{"repo": 0, "tmp": 1}) {
		t.Fatalf("hold = %v, want repo=0 tmp=1", hold)
	}
	// tmp has InodesMeasured == false, so inode gauges must be omitted for tmp.
	if freeInodes := byMount(telemetry.MetricHostDiskFreeInodes); !reflect.DeepEqual(freeInodes, map[string]float64{"repo": 60}) {
		t.Fatalf("free_inodes = %v, want repo=60 only", freeInodes)
	}
	if totalInodes := byMount(telemetry.MetricHostDiskTotalInodes); !reflect.DeepEqual(totalInodes, map[string]float64{"repo": 200}) {
		t.Fatalf("total_inodes = %v, want repo=200 only", totalInodes)
	}

	// Clearing with nil removes all host disk gauge series.
	l.SetDisk(nil)
	cleared := collectAllMetrics(t, r)
	for _, name := range []string{
		telemetry.MetricHostDiskAvailableBytes,
		telemetry.MetricHostDiskTotalBytes,
		telemetry.MetricHostDiskFreeInodes,
		telemetry.MetricHostDiskTotalInodes,
		telemetry.MetricHostDiskHold,
	} {
		if len(cleared[name]) != 0 {
			t.Fatalf("%s after SetDisk(nil) = %v, want empty", name, cleared[name])
		}
	}
}

func TestLiveDiskGaugesClampUint64Overflow(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetDisk([]DiskMountSample{{
		Mount:          "state",
		AvailableBytes: math.MaxUint64,
		TotalBytes:     math.MaxUint64,
	}})
	got := collectAllMetrics(t, r)
	pts := got[telemetry.MetricHostDiskAvailableBytes]
	if len(pts) != 1 || pts[0].value != float64(math.MaxInt64) {
		t.Fatalf("available_bytes = %v, want clamped MaxInt64", pts)
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Host disk gauges and reclaim counters (R5)
func TestRecordDiskReclaimCounters(t *testing.T) {
	r := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(r))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	meter := mp.Meter("test")
	l := NewLive(meter)

	// Soft-tier pass freeing artifacts and gocache without errors.
	l.RecordDiskReclaim(context.Background(), DiskReclaimSample{
		Tier:    "soft",
		Outcome: "ok",
		ReclaimedBytes: map[string]int64{
			"artifacts":       1024,
			"gocache":         2048,
			"handoff_archive": 512,
			"tmp":             0,     // non-positive skipped
			"bench":           -100,  // negative skipped
			"custom_cache":    99999, // outside closed set skipped
		},
	})

	// Package-level helper with out-of-set tier/outcome normalizes to "unknown".
	RecordDiskReclaim(context.Background(), meter, DiskReclaimSample{
		Tier:    "bogus_tier",
		Outcome: "bogus_outcome",
	})

	// Nil meter / nil context are safe no-ops.
	RecordDiskReclaim(context.Background(), nil, DiskReclaimSample{Tier: "soft", Outcome: "ok"})

	got := collectAllMetrics(t, r)

	reclaimed := got[telemetry.MetricDiskReclaimedBytes]
	if len(reclaimed) != 3 {
		t.Fatalf("reclaimed_bytes series = %v, want 3 (artifacts, gocache, handoff_archive)", reclaimed)
	}
	gotBytes := map[string]float64{}
	for _, s := range reclaimed {
		wantKeys := []string{string(telemetry.AttrDiskCategory), string(telemetry.AttrDiskTier)}
		if !reflect.DeepEqual(s.keys(), wantKeys) {
			t.Fatalf("reclaimed_bytes keys = %v, want %v", s.keys(), wantKeys)
		}
		if s.attrs[string(telemetry.AttrDiskTier)] != "soft" {
			t.Fatalf("reclaimed_bytes tier = %q, want soft", s.attrs[string(telemetry.AttrDiskTier)])
		}
		gotBytes[s.attrs[string(telemetry.AttrDiskCategory)]] = s.value
	}
	if !reflect.DeepEqual(gotBytes, map[string]float64{"artifacts": 1024, "gocache": 2048, "handoff_archive": 512}) {
		t.Fatalf("reclaimed_bytes = %v, want artifacts=1024 gocache=2048 handoff_archive=512", gotBytes)
	}

	runs := got[telemetry.MetricDiskReclaimRuns]
	if len(runs) != 2 {
		t.Fatalf("reclaim_runs series = %v, want 2", runs)
	}
	gotRuns := map[string]float64{}
	for _, s := range runs {
		wantKeys := []string{string(telemetry.AttrDiskOutcome), string(telemetry.AttrDiskTier)}
		if !reflect.DeepEqual(s.keys(), wantKeys) {
			t.Fatalf("reclaim_runs keys = %v, want %v", s.keys(), wantKeys)
		}
		key := s.attrs[string(telemetry.AttrDiskTier)] + "/" + s.attrs[string(telemetry.AttrDiskOutcome)]
		gotRuns[key] = s.value
	}
	if !reflect.DeepEqual(gotRuns, map[string]float64{"soft/ok": 1, "unknown/unknown": 1}) {
		t.Fatalf("reclaim_runs = %v, want soft/ok=1 unknown/unknown=1", gotRuns)
	}
}
