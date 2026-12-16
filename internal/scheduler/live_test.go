package scheduler

import (
	"testing"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

func TestSharedLiveIsOnePerProviders(t *testing.T) {
	a := telemetrytest.Install(t)
	first := SharedLive(a.Providers)
	if again := SharedLive(a.Providers); again != first {
		t.Fatal("same providers must return the identical Live")
	}
	b := telemetrytest.Install(t)
	if SharedLive(b.Providers) == first {
		t.Fatal("different providers must get a different Live")
	}
	if SharedLive(nil) != SharedLive(telemetry.Disabled()) {
		t.Fatal("nil providers must resolve to telemetry.Disabled()")
	}

	rec := telemetrytest.Install(t)
	SharedLive(rec.Providers).SetCandidates("rust", 3)
	rm := rec.Collect(t)
	found := false
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != "lotan.scheduler.candidates" {
				continue
			}
			g, ok := m.Data.(metricdata.Gauge[int64])
			if !ok {
				t.Fatalf("candidates data = %T, want Gauge[int64]", m.Data)
			}
			for _, dp := range g.DataPoints {
				if _, ok := dp.Attributes.Value("lotan.domain"); !ok && dp.Value == 3 {
					found = true
				}
			}
		}
	}
	if !found {
		t.Fatalf("no lotan.scheduler.candidates point without lotan.domain value 3 in %+v", rm)
	}
}
