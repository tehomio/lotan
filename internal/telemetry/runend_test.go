package telemetry_test

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// point is one exported data point: its instrument, attributes as a map and
// value (a histogram point's sum, with count).
type point struct {
	name  string
	attrs map[string]string
	value float64
	count uint64
	hist  bool
	unit  string
}

func runEndPoints(t *testing.T, rec *telemetrytest.Recorder) []point {
	t.Helper()
	rm := rec.Collect(t)
	var out []point
	attrMap := func(s attribute.Set) map[string]string {
		m := map[string]string{}
		for _, kv := range s.ToSlice() {
			m[string(kv.Key)] = kv.Value.String()
		}
		return m
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range d.DataPoints {
					out = append(out, point{name: m.Name, attrs: attrMap(dp.Attributes), value: float64(dp.Value), unit: m.Unit})
				}
			case metricdata.Histogram[float64]:
				for _, dp := range d.DataPoints {
					out = append(out, point{name: m.Name, attrs: attrMap(dp.Attributes), value: dp.Sum, count: dp.Count, hist: true, unit: m.Unit})
				}
			}
		}
	}
	return out
}

func named(pts []point, name string) []point {
	var out []point
	for _, p := range pts {
		if p.name == name {
			out = append(out, p)
		}
	}
	return out
}

// byAttr indexes the points of one instrument by the value of key.
func byAttr(t *testing.T, pts []point, key string) map[string]point {
	t.Helper()
	out := map[string]point{}
	for _, p := range pts {
		v, ok := p.attrs[key]
		if !ok {
			t.Fatalf("%s point has no %s attribute: %v", p.name, key, p.attrs)
		}
		if _, dup := out[v]; dup {
			t.Fatalf("two %s points with %s=%s", p.name, key, v)
		}
		out[v] = p
	}
	return out
}

const goodFingerprint = "0123456789ab"

func buildRunEnd() telemetry.RunEnd {
	return telemetry.RunEnd{
		Workflow:    "build",
		Lane:        "direct",
		Outcome:     "landed",
		Fingerprint: goodFingerprint,
		TimeSeconds: map[string]float64{
			"human_wait": 100, "ci_merge_wait": 50.5, "scheduler_overhead": 10,
			"agent_active": 300.25, "unattributed": 4,
		},
		PhaseActiveSeconds: map[string]float64{"plan": 60, "implement": 200, "review": 40.25, "close": 0},
		TokensByPhase: map[string]map[string]int64{
			"implement": {"input": 1000, "output": 200, "cache_read": 5000, "cache_write": 300, "reasoning": 0},
			"review":    {"input": 10},
		},
		Findings: map[string]int64{"build:must-fix": 2, "research:material": 3, "nit": 1, "build:should-fix": 0},
	}
}

func commonAttrs(workflow, lane, outcome, fingerprint string) map[string]string {
	return map[string]string{
		"lotan.workflow":           workflow,
		"lotan.build.lane":         lane,
		"outcome":                  outcome,
		"lotan.config.fingerprint": fingerprint,
		"lotan.version":            telemetrytest.Version,
	}
}

func withAttrs(base map[string]string, kv ...string) map[string]string {
	out := map[string]string{}
	for k, v := range base {
		out[k] = v
	}
	for i := 0; i < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

func TestRecordRunEndExportsTheRunEndPoints(t *testing.T) {
	rec := telemetrytest.Install(t)
	telemetry.RecordRunEnd(context.Background(), rec.Providers.Meter(), buildRunEnd())
	pts := runEndPoints(t, rec)
	base := commonAttrs("build", "direct", "landed", goodFingerprint)

	records := named(pts, telemetry.MetricRunRecords)
	if len(records) != 1 || records[0].value != 1 || records[0].unit != "{run}" || !equalAttrs(records[0].attrs, base) {
		t.Fatalf("lotan.run.records = %+v, want one +1 {run} point with %v", records, base)
	}

	times := named(pts, telemetry.MetricRunTime)
	if len(times) != 5 {
		t.Fatalf("lotan.run.time points = %+v, want one per class", times)
	}
	sum := 0.0
	for _, p := range times {
		sum += p.value
		if !p.hist || p.count != 1 || p.unit != "s" {
			t.Errorf("lotan.run.time point %+v, want a one-observation histogram in s", p)
		}
		class := p.attrs["lotan.run.time.class"]
		if !equalAttrs(p.attrs, withAttrs(base, "lotan.run.time.class", class)) {
			t.Errorf("lotan.run.time attrs = %v", p.attrs)
		}
	}
	if want := 464.75; sum != want {
		t.Errorf("lotan.run.time sums to %v, want the input %v", sum, want)
	}
	wantClass := map[string]float64{"human_wait": 100, "ci_merge_wait": 50.5, "scheduler_overhead": 10, "agent_active": 300.25, "unattributed": 4}
	for class, p := range byAttr(t, times, "lotan.run.time.class") {
		if p.value != wantClass[class] {
			t.Errorf("class %s = %v, want %v", class, p.value, wantClass[class])
		}
	}

	phases := byAttr(t, named(pts, telemetry.MetricRunPhaseActive), "lotan.workflow.phase")
	if len(phases) != 3 {
		t.Fatalf("lotan.run.phase.active phases = %v, want plan, implement and review (a zero phase records nothing)", phases)
	}
	for phase, want := range map[string]float64{"plan": 60, "implement": 200, "review": 40.25} {
		p := phases[phase]
		if p.value != want || !p.hist || p.unit != "s" || !equalAttrs(p.attrs, withAttrs(base, "lotan.workflow.phase", phase)) {
			t.Errorf("phase %s point = %+v, want sum %v with the common attrs", phase, p, want)
		}
	}

	tokens := named(pts, telemetry.MetricRunTokens)
	gotTokens := map[string]float64{}
	for _, p := range tokens {
		if p.unit != "{token}" {
			t.Errorf("tokens unit = %q", p.unit)
		}
		if !equalAttrs(p.attrs, withAttrs(base, "lotan.workflow.phase", p.attrs["lotan.workflow.phase"], "lotan.token.type", p.attrs["lotan.token.type"])) {
			t.Errorf("tokens attrs = %v", p.attrs)
		}
		gotTokens[p.attrs["lotan.workflow.phase"]+"/"+p.attrs["lotan.token.type"]] = p.value
	}
	wantTokens := map[string]float64{
		"implement/input": 1000, "implement/output": 200, "implement/cache_read": 5000, "implement/cache_write": 300, "review/input": 10,
	}
	if !equalFloats(gotTokens, wantTokens) {
		t.Errorf("tokens = %v, want %v (zero counts are not added)", gotTokens, wantTokens)
	}

	findings := byAttr(t, named(pts, telemetry.MetricRunReviewFindings), "lotan.review.severity")
	wantFindings := map[string]float64{"must-fix": 2, "material": 3, "nit": 1}
	if len(findings) != len(wantFindings) {
		t.Fatalf("findings = %v, want severities %v", findings, wantFindings)
	}
	for sev, want := range wantFindings {
		p := findings[sev]
		if p.value != want || p.unit != "{finding}" || !equalAttrs(p.attrs, withAttrs(base, "lotan.review.severity", sev)) {
			t.Errorf("severity %s point = %+v, want %v", sev, p, want)
		}
	}
}

func TestRecordRunEndMapsValuesOutsideTheClosedSetsAway(t *testing.T) {
	rec := telemetrytest.Install(t)
	telemetry.RecordRunEnd(context.Background(), rec.Providers.Meter(), telemetry.RunEnd{
		Workflow:           "Frobnicate",
		Lane:               "weird",
		Outcome:            "Not A Token!",
		Fingerprint:        "ABCDEF012345",
		TimeSeconds:        map[string]float64{"coffee_break": 7},
		PhaseActiveSeconds: map[string]float64{"deep-thought": 3},
		TokensByPhase:      map[string]map[string]int64{"nap": {"thoughts": 4}},
		Findings:           map[string]int64{"build:blocker": 2, "": 1, "a:b:must-fix": 5},
	})
	pts := runEndPoints(t, rec)
	base := commonAttrs("unknown", "unknown", "unknown", "unknown")
	for _, name := range []string{telemetry.MetricRunRecords, telemetry.MetricRunTime, telemetry.MetricRunPhaseActive, telemetry.MetricRunTokens, telemetry.MetricRunReviewFindings} {
		got := named(pts, name)
		if len(got) == 0 {
			t.Fatalf("no %s point", name)
		}
		for _, p := range got {
			for k, v := range base {
				if p.attrs[k] != v {
					t.Errorf("%s %s = %q, want %q", name, k, p.attrs[k], v)
				}
			}
		}
	}
	if p := named(pts, telemetry.MetricRunTime); len(p) != 1 || p[0].attrs["lotan.run.time.class"] != "unknown" {
		t.Errorf("time points = %+v, want one with class unknown", p)
	}
	if p := named(pts, telemetry.MetricRunPhaseActive); len(p) != 1 || p[0].attrs["lotan.workflow.phase"] != "unknown" {
		t.Errorf("phase points = %+v, want one with phase unknown", p)
	}
	if p := named(pts, telemetry.MetricRunTokens); len(p) != 1 || p[0].attrs["lotan.workflow.phase"] != "unknown" || p[0].attrs["lotan.token.type"] != "unknown" {
		t.Errorf("token points = %+v, want one with phase and type unknown", p)
	}
	sev := byAttr(t, named(pts, telemetry.MetricRunReviewFindings), "lotan.review.severity")
	if len(sev) != 2 || sev["other"].value != 3 || sev["must-fix"].value != 5 {
		t.Errorf("severity points = %+v, want other=3 (blocker and empty) and must-fix=5", sev)
	}
}

// @spec-ref: openspec/specs/lotan/observability/metrics-and-logs/spec.md#Build run summary carries its lane
func TestRecordRunEndLane(t *testing.T) {
	for _, tc := range []struct{ workflow, lane, want string }{
		{"build", "direct", "direct"}, {"build", "single", "single"}, {"build", "multi", "multi"},
		{"build", "", "unknown"}, {"build", "none", "unknown"},
		{"research", "direct", "none"}, {"research", "", "none"}, {"deploy", "multi", "none"},
	} {
		t.Run(tc.workflow+"/"+tc.lane, func(t *testing.T) {
			rec := telemetrytest.Install(t)
			telemetry.RecordRunEnd(context.Background(), rec.Providers.Meter(),
				telemetry.RunEnd{Workflow: tc.workflow, Lane: tc.lane, Outcome: "landed", Fingerprint: goodFingerprint})
			got := named(runEndPoints(t, rec), telemetry.MetricRunRecords)
			if len(got) != 1 || got[0].attrs["lotan.build.lane"] != tc.want || got[0].attrs["lotan.workflow"] != tc.workflow {
				t.Fatalf("records = %+v, want lane %s", got, tc.want)
			}
		})
	}
}

func TestRecordRunEndNilMapsRecordOnlyTheRunCount(t *testing.T) {
	rec := telemetrytest.Install(t)
	telemetry.RecordRunEnd(context.Background(), rec.Providers.Meter(), telemetry.RunEnd{Workflow: "research", Outcome: "landed", Fingerprint: goodFingerprint})
	pts := runEndPoints(t, rec)
	if len(pts) != 1 || pts[0].name != telemetry.MetricRunRecords {
		t.Fatalf("points = %+v, want only lotan.run.records", pts)
	}
}

func TestRecordRunEndSkipsUnusableNumbers(t *testing.T) {
	rec := telemetrytest.Install(t)
	telemetry.RecordRunEnd(context.Background(), rec.Providers.Meter(), telemetry.RunEnd{
		Workflow: "build", Lane: "single", Outcome: "landed", Fingerprint: goodFingerprint,
		TimeSeconds:        map[string]float64{"human_wait": math.NaN(), "agent_active": -1, "unattributed": math.Inf(1)},
		PhaseActiveSeconds: map[string]float64{"plan": -5},
		TokensByPhase:      map[string]map[string]int64{"plan": {"input": -3}, "review": nil},
		Findings:           map[string]int64{"nit": -1},
	})
	if pts := runEndPoints(t, rec); len(pts) != 1 {
		t.Fatalf("points = %+v, want only lotan.run.records", pts)
	}
}

func TestRecordRunEndCarriesNoRunIdentity(t *testing.T) {
	rec := telemetrytest.Install(t)
	e := buildRunEnd()
	e.Findings["PR 2695: free text"] = 1
	telemetry.RecordRunEnd(context.Background(), rec.Providers.Meter(), e)
	allowed := []string{
		"lotan.workflow", "lotan.build.lane", "outcome", "lotan.config.fingerprint", "lotan.version",
		"lotan.run.time.class", "lotan.workflow.phase", "lotan.token.type", "lotan.review.severity",
	}
	forbidden := regexp.MustCompile(`(?i)bead|run\.id|\bpr\b|number|session|trace|span|\$|usd|cost`)
	pts := runEndPoints(t, rec)
	if len(pts) == 0 {
		t.Fatal("no points")
	}
	for _, p := range pts {
		keys := make([]string, 0, len(p.attrs))
		for k, v := range p.attrs {
			keys = append(keys, k)
			if !slices.Contains(allowed, k) {
				t.Errorf("%s carries attribute %s", p.name, k)
			}
			if forbidden.MatchString(v) {
				t.Errorf("%s %s = %q looks like an identifier or free text", p.name, k, v)
			}
		}
		sort.Strings(keys)
		if strings.Contains(strings.Join(keys, ","), "lotan.run.id") {
			t.Errorf("%s carries lotan.run.id", p.name)
		}
	}
	rm := rec.Collect(t)
	for _, kv := range rm.Resource.Attributes() {
		if kv.Key == telemetry.AttrRunID || kv.Key == telemetry.AttrBeadID {
			t.Errorf("meter resource carries %s", kv.Key)
		}
	}
}

func TestRecordRunEndAccumulatesRuns(t *testing.T) {
	rec := telemetrytest.Install(t)
	for range 3 {
		telemetry.RecordRunEnd(context.Background(), rec.Providers.Meter(), buildRunEnd())
	}
	records := named(runEndPoints(t, rec), telemetry.MetricRunRecords)
	if len(records) != 1 || records[0].value != 3 {
		t.Fatalf("records = %+v, want one series at 3", records)
	}
}

func TestRecordRunEndNeverPanicsOnUnusableMeter(t *testing.T) {
	telemetry.RecordRunEnd(context.Background(), nil, buildRunEnd())
	telemetry.RecordRunEnd(context.Background(), telemetry.Disabled().Meter(), buildRunEnd())
}

func equalAttrs(a, b map[string]string) bool {
	return fmt.Sprint(a) == fmt.Sprint(b)
}

func equalFloats(a, b map[string]float64) bool {
	return fmt.Sprint(a) == fmt.Sprint(b)
}
