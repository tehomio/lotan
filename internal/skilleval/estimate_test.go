package skilleval

import (
	"bytes"
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/pricing"
)

func estimatePrices(t *testing.T) *pricing.PriceTable {
	t.Helper()
	table, err := pricing.ParsePrices([]byte(`
version = "t"
currency = "USD"
[[price]]
provider = "acme"
model = "acme/m"
input = 100.0
output = 200.0
cache_read = 0.0
cache_write = 0.0
[[price]]
provider = "acme"
model = "acme/m2"
input = 200.0
output = 400.0
cache_read = 0.0
cache_write = 0.0
[[price]]
provider = "acme"
model = "acme/judge"
input = 500.0
output = 1000.0
cache_read = 0.0
cache_write = 0.0
`))
	if err != nil {
		t.Fatal(err)
	}
	return &table
}

// pricedRunner returns StatusOK trials with fixed token counts on provider/model
// (10,000 input + 5,000 output -> $2.00 on acme/m, $4.00 on acme/m2).
func pricedRunner(version, provider, model string, input, output int64) *fakeRunner {
	return &fakeRunner{
		version: version,
		out: func(s TrialSpec) TrialOutput {
			o := passing(input)(s)
			o.Usage.Provider = provider
			o.Usage.Model = model
			o.Usage.Output = output
			return o
		},
	}
}

func assertNear(t *testing.T, label string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-6 {
		t.Fatalf("%s = %.6f, want %.6f", label, got, want)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval run` supports parallel execution, fail-closed USD caps, and fixture `bin/` shims
func TestPreRunEstimateSkillHistoryAndRefusal(t *testing.T) {
	root := corpusRoot(t)
	store := t.TempDir()
	prices := estimatePrices(t)

	// Seed the store with one prior run of solo on acme/m ($2.00/trial).
	seed := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"solo"}, NoReuse: true})
	ro := reuseRun(pricedRunner("1.0", "acme", "m", 10_000, 5_000))
	ro.EvidenceStore, ro.Prices = store, prices
	if _, err := RunSuite(context.Background(), seed.Dir, ro); err != nil {
		t.Fatalf("seed RunSuite: %v", err)
	}

	// New suite of solo (2 trials -> $4.00 estimated) with cap $3.00 refuses pre-run.
	next := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"solo"}, NoReuse: true})
	r := pricedRunner("1.0", "acme", "m", 10_000, 5_000)
	ro2 := reuseRun(r)
	ro2.EvidenceStore, ro2.Prices, ro2.MaxCostUSD = store, prices, 3.0
	if _, err := RunSuite(context.Background(), next.Dir, ro2); !errors.Is(err, ErrRefused) ||
		!strings.Contains(err.Error(), "estimated $4.0000 for 2 trials and 0 judgments exceeds --max-cost-usd $3.0000") {
		t.Fatalf("refused RunSuite err = %v, want ErrRefused naming $4.0000 and $3.0000", err)
	}
	if r.ran() != 0 {
		t.Fatalf("runner ran %d trials on pre-run refusal, want 0", r.ran())
	}
	if _, err := os.Stat(filepath.Join(next.Dir, "skills", "solo", "records")); err == nil {
		t.Fatal("records/ created on pre-run refusal")
	}

	// Bare --model "m" matches stored "acme/m" and succeeds above cap.
	ro2.Model = "m"
	ro2.MaxCostUSD = 5.0
	sum, err := RunSuite(context.Background(), next.Dir, ro2)
	if err != nil {
		t.Fatalf("RunSuite above cap: %v", err)
	}
	assertNear(t, "EstimatedCostUSD", sum.EstimatedCostUSD, 4.0)
	if sum.EstimateBasis != EstimateBasisSkillHistory {
		t.Fatalf("EstimateBasis = %q, want %q", sum.EstimateBasis, EstimateBasisSkillHistory)
	}
	if !strings.Contains(sum.Text(), "estimated $4.0000 (skill-history)") {
		t.Errorf("Text() = %q, want estimated $4.0000 (skill-history)", sum.Text())
	}

	// Single-skill Run uses the same store history and refuses below cap.
	single := prepare(t, PrepareOptions{Skill: filepath.Join(root, ".lotan", "skills", "solo.md")})
	rSingle := pricedRunner("1.0", "acme", "m", 10_000, 5_000)
	_, err = Run(context.Background(), single.Dir, RunOptions{
		ApproveModelRun: true, Runner: rSingle, Model: "acme/m",
		EvidenceStore: store, Prices: prices, MaxCostUSD: 3.0,
	})
	if !errors.Is(err, ErrRefused) || rSingle.ran() != 0 {
		t.Fatalf("single Run below cap = %v (ran %d), want ErrRefused and 0 trials", err, rSingle.ran())
	}
	if _, err := os.Stat(filepath.Join(single.Dir, "records")); err == nil {
		t.Fatal("single Run created records/ on pre-run refusal")
	}
	singleSum, err := Run(context.Background(), single.Dir, RunOptions{
		ApproveModelRun: true, Runner: rSingle, Model: "acme/m",
		EvidenceStore: store, Prices: prices, MaxCostUSD: 5.0,
	})
	if err != nil {
		t.Fatalf("single Run above cap: %v", err)
	}
	assertNear(t, "single EstimatedCostUSD", singleSum.EstimatedCostUSD, 4.0)
	if singleSum.EstimateBasis != EstimateBasisSkillHistory || !strings.Contains(singleSum.Text(), "estimated $4.0000 (skill-history)") {
		t.Errorf("single RunSummary = %+v text=%q", singleSum, singleSum.Text())
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval run` supports parallel execution, fail-closed USD caps, and fixture `bin/` shims
func TestPreRunEstimateAllReusedCostsZeroAndSkipsBeforeSpend(t *testing.T) {
	root := corpusRoot(t)
	store := t.TempDir()
	prices := estimatePrices(t)

	seed := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"solo"}, NoReuse: true})
	ro := reuseRun(pricedRunner("1.0", "acme", "m", 10_000, 5_000))
	ro.EvidenceStore, ro.Prices = store, prices
	if _, err := RunSuite(context.Background(), seed.Dir, ro); err != nil {
		t.Fatalf("seed RunSuite: %v", err)
	}

	reused := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"solo"}, EvidenceStore: store})
	r := pricedRunner("1.0", "acme", "m", 10_000, 5_000)
	hookCalls := 0
	ro2 := reuseRun(r)
	ro2.EvidenceStore, ro2.Prices, ro2.MaxCostUSD = store, prices, 0.0001
	ro2.BeforeSpend = func(Estimate) (float64, error) {
		hookCalls++
		return 0, errors.New("must not be called when 0 trials and 0 judgments run")
	}
	sum, err := RunSuite(context.Background(), reused.Dir, ro2)
	if err != nil {
		t.Fatalf("all-reused RunSuite: %v", err)
	}
	if sum.EstimatedCostUSD != 0 || sum.EstimateBasis != EstimateBasisNone || len(sum.Reused) != 1 || r.ran() != 0 || hookCalls != 0 {
		t.Fatalf("all-reused sum = %+v (ran %d, hookCalls %d), want 0 estimate, 1 reused, 0 ran, 0 hook calls", sum, r.ran(), hookCalls)
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval run` supports parallel execution, fail-closed USD caps, and fixture `bin/` shims
func TestPreRunEstimateColdStartLadder(t *testing.T) {
	root := corpusRoot(t)
	store := t.TempDir()
	prices := estimatePrices(t)

	// Seed only solo on acme/m (10,000 input + 5,000 output -> $2.00 on acme/m, $4.00 on acme/m2).
	seed := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"solo"}, NoReuse: true})
	ro := reuseRun(pricedRunner("1.0", "acme", "m", 10_000, 5_000))
	ro.EvidenceStore, ro.Prices = store, prices
	if _, err := RunSuite(context.Background(), seed.Dir, ro); err != nil {
		t.Fatalf("seed RunSuite: %v", err)
	}

	// Rung 2: model-history — another skill (router) on the same model acme/m.
	mSuite := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"router"}, NoReuse: true})
	roM := reuseRun(pricedRunner("1.0", "acme", "m", 10_000, 5_000))
	roM.EvidenceStore, roM.Prices = store, prices
	sum, err := RunSuite(context.Background(), mSuite.Dir, roM)
	if err != nil {
		t.Fatalf("model-history RunSuite: %v", err)
	}
	if sum.EstimateBasis != EstimateBasisModelHistory {
		t.Fatalf("model-history basis = %q, want %q", sum.EstimateBasis, EstimateBasisModelHistory)
	}
	assertNear(t, "model-history USD", sum.EstimatedCostUSD, float64(mSuite.TotalTrials)*2.0)

	// Rung 3: token-history — solo on a different priced model acme/m2 (2x prices -> $4.00/trial -> $8.00).
	tSuite := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"solo"}, NoReuse: true})
	roT := reuseRun(pricedRunner("1.0", "acme", "m2", 10_000, 5_000))
	roT.Model = "acme/m2"
	roT.EvidenceStore, roT.Prices = store, prices
	sum, err = RunSuite(context.Background(), tSuite.Dir, roT)
	if err != nil {
		t.Fatalf("token-history RunSuite: %v", err)
	}
	if sum.EstimateBasis != EstimateBasisTokenHistory {
		t.Fatalf("token-history basis = %q, want %q", sum.EstimateBasis, EstimateBasisTokenHistory)
	}
	assertNear(t, "token-history USD", sum.EstimatedCostUSD, 8.0)

	// Rung 4: price-floor — empty store, priced model acme/m.
	emptyStore := t.TempDir()
	fSuite := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"solo"}, NoReuse: true})
	rFloor := pricedRunner("1.0", "acme", "m", 100, 64)
	roF := reuseRun(rFloor)
	roF.EvidenceStore, roF.Prices, roF.MaxCostUSD = emptyStore, prices, 0.0001
	if _, err := RunSuite(context.Background(), fSuite.Dir, roF); !errors.Is(err, ErrRefused) || rFloor.ran() != 0 {
		t.Fatalf("price-floor below cap = %v (ran %d), want ErrRefused and 0 trials", err, rFloor.ran())
	}
	var prog bytes.Buffer
	roF.MaxCostUSD = 1.0
	roF.Progress = &prog
	sum, err = RunSuite(context.Background(), fSuite.Dir, roF)
	if err != nil {
		t.Fatalf("price-floor above cap: %v", err)
	}
	if sum.EstimateBasis != EstimateBasisPriceFloor || sum.EstimatedCostUSD <= 0 {
		t.Fatalf("price-floor sum = %+v, want basis=%q and USD > 0", sum, EstimateBasisPriceFloor)
	}
	if !strings.Contains(prog.String(), "multi-turn") {
		t.Errorf("price-floor progress = %q, want multi-turn warning", prog.String())
	}

	// Rung 5: unknown — empty store, unpriced model; proceeds with warning and runtime cap stops it.
	uSuite := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"solo"}, NoReuse: true})
	prog.Reset()
	rUnk := pricedRunner("1.0", "other", "unpriced", 100, 50)
	roU := reuseRun(rUnk)
	roU.Model = "other/unpriced"
	roU.EvidenceStore, roU.Prices, roU.MaxCostUSD, roU.Progress = emptyStore, prices, 1.0, &prog
	sum, err = RunSuite(context.Background(), uSuite.Dir, roU)
	if err != nil {
		t.Fatalf("unknown RunSuite: %v", err)
	}
	if sum.EstimateBasis != EstimateBasisUnknown || sum.EstimatedCostUSD != 0 || !sum.BudgetExceeded || rUnk.ran() != 1 {
		t.Fatalf("unknown sum = %+v (ran %d), want basis=unknown, budget_exceeded=true, 1 trial", sum, rUnk.ran())
	}
	if !strings.Contains(prog.String(), "enforced during the run only") {
		t.Errorf("unknown progress = %q, want runtime-only warning", prog.String())
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval run` supports parallel execution, fail-closed USD caps, and fixture `bin/` shims
func TestPreRunEstimateBeforeSpendOrderAndCapTightening(t *testing.T) {
	root := corpusRoot(t)
	store := t.TempDir()
	prices := estimatePrices(t)

	// Seed solo ($2.00/trial -> 4 trials with Repeats=2 -> $8.00).
	seed := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"solo"}, NoReuse: true})
	ro := reuseRun(pricedRunner("1.0", "acme", "m", 10_000, 5_000))
	ro.EvidenceStore, ro.Prices = store, prices
	if _, err := RunSuite(context.Background(), seed.Dir, ro); err != nil {
		t.Fatalf("seed RunSuite: %v", err)
	}

	// 1. --max-cost-usd pre-run refusal fires BEFORE BeforeSpend.
	s1 := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"solo"}, Repeats: 2, NoReuse: true})
	hookCalls := 0
	ro1 := reuseRun(pricedRunner("1.0", "acme", "m", 10_000, 5_000))
	ro1.EvidenceStore, ro1.Prices, ro1.MaxCostUSD = store, prices, 5.0
	ro1.BeforeSpend = func(Estimate) (float64, error) {
		hookCalls++
		return 0, nil
	}
	if _, err := RunSuite(context.Background(), s1.Dir, ro1); !errors.Is(err, ErrRefused) || hookCalls != 0 {
		t.Fatalf("cap < estimate: err=%v hookCalls=%d, want ErrRefused and 0 hook calls", err, hookCalls)
	}

	// 2. BeforeSpend returning an error refuses before records are created.
	hookErr := errors.New("epic budget declined")
	r2 := pricedRunner("1.0", "acme", "m", 10_000, 5_000)
	ro2 := reuseRun(r2)
	ro2.EvidenceStore, ro2.Prices, ro2.MaxCostUSD = store, prices, 20.0
	ro2.BeforeSpend = func(est Estimate) (float64, error) {
		assertNear(t, "BeforeSpend est.USD", est.USD, 8.0)
		return 0, hookErr
	}
	if _, err := RunSuite(context.Background(), s1.Dir, ro2); !errors.Is(err, hookErr) || r2.ran() != 0 {
		t.Fatalf("BeforeSpend error: err=%v ran=%d, want hookErr and 0 trials", err, r2.ran())
	}
	if _, err := os.Stat(filepath.Join(s1.Dir, "skills", "solo", "records")); err == nil {
		t.Fatal("records/ created when BeforeSpend returned error")
	}

	// 3. BeforeSpend returning a lower positive cap tightens via min and stops runtime spend at that lower cap.
	r3 := pricedRunner("1.0", "acme", "m", 10_000, 5_000)
	ro3 := reuseRun(r3)
	ro3.EvidenceStore, ro3.Prices, ro3.MaxCostUSD = store, prices, 20.0
	ro3.BeforeSpend = func(Estimate) (float64, error) {
		return 3.0, nil // 2 trials = $4.00 >= $3.00 -> stops after 2 of 4 trials
	}
	sum, err := RunSuite(context.Background(), s1.Dir, ro3)
	if err != nil {
		t.Fatalf("BeforeSpend lower cap: %v", err)
	}
	if !sum.BudgetExceeded || sum.MaxCostUSD != 3.0 || sum.Trials != 2 || r3.ran() != 2 {
		t.Fatalf("BeforeSpend lower cap sum = %+v (ran %d), want cap=3.0, exceeded, 2 trials", sum, r3.ran())
	}

	// 4. BeforeSpend returning 0 keeps opts.MaxCostUSD; returning higher than opts.MaxCostUSD keeps opts.MaxCostUSD.
	for _, tc := range []struct {
		name    string
		hookCap float64
		wantCap float64
	}{
		{"zero keeps opts.MaxCostUSD", 0, 10.0},
		{"higher does not loosen opts.MaxCostUSD", 50.0, 10.0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := prepareSuite(t, SuiteOptions{Root: root, Filters: []string{"solo"}, NoReuse: true})
			ro := reuseRun(pricedRunner("1.0", "acme", "m", 10_000, 5_000))
			ro.EvidenceStore, ro.Prices, ro.MaxCostUSD = store, prices, 10.0
			ro.BeforeSpend = func(Estimate) (float64, error) { return tc.hookCap, nil }
			sum, err := RunSuite(context.Background(), s.Dir, ro)
			if err != nil || sum.MaxCostUSD != tc.wantCap {
				t.Fatalf("RunSuite = %+v, %v; want MaxCostUSD=%.2f", sum, err, tc.wantCap)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan skill eval run` supports parallel execution, fail-closed USD caps, and fixture `bin/` shims
func TestPreRunEstimateJudgeOnlyCountsZeroTrialsAndUsesJudgeModel(t *testing.T) {
	root := corpusRoot(t)
	write(t, filepath.Join(root, ".lotan", "skills", "solo", "evals", "evals.json"), `{
  "schema_version": 1,
  "skill": "solo",
  "evals": [{
    "id": "c1",
    "mode": "loaded",
    "prompt": "Explain the architecture carefully.",
    "expect": {
      "outcome": {"contains": ["DONE"]},
      "rubric": {
        "pass_threshold": 0.5,
        "criteria": [{"id": "q1", "pillar": "outcome", "description": "Clear answer.", "weight": 1.0}]
      }
    }
  }]
}`)
	prices := estimatePrices(t)
	single := prepare(t, PrepareOptions{Skill: filepath.Join(root, ".lotan", "skills", "solo.md")})

	// Run trials only (simulate existing records without judgments by failing judge or removing judgments).
	rTrial := pricedRunner("1.0", "acme", "m", 100, 64)
	rJudge := &fakeRunner{out: func(s TrialSpec) TrialOutput {
		return TrialOutput{
			Status:    StatusOK,
			FinalText: `{"scores":[{"id":"q1","score":1.0,"reason":"ok"}]}`,
			Usage:     Usage{Provider: "acme", Model: "judge", Input: 1000, Output: 500},
		}
	}}
	if _, err := Run(context.Background(), single.Dir, RunOptions{
		ApproveModelRun: true, Runner: rTrial, JudgeRunner: rJudge,
		Model: "acme/m", JudgeModel: "acme/judge", Prices: prices,
	}); err != nil {
		t.Fatalf("initial Run: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(single.Dir, "judgments")); err != nil {
		t.Fatal(err)
	}

	// JudgeOnly must count 0 trials, 2 judgments, priced with acme/judge (price-floor).
	var gotEst Estimate
	rJudge2 := &fakeRunner{out: rJudge.out}
	_, err := Run(context.Background(), single.Dir, RunOptions{
		ApproveModelRun: true, Runner: rTrial, JudgeRunner: rJudge2,
		Model: "other/unpriced", JudgeModel: "acme/judge",
		JudgeOnly: true, Prices: prices, MaxCostUSD: 0.00001,
		BeforeSpend: func(est Estimate) (float64, error) {
			gotEst = est
			return 0, nil
		},
	})
	if !errors.Is(err, ErrRefused) || rJudge2.ran() != 0 {
		t.Fatalf("JudgeOnly below cap = %v (ran %d), want ErrRefused and 0 judge calls", err, rJudge2.ran())
	}
	if _, err := Run(context.Background(), single.Dir, RunOptions{
		ApproveModelRun: true, Runner: rTrial, JudgeRunner: rJudge2,
		Model: "other/unpriced", JudgeModel: "acme/judge",
		JudgeOnly: true, Prices: prices, MaxCostUSD: 1.0,
		BeforeSpend: func(est Estimate) (float64, error) {
			gotEst = est
			return 0, nil
		},
	}); err != nil {
		t.Fatalf("JudgeOnly above cap: %v", err)
	}
	if gotEst.Trials != 0 || gotEst.Judgments != 2 || !gotEst.Known || gotEst.Basis != EstimateBasisPriceFloor {
		t.Fatalf("JudgeOnly estimate = %+v, want Trials=0 Judgments=2 Known=true Basis=price-floor", gotEst)
	}
}
