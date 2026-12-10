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
	if p, _, found := strings.Cut(model, "/"); found {
		if provider == "" {
			provider = p
		}
	} else if provider != "" {
		model = provider + "/" + model
	}
	zero := int64(0)
	return prices.Cost(provider, model, pricing.TokenCounts{
		Input: &u.Input, Output: &u.Output, CacheRead: &u.CacheRead, CacheWrite: &u.CacheWrite, Reasoning: &zero,
	})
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

// gradeTrial runs the deterministic pillar checks, the skill-read check and
// the judgment (nil without a rubric) against one valid trial output and
// returns its failures; the trial passes iff there are none.
func gradeTrial(e evalcore.Expect, out *evalcore.TrialOutput, j *evalcore.Judgment) []evalcore.Failure {
	f := evalcore.EvaluatePillars(e, out, j)
	if p := e.Process; p != nil && p.SkillRead != nil {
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
func cacheKnown(t TrialRecord) bool { return t.InputTokens+t.CacheReadTokens > 0 }

// Summarize aggregates trials per arm, in the given arm order: trial and
// valid counts, pass rate with its Wilson 95% interval, the per-task mean of
// pass@k and pass^k (k = repeats, capped at a task's valid trials), and
// per-trial means of tokens, wall time, cache-hit ratio (over trials with
// cache telemetry) and USD (known only when every valid trial is priced).
// The Pareto flags are set by MarkPareto.
func Summarize(trials []TrialRecord, arms []string, repeats int) []ArmSummary {
	out := make([]ArmSummary, 0, len(arms))
	for _, arm := range arms {
		s := ArmSummary{Arm: arm}
		type cell struct{ n, c int }
		tasks := map[string]*cell{}
		var tokens, wall, cache, usd float64
		var cached, priced int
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
				c = &cell{}
				tasks[t.TaskID] = c
			}
			c.n++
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
		if len(tasks) > 0 {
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
// as often for at most its cost, strictly better on one of the two. Cost is
// mean USD per trial when every arm is priced, else mean tokens per trial.
func MarkPareto(arms []ArmSummary) {
	usd := true
	for _, a := range arms {
		if a.Valid > 0 && !a.USDKnown {
			usd = false
		}
	}
	cost := func(a ArmSummary) float64 {
		if usd {
			return a.MeanUSD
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

// DecideBench applies the mutually exclusive benchmark verdict precedence:
// run-more on any incomplete trial; reject on a negative pass-rate lift, a
// pass^k delta below the guardrail, or zero lift with a token or USD tax;
// revise on a positive lift that breaches a cost or cache guardrail; keep on
// a positive lift within the guardrails, or on zero lift at a strictly lower
// cost (a Pareto improvement); and run-more when nothing differs.
func DecideBench(in BenchInput) BenchVerdict {
	b, h, g := in.Base, in.Head, in.Guardrails
	v := BenchVerdict{
		PassRateDelta: h.PassRate - b.PassRate,
		PassPowKDelta: h.PassPowK - b.PassPowK,
		TokenTaxPct:   pctDelta(b.MeanTokens, h.MeanTokens),
		Breaches:      []string{},
	}
	priced := b.USDKnown && h.USDKnown
	if priced {
		v.USDDeltaPct = pctDelta(b.MeanUSD, h.MeanUSD)
	}
	tokenSign := evalcore.Sign(h.MeanTokens - b.MeanTokens)
	usdSign := 0
	if priced {
		usdSign = evalcore.Sign(h.MeanUSD - b.MeanUSD)
	}
	if priced && usdSign > 0 && (v.USDDeltaPct == nil || *v.USDDeltaPct > g.MaxUSDDeltaPct+evalcore.Eps) {
		v.Breaches = append(v.Breaches, fmt.Sprintf("usd_delta_pct %s exceeds max_usd_delta_pct %g", pctText(v.USDDeltaPct), g.MaxUSDDeltaPct))
	}
	if tokenSign > 0 && (v.TokenTaxPct == nil || *v.TokenTaxPct > g.MaxTokenTaxPct+evalcore.Eps) {
		v.Breaches = append(v.Breaches, fmt.Sprintf("token_tax_pct %s exceeds max_token_tax_pct %g", pctText(v.TokenTaxPct), g.MaxTokenTaxPct))
	}
	if in.HeadCacheKnown && h.MeanCacheHitRatio < g.MinCacheHitRatio-evalcore.Eps {
		v.Breaches = append(v.Breaches, fmt.Sprintf("cache_hit_ratio %.2f is below min_cache_hit_ratio %g", h.MeanCacheHitRatio, g.MinCacheHitRatio))
	}

	lift := evalcore.Sign(v.PassRateDelta)
	switch {
	case in.Incomplete > 0:
		v.Verdict, v.Reason = evalcore.VerdictRunMore,
			fmt.Sprintf("%d invalid, timed-out or missing trials make %s vs %s incomplete", in.Incomplete, h.Arm, b.Arm)
	case lift < 0:
		v.Verdict, v.Reason = evalcore.VerdictReject,
			fmt.Sprintf("negative pass-rate lift (%+.3f) of %s over %s", v.PassRateDelta, h.Arm, b.Arm)
	case v.PassPowKDelta < g.MinPassPowKDelta-evalcore.Eps:
		v.Verdict, v.Reason = evalcore.VerdictReject,
			fmt.Sprintf("pass^k delta %+.3f is below min_pass_pow_k_delta %g", v.PassPowKDelta, g.MinPassPowKDelta)
	case lift == 0 && (tokenSign > 0 || usdSign > 0):
		v.Verdict, v.Reason = evalcore.VerdictReject,
			fmt.Sprintf("zero pass-rate lift with a cost tax (%+.0f tokens per trial, USD %s)", h.MeanTokens-b.MeanTokens, pctText(v.USDDeltaPct))
	case lift > 0 && len(v.Breaches) > 0:
		v.Verdict, v.Reason = evalcore.VerdictRevise,
			fmt.Sprintf("positive pass-rate lift (%+.3f) but %s", v.PassRateDelta, strings.Join(v.Breaches, "; "))
	case lift > 0:
		v.Verdict, v.Reason = evalcore.VerdictKeep,
			fmt.Sprintf("positive pass-rate lift (%+.3f) of %s over %s within every guardrail", v.PassRateDelta, h.Arm, b.Arm)
	case tokenSign < 0 || usdSign < 0:
		v.Verdict, v.Reason = evalcore.VerdictKeep,
			fmt.Sprintf("equal pass rate at lower cost (%+.0f tokens per trial): a Pareto improvement", h.MeanTokens-b.MeanTokens)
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
	c.BenchVerdict = DecideBench(BenchInput{Incomplete: incomplete, Base: *bs, Head: *hs, HeadCacheKnown: headCache, Guardrails: g})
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
