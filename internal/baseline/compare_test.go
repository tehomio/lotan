// Comparison tests drive report behavior through the typed dataset Builder.

package baseline

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/runrecord"
)

func comparePtr[T any](v T) *T { return &v }

func comparisonRecord(id string, ended time.Time) runrecord.Record {
	return runrecord.Record{
		SchemaVersion: runrecord.SchemaVersion, Run: id, Origin: runrecord.OriginScheduler, Controlled: true,
		Workflow: runrecord.WorkflowBuild, Lane: runrecord.LaneDirect, Outcome: runrecord.OutcomeCompleted,
		StartedAt: ended.Add(-time.Minute), EndedAt: ended, WallSeconds: 60,
	}
}

func comparisonStore(t *testing.T, runs ...runrecord.Record) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "baseline.sqlite")
	b, err := NewBuilder(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Abort() })
	for i, r := range runs {
		if err := b.AddRecord(fmt.Sprintf("archive-%03d", i), r); err != nil {
			t.Fatalf("AddRecord %s: %v", r.Run, err)
		}
	}
	if err := b.Commit(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func compareFixture(t *testing.T, store *Store, a, b string, since, until time.Time, opts CompareOptions) CompareReport {
	t.Helper()
	as, err := ParseSelector(a)
	if err != nil {
		t.Fatal(err)
	}
	bs, err := ParseSelector(b)
	if err != nil {
		t.Fatal(err)
	}
	r, err := Compare(store, as, bs, since, until, opts)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func findSignal(t *testing.T, cell CompareCell, signal string) QualityComparison {
	t.Helper()
	for _, q := range cell.Quality {
		if q.Signal == signal {
			return q
		}
	}
	t.Fatalf("signal %s not in %+v", signal, cell.Quality)
	return QualityComparison{}
}

func expectRate(t *testing.T, actual EventRate, eligible, events int) {
	t.Helper()
	if actual.Eligible != eligible || actual.Events != events {
		t.Fatalf("counts = %d/%d, want %d/%d", actual.Events, actual.Eligible, events, eligible)
	}
	if eligible == 0 {
		if actual.Rate != nil {
			t.Fatal("unobserved rate should be null")
		}
	} else if actual.Rate == nil || *actual.Rate != float64(events)/float64(eligible) {
		t.Fatalf("rate = %v, want %d/%d", actual.Rate, events, eligible)
	}
}

func TestCompareEligibilityAndVerdicts(t *testing.T) {
	now := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	var runs []runrecord.Record
	for arm, origin := range []string{"scheduler", "manual"} {
		for i := range 40 {
			r := comparisonRecord(fmt.Sprintf("run-%d-%d", arm, i), now)
			r.Origin = origin
			r.Quality.ChangesRequested = comparePtr(int64(0))
			if arm == 1 {
				r.Quality.ChangesRequested = comparePtr(int64(3))
			}
			switch i {
			case 0:
				r.Quality.ReviewFindings = map[string]int64{"build:must-fix": 1}
				r.Quality.ForeignCommits = comparePtr(int64(0))
			case 1:
				r.Quality.ReviewFindings = map[string]int64{"build:should-fix": 3}
				r.Quality.ForeignCommits = comparePtr(int64(5))
			case 2:
				r.Quality.ReviewFindings = map[string]int64{"build:must-fix": 2}
				r.Gaps = []string{runrecord.GapQualityReviewFindings}
			case 3:
				r.Quality.ReviewFindings = map[string]int64{"build:nit": 5, "research:critical": 2}
			}
			if arm == 0 || i < 19 {
				r.Quality.CIRedFirstPush = comparePtr(i == 0)
			}
			runs = append(runs, r)
		}
	}
	// Both arms have fully observed, zero-event rates in this separate lane.
	for i := range 80 {
		r := comparisonRecord(fmt.Sprintf("zero-%d", i), now)
		r.Lane = runrecord.LaneMulti
		if i >= 40 {
			r.Origin = runrecord.OriginManual
		}
		r.Quality.CIRedFirstPush = comparePtr(false)
		runs = append(runs, r)
	}
	store := comparisonStore(t, runs...)
	opts := CompareOptions{Now: now, Resamples: 8}
	r := compareFixture(t, store, "origin=scheduler", "origin=manual", time.Time{}, time.Time{}, opts)
	cell := r.Cells[0]
	if cell.Insufficient || cell.A.N != 40 || cell.B.N != 40 || r.Label != "controlled" || r.Margin != .05 {
		t.Fatalf("unexpected cell gate, label or margin: %+v", r)
	}
	for _, tc := range []struct {
		signal         string
		aN, aK, bN, bK int
		verdict        Verdict
	}{
		{"review_findings", 39, 2, 39, 2, "inconclusive"},
		{"ci_red_first_push", 40, 1, 19, 1, "insufficient"},
		{"foreign_commits", 2, 1, 2, 1, "insufficient"},
		{"changes_requested", 40, 0, 40, 40, "inferior"},
		{"escaped_defect", 0, 0, 0, 0, "insufficient"},
	} {
		t.Run(tc.signal, func(t *testing.T) {
			q := findSignal(t, cell, tc.signal)
			expectRate(t, q.A, tc.aN, tc.aK)
			expectRate(t, q.B, tc.bN, tc.bK)
			if q.Verdict != tc.verdict || (q.Diff == nil) != (tc.aN == 0 || tc.bN == 0) {
				t.Fatalf("unexpected comparison: %+v", q)
			}
		})
	}
	q := findSignal(t, r.Cells[1], "ci_red_first_push")
	// Wilson(0,40) has upper bound z²/(40+z²), which also bounds the
	// symmetric Newcombe interval when the observed rates are both zero.
	const upper = .0876216016
	if q.Diff == nil || q.Diff.Value != 0 || math.Abs(q.Diff.High-upper) > 1e-7 || math.Abs(q.Diff.Low+upper) > 1e-7 || q.Verdict != "inconclusive" {
		t.Fatalf("zero-event interval or verdict: %+v, %+v", q, q.Diff)
	}
	opts.Margin = .09
	r = compareFixture(t, store, "origin=scheduler", "origin=manual", time.Time{}, time.Time{}, opts)
	if q := findSignal(t, r.Cells[1], "ci_red_first_push"); q.Verdict != "non-inferior" {
		t.Fatalf("at 9 pp, got %s", q.Verdict)
	}
}

func TestCompareCellsWindowAndOrderedOutput(t *testing.T) {
	since := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	until := since.Add(time.Hour)
	var runs []runrecord.Record
	for i := range 39 {
		r := comparisonRecord(fmt.Sprintf("direct-%d", i), since)
		if i < 19 {
			r.Origin = runrecord.OriginManual
		}
		r.Quality.CIRedFirstPush = comparePtr(i < 19)
		r.Time.AgentActive = comparePtr(float64(i))
		runs = append(runs, r)
	}
	deploy := comparisonRecord("deploy", since)
	deploy.Workflow, deploy.Lane, deploy.Outcome = "deploy", "", "exhausted"
	deploy.Quality.DeployFailed = comparePtr(true)
	research := comparisonRecord("research", since)
	research.Workflow, research.Lane = "research", ""
	research.Quality.ReviewFindings = map[string]int64{"research:material": 1}
	research.Origin, research.Controlled = "manual", false
	researchOther := comparisonRecord("research-other", since)
	researchOther.Workflow, researchOther.Lane = "research", ""
	researchOther.Quality.ReviewFindings = map[string]int64{"research:critical": 1}
	before := comparisonRecord("before", since.Add(-time.Nanosecond))
	atEnd := comparisonRecord("end", until)
	exhausted := comparisonRecord("direct-exhausted", since)
	exhausted.Outcome = "exhausted"
	single := comparisonRecord("single", since)
	single.Lane = "single"
	runs = append(runs, research, before, single, exhausted, deploy, atEnd, researchOther)
	s := comparisonStore(t, runs...)
	opts := CompareOptions{Now: until, Resamples: 8, Seed: 17}
	compare := func() CompareReport {
		return compareFixture(t, s, "origin=scheduler", "origin=manual", since, until, opts)
	}
	r := compare()
	assertOrderedWindowCells(t, r)
	assertDeterministicCompareOutput(t, r, compare())
}

func assertOrderedWindowCells(t *testing.T, r CompareReport) {
	t.Helper()
	if r.Label != "observational (confounded)" || r.NA != 24 || r.NB != 20 {
		t.Fatalf("unexpected label or counts: %s, %d/%d", r.Label, r.NA, r.NB)
	}
	var keys []string
	for _, cell := range r.Cells {
		keys = append(keys, cell.Workflow+":"+cell.Lane+":"+cell.Outcome)
		if !cell.Insufficient {
			t.Fatalf("cell %+v should be insufficient", cell)
		}
		assertInsufficientCellSignals(t, cell)
	}
	if got := strings.Join(keys, " "); got != "build:direct:completed build:direct:exhausted build:single:completed deploy::exhausted research::completed" {
		t.Fatalf("cell keys = %s", got)
	}
	expectRate(t, findSignal(t, r.Cells[0], "ci_red_first_push").B, 19, 19)
	expectRate(t, findSignal(t, r.Cells[3], "deploy_failed").A, 1, 1)
	review := findSignal(t, r.Cells[4], "review_findings")
	expectRate(t, review.A, 1, 1)
	expectRate(t, review.B, 1, 1)
}

func assertInsufficientCellSignals(t *testing.T, cell CompareCell) {
	t.Helper()
	for _, q := range cell.Quality {
		if q.Verdict != "insufficient" || (cell.Workflow != "deploy" && q.Signal == "deploy_failed") || q.Signal == "merged" {
			t.Fatalf("unexpected quality signal: %+v", q)
		}
	}
}

func assertDeterministicCompareOutput(t *testing.T, r, repeat CompareReport) {
	t.Helper()
	encode := func(r CompareReport) ([]byte, string) {
		t.Helper()
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		var text bytes.Buffer
		if err := r.Text(&text); err != nil {
			t.Fatal(err)
		}
		return data, text.String()
	}
	data, text := encode(r)
	if other, otherText := encode(repeat); !bytes.Equal(data, other) || text != otherText {
		t.Fatal("fixed seed, clock and dataset produced different reports")
	}
	for _, term := range []string{`"price_table_version":"` + r.PriceTableVersion + `"`, `"include_window_open":false`, `"complete_cost_coverage":0`, `"eligible":19,"events":19`, `"median":null,"p90":null`} {
		if !bytes.Contains(data, []byte(term)) {
			t.Errorf("JSON missing %q", term)
		}
	}
	for _, term := range []string{"observational (confounded)", "Price table version: " + r.PriceTableVersion, "margin: 5 pp; seed: 17; resamples: 8",
		"A N=20 complete-cost coverage=0/20 (0%) unpriced=0", "B 19 events / 19 eligible (100%)", "(insufficient)", "p90 n/a"} {
		if !strings.Contains(text, term) {
			t.Errorf("text missing %q", term)
		}
	}
}

func TestComparePerArmCompleteCostAndBootstrap(t *testing.T) {
	now := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	row := func(x int64, provider, model string) runrecord.TokenRow {
		return runrecord.TokenRow{Provider: provider, Model: model, Input: comparePtr(x), Output: comparePtr(2 * x),
			CacheRead: comparePtr(3 * x), CacheWrite: comparePtr(4 * x), Reasoning: comparePtr(5 * x), Complete: true}
	}
	a, b := "codex", "anthropic"
	var runs []runrecord.Record
	for i, rows := range [][]runrecord.TokenRow{
		{row(1, a, "a"), row(1, b, "b")}, {row(2, a, "a")}, {row(3, a, "a"), row(0, a, "unknown")},
		{row(1000, a, "a"), {Complete: false}}, nil, {row(4, b, "b")}, {row(5, b, "b")},
	} {
		r := comparisonRecord(fmt.Sprintf("cost-%d", i), now)
		r.Tokens = rows
		switch i {
		case 0, 1:
			r.Time.AgentActive = comparePtr(float64(i * 10))
		case 5, 6:
			r.Origin = "manual"
			r.Time.AgentActive = comparePtr(float64((i - 3) * 10))
		}
		runs = append(runs, r)
	}
	opts := CompareOptions{Now: now, Resamples: 64, Seed: 11, Prices: PriceTable{Version: "fixture-v1", Currency: "USD", Prices: []Price{
		{Provider: a, Model: "a", Input: 1e6, Output: 2e6}, {Provider: b, Model: "b", Input: 2e6, Output: 3e6, Reasoning: comparePtr(1e6)},
	}}}
	r := compareFixture(t, comparisonStore(t, runs...), "origin=scheduler", "origin=manual", time.Time{}, time.Time{}, opts)
	if r.PriceTableVersion != "fixture-v1" {
		t.Fatalf("price table version = %q", r.PriceTableVersion)
	}
	cell := r.Cells[0]
	assertCompleteCostCoverage(t, cell)
	assertCostDistributions(t, cell.Cost, opts)
}

func assertCompleteCostCoverage(t *testing.T, cell CompareCell) {
	t.Helper()
	for _, tc := range []struct {
		arm                            CompareArm
		n, complete, unpriced, missing int
		coverage                       float64
	}{{cell.A, 5, 3, 1, 3, .6}, {cell.B, 2, 2, 0, 0, 1}} {
		a := tc.arm
		if a.N != tc.n || a.CompleteCost != tc.complete || a.Unpriced != tc.unpriced || a.AgentActiveNull != tc.missing || a.CompleteCostCoverage == nil || *a.CompleteCostCoverage != tc.coverage {
			t.Fatalf("unexpected arm coverage: %+v", a)
		}
	}
}

func assertCostDistributions(t *testing.T, cost []CostComparison, opts CompareOptions) {
	t.Helper()
	want := map[string]struct{ a, b []float64 }{
		"tokens": {[]float64{30, 30, 45}, []float64{60, 75}}, "input_tokens": {[]float64{2, 2, 3}, []float64{4, 5}},
		"output_tokens": {[]float64{4, 4, 6}, []float64{8, 10}}, "cache_read_tokens": {[]float64{6, 6, 9}, []float64{12, 15}},
		"cache_write_tokens": {[]float64{8, 8, 12}, []float64{16, 20}}, "reasoning_tokens": {[]float64{10, 10, 15}, []float64{20, 25}},
		"usd": {[]float64{28, 30}, []float64{52, 65}}, "agent_active_seconds": {[]float64{0, 10}, []float64{20, 30}},
	}
	for _, metric := range cost {
		samples, exists := want[metric.Metric]
		if !exists {
			t.Fatalf("unexpected or duplicate metric %q", metric.Metric)
		}
		delete(want, metric.Metric)
		assertCostMetricEstimates(t, metric, samples.a, samples.b, opts)
	}
	if len(want) != 0 {
		t.Fatal("missing metrics", want)
	}
}

func assertCostMetricEstimates(t *testing.T, metric CostComparison, a, b []float64, opts CompareOptions) {
	t.Helper()
	for _, p := range []struct {
		name        string
		stat        func([]float64) float64
		a, b, delta *Estimate
	}{{"median", Median, metric.A.Median, metric.B.Median, metric.Diff.Median}, {"p90", P90, metric.A.P90, metric.B.P90, metric.Diff.P90}} {
		al, ah := BootstrapCI(a, p.stat, opts.Resamples, opts.Seed)
		bl, bh := BootstrapCI(b, p.stat, opts.Resamples, opts.Seed)
		dl, dh := BootstrapDiffCI(a, b, p.stat, opts.Resamples, opts.Seed)
		for _, c := range []struct {
			arm  string
			got  *Estimate
			want Estimate
		}{{"A", p.a, Estimate{p.stat(a), al, ah}}, {"B", p.b, Estimate{p.stat(b), bl, bh}},
			{"B-A", p.delta, Estimate{p.stat(b) - p.stat(a), dl, dh}}} {
			if c.got == nil || *c.got != c.want {
				t.Errorf("%s %s %s: got %v, want %+v", metric.Metric, p.name, c.arm, c.got, c.want)
			}
		}
	}
}

func TestCompareLateWindowOptInKeepsOtherEligibilityGates(t *testing.T) {
	now := time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC)
	closed, open := now.AddDate(0, 0, -30), now.AddDate(0, 0, -1)
	sha, revertSHA := strings.Repeat("a", 40), strings.Repeat("b", 40)
	merged := func(id, goal, hash string, at time.Time) runrecord.Record {
		r := comparisonRecord(id, at)
		r.GoalBead = goal
		r.PR = runrecord.PR{MergeSHA: &hash, MergedAt: &at}
		return r
	}
	unmerged := merged("unmerged", "fix", revertSHA, open)
	unmerged.PR.MergedAt = nil
	runs := []runrecord.Record{
		merged("closed-good", "good", sha, closed), merged("closed-revert", "revert", revertSHA, closed),
		merged("open-fix", "fix", sha, open), merged("open-good", "good", sha, open),
		merged("open-unavailable", "unavailable", revertSHA, open), merged("missing-goal", "", revertSHA, open),
		merged("missing-sha", "fix", "", open), unmerged,
	}
	s := comparisonStore(t, runs...)
	opts := CompareOptions{Now: now, Resamples: 8, Late: LateSignalSources{
		Reverts: lateReverts{values: map[string]time.Time{revertSHA: now}},
		Links:   lateLinks{failGoal: "unavailable", values: map[string][]Fix{"fix": {{ID: "linked-fix", CreatedAt: now}}}},
	}}
	for _, tc := range []struct {
		include          bool
		eligible, events int
	}{{false, 2, 1}, {true, 4, 2}} {
		opts.IncludeWindowOpen = tc.include
		r := compareFixture(t, s, "all", "all", time.Time{}, time.Time{}, opts)
		q := findSignal(t, r.Cells[0], "escaped_defect")
		expectRate(t, q.A, tc.eligible, tc.events)
		expectRate(t, q.B, tc.eligible, tc.events)
		if r.IncludeWindowOpen != tc.include || r.NA != len(runs) || r.NB != len(runs) {
			t.Fatalf("opt-in changed arm population or was not reported: %+v", r)
		}
	}
}
