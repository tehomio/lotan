package sessiontrace

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/telemetry"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

type liveSeries struct {
	attrs map[string]string
	value float64
}

func (s liveSeries) keys() []string {
	k := make([]string, 0, len(s.attrs))
	for key := range s.attrs {
		k = append(k, key)
	}
	sort.Strings(k)
	return k
}

func liveNewHarness(t *testing.T) (*Live, *sdkmetric.ManualReader) {
	t.Helper()
	r := sdkmetric.NewManualReader()
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithReader(r))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })
	return NewLive(mp.Meter("test")), r
}

func liveAttrMap(set attribute.Set) map[string]string {
	m := map[string]string{}
	for _, kv := range set.ToSlice() {
		m[string(kv.Key)] = kv.Value.String()
	}
	return m
}

func liveCollect(t *testing.T, r *sdkmetric.ManualReader) map[string][]liveSeries {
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
			}
		}
	}
	return out
}

func liveFull() RunGauge {
	return RunGauge{
		Bead: "tevel-1", Domain: "agentic", DrainEpic: "tevel-d", Epic: "tevel-e", EpicRoot: "tevel-r",
		State: StateWorking, Workflow: "build", Step: "impl", Round: 3, StepAge: 12.5, Idle: 4,
	}
}

func liveAssertKeys(t *testing.T, got map[string][]liveSeries, name string, want []string) {
	t.Helper()
	if len(got[name]) != 1 {
		t.Fatalf("%s: want 1 series, got %v", name, got[name])
	}
	if k := got[name][0].keys(); !reflect.DeepEqual(k, want) {
		t.Fatalf("%s keys = %v, want %v", name, k, want)
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Live per-active-run gauges (R5)
func TestLiveGaugesStopWhenTheRunEnds(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetRuns("agentic", []RunGauge{liveFull()})
	first := liveCollect(t, r)
	four := []string{"lotan.run.active", "lotan.run.step.age_seconds", "lotan.run.step.round", "lotan.run.idle_seconds"}
	for _, n := range four {
		if len(first[n]) != 1 || first[n][0].attrs["lotan.bead.id"] != "tevel-1" {
			t.Fatalf("fixture honesty: collection 1 missing %s: %v", n, first[n])
		}
	}
	l.SetRuns("agentic", nil)
	second := liveCollect(t, r)
	for _, n := range four {
		for _, s := range second[n] {
			if s.attrs["lotan.bead.id"] == "tevel-1" {
				t.Fatalf("%s still carries the ended bead", n)
			}
		}
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Scheduler metric attribute keys (R5)
func TestLiveSeriesAttributeKeys(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetRuns("agentic", []RunGauge{liveFull()})
	got := liveCollect(t, r)
	liveAssertKeys(t, got, "lotan.run.active", []string{
		"lotan.bead.id", "lotan.drain.epic", "lotan.epic.id", "lotan.epic.root",
		"lotan.run.state", "lotan.workflow", "lotan.workflow.step"})
	step := []string{"lotan.bead.id", "lotan.drain.epic", "lotan.workflow", "lotan.workflow.step"}
	liveAssertKeys(t, got, "lotan.run.step.age_seconds", step)
	liveAssertKeys(t, got, "lotan.run.step.round", step)
	liveAssertKeys(t, got, "lotan.run.idle_seconds", []string{"lotan.bead.id", "lotan.drain.epic"})
	if got["lotan.run.step.round"][0].value != 3 || got["lotan.run.step.age_seconds"][0].value != 12.5 {
		t.Fatalf("values: %v %v", got["lotan.run.step.round"], got["lotan.run.step.age_seconds"])
	}

	l.SetRuns("agentic", []RunGauge{{Bead: "tevel-2", State: StateStalled, Idle: 1}})
	got = liveCollect(t, r)
	liveAssertKeys(t, got, "lotan.run.active", []string{"lotan.bead.id", "lotan.run.state"})
	liveAssertKeys(t, got, "lotan.run.idle_seconds", []string{"lotan.bead.id"})
	if len(got["lotan.run.step.age_seconds"]) != 0 || len(got["lotan.run.step.round"]) != 0 {
		t.Fatal("a run with no step must have no age/round series")
	}
}

func TestLiveDomainsAreIndependent(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetRuns("a", []RunGauge{{Bead: "tevel-a"}})
	l.SetRuns("b", []RunGauge{{Bead: "tevel-b"}})
	l.SetRuns("a", []RunGauge{{Bead: "tevel-a2"}})
	got := liveCollect(t, r)["lotan.run.active"]
	if len(got) != 2 {
		t.Fatalf("want 2 series, got %v", got)
	}
	beads := []string{got[0].attrs["lotan.bead.id"], got[1].attrs["lotan.bead.id"]}
	sort.Strings(beads)
	if !reflect.DeepEqual(beads, []string{"tevel-a2", "tevel-b"}) {
		t.Fatalf("beads = %v", beads)
	}
}

func TestLiveSetRunsCopiesItsInput(t *testing.T) {
	l, r := liveNewHarness(t)
	in := []RunGauge{{Bead: "tevel-1"}}
	l.SetRuns("d", in)
	in[0].Bead = "tevel-2"
	if got := liveCollect(t, r)["lotan.run.active"]; got[0].attrs["lotan.bead.id"] != "tevel-1" {
		t.Fatalf("snapshot aliased the caller slice: %v", got)
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Host and subscription gauges (R5)
func TestLiveHostSeriesCarryNoAttributes(t *testing.T) {
	l, r := liveNewHarness(t)
	a, tot := 100.0, 200.0
	l.SetHost(HostSample{AvailableMB: &a, TotalMB: &tot})
	got := liveCollect(t, r)
	if len(got["lotan.host.memory.available_mb"]) != 1 || got["lotan.host.memory.available_mb"][0].value != a || len(got["lotan.host.memory.total_mb"]) != 0 || len(got["lotan.run.active"]) != 0 {
		t.Fatalf("pre-publication gauges: %v", got)
	}
	l.SetRuns("", nil)
	got = liveCollect(t, r)
	if len(got["lotan.host.memory.total_mb"]) != 1 || got["lotan.host.memory.total_mb"][0].value != tot || len(got["lotan.run.active"]) != 0 {
		t.Fatalf("empty publication gauges: %v", got)
	}
	for _, n := range []string{"lotan.host.memory.available_mb", "lotan.host.memory.total_mb"} {
		if len(got[n]) != 1 || len(got[n][0].attrs) != 0 {
			t.Fatalf("%s: %v", n, got[n])
		}
	}
	for _, n := range []string{"lotan.host.memory.pressure.some_avg10", "lotan.host.memory.pressure.full_avg10"} {
		if len(got[n]) != 0 {
			t.Fatalf("nil field produced %s: %v", n, got[n])
		}
	}
}

func TestLiveFirstRunPublishesTotalUntilCleared(t *testing.T) {
	l, r := liveNewHarness(t)
	total := 200.0
	l.SetHost(HostSample{TotalMB: &total})
	before := liveCollect(t, r)
	if len(before["lotan.host.memory.total_mb"]) != 0 || len(before["lotan.run.active"]) != 0 {
		t.Fatalf("pre-publication gauges: %v", before)
	}
	l.SetRuns("agentic", []RunGauge{{Bead: "tevel-1", State: StateWaitingInput}})
	got := liveCollect(t, r)
	active := got["lotan.run.active"]
	if len(active) != 1 || active[0].value != 1 || active[0].attrs["lotan.bead.id"] != "tevel-1" || active[0].attrs["lotan.run.state"] != StateWaitingInput || len(got["lotan.host.memory.total_mb"]) != 1 || got["lotan.host.memory.total_mb"][0].value != total {
		t.Fatalf("published gauges: %v", got)
	}
	l.SetRuns("agentic", nil)
	got = liveCollect(t, r)
	if len(got["lotan.run.active"]) != 0 || len(got["lotan.host.memory.total_mb"]) != 1 || got["lotan.host.memory.total_mb"][0].value != total {
		t.Fatalf("cleared gauges: %v", got)
	}
}

func TestLiveCandidates(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetCandidates("agentic", 4)
	l.SetCandidates("", 1)
	got := liveCollect(t, r)["lotan.scheduler.candidates"]
	if len(got) != 1 || got[0].value != 5 || len(got[0].attrs) != 0 {
		t.Fatalf("candidates = %v, want one unlabelled total of 5", got)
	}
}

func TestLiveUsagePresentThenAbsent(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetUsageSeries([]UsageSeries{{Account: "anthropic", Window: "5h", Ratio: 0.5}})
	got := liveCollect(t, r)["lotan.subscription.usage_ratio"]
	if len(got) != 1 || got[0].value != 0.5 ||
		!reflect.DeepEqual(got[0].keys(), []string{"lotan.usage.account", "lotan.usage.window"}) {
		t.Fatalf("got %v", got)
	}
	l.SetUsageSeries(nil)
	if got := liveCollect(t, r)["lotan.subscription.usage_ratio"]; len(got) != 0 {
		t.Fatalf("still present: %v", got)
	}
}

// liveUsageByLabel keys the collected usage_ratio series by "account/window".
func liveUsageByLabel(t *testing.T, r *sdkmetric.ManualReader) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	for _, s := range liveCollect(t, r)["lotan.subscription.usage_ratio"] {
		k := s.attrs["lotan.usage.account"] + "/" + s.attrs["lotan.usage.window"]
		if _, dup := out[k]; dup {
			t.Fatalf("duplicate usage series %s", k)
		}
		out[k] = s.value
	}
	return out
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Host and subscription gauges (R5)
func TestLiveUsageSeriesCarryAccountAndWindow(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetUsageSeries([]UsageSeries{
		{Account: "anthropic", Window: "five_hour", Ratio: 0.4},
		{Account: "anthropic-account-2", Window: "seven_day", Ratio: 0.7},
		{Account: "pool", Window: "five_hour", Ratio: 0.4},
	})
	got := liveCollect(t, r)["lotan.subscription.usage_ratio"]
	if len(got) != 3 {
		t.Fatalf("want 3 series, got %v", got)
	}
	for _, s := range got {
		if !reflect.DeepEqual(s.keys(), []string{"lotan.usage.account", "lotan.usage.window"}) {
			t.Fatalf("series keys = %v, want account and window", s.keys())
		}
	}
	want := map[string]float64{
		"anthropic/five_hour": 0.4, "anthropic-account-2/seven_day": 0.7, "pool/five_hour": 0.4,
	}
	if by := liveUsageByLabel(t, r); !reflect.DeepEqual(by, want) {
		t.Fatalf("series = %v, want %v", by, want)
	}
}

func TestLiveUsageSeriesReplaceTheSet(t *testing.T) {
	l, r := liveNewHarness(t)
	in := []UsageSeries{
		{Account: "anthropic-account-2", Window: "five_hour", Ratio: 0.2},
		{Account: "anthropic", Window: "five_hour", Ratio: 0.1},
	}
	l.SetUsageSeries(in)
	in[0].Ratio = 0.9 // the caller's slice is copied, not retained
	if by := liveUsageByLabel(t, r); !reflect.DeepEqual(by, map[string]float64{
		"anthropic/five_hour": 0.1, "anthropic-account-2/five_hour": 0.2,
	}) {
		t.Fatalf("first set = %v", by)
	}
	l.SetUsageSeries([]UsageSeries{{Account: "anthropic", Window: "seven_day", Ratio: 0.3}})
	if by := liveUsageByLabel(t, r); !reflect.DeepEqual(by, map[string]float64{"anthropic/seven_day": 0.3}) {
		t.Fatalf("replaced set = %v, want only anthropic/seven_day (every other series ends)", by)
	}
}

func TestLiveUsageSeriesDropUnsafeTokens(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetUsageSeries([]UsageSeries{
		{Account: "someone@example.com", Window: "five_hour", Ratio: 0.5},
		{Account: "Upper", Window: "five_hour", Ratio: 0.5},
		{Account: "has space", Window: "five_hour", Ratio: 0.5},
		{Account: "", Window: "five_hour", Ratio: 0.5},
		{Account: "anthropic", Window: "bad window", Ratio: 0.5},
		{Account: "anthropic", Window: "", Ratio: 0.5},
		{Account: "anthropic", Window: "five_hour", Ratio: 0.6},
	})
	if by := liveUsageByLabel(t, r); !reflect.DeepEqual(by, map[string]float64{"anthropic/five_hour": 0.6}) {
		t.Fatalf("series = %v, want only the safe anthropic/five_hour", by)
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Live per-active-run gauges (R5)
func TestLiveFocus(t *testing.T) {
	l, r := liveNewHarness(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return base.Add(90 * time.Second) }

	l.SetFocuses([]FocusSample{{Epic: "tevel-e", Since: base}})
	got := liveCollect(t, r)
	liveAssertKeys(t, got, "lotan.focus.active", []string{"lotan.focus.epic"})
	liveAssertKeys(t, got, "lotan.focus.age_seconds", []string{"lotan.focus.epic"})
	if got["lotan.focus.age_seconds"][0].value != 90 || got["lotan.focus.active"][0].value != 1 {
		t.Fatalf("got %v", got)
	}

	l.SetFocuses([]FocusSample{{Epic: "tevel-e", Since: base.Add(time.Hour)}}) // since in the future clamps to 0
	if v := liveCollect(t, r)["lotan.focus.age_seconds"][0].value; v != 0 {
		t.Fatalf("age = %v, want 0", v)
	}

	l.SetFocuses(nil)
	got = liveCollect(t, r)
	if len(got["lotan.focus.active"])+len(got["lotan.focus.age_seconds"]) != 0 {
		t.Fatalf("cleared focus still present: %v", got)
	}

	l.SetFocuses([]FocusSample{{Epic: "bad epic!", Since: base}})
	got = liveCollect(t, r)
	if len(got["lotan.focus.active"])+len(got["lotan.focus.age_seconds"]) != 0 {
		t.Fatalf("invalid epic produced series: %v", got)
	}
}

func TestLiveNilSafety(t *testing.T) {
	var l *Live
	l.SetRuns("d", []RunGauge{{Bead: "x"}})
	l.SetHost(HostSample{})
	l.SetDisk([]DiskMountSample{{Mount: "repo", AvailableBytes: 1, TotalBytes: 2}})
	l.RecordDiskReclaim(context.Background(), DiskReclaimSample{Tier: "soft", Outcome: "ok"})
	l.SetCandidates("d", 1)
	l.SetUsageSeries([]UsageSeries{{Account: "a", Window: "w", Ratio: 1}})
	l.SetFocuses([]FocusSample{{Epic: "e", Since: time.Now()}})
	l.SetAccountStates([]AccountState{{Account: "a", State: "fresh"}})

	n := NewLive(nil)
	n.SetRuns("d", []RunGauge{{Bead: "x"}})
	n.SetHost(HostSample{})
	n.SetDisk([]DiskMountSample{{Mount: "repo", AvailableBytes: 1, TotalBytes: 2}})
	n.RecordDiskReclaim(context.Background(), DiskReclaimSample{Tier: "soft", Outcome: "ok"})
	n.SetCandidates("d", 1)
	n.SetUsageSeries([]UsageSeries{{Account: "a", Window: "w", Ratio: 1}})
	n.SetFocuses([]FocusSample{{Epic: "e", Since: time.Now()}})
	n.SetAccountStates([]AccountState{{Account: "a", State: "fresh"}})
}

func TestLiveConcurrentSetAndCollect(t *testing.T) {
	l, r := liveNewHarness(t)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f := 1.0
			for j := 0; j < 100; j++ {
				l.SetRuns("d", []RunGauge{liveFull()})
				l.SetHost(HostSample{AvailableMB: &f})
				l.SetCandidates("d", j)
				var series []UsageSeries
				if j%2 == 0 {
					series = []UsageSeries{{Account: "a", Window: "w", Ratio: f}}
				}
				l.SetUsageSeries(series)
				var focuses []FocusSample
				if j%2 == 0 {
					focuses = []FocusSample{{Epic: "tevel-e", Since: time.Now()}}
				}
				l.SetFocuses(focuses)
				var states []AccountState
				if j%2 == 0 {
					states = []AccountState{{Account: "a", State: "fresh"}}
				}
				l.SetAccountStates(states)
				var disk []DiskMountSample
				if j%2 == 0 {
					disk = []DiskMountSample{{Mount: "repo", AvailableBytes: 100, TotalBytes: 200, FreeInodes: 10, TotalInodes: 20, InodesMeasured: true}}
				}
				l.SetDisk(disk)
			}
		}()
	}
	for j := 0; j < 50; j++ {
		liveCollect(t, r)
	}
	wg.Wait()
}

func TestLiveObservesOneSeriesPerDrain(t *testing.T) {
	l, r := liveNewHarness(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return base.Add(100 * time.Second) }

	l.SetFocuses([]FocusSample{
		{Epic: "tevel-a", Since: base.Add(40 * time.Second)},
		{Epic: "bad epic!", Since: base},
		{Epic: "tevel-b", Since: base.Add(70 * time.Second)},
	})
	got := liveCollect(t, r)
	for _, name := range []string{"lotan.focus.active", "lotan.focus.age_seconds"} {
		if len(got[name]) != 2 {
			t.Fatalf("%s series = %v, want 2", name, got[name])
		}
	}
	byEpic := map[string]float64{}
	for _, s := range got["lotan.focus.age_seconds"] {
		byEpic[s.attrs["lotan.focus.epic"]] = s.value
	}
	if byEpic["tevel-a"] != 60 || byEpic["tevel-b"] != 30 || len(byEpic) != 2 {
		t.Fatalf("ages = %v", byEpic)
	}
	for _, s := range got["lotan.focus.active"] {
		if s.value != 1 {
			t.Fatalf("active = %v", s)
		}
	}

	l.SetFocuses([]FocusSample{{Epic: "tevel-a", Since: base}})
	got = liveCollect(t, r)
	if len(got["lotan.focus.active"]) != 1 || len(got["lotan.focus.age_seconds"]) != 1 {
		t.Fatalf("one sample left: %v", got)
	}

	l.SetFocuses(nil)
	got = liveCollect(t, r)
	if len(got["lotan.focus.active"])+len(got["lotan.focus.age_seconds"]) != 0 {
		t.Fatalf("cleared: %v", got)
	}

	var nilLive *Live
	nilLive.SetFocuses([]FocusSample{{Epic: "tevel-a"}})
}

// TestLiveObservesEveryDrainUncapped pins tevel-26o2o1.7's decision that the
// focus gauges carry one series per open drain with no per-drain cap: a cap
// added here must revisit that decision (see liveObserveFocus).
func TestLiveObservesEveryDrainUncapped(t *testing.T) {
	l, r := liveNewHarness(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return base }

	const drains = 64
	samples := make([]FocusSample, drains)
	for i := range samples {
		samples[i] = FocusSample{Epic: fmt.Sprintf("tevel-e%d", i), Since: base}
	}
	l.SetFocuses(samples)
	got := liveCollect(t, r)
	for _, name := range []string{"lotan.focus.active", "lotan.focus.age_seconds"} {
		if len(got[name]) != drains {
			t.Fatalf("%s series = %d, want %d (one per drain, uncapped)", name, len(got[name]), drains)
		}
	}
}

func TestLiveSetFocusesCopiesItsInput(t *testing.T) {
	l, r := liveNewHarness(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return base.Add(100 * time.Second) }

	in := []FocusSample{{Epic: "tevel-a", Since: base.Add(40 * time.Second)}}
	l.SetFocuses(in)
	in[0].Epic = "tevel-z"
	in[0].Since = base.Add(90 * time.Second)

	got := liveCollect(t, r)
	series := got["lotan.focus.age_seconds"]
	if len(series) != 1 || series[0].attrs["lotan.focus.epic"] != "tevel-a" || series[0].value != 60 {
		t.Fatalf("gauges followed the caller's slice: %v", series)
	}
}

func TestLiveUsageSeriesCarryState(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetUsageSeries([]UsageSeries{
		{Account: "anthropic", Window: "five_hour", State: telemetry.UsageStateFresh, Ratio: 0.4},
		{Account: "anthropic-account-2", Window: "seven_day", State: telemetry.UsageStateStale, Ratio: 0.7},
		{Account: "pool", Window: "five_hour", Ratio: 0.4},
	})
	got := liveCollect(t, r)["lotan.subscription.usage_ratio"]
	if len(got) != 3 {
		t.Fatalf("want 3 series, got %v", got)
	}
	states := map[string]string{}
	for _, s := range got {
		acct := s.attrs["lotan.usage.account"]
		if acct == "pool" {
			if !reflect.DeepEqual(s.keys(), []string{"lotan.usage.account", "lotan.usage.window"}) {
				t.Fatalf("pool keys = %v, want no state", s.keys())
			}
			continue
		}
		if !reflect.DeepEqual(s.keys(), []string{"lotan.usage.account", "lotan.usage.state", "lotan.usage.window"}) {
			t.Fatalf("series keys = %v", s.keys())
		}
		states[acct] = s.attrs["lotan.usage.state"]
	}
	if want := map[string]string{"anthropic": telemetry.UsageStateFresh, "anthropic-account-2": telemetry.UsageStateStale}; !reflect.DeepEqual(states, want) {
		t.Fatalf("states = %v, want %v", states, want)
	}
}

func TestLiveUsageSeriesDropUnsafeState(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetUsageSeries([]UsageSeries{
		{Account: "a", Window: "five_hour", State: "Bad State", Ratio: 0.1},
		{Account: "b", Window: "five_hour", State: "", Ratio: 0.2},
		{Account: "c", Window: "five_hour", State: telemetry.UsageStateStale, Ratio: 0.3},
	})
	if by := liveUsageByLabel(t, r); !reflect.DeepEqual(by, map[string]float64{"b/five_hour": 0.2, "c/five_hour": 0.3}) {
		t.Fatalf("series = %v, want b and c only", by)
	}
}

func liveAccountStates(t *testing.T, r *sdkmetric.ManualReader) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, s := range liveCollect(t, r)["lotan.subscription.account_state"] {
		if s.value != 1 {
			t.Fatalf("account_state value = %v, want 1", s.value)
		}
		if !reflect.DeepEqual(s.keys(), []string{"lotan.usage.account", "lotan.usage.state"}) {
			t.Fatalf("account_state keys = %v", s.keys())
		}
		out[s.attrs["lotan.usage.account"]] = s.attrs["lotan.usage.state"]
	}
	return out
}

func TestLiveAccountStates(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetAccountStates([]AccountState{{Account: "anthropic-account-2", State: telemetry.UsageStateStale}, {Account: "anthropic", State: telemetry.UsageStateFresh}})
	if got := liveAccountStates(t, r); !reflect.DeepEqual(got, map[string]string{"anthropic": telemetry.UsageStateFresh, "anthropic-account-2": telemetry.UsageStateStale}) {
		t.Fatalf("first set = %v", got)
	}
	l.SetAccountStates([]AccountState{{Account: "anthropic", State: telemetry.UsageStateAbsent}})
	if got := liveAccountStates(t, r); !reflect.DeepEqual(got, map[string]string{"anthropic": telemetry.UsageStateAbsent}) {
		t.Fatalf("replaced set = %v", got)
	}
	l.SetAccountStates(nil)
	if got := liveAccountStates(t, r); len(got) != 0 {
		t.Fatalf("after nil = %v, want none", got)
	}
}

func TestLiveAccountStatesDropUnsafeAndDedupe(t *testing.T) {
	l, r := liveNewHarness(t)
	in := []AccountState{
		{Account: "someone@example.com", State: telemetry.UsageStateFresh},
		{Account: "empty-state", State: ""},
		{Account: "bad-state", State: "Bad"},
		{Account: "dup", State: telemetry.UsageStateFresh},
		{Account: "dup", State: telemetry.UsageStateStale},
		{Account: "ok", State: telemetry.UsageStateStale},
	}
	l.SetAccountStates(in)
	in[4].State = telemetry.UsageStateAbsent // the caller's slice is copied, not retained
	if got := liveAccountStates(t, r); !reflect.DeepEqual(got, map[string]string{"dup": telemetry.UsageStateStale, "ok": telemetry.UsageStateStale}) {
		t.Fatalf("states = %v", got)
	}
}

func TestLiveAccountStatesUnsafeAfterSafeDuplicateKeepsSafe(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetAccountStates([]AccountState{
		{Account: "dup", State: telemetry.UsageStateFresh},
		{Account: "dup", State: "Bad"},
	})
	if got := liveAccountStates(t, r); !reflect.DeepEqual(got, map[string]string{"dup": "fresh"}) {
		t.Fatalf("states = %v, want the safe duplicate kept", got)
	}
}

func TestLiveAccountStatesSortedByAccount(t *testing.T) {
	l, _ := liveNewHarness(t)
	var in, want []AccountState
	for i := 0; i < 24; i++ {
		want = append(want, AccountState{Account: fmt.Sprintf("acct-%02d", i), State: "fresh"})
	}
	// A fixed stride coprime with 24 yields a deterministic shuffle.
	for i := 0; i < 24; i++ {
		in = append(in, want[(i*7+3)%24])
	}
	l.SetAccountStates(in)
	l.mu.Lock()
	got := append([]AccountState(nil), l.accounts...)
	l.mu.Unlock()
	if !sort.SliceIsSorted(got, func(i, j int) bool { return got[i].Account < got[j].Account }) {
		t.Fatalf("accounts not sorted: %v", got)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("accounts = %v, want %v", got, want)
	}
}

func TestLiveNoThrottleHeldSeries(t *testing.T) {
	l, r := liveNewHarness(t)
	l.SetUsageSeries([]UsageSeries{{Account: "a", Window: "w", State: telemetry.UsageStateFresh, Ratio: 1}})
	l.SetAccountStates([]AccountState{{Account: "a", State: telemetry.UsageStateFresh}})
	if got, ok := liveCollect(t, r)["lotan.subscription.throttle_held"]; ok {
		t.Fatalf("throttle_held series = %v, want none", got)
	}
}
