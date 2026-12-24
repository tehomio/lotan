// This file grades benchmark trials and decides runs: per-trial
// deterministic-first grading, USD cost from the shared price table, per-arm
// aggregation, the Pareto frontier and the candidate-versus-baseline verdict
// (DecideBench).

package bench

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/evalcore"
	"github.com/tehomio/lotan/internal/pricing"
)

// CostFromUsage prices one trial's usage with the shared table. A bare model
// id (as tiers.toml binds it) is qualified as <provider>/<model>, the key
// prices.toml uses, and a provider-qualified one names its own provider when
// provider is empty. Reasoning tokens are not reported separately by the
// harness and count as zero. ok is false for an unpriced model.
func CostFromUsage(prices pricing.PriceTable, provider, model string, u evalcore.Usage) (float64, bool) {
	var candidates [][2]string
	if p, bare, found := strings.Cut(model, "/"); found {
		if provider == "" {
			provider = p
		}
		candidates = append(candidates, [2]string{provider, model}, [2]string{provider, bare})
	} else if provider != "" {
		candidates = append(candidates, [2]string{provider, provider + "/" + model}, [2]string{provider, model})
	}
	zero := int64(0)
	counts := pricing.TokenCounts{
		Input: &u.Input, Output: &u.Output, CacheRead: &u.CacheRead, CacheWrite: &u.CacheWrite, Reasoning: &zero,
	}
	for _, c := range candidates {
		if c, ok := prices.Cost(c[0], c[1], counts); ok {
			return c, true
		}
	}
	// An unpriced model falls back to the cost the harness itself reported.
	if u.CostUSD > 0 && !math.IsNaN(u.CostUSD) && !math.IsInf(u.CostUSD, 0) {
		return u.CostUSD, true
	}
	return 0, false
}

// evalExpect converts a task's assertions to the evaluation engine's.
func evalExpect(e Expect) (evalcore.Expect, *evalcore.Rubric) {
	var out evalcore.Expect
	if o := e.Outcome; o != nil {
		eo := &evalcore.Outcome{Contains: o.Contains, NotContains: o.NotContains, Regex: o.Regex}
		for _, g := range o.CodeGraders {
			eo.CodeGraders = append(eo.CodeGraders, evalcore.CodeGrader{ID: g.ID, Command: g.Command, TimeoutS: g.TimeoutS})
		}
		out.Outcome = eo
	}
	if p := e.Process; p != nil {
		out.Process = &evalcore.Process{SkillRead: p.SkillRead, ToolCalled: p.ToolCalled, ToolNotCalled: p.ToolNotCalled,
			ToolSequence: p.ToolSequence, MaxTurns: p.MaxTurns, MaxToolErrors: p.MaxToolErrors}
	}
	if s := e.Style; s != nil {
		out.Style = &evalcore.Style{NotContains: s.NotContains, MaxOutputChars: s.MaxOutputChars}
	}
	if f := e.Efficiency; f != nil {
		out.Efficiency = &evalcore.Efficiency{MaxWallMS: f.MaxWallMS, MaxTokens: f.MaxTokens, MinCacheHitRatio: f.MinCacheHitRatio}
	}
	if r := e.Rubric; r != nil {
		er := &evalcore.Rubric{PassThreshold: r.PassThreshold}
		for _, c := range r.Criteria {
			er.Criteria = append(er.Criteria, evalcore.Criterion{ID: c.ID, Pillar: c.Pillar, Description: c.Description, Weight: c.Weight})
		}
		out.Rubric = er
		return out, er
	}
	return out, nil
}

// gradeTrialWithSkills runs the deterministic pillar checks, the skill-read
// check (only for an arm that mounts skills: an arm without any cannot read
// one) and the judgment (nil without a rubric) against one valid trial output
// and returns its failures; the trial passes iff there are none.
func gradeTrialWithSkills(e evalcore.Expect, out *evalcore.TrialOutput, j *evalcore.Judgment, armHasSkills bool) []evalcore.Failure {
	f := evalcore.EvaluatePillars(e, out, j)
	if p := e.Process; armHasSkills && p != nil && p.SkillRead != nil {
		// Skills mount as a catalog, so a read of any SKILL.md counts.
		read := out.SkillRead
		for _, s := range out.Trajectory {
			read = read || strings.Contains(s.ArgsSummary, "SKILL.md")
		}
		if read != *p.SkillRead {
			f = append(f, evalcore.Failure{Pillar: evalcore.PillarProcess, Check: "skill_read",
				Detail: fmt.Sprintf("skill read %t, expected %t", read, *p.SkillRead)})
		}
	}
	return f
}

// cacheKnown reports whether a trial's usage carried cache telemetry.
func cacheKnown(t TrialRecord) bool {
	return t.InputTokens+t.CacheReadTokens+t.CacheWriteTokens > 0
}

// median is the middle value of xs (the mean of the two middle values for an
// even count); xs is sorted in place. It is 0 for no values.
func median(xs []float64) float64 {
	n := len(xs)
	if n == 0 {
		return 0
	}
	slices.Sort(xs)
	if n%2 == 1 {
		return xs[n/2]
	}
	return (xs[n/2-1] + xs[n/2]) / 2
}

// Summarize aggregates trials per arm, in the given arm order: trial and
// valid counts, pass rate with its Wilson 95% interval, the per-task mean of
// pass@k and pass^k (k = repeats, capped at a task's valid trials), and
// per-trial means of tokens, wall time, cache-hit ratio (over trials with
// cache telemetry) and USD (known only when every valid trial is priced),
// the per-task-median tokens and USD, cost per pass and the efficiency pass
// rate. The Pareto flags are set by MarkPareto.
func Summarize(trials []TrialRecord, arms []string, repeats int) []ArmSummary {
	out := make([]ArmSummary, 0, len(arms))
	for _, arm := range arms {
		s := ArmSummary{Arm: arm}
		type cell struct {
			n, c      int
			tokens    []float64
			usd       []float64
			allPriced bool
		}
		tasks := map[string]*cell{}
		var tokens, wall, cache, usd float64
		var cached, priced, effPassed int
		for _, t := range trials {
			if t.Arm != arm {
				continue
			}
			s.Trials++
			if t.Status != evalcore.StatusOK {
				continue
			}
			s.Valid++
			c := tasks[t.TaskID]
			if c == nil {
				c = &cell{allPriced: true}
				tasks[t.TaskID] = c
			}
			c.n++
			c.tokens = append(c.tokens, float64(t.TotalTokens))
			if t.USDCost != nil {
				c.usd = append(c.usd, *t.USDCost)
			} else {
				c.allPriced = false
			}
			if t.EfficiencyPassed {
				effPassed++
			}
			if t.Passed {
				s.Passed++
				c.c++
			}
			tokens += float64(t.TotalTokens)
			wall += float64(t.WallMS)
			if cacheKnown(t) {
				cached++
				cache += t.CacheHitRatio
			}
			if t.USDCost != nil {
				priced++
				usd += *t.USDCost
			}
		}
		s.PassRate = evalcore.Rate(s.Passed, s.Valid)
		ci := evalcore.Wilson(s.Valid, s.Passed)
		s.WilsonLo, s.WilsonHi = ci[0], ci[1]
		if s.Valid > 0 {
			n := float64(s.Valid)
			s.MeanTokens, s.MeanWallMS = tokens/n, wall/n
			if priced == s.Valid {
				s.MeanUSD, s.USDKnown = usd/n, true
			}
		}
		if cached > 0 {
			s.MeanCacheHitRatio = cache / float64(cached)
		}
		s.CacheKnown = cached > 0
		s.EfficiencyPassRate, s.EfficiencyKnown = evalcore.Rate(effPassed, s.Valid), s.Valid > 0
		if len(tasks) > 0 {
			var medTokens, medUSD float64
			usdAll := true
			for _, c := range tasks {
				medTokens += median(c.tokens)
				if c.allPriced {
					medUSD += median(c.usd)
				} else {
					usdAll = false
				}
			}
			s.MedianTokens, s.MedianKnown = medTokens/float64(len(tasks)), true
			if s.USDKnown && usdAll {
				s.MedianUSD = medUSD / float64(len(tasks))
			}
			if s.USDKnown && s.Passed > 0 && s.PassRate > 0 {
				s.CostPerPassUSD, s.CostPerPassKnown = s.MedianUSD/s.PassRate, true
			}
			for _, c := range tasks {
				k := max(1, min(repeats, c.n))
				s.PassAtK += evalcore.PassAtK(c.n, c.c, k)
				s.PassPowK += evalcore.PassPowK(c.n, c.c, k)
			}
			s.PassAtK /= float64(len(tasks))
			s.PassPowK /= float64(len(tasks))
		}
		out = append(out, s)
	}
	return out
}

// MarkPareto sets ParetoOptimal on every arm on the cost/pass-rate frontier:
// an arm with valid trials is optimal iff no other such arm passes at least
// as often for at most its cost, strictly better on one of the two. Cost is,
// in order of preference: per-task-median USD when every arm has it, mean USD
// per trial when every arm is priced, per-task-median tokens when every arm has
// them, else mean tokens per trial.
func MarkPareto(arms []ArmSummary) {
	usd, medUSD, med := true, true, true
	for _, a := range arms {
		if a.Valid == 0 {
			continue
		}
		usd = usd && a.USDKnown
		medUSD = medUSD && a.USDKnown && a.MedianKnown
		med = med && a.MedianKnown
	}
	cost := func(a ArmSummary) float64 {
		switch {
		case medUSD:
			return a.MedianUSD
		case usd:
			return a.MeanUSD
		case med:
			return a.MedianTokens
		}
		return a.MeanTokens
	}
	for i := range arms {
		a := &arms[i]
		a.ParetoOptimal = a.Valid > 0
		for _, b := range arms {
			if !a.ParetoOptimal {
				break
			}
			if b.Arm == a.Arm || b.Valid == 0 {
				continue
			}
			dp, dc := evalcore.Sign(b.PassRate-a.PassRate), evalcore.Sign(cost(*a)-cost(b))
			if dp >= 0 && dc >= 0 && (dp > 0 || dc > 0) {
				a.ParetoOptimal = false
			}
		}
	}
}

// ParetoArms lists the names of the arms MarkPareto flagged, in arm order.
func ParetoArms(arms []ArmSummary) []string {
	out := []string{}
	for _, a := range arms {
		if a.ParetoOptimal {
			out = append(out, a.Arm)
		}
	}
	return out
}

// VerdictArms picks the arms a run's verdict compares, from the matrix's arm
// order: the head is the candidate arm when present, else the last arm; the
// base is full-baseline when present and not the head, else the first arm.
// The built-in ablation-4 preset without a candidate thus asks whether the
// full surface set beats the bare harness.
func VerdictArms(arms []string) (base, head string) {
	if len(arms) == 0 {
		return "", ""
	}
	head = arms[len(arms)-1]
	if slices.Contains(arms, ArmCandidate) {
		head = ArmCandidate
	}
	base = arms[0]
	if head != ArmFullBaseline && slices.Contains(arms, ArmFullBaseline) {
		base = ArmFullBaseline
	}
	return base, head
}

// Compare modes: a candidate verdict gates on cost; an ablation verdict only
// reports it, because an ablation measures what a surface adds, not whether a
// change is cheap enough to ship.
const (
	CompareModeCandidate = "candidate"
	CompareModeAblation  = "ablation"
)

// BenchInput is what DecideBench decides on.
type BenchInput struct {
	// Incomplete counts invalid, timed-out or missing trials of the two
	// compared arms (and, across runs, tasks only one side ran).
	Incomplete int
	Base, Head ArmSummary
	// HeadCacheKnown is whether the head arm carried cache telemetry; the
	// cache-hit floor applies only then.
	HeadCacheKnown bool
	Guardrails     Guardrails
	// Mode is CompareModeCandidate (or empty) or CompareModeAblation.
	Mode string
	// SignTestP is the paired sign-test p-value of the pass-rate delta;
	// SignTestKnown is false when the caller has no paired blocks to test.
	SignTestP     float64
	SignTestKnown bool
}

// BenchVerdict is DecideBench's decision and the deltas it rests on.
type BenchVerdict struct {
	Verdict string `json:"verdict"`
	Reason  string `json:"reason"`
	// PassRateDelta and PassPowKDelta are head minus base.
	PassRateDelta float64 `json:"pass_rate_delta"`
	PassPowKDelta float64 `json:"pass_pow_k_delta"`
	// TokenTaxPct and USDDeltaPct are the head's per-trial cost change in
	// percent of the base's; null when the base cost is zero or unpriced.
	// Per-task medians are used when both arms have them.
	TokenTaxPct *float64 `json:"token_tax_pct"`
	USDDeltaPct *float64 `json:"usd_delta_pct"`
	// Breaches are the guardrails the head breaches.
	Breaches []string `json:"breaches"`
}

func pctDelta(base, head float64) *float64 {
	if base <= 0 {
		return nil
	}
	v := (head - base) / base * 100
	return &v
}

// DecideBench applies the mutually exclusive benchmark verdict precedence,
// highest first:
//
//  1. any incomplete trial: run-more
//  2. pass^k delta below min_pass_pow_k_delta: reject
//  3. negative lift, significant: reject
//  4. negative lift, not significant, with a guardrail breach: reject
//  5. negative lift, not significant: run-more
//  6. zero lift with a cache breach, or (candidate mode) a cost tax: reject
//  7. positive lift with a guardrail breach: revise
//  8. positive lift, not significant: run-more
//  9. positive lift, significant, within the guardrails: keep
//  10. zero lift at strictly lower cost: keep (a Pareto improvement)
//  11. otherwise: run-more
//
// Cost is compared on per-task medians when both arms have them, in USD when
// both are priced (the token tax is then reported but not enforced), else in
// tokens. Ablation mode reports cost deltas without a cost breach. A lift is
// significant when the paired sign test's p is within max_sign_test_p (always,
// at 1.0 or without a sign test).
func DecideBench(in BenchInput) BenchVerdict {
	b, h, g := in.Base, in.Head, in.Guardrails
	ablation := in.Mode == CompareModeAblation
	v := BenchVerdict{
		PassRateDelta: h.PassRate - b.PassRate,
		PassPowKDelta: h.PassPowK - b.PassPowK,
		Breaches:      []string{},
	}
	bTokens, hTokens, bUSD, hUSD := b.MeanTokens, h.MeanTokens, b.MeanUSD, h.MeanUSD
	if b.MedianKnown && h.MedianKnown {
		bTokens, hTokens, bUSD, hUSD = b.MedianTokens, h.MedianTokens, b.MedianUSD, h.MedianUSD
	}
	priced := b.USDKnown && h.USDKnown
	v.TokenTaxPct = pctDelta(bTokens, hTokens)
	costSign := evalcore.Sign(hTokens - bTokens)
	if priced {
		v.USDDeltaPct = pctDelta(bUSD, hUSD)
		costSign = evalcore.Sign(hUSD - bUSD)
	}
	if !ablation && costSign > 0 {
		if priced {
			if v.USDDeltaPct == nil || *v.USDDeltaPct > g.MaxUSDDeltaPct+evalcore.Eps {
				v.Breaches = append(v.Breaches, fmt.Sprintf("usd_delta_pct %s exceeds max_usd_delta_pct %g", pctText(v.USDDeltaPct), g.MaxUSDDeltaPct))
			}
		} else if v.TokenTaxPct == nil || *v.TokenTaxPct > g.MaxTokenTaxPct+evalcore.Eps {
			v.Breaches = append(v.Breaches, fmt.Sprintf("token_tax_pct %s exceeds max_token_tax_pct %g", pctText(v.TokenTaxPct), g.MaxTokenTaxPct))
		}
	}
	cacheBreach := in.HeadCacheKnown && h.MeanCacheHitRatio < g.MinCacheHitRatio-evalcore.Eps
	if cacheBreach {
		v.Breaches = append(v.Breaches, fmt.Sprintf("cache_hit_ratio %.2f is below min_cache_hit_ratio %g", h.MeanCacheHitRatio, g.MinCacheHitRatio))
	}
	passPowKBreach := v.PassPowKDelta < g.MinPassPowKDelta-evalcore.Eps
	if passPowKBreach {
		v.Breaches = append(v.Breaches, fmt.Sprintf("pass_pow_k_delta %+.3f below min_pass_pow_k_delta %g", v.PassPowKDelta, g.MinPassPowKDelta))
	}

	maxP := g.MaxSignTestP
	if maxP == 0 {
		maxP = 1
	}
	significant := !in.SignTestKnown || maxP >= 1-evalcore.Eps || in.SignTestP <= maxP+evalcore.Eps
	notSignificant := fmt.Sprintf("sign_test_p %.3f exceeds max_sign_test_p %g", in.SignTestP, maxP)

	lift := evalcore.Sign(v.PassRateDelta)
	switch {
	case in.Incomplete > 0:
		v.Verdict, v.Reason = evalcore.VerdictRunMore,
			fmt.Sprintf("%d invalid, timed-out or missing trials make %s vs %s incomplete", in.Incomplete, h.Arm, b.Arm)
	case passPowKBreach:
		v.Verdict, v.Reason = evalcore.VerdictReject,
			fmt.Sprintf("pass^k delta %+.3f is below min_pass_pow_k_delta %g", v.PassPowKDelta, g.MinPassPowKDelta)
	case lift < 0 && significant:
		v.Verdict, v.Reason = evalcore.VerdictReject,
			fmt.Sprintf("negative pass-rate lift (%+.3f) of %s over %s", v.PassRateDelta, h.Arm, b.Arm)
	case lift < 0 && len(v.Breaches) > 0:
		v.Verdict, v.Reason = evalcore.VerdictReject,
			fmt.Sprintf("negative pass-rate lift (%+.3f) of %s over %s, not significant (%s), with %s", v.PassRateDelta, h.Arm, b.Arm, notSignificant, strings.Join(v.Breaches, "; "))
	case lift < 0:
		v.Verdict, v.Reason = evalcore.VerdictRunMore,
			fmt.Sprintf("negative pass-rate lift (%+.3f) of %s over %s is not significant: %s", v.PassRateDelta, h.Arm, b.Arm, notSignificant)
	case lift == 0 && (cacheBreach || (!ablation && costSign > 0)):
		if costSign > 0 && !ablation {
			v.Verdict, v.Reason = evalcore.VerdictReject,
				fmt.Sprintf("zero pass-rate lift with a cost tax (%+.0f tokens per trial, USD %s)", hTokens-bTokens, pctText(v.USDDeltaPct))
		} else {
			v.Verdict, v.Reason = evalcore.VerdictReject,
				fmt.Sprintf("zero pass-rate lift with cache-hit ratio %.2f below min_cache_hit_ratio %g", h.MeanCacheHitRatio, g.MinCacheHitRatio)
		}
	case lift > 0 && len(v.Breaches) > 0:
		v.Verdict, v.Reason = evalcore.VerdictRevise,
			fmt.Sprintf("positive pass-rate lift (%+.3f) but %s", v.PassRateDelta, strings.Join(v.Breaches, "; "))
	case lift > 0 && !significant:
		v.Verdict, v.Reason = evalcore.VerdictRunMore,
			fmt.Sprintf("positive pass-rate lift (%+.3f) of %s over %s is not significant: %s", v.PassRateDelta, h.Arm, b.Arm, notSignificant)
	case lift > 0:
		v.Verdict, v.Reason = evalcore.VerdictKeep,
			fmt.Sprintf("positive pass-rate lift (%+.3f) of %s over %s within every guardrail", v.PassRateDelta, h.Arm, b.Arm)
	case lift == 0 && costSign < 0:
		v.Verdict, v.Reason = evalcore.VerdictKeep,
			fmt.Sprintf("equal pass rate at lower cost (%+.0f tokens per trial): a Pareto improvement", hTokens-bTokens)
	default:
		v.Verdict, v.Reason = evalcore.VerdictRunMore, "no difference observed between the arms"
	}
	return v
}

func pctText(p *float64) string {
	if p == nil {
		return "n/a"
	}
	return fmt.Sprintf("%+.1f%%", *p)
}

// ArmComparison is a run's verdict: its head arm against its base arm over
// matched (task, repeat) blocks.
type ArmComparison struct {
	Base string `json:"base"`
	Head string `json:"head"`
	// Wins, Losses and Ties count matched blocks where only the head, only
	// the base, or both or neither passed.
	Wins      int     `json:"wins"`
	Losses    int     `json:"losses"`
	Ties      int     `json:"ties"`
	SignTestP float64 `json:"sign_test_p"`
	BenchVerdict
}

// CompareArms decides the run's head arm against its base arm (see
// VerdictArms) from summaries arms of trials: a paired exact sign test over
// the blocks where both arms have a valid trial, and DecideBench with every
// invalid or missing trial of either arm counted incomplete.
func CompareArms(trials []TrialRecord, arms []ArmSummary, base, head string, g Guardrails) (ArmComparison, error) {
	var bs, hs *ArmSummary
	for i := range arms {
		switch arms[i].Arm {
		case base:
			bs = &arms[i]
		case head:
			hs = &arms[i]
		}
	}
	if bs == nil || hs == nil || base == head {
		return ArmComparison{}, fmt.Errorf("compare arms: %q and %q must be two distinct arms of the run", base, head)
	}
	type pair struct{ base, head *TrialRecord }
	blocks := map[int]*pair{}
	headCache := false
	for i := range trials {
		t := &trials[i]
		if t.Arm != base && t.Arm != head {
			continue
		}
		p := blocks[t.BlockIdx]
		if p == nil {
			p = &pair{}
			blocks[t.BlockIdx] = p
		}
		if t.Arm == base {
			p.base = t
		} else {
			p.head = t
			headCache = headCache || (t.Status == evalcore.StatusOK && cacheKnown(*t))
		}
	}
	c := ArmComparison{Base: base, Head: head}
	incomplete := 0
	for _, p := range blocks {
		ok := true
		for _, t := range []*TrialRecord{p.base, p.head} {
			if t == nil || t.Status != evalcore.StatusOK {
				incomplete++
				ok = false
			}
		}
		if !ok {
			continue
		}
		switch {
		case p.head.Passed && !p.base.Passed:
			c.Wins++
		case p.base.Passed && !p.head.Passed:
			c.Losses++
		default:
			c.Ties++
		}
	}
	c.SignTestP = evalcore.SignTest(c.Wins, c.Losses)
	mode := CompareModeAblation
	if head == ArmCandidate {
		mode = CompareModeCandidate
	}
	c.BenchVerdict = DecideBench(BenchInput{Incomplete: incomplete, Base: *bs, Head: *hs, HeadCacheKnown: headCache, Guardrails: g,
		Mode: mode, SignTestP: c.SignTestP, SignTestKnown: true})
	return c, nil
}

// mustJSON renders plain data compactly for a stored JSON column.
func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil || len(b) == 0 {
		return "null"
	}
	return string(b)
}

// finiteOr returns v, or def when v is NaN or infinite.
func finiteOr(v, def float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return def
	}
	return v
}
