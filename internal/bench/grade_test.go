package bench_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"math"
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

const (
	sig    = 0.02 // a significant paired sign test under the default max_sign_test_p of 0.10
	nonSig = 0.50
)

// TestDecideBenchPrecedenceTable has one row per verdict rule (1-11), run in
// candidate and ablation mode; the two modes differ only where a cost
// guardrail would apply.
func TestDecideBenchPrecedenceTable(t *testing.T) {
	g := bench.DefaultGuardrails()
	base := arm("full-baseline", 0.6, 0.3, 1000, 0.010, 0.5)
	cases := []struct {
		name       string
		head       bench.ArmSummary
		incomplete int
		p          float64
		candidate  string // verdict in candidate mode
		ablation   string // verdict in ablation mode
		reason     string
	}{
		{"1 incomplete beats a clear win", arm("h", 0.9, 0.6, 1000, 0.010, 0.5), 1, sig, "run-more", "run-more", "incomplete"},
		{"2 pass^k regression beats a lift", arm("h", 0.7, 0.2, 1000, 0.010, 0.5), 0, sig, "reject", "reject", "pass^k delta"},
		{"3 significant negative lift", arm("h", 0.5, 0.3, 900, 0.009, 0.5), 0, sig, "reject", "reject", "negative pass-rate lift"},
		{"4 insignificant negative lift with a cache breach", arm("h", 0.5, 0.3, 900, 0.009, 0.1), 0, nonSig, "reject", "reject", "min_cache_hit_ratio"},
		{"5 insignificant negative lift", arm("h", 0.5, 0.3, 900, 0.009, 0.5), 0, nonSig, "run-more", "run-more", "max_sign_test_p"},
		{"6 zero lift with a usd tax", arm("h", 0.6, 0.3, 1100, 0.011, 0.5), 0, sig, "reject", "run-more", "zero pass-rate lift"},
		{"6 zero lift under the cache floor", arm("h", 0.6, 0.3, 1000, 0.010, 0.1), 0, sig, "reject", "reject", "zero pass-rate lift"},
		{"7 lift breaching usd, even when insignificant", arm("h", 0.8, 0.4, 1100, 0.013, 0.5), 0, nonSig, "revise", "run-more", "max_usd_delta_pct"},
		{"7 lift under the cache floor", arm("h", 0.8, 0.4, 1000, 0.010, 0.1), 0, sig, "revise", "revise", "min_cache_hit_ratio"},
		{"8 insignificant lift", arm("h", 0.8, 0.4, 1000, 0.010, 0.5), 0, nonSig, "run-more", "run-more", "max_sign_test_p"},
		{"9 significant lift within guardrails", arm("h", 0.8, 0.4, 1200, 0.012, 0.5), 0, sig, "keep", "keep", "within every guardrail"},
		{"10 equal pass, cheaper", arm("h", 0.6, 0.3, 800, 0.008, 0.5), 0, sig, "keep", "keep", "Pareto improvement"},
		{"11 no difference", arm("h", 0.6, 0.3, 1000, 0.010, 0.5), 0, sig, "run-more", "run-more", "no difference"},
	}
	for _, c := range cases {
		for mode, want := range map[string]string{bench.CompareModeCandidate: c.candidate, bench.CompareModeAblation: c.ablation} {
			v := bench.DecideBench(bench.BenchInput{Incomplete: c.incomplete, Base: base, Head: c.head, HeadCacheKnown: true,
				Guardrails: g, Mode: mode, SignTestP: c.p, SignTestKnown: true})
			if v.Verdict != want {
				t.Errorf("%s (%s): %s (%s); want %s", c.name, mode, v.Verdict, v.Reason, want)
			}
			if want == c.candidate && mode == bench.CompareModeCandidate && !strings.Contains(v.Reason, c.reason) {
				t.Errorf("%s (%s): reason %q lacks %q", c.name, mode, v.Reason, c.reason)
			}
		}
	}
	// Without cache telemetry the cache floor cannot breach.
	v := bench.DecideBench(bench.BenchInput{Base: base, Head: arm("h", 0.8, 0.4, 1000, 0.010, 0), Guardrails: g})
	if v.Verdict != evalcore.VerdictKeep {
		t.Errorf("no cache telemetry: %s (%s), want keep", v.Verdict, v.Reason)
	}
}

func TestDecideBenchCostBasis(t *testing.T) {
	g := bench.DefaultGuardrails()
	base := arm("full-baseline", 0.6, 0.3, 1000, 0.010, 0.5)
	in := func(head bench.ArmSummary, mode string) bench.BenchVerdict {
		return bench.DecideBench(bench.BenchInput{Base: base, Head: head, HeadCacheKnown: true, Guardrails: g, Mode: mode,
			SignTestP: sig, SignTestKnown: true})
	}
	// Priced: USD gates, so a +100% token tax under the USD limit is no breach.
	v := in(arm("h", 0.8, 0.4, 2000, 0.012, 0.5), bench.CompareModeCandidate)
	if v.Verdict != evalcore.VerdictKeep || len(v.Breaches) != 0 || v.TokenTaxPct == nil || *v.TokenTaxPct < 99 {
		t.Errorf("priced token tax: %+v, want keep with the tax reported but not enforced", v)
	}
	// Unpriced: tokens gate.
	unpriced := arm("h", 0.8, 0.4, 1400, 0.010, 0.5)
	unpriced.USDKnown = false
	if v := in(unpriced, bench.CompareModeCandidate); v.Verdict != evalcore.VerdictRevise || !strings.Contains(v.Reason, "max_token_tax_pct") {
		t.Errorf("unpriced token tax: %s (%s), want revise", v.Verdict, v.Reason)
	}
	// Ablation reports the deltas without a cost breach.
	v = in(arm("h", 0.8, 0.4, 2000, 0.020, 0.5), bench.CompareModeAblation)
	if v.Verdict != evalcore.VerdictKeep || len(v.Breaches) != 0 || v.USDDeltaPct == nil || *v.USDDeltaPct < 99 || v.TokenTaxPct == nil {
		t.Errorf("ablation: %+v, want keep with both deltas reported", v)
	}
	// Per-task medians override the means when both arms have them.
	b, h := base, arm("h", 0.8, 0.4, 3000, 0.030, 0.5) // outlier-inflated means
	b.MedianKnown, b.MedianTokens, b.MedianUSD = true, 1000, 0.010
	h.MedianKnown, h.MedianTokens, h.MedianUSD = true, 1100, 0.011
	v = bench.DecideBench(bench.BenchInput{Base: b, Head: h, HeadCacheKnown: true, Guardrails: g, SignTestP: sig, SignTestKnown: true})
	if v.Verdict != evalcore.VerdictKeep || v.USDDeltaPct == nil || *v.USDDeltaPct > 11 {
		t.Errorf("median basis: %+v, want keep on the median cost", v)
	}
}

func TestDecideBenchSignificanceGate(t *testing.T) {
	g := bench.DefaultGuardrails()
	base := arm("full-baseline", 0.6, 0.3, 1000, 0.010, 0.5)
	head := arm("h", 0.8, 0.4, 1000, 0.010, 0.5)
	decide := func(g bench.Guardrails, p float64) string {
		return bench.DecideBench(bench.BenchInput{Base: base, Head: head, HeadCacheKnown: true, Guardrails: g, SignTestP: p, SignTestKnown: true}).Verdict
	}
	if got := decide(g, 0.30); got != evalcore.VerdictRunMore {
		t.Errorf("p 0.30 over max 0.10: %s, want run-more", got)
	}
	g.MaxSignTestP = 1
	if got := decide(g, 0.99); got != evalcore.VerdictKeep {
		t.Errorf("max_sign_test_p 1.0 must disable the gate: %s", got)
	}
}

func TestCompareArmsFlagsAZeroCacheRatioWithTelemetry(t *testing.T) {
	var trials []bench.TrialRecord
	for i := range 3 {
		trials = append(trials,
			bench.TrialRecord{TrialID: "b" + string(rune('0'+i)), TaskID: "t", Arm: "full-baseline", BlockIdx: i, Status: "ok",
				InputTokens: 100, CacheHitRatio: 0.5, TotalTokens: 100, Passed: false},
			bench.TrialRecord{TrialID: "h" + string(rune('0'+i)), TaskID: "t", Arm: "candidate", BlockIdx: i, Status: "ok",
				InputTokens: 100, CacheHitRatio: 0, TotalTokens: 100, Passed: true})
	}
	arms := bench.Summarize(trials, []string{"full-baseline", "candidate"}, 3)
	c, err := bench.CompareArms(trials, arms, "full-baseline", "candidate", bench.DefaultGuardrails())
	if err != nil {
		t.Fatal(err)
	}
	if c.Verdict != evalcore.VerdictRevise || !strings.Contains(c.Reason, "min_cache_hit_ratio") {
		t.Errorf("true 0.0 cache ratio with telemetry: %s (%s), want revise on the cache floor", c.Verdict, c.Reason)
	}
}

func TestCompareArmsAblationModeDoesNotGateCost(t *testing.T) {
	var trials []bench.TrialRecord
	for i := range 5 {
		trials = append(trials,
			bench.TrialRecord{TrialID: "b" + string(rune('0'+i)), TaskID: "t", Arm: "full-baseline", BlockIdx: i, Status: "ok",
				InputTokens: 100, CacheHitRatio: 0.5, TotalTokens: 100, USDCost: fakeUSD(0.01), Passed: false},
			bench.TrialRecord{TrialID: "h" + string(rune('0'+i)), TaskID: "t", Arm: "ablated", BlockIdx: i, Status: "ok",
				InputTokens: 100, CacheHitRatio: 0.5, TotalTokens: 100, USDCost: fakeUSD(0.02), Passed: true})
	}
	arms := bench.Summarize(trials, []string{"full-baseline", "ablated"}, 5)
	c, err := bench.CompareArms(trials, arms, "full-baseline", "ablated", bench.DefaultGuardrails())
	if err != nil {
		t.Fatal(err)
	}
	if c.Verdict != evalcore.VerdictKeep || len(c.Breaches) != 0 || c.USDDeltaPct == nil || *c.USDDeltaPct < 99 {
		t.Errorf("ablation with +100%% cost: %+v, want keep with the delta reported but not enforced", c.BenchVerdict)
	}
}

func TestSummarizeComputesPerTaskMediansAndCostPerPass(t *testing.T) {
	trial := func(task string, i int, tokens int64, usd float64, pass, eff bool) bench.TrialRecord {
		return bench.TrialRecord{TrialID: task + string(rune('a'+i)), TaskID: task, Arm: "a", Status: "ok", Passed: pass,
			EfficiencyPassed: eff, TotalTokens: tokens, USDCost: fakeUSD(usd)}
	}
	trials := []bench.TrialRecord{
		// t1: odd count with an outlier; the median ignores it, the mean does not.
		trial("t1", 0, 100, 0.01, true, true), trial("t1", 1, 110, 0.02, true, true), trial("t1", 2, 10_000, 1.00, true, false),
		// t2: even count, the median is the mean of the middle two.
		trial("t2", 0, 200, 0.10, false, true), trial("t2", 1, 400, 0.30, true, true),
		{TrialID: "bad", TaskID: "t2", Arm: "a", Status: "invalid", TotalTokens: 99999},
	}
	s := bench.Summarize(trials, []string{"a"}, 3)[0]
	if !s.MedianKnown || s.MedianTokens != (110.0+300.0)/2 || !s.USDKnown {
		t.Fatalf("medians = %+v", s)
	}
	if want := (0.02 + 0.20) / 2; math.Abs(s.MedianUSD-want) > 1e-9 {
		t.Errorf("MedianUSD = %v, want %v", s.MedianUSD, want)
	}
	if s.MeanUSD < 0.2 || s.MedianUSD > 0.12 {
		t.Errorf("an outlier must move MeanUSD (%v) but barely MedianUSD (%v)", s.MeanUSD, s.MedianUSD)
	}
	if !s.CostPerPassKnown || math.Abs(s.CostPerPassUSD-s.MedianUSD/s.PassRate) > 1e-9 {
		t.Errorf("CostPerPassUSD = %v (known %v), want MedianUSD/PassRate", s.CostPerPassUSD, s.CostPerPassKnown)
	}
	if !s.EfficiencyKnown || s.EfficiencyPassRate != 4.0/5.0 {
		t.Errorf("EfficiencyPassRate = %v, want 0.8 from EfficiencyPassed", s.EfficiencyPassRate)
	}

	// No passes, or an unpriced arm, leaves cost per pass unknown.
	for i := range trials {
		trials[i].Passed = false
	}
	if s := bench.Summarize(trials, []string{"a"}, 3)[0]; s.CostPerPassKnown || s.CostPerPassUSD != 0 {
		t.Errorf("no passes: cost per pass %v known=%v", s.CostPerPassUSD, s.CostPerPassKnown)
	}
	trials[0].Passed, trials[0].USDCost = true, nil
	if s := bench.Summarize(trials, []string{"a"}, 3)[0]; s.CostPerPassKnown || s.USDKnown || s.MedianUSD != 0 || !s.MedianKnown {
		t.Errorf("unpriced arm: %+v, want token medians only", s)
	}
}

func TestSummarizeCacheKnownCountsCacheWriteOnlyTelemetry(t *testing.T) {
	w := bench.TrialRecord{TrialID: "w", TaskID: "t", Arm: "a", Status: "ok", CacheWriteTokens: 500}
	if s := bench.Summarize([]bench.TrialRecord{w}, []string{"a"}, 1)[0]; !s.CacheKnown {
		t.Error("cache-write-only telemetry must count as cache telemetry")
	}
	w.CacheWriteTokens = 0
	if s := bench.Summarize([]bench.TrialRecord{w}, []string{"a"}, 1)[0]; s.CacheKnown {
		t.Error("no usage at all is not cache telemetry")
	}
}

func TestMarkParetoPrefersMedianCost(t *testing.T) {
	// By mean USD "spiky" costs more than "steady"; by median it is cheaper.
	steady := arm("steady", 0.5, 0, 100, 0.02, 0)
	spiky := arm("spiky", 0.5, 0, 100, 0.05, 0)
	steady.MedianKnown, steady.MedianUSD = true, 0.02
	spiky.MedianKnown, spiky.MedianUSD = true, 0.01
	arms := []bench.ArmSummary{steady, spiky}
	bench.MarkPareto(arms)
	if got := bench.ParetoArms(arms); !slices.Equal(got, []string{"spiky"}) {
		t.Errorf("median frontier = %v, want [spiky]", got)
	}
}

func TestCompareWithOptionsHandlesDatasetVersionMismatch(t *testing.T) {
	base := snapshotOf(t, "base", map[string]float64{"t1/full-baseline": 1, "t1/bare": 1})
	head := snapshotOf(t, "head", map[string]float64{"t1/full-baseline": 1, "t1/bare": 1})
	head.DatasetVersion = "2"
	g := bench.DefaultGuardrails()
	_, err := bench.CompareWithOptions(base, head, bench.CompareOptions{Guardrails: g})
	if !errors.Is(err, evalcore.ErrRefused) || !strings.Contains(err.Error(), `"1"`) || !strings.Contains(err.Error(), `"2"`) {
		t.Fatalf("version mismatch = %v, want a refusal naming both versions", err)
	}
	if _, err := bench.Compare(base, head, g); !errors.Is(err, evalcore.ErrRefused) {
		t.Errorf("Compare must keep refusing a mismatch: %v", err)
	}
	c, err := bench.CompareWithOptions(base, head, bench.CompareOptions{Guardrails: g, AllowVersionMismatch: true})
	if err != nil || c.Warning == "" || c.BaseDatasetVersion != "1" || c.HeadDatasetVersion != "2" {
		t.Fatalf("allowed mismatch: %+v, %v", c, err)
	}
	var out bytes.Buffer
	if err := bench.WriteCompare(&out, c, bench.FormatTable); err != nil || !strings.Contains(out.String(), "warning:") {
		t.Errorf("table lacks the warning line: %v\n%s", err, out.String())
	}
}

func TestCompareUsesCacheKnownFromTheSnapshot(t *testing.T) {
	snap := func(id string, pass, cache float64, known bool) bench.Snapshot {
		usd, tok := 0.01, 1000.0
		return bench.Snapshot{SnapshotID: id, DatasetID: "d", DatasetVersion: "1", Arms: []bench.SnapshotArm{{
			Arm: "full-baseline", Trials: 10, Valid: 10, Passed: int(pass * 10), PassRate: pass, PassPowK: pass, MeanTokens: tok,
			MeanUSD: &usd, MeanCacheHitRatio: cache, CacheKnown: &known}}}
	}
	head := snap("head", 0.8, 0, true)
	c, err := bench.Compare(snap("base", 0.6, 0.5, true), head, bench.DefaultGuardrails())
	if err != nil || c.Verdict != evalcore.VerdictRevise || !strings.Contains(c.Reason, "min_cache_hit_ratio") {
		t.Errorf("cache_known with a 0.0 ratio: %+v, %v; want revise on the cache floor", c.BenchVerdict, err)
	}
	head = snap("head", 0.8, 0, false)
	if c, err = bench.Compare(snap("base", 0.6, 0.5, true), head, bench.DefaultGuardrails()); err != nil || c.Verdict == evalcore.VerdictRevise {
		t.Errorf("cache_known=false must skip the floor: %+v, %v", c.BenchVerdict, err)
	}
}

func TestCostFromUsageFallsBackToHarnessReportedCost(t *testing.T) {
	prices, err := pricing.ParsePrices([]byte("version = \"test\"\ncurrency = \"USD\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := bench.CostFromUsage(prices, "p", "unpriced", evalcore.Usage{Input: 10, CostUSD: 0.42}); !ok || c != 0.42 {
		t.Errorf("fallback = %v, %v; want 0.42", c, ok)
	}
	for _, usd := range []float64{0, math.NaN(), math.Inf(1)} {
		if c, ok := bench.CostFromUsage(prices, "p", "unpriced", evalcore.Usage{Input: 10, CostUSD: usd}); ok || c != 0 {
			t.Errorf("CostUSD %v: got %v, %v; want unknown", usd, c, ok)
		}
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
