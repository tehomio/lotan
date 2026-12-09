package sessiontrace

import (
	"slices"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/throttle"
	"github.com/tehomio/lotan/internal/usage"
)

func TestNativeQuotaGaugesAgeBetweenProbesAndCoexistWithPi(t *testing.T) {
	live, reader := liveNewHarness(t)
	live.SetUsageSeries([]UsageSeries{{Account: "pool", Window: "5h", Provider: "anthropic", Ratio: 0.2}})
	now := time.Now()
	s := usage.AgySample{SampledAtMs: now.UnixMilli(), Buckets: map[string]usage.AgyReading{"3p-5h": {Remaining: 1}}}
	live.SetAgyQuota(func() (throttle.AgyQuota, bool) { return throttle.AgyLimits(s, now, time.Minute), false })
	for _, state := range []string{"fresh", "stale"} {
		got := liveCollect(t, reader)
		pi := got[telemetry.MetricSubscriptionUsageRatio]
		if len(pi) != 1 || pi[0].attrs[string(telemetry.AttrUsageProvider)] != "anthropic" || pi[0].value != 0.2 {
			t.Fatalf("native sample affected Pi usage: %v", pi)
		}
		used := got[telemetry.MetricAgyUsageRatio]
		if len(used) != 1 || !slices.ContainsFunc(used, func(row liveSeries) bool {
			return row.attrs[string(telemetry.AttrUsageProvider)] == "agy-claude" && row.attrs[string(telemetry.AttrAgyBucket)] == "3p-5h" && row.value == 0 && row.attrs[string(telemetry.AttrUsageState)] == state
		}) {
			t.Fatalf("native usage missing or mislabeled: %v", used)
		}
		holds := got[telemetry.MetricAgyAdmissionHold]
		var want float64
		if state == "stale" {
			want = 1
		}
		if len(holds) != 4 || !slices.ContainsFunc(holds, func(row liveSeries) bool {
			return row.attrs[string(telemetry.AttrUsageWindow)] == "3p-5h" && row.value == want
		}) {
			t.Fatalf("%s hold not exported: %v", state, holds)
		}
		if health := got[telemetry.MetricAgyProbeHealthy]; len(health) != 1 || health[0].value != 0 {
			t.Fatalf("incomplete probe reported healthy: %v", health)
		}
		now = now.Add(2 * time.Minute)
	}
}
