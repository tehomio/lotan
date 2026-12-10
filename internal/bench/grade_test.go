package bench_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/bench"
	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/pricing"
	"github.com/tehomio/lotan/internal/tiers"
)

func TestBindResolvesTierProviderAndModelOverride(t *testing.T) {
	ladder, err := tiers.Parse(nil, []byte(`default_provider = "anthropic"
[tiers.balanced.anthropic]
model = "claude-sonnet-5-5"
effort = "high"
[tiers.balanced.openai]
model = "gpt-6"
effort = "medium"
`), nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		req  bench.BindRequest
		want bench.ModelBinding
	}{
		{"tier default provider", bench.BindRequest{Tier: "balanced"},
			bench.ModelBinding{Tier: "balanced", Provider: "anthropic", Model: "anthropic/claude-sonnet-5-5", Thinking: "high"}},
		{"tier and provider", bench.BindRequest{Tier: "balanced", Provider: "openai"},
			bench.ModelBinding{Tier: "balanced", Provider: "openai", Model: "openai/gpt-6", Thinking: "medium"}},
		{"model overrides tier, keeps its effort", bench.BindRequest{Tier: "balanced", Model: "openai/gpt-7"},
			bench.ModelBinding{Tier: "balanced", Provider: "openai", Model: "openai/gpt-7", Thinking: "medium"}},
		{"bare model", bench.BindRequest{Model: "google/gemini-4"},
			bench.ModelBinding{Provider: "google", Model: "google/gemini-4"}},
	}
	for _, c := range cases {
		got, err := bench.Bind(ladder, c.req)
		if err != nil || got != c.want {
			t.Errorf("%s: got %+v, %v; want %+v", c.name, got, err, c.want)
		}
	}
	for _, req := range []bench.BindRequest{
		{}, {Tier: "frontier"}, {Tier: "balanced", Provider: "google"}, {Model: "no-provider"},
		{Model: "openai/gpt-7", Provider: "anthropic"},
	} {
		if _, err := bench.Bind(ladder, req); !errors.Is(err, evalcore.ErrRefused) {
			t.Errorf("Bind(%+v) = %v, want ErrRefused", req, err)
		}
	}
}

func TestAPIKeysPassOnlyTheProviderVariable(t *testing.T) {
	env := map[string]string{"ANTHROPIC_API_KEY": "sk-a", "MY_KEY": "sk-mine"}
	getenv := func(k string) string { return env[k] }
	if got, err := bench.APIKeys("anthropic", "", getenv); err != nil || len(got) != 1 || got["ANTHROPIC_API_KEY"] != "sk-a" {
		t.Errorf("standard variable: %v, %v", got, err)
	}
	if got, err := bench.APIKeys("anthropic", "MY_KEY", getenv); err != nil || len(got) != 1 || got["ANTHROPIC_API_KEY"] != "sk-mine" {
		t.Errorf("--api-key-env: %v, %v", got, err)
	}
	for _, c := range [][2]string{{"openai", ""}, {"unknown", ""}, {"anthropic", "UNSET"}} {
		_, err := bench.APIKeys(c[0], c[1], getenv)
		if !errors.Is(err, evalcore.ErrRefused) || strings.Contains(err.Error(), "sk-") {
			t.Errorf("APIKeys(%q, %q) = %v, want a keyless refusal", c[0], c[1], err)
		}
	}
}

func TestCostFromUsageQualifiesBareTierModels(t *testing.T) {
	prices, err := pricing.ParsePrices([]byte(`version = "test"
currency = "USD"
[[price]]
provider = "p"
model = "p/m"
input = 1.0
output = 2.0
cache_read = 0.5
cache_write = 4.0
`))
	if err != nil {
		t.Fatal(err)
	}
	u := evalcore.Usage{Input: 2_000_000, Output: 1_000_000, CacheRead: 2_000_000, CacheWrite: 1_000_000}
	const want = 2*1.0 + 1*2.0 + 2*0.5 + 1*4.0
	bare, ok1 := bench.CostFromUsage(prices, "p", "m", u)
	routed, ok2 := bench.CostFromUsage(prices, "", "p/m", u)
	if !ok1 || !ok2 || bare != want || routed != want {
		t.Errorf("costs %v (%v), %v (%v); want %v for both", bare, ok1, routed, ok2, want)
	}
	if _, ok := bench.CostFromUsage(prices, "p", "unpriced", u); ok {
		t.Error("an unpriced model must have no cost")
	}
}

func arm(name string, pass, passPowK, tokens, usd, cache float64) bench.ArmSummary {
	return bench.ArmSummary{Arm: name, Trials: 10, Valid: 10, Passed: int(pass * 10), PassRate: pass, PassPowK: passPowK,
		MeanTokens: tokens, MeanUSD: usd, USDKnown: true, MeanCacheHitRatio: cache}
}

func TestDecideBenchVerdictPrecedence(t *testing.T) {
	g := bench.DefaultGuardrails()
	base := arm("full-baseline", 0.6, 0.3, 1000, 0.010, 0.5)
	cases := []struct {
		name       string
		head       bench.ArmSummary
		incomplete int
		want       string
		reason     string
	}{
		{"incomplete beats a clear win", arm("candidate", 0.9, 0.6, 1000, 0.010, 0.5), 1, evalcore.VerdictRunMore, "incomplete"},
		{"negative lift", arm("candidate", 0.5, 0.3, 900, 0.009, 0.5), 0, evalcore.VerdictReject, "negative pass-rate lift"},
		{"pass^k regression", arm("candidate", 0.7, 0.2, 1000, 0.010, 0.5), 0, evalcore.VerdictReject, "pass^k delta"},
		{"zero lift token tax", arm("candidate", 0.6, 0.3, 1100, 0.010, 0.5), 0, evalcore.VerdictReject, "zero pass-rate lift"},
		{"lift over usd guardrail", arm("candidate", 0.8, 0.4, 1100, 0.013, 0.5), 0, evalcore.VerdictRevise, "max_usd_delta_pct"},
		{"lift over token guardrail", arm("candidate", 0.8, 0.4, 1400, 0.011, 0.5), 0, evalcore.VerdictRevise, "max_token_tax_pct"},
		{"lift under cache floor", arm("candidate", 0.8, 0.4, 1000, 0.010, 0.1), 0, evalcore.VerdictRevise, "min_cache_hit_ratio"},
		{"lift within guardrails", arm("candidate", 0.8, 0.4, 1200, 0.012, 0.5), 0, evalcore.VerdictKeep, "within every guardrail"},
		{"equal pass, cheaper", arm("candidate", 0.6, 0.3, 800, 0.008, 0.5), 0, evalcore.VerdictKeep, "Pareto improvement"},
		{"no difference", arm("candidate", 0.6, 0.3, 1000, 0.010, 0.5), 0, evalcore.VerdictRunMore, "no difference"},
	}
	for _, c := range cases {
		v := bench.DecideBench(bench.BenchInput{Incomplete: c.incomplete, Base: base, Head: c.head, HeadCacheKnown: true, Guardrails: g})
		if v.Verdict != c.want || !strings.Contains(v.Reason, c.reason) {
			t.Errorf("%s: %s (%s); want %s containing %q", c.name, v.Verdict, v.Reason, c.want, c.reason)
		}
	}
	// Without cache telemetry the cache floor cannot breach.
	v := bench.DecideBench(bench.BenchInput{Base: base, Head: arm("candidate", 0.8, 0.4, 1000, 0.010, 0), Guardrails: g})
	if v.Verdict != evalcore.VerdictKeep {
		t.Errorf("no cache telemetry: %s (%s), want keep", v.Verdict, v.Reason)
	}
}

func TestMarkParetoFallsBackToTokensWhenUnpriced(t *testing.T) {
	arms := []bench.ArmSummary{
		arm("cheap", 0.5, 0, 100, 0.01, 0),
		arm("dominated", 0.5, 0, 200, 0.001, 0), // cheapest in USD, but USD is not comparable
		arm("best", 0.9, 0, 300, 0.03, 0),
		{Arm: "empty"},
	}
	arms[1].USDKnown = false
	bench.MarkPareto(arms)
	if got := bench.ParetoArms(arms); !slices.Equal(got, []string{"cheap", "best"}) {
		t.Errorf("token frontier = %v", got)
	}
	arms[1].USDKnown = true
	bench.MarkPareto(arms)
	if got := bench.ParetoArms(arms); !slices.Equal(got, []string{"dominated", "best"}) {
		t.Errorf("USD frontier = %v", got)
	}
}

func snapshotOf(t *testing.T, id string, rates map[string]float64) bench.Snapshot {
	t.Helper()
	run := fakeRun(id, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	for i := range run.Trials {
		tr := &run.Trials[i]
		tr.Passed = rates[tr.TaskID+"/"+tr.Arm] > 0
	}
	run.Arms = bench.Summarize(run.Trials, []string{"bare", "full-baseline"}, 1)
	bench.MarkPareto(run.Arms)
	s, err := bench.NewSnapshot(run, id)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCompareSnapshotsAndRenderEveryFormat(t *testing.T) {
	base := snapshotOf(t, "base", map[string]float64{"t1/full-baseline": 1, "t2/full-baseline": 1, "t1/bare": 1})
	head := snapshotOf(t, "head", map[string]float64{"t1/full-baseline": 1, "t1/bare": 1, "t2/bare": 1})
	c, err := bench.Compare(base, head, bench.DefaultGuardrails())
	if err != nil {
		t.Fatal(err)
	}
	if c.Arm != "full-baseline" || c.Wins != 0 || c.Losses != 1 || c.Ties != 1 || c.SignTestP != 1 {
		t.Errorf("verdict arm %s: %d wins %d losses %d ties p=%v", c.Arm, c.Wins, c.Losses, c.Ties, c.SignTestP)
	}
	if c.Verdict != evalcore.VerdictReject {
		t.Errorf("regressed full-baseline: %s (%s), want reject", c.Verdict, c.Reason)
	}
	var regressed []string
	for _, d := range c.TaskDeltas {
		if d.Delta < 0 {
			regressed = append(regressed, d.TaskID+"/"+d.Arm)
		}
	}
	if !slices.Equal(regressed, []string{"t2/full-baseline"}) {
		t.Errorf("regressions = %v", regressed)
	}
	other := base
	other.DatasetID = "other"
	if _, err := bench.Compare(other, head, bench.DefaultGuardrails()); err == nil {
		t.Error("comparing different datasets must fail")
	}

	run := fakeRun("run-1", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	rep, err := bench.ReportFromRun(run)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Surfaces) != 2 || rep.Surfaces[0].Surface != "context" || !slices.Equal(rep.Pareto, []string{"full-baseline"}) {
		t.Errorf("report surfaces %+v pareto %v", rep.Surfaces, rep.Pareto)
	}
	for _, format := range []string{bench.FormatJSON, bench.FormatMarkdown, bench.FormatTable} {
		var rb, cb bytes.Buffer
		if err := bench.WriteReport(&rb, rep, format); err != nil {
			t.Fatalf("%s report: %v", format, err)
		}
		if err := bench.WriteCompare(&cb, c, format); err != nil {
			t.Fatalf("%s compare: %v", format, err)
		}
		if strings.Contains(rb.String(), secretTranscript) || strings.Contains(rb.String(), secretPath) {
			t.Errorf("%s report leaks a transcript or path", format)
		}
		if format == bench.FormatJSON {
			var r bench.RunReport
			var cr bench.CompareResult
			if json.Unmarshal(rb.Bytes(), &r) != nil || r.Schema != bench.ReportSchema || len(r.Arms) != 2 {
				t.Errorf("report JSON does not round-trip: %s", rb.String())
			}
			if json.Unmarshal(cb.Bytes(), &cr) != nil || cr.Schema != bench.CompareSchema || cr.Verdict != c.Verdict {
				t.Errorf("compare JSON does not round-trip: %s", cb.String())
			}
			continue
		}
		for _, want := range []string{"full-baseline", "bare", run.Verdict} {
			if !strings.Contains(rb.String(), want) {
				t.Errorf("%s report lacks %q:\n%s", format, want, rb.String())
			}
		}
		if !strings.Contains(cb.String(), "t2") || !strings.Contains(cb.String(), c.Verdict) {
			t.Errorf("%s compare lacks the regressed task or verdict:\n%s", format, cb.String())
		}
	}
	if err := bench.WriteReport(&bytes.Buffer{}, rep, "html"); !errors.Is(err, evalcore.ErrRefused) {
		t.Errorf("unknown format: %v", err)
	}
}
