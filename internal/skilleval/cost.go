package skilleval

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/pricing"
	"github.com/tehomio/lotan/internal/skillmeta"
)

// EstimateBasis values name the evidence rung used to compute an Estimate,
// ordered from strongest to weakest: skill-history -> model-history ->
// token-history -> price-floor -> unknown (plus none when 0 work will run).
const (
	EstimateBasisNone         = "none"
	EstimateBasisSkillHistory = "skill-history"
	EstimateBasisModelHistory = "model-history"
	EstimateBasisTokenHistory = "token-history"
	EstimateBasisPriceFloor   = "price-floor"
	EstimateBasisUnknown      = "unknown"
)

// priceFloorOutputTokens is the minimal per-call output token floor used by
// the price-floor estimate rung when no historical usage exists.
const priceFloorOutputTokens int64 = 64

// Estimate is a pre-run dollar cost estimate for the trials and judgments a
// run will execute (reused skills excluded).
type Estimate struct {
	USD       float64
	Known     bool
	Basis     string
	Trials    int
	Judgments int
}

// pricesFile is the user's price overrides, under the private root.
const pricesFile = "prices.toml"

// loadPrices is the table a run prices its calls with: opts.Prices when set,
// else the embedded table under the user's ~/.lotan/prices.toml. Under a
// cost cap an unreadable override refuses the run (the cap must not price
// with a table the operator did not intend); uncapped it falls back to the
// embedded table.
func loadPrices(opts RunOptions) (*pricing.PriceTable, error) {
	if opts.Prices != nil {
		return opts.Prices, nil
	}
	var paths []string
	if root, err := fspath.PrivateRoot(); err == nil {
		paths = append(paths, filepath.Join(root, pricesFile))
	}
	table, err := pricing.LoadPricesWithOverrides(paths...)
	if err != nil {
		if opts.MaxCostUSD > 0 {
			return nil, refusef("--max-cost-usd needs a usable price table: %v", err)
		}
		if table, err = pricing.LoadPrices(); err != nil {
			return nil, fmt.Errorf("skill eval run: %w", err)
		}
	}
	return &table, nil
}

// validCap refuses a negative, NaN or infinite --max-cost-usd. Zero is
// uncapped.
func validCap(v float64) error {
	if v < 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return refusef("--max-cost-usd must be a finite amount >= 0 (0 is uncapped)")
	}
	return nil
}

// callCost is the dollar cost of one trial or judge call: the price table's
// for the requested model (or, when none was requested, the provider and
// model Pi reports), else the cost Pi reports itself. A call that used no
// tokens costs nothing; ok is false when a call used tokens and neither
// source prices it. The table prices only per-component counts, so a call
// that reports just a total (no input, output or cache split) is priced by
// Pi's own cost or not at all.
func callCost(prices *pricing.PriceTable, model string, u Usage) (float64, bool) {
	components := u.Input + u.Output + u.CacheRead + u.CacheWrite
	if components+u.TotalTokens == 0 && u.CostUSD == 0 {
		return 0, true
	}
	if prices != nil && components > 0 {
		zero := int64(0)
		counts := pricing.TokenCounts{Input: &u.Input, Output: &u.Output, CacheRead: &u.CacheRead,
			CacheWrite: &u.CacheWrite, Reasoning: &zero}
		for _, c := range priceCandidates(model, u.Provider, u.Model) {
			if usd, ok := prices.Cost(c[0], c[1], counts); ok {
				return usd, true
			}
		}
	}
	if u.CostUSD > 0 {
		return u.CostUSD, true
	}
	return 0, false
}

// priceCandidates are the (provider, model) rows a call may be priced under:
// the requested provider/model as written and bare, then Pi's reported
// provider with its model as written and provider-qualified.
func priceCandidates(requested, provider, model string) [][2]string {
	var out [][2]string
	if p, bare, ok := strings.Cut(requested, "/"); ok && p != "" && bare != "" {
		out = append(out, [2]string{p, requested}, [2]string{p, bare})
	}
	if provider != "" && model != "" {
		out = append(out, [2]string{provider, model}, [2]string{provider, provider + "/" + model})
	}
	return out
}

// budget tracks a run's spend against its --max-cost-usd cap. Its methods
// are called from RunParallel's serialized callback and from the sequential
// judging, never concurrently.
type budget struct {
	max      float64
	prices   *pricing.PriceTable
	spent    float64
	exceeded bool
	reason   string
	// stop cancels every trial not yet started.
	stop context.CancelFunc
}

// charge adds one call's cost and reports it. Under a cap, an unpriced call
// (tokens spent, no known dollar cost) or reaching the cap stops the run:
// the cap fails closed and never runs uncapped.
func (b *budget) charge(model string, u Usage) float64 {
	usd, ok := callCost(b.prices, model, u)
	if !ok {
		if b.max > 0 && !b.exceeded {
			name := model
			if name == "" {
				name = strings.Trim(u.Provider+"/"+u.Model, "/")
			}
			b.halt(fmt.Sprintf("no price for model %q: --max-cost-usd cannot be enforced; add it to ~/.lotan/prices.toml", name))
		}
		return 0
	}
	b.spent += usd
	if b.max > 0 && b.spent >= b.max && !b.exceeded {
		b.halt(fmt.Sprintf("spent $%.4f, reaching --max-cost-usd $%.4f", b.spent, b.max))
	}
	return usd
}

func (b *budget) halt(reason string) {
	b.exceeded, b.reason = true, reason
	if b.stop != nil {
		b.stop()
	}
}

// errNotStarted marks a trial the budget stopped before it started.
var errNotStarted = errors.New("not started: the run was stopped")

// gatedRunner starts a trial only while stop is live, so a budget stop
// cancels unstarted work while trials already in flight finish cleanly
// under the run's own context.
type gatedRunner struct {
	r    Runner
	stop context.Context
}

func (g gatedRunner) Run(ctx context.Context, spec TrialSpec) (TrialOutput, error) {
	if g.stop.Err() != nil || ctx.Err() != nil {
		return TrialOutput{}, errNotStarted
	}
	return g.r.Run(ctx, spec)
}

// historyEntry holds one evidence-store entry's observed models and usage.
type historyEntry struct {
	skill      string
	trialModel string
	judgeModel string
	trials     []Usage
	judgments  []Usage
}

// scanStoreHistory reads every valid entry in the evidence store for cost
// estimation. Unreadable, malformed or mixed-model entries are skipped.
func scanStoreHistory(store string) []historyEntry {
	if store == "" {
		return nil
	}
	skillsRoot := filepath.Join(store, storeSkills)
	skills, err := os.ReadDir(skillsRoot)
	if err != nil {
		return nil
	}
	var out []historyEntry
	for _, se := range skills {
		if !se.IsDir() || !nameRE.MatchString(se.Name()) {
			continue
		}
		skillDir := filepath.Join(skillsRoot, se.Name())
		keys, err := os.ReadDir(skillDir)
		if err != nil {
			continue
		}
		for _, ke := range keys {
			if !ke.IsDir() || !isHexDigest(ke.Name()) {
				continue
			}
			keyDir := filepath.Join(skillDir, ke.Name())
			ids, err := os.ReadDir(keyDir)
			if err != nil {
				continue
			}
			for _, ie := range ids {
				if !ie.IsDir() || !isHexDigest(ie.Name()) {
					continue
				}
				if h, ok := readHistoryEntry(se.Name(), filepath.Join(keyDir, ie.Name())); ok {
					out = append(out, h)
				}
			}
		}
	}
	return out
}

func usagePresent(u Usage) bool {
	return u.Input+u.Output+u.CacheRead+u.CacheWrite+u.TotalTokens > 0 || u.CostUSD > 0
}

func readHistoryEntry(skill, dir string) (historyEntry, bool) {
	recPaths, _ := filepath.Glob(filepath.Join(dir, "records", "*.json"))
	if len(recPaths) == 0 {
		return historyEntry{}, false
	}
	trialModels := map[string]bool{}
	var trials []Usage
	for _, p := range recPaths {
		var rec Record
		if err := readJSON(p, maxRecordBytes, &rec); err != nil {
			return historyEntry{}, false
		}
		trialModels[usageModel(&rec.Usage)] = true
		if rec.Status == StatusOK || usagePresent(rec.Usage) {
			trials = append(trials, rec.Usage)
		}
	}
	tm, ok := single(trialModels)
	if !ok || len(trials) == 0 {
		return historyEntry{}, false
	}
	entry := historyEntry{skill: skill, trialModel: tm, trials: trials}
	judgePaths, _ := filepath.Glob(filepath.Join(dir, "judgments", "*.json"))
	if len(judgePaths) > 0 {
		judgeModels := map[string]bool{}
		var judgments []Usage
		for _, p := range judgePaths {
			var j Judgment
			if err := readJSON(p, maxRecordBytes, &j); err != nil {
				return historyEntry{}, false
			}
			judgeModels[usageModel(j.Usage)] = true
			if j.Usage != nil && (j.Status == StatusOK || usagePresent(*j.Usage)) {
				judgments = append(judgments, *j.Usage)
			}
		}
		if jm, ok := single(judgeModels); ok && len(judgments) > 0 {
			entry.judgeModel = jm
			entry.judgments = judgments
		}
	}
	return entry, true
}

// splitModel splits a model name into (provider, bare), collapsing a duplicate
// leading provider/provider/ prefix produced by usageModel when u.Model is
// already provider-qualified.
func splitModel(s string) (provider, bare string) {
	p, rest, ok := strings.Cut(s, "/")
	if !ok {
		return "", s
	}
	if p2, rest2, ok2 := strings.Cut(rest, "/"); ok2 && p2 == p {
		return p, rest2
	}
	return p, rest
}

// modelsMatch reports whether a requested model (provider/model or bare)
// matches an observed provider/model from a store entry.
func modelsMatch(requested, observed string) bool {
	if requested == "" || observed == "" {
		return false
	}
	if requested == observed {
		return true
	}
	rp, rbare := splitModel(requested)
	op, obare := splitModel(observed)
	if rbare == "" || obare == "" || rbare != obare {
		return false
	}
	return rp == "" || op == "" || rp == op
}

func usageToCounts(u Usage) (pricing.TokenCounts, bool) {
	if u.Input+u.Output+u.CacheRead+u.CacheWrite == 0 {
		return pricing.TokenCounts{}, false
	}
	zero := int64(0)
	return pricing.TokenCounts{
		Input:      &u.Input,
		Output:     &u.Output,
		CacheRead:  &u.CacheRead,
		CacheWrite: &u.CacheWrite,
		Reasoning:  &zero,
	}, true
}

// priceTokens prices token counts for model against prices, supporting both
// provider/model and bare model names (when unambiguous in prices).
func priceTokens(prices *pricing.PriceTable, model string, counts pricing.TokenCounts) (float64, bool) {
	if prices == nil || model == "" {
		return 0, false
	}
	for _, c := range priceCandidates(model, "", "") {
		if usd, ok := prices.Cost(c[0], c[1], counts); ok {
			return usd, true
		}
	}
	if strings.Contains(model, "/") {
		return 0, false
	}
	var (
		usd     float64
		matched int
	)
	for _, row := range prices.Prices {
		_, bare := splitModel(row.Model)
		if row.Model == model || bare == model {
			if c, ok := prices.Cost(row.Provider, row.Model, counts); ok {
				usd = c
				matched++
			}
		}
	}
	return usd, matched == 1
}

// meanFromHistory computes the mean per-call cost for skill and targetModel
// across history: skill-history -> model-history -> token-history.
func meanFromHistory(history []historyEntry, prices *pricing.PriceTable, skill, targetModel string, forJudge bool) (float64, string, bool) {
	if len(history) == 0 || targetModel == "" {
		return 0, "", false
	}
	if mean, ok := meanPricedUsage(history, prices, skill, targetModel, forJudge); ok {
		return mean, EstimateBasisSkillHistory, true
	}
	if mean, ok := meanPricedUsage(history, prices, "", targetModel, forJudge); ok {
		return mean, EstimateBasisModelHistory, true
	}
	if mean, ok := meanRepricedTokens(history, prices, skill, targetModel, forJudge); ok {
		return mean, EstimateBasisTokenHistory, true
	}
	if mean, ok := meanRepricedTokens(history, prices, "", targetModel, forJudge); ok {
		return mean, EstimateBasisTokenHistory, true
	}
	return 0, "", false
}

func meanPricedUsage(history []historyEntry, prices *pricing.PriceTable, skill, targetModel string, forJudge bool) (float64, bool) {
	var (
		sum float64
		n   int
	)
	for _, e := range history {
		if skill != "" && e.skill != skill {
			continue
		}
		obs, usages := e.trialModel, e.trials
		if forJudge {
			obs, usages = e.judgeModel, e.judgments
		}
		if !modelsMatch(targetModel, obs) {
			continue
		}
		for _, u := range usages {
			if usd, ok := callCost(prices, targetModel, u); ok {
				sum += usd
				n++
			}
		}
	}
	if n == 0 {
		return 0, false
	}
	return sum / float64(n), true
}

func meanRepricedTokens(history []historyEntry, prices *pricing.PriceTable, skill, targetModel string, forJudge bool) (float64, bool) {
	var (
		sum float64
		n   int
	)
	for _, e := range history {
		if skill != "" && e.skill != skill {
			continue
		}
		usages := e.trials
		if forJudge {
			usages = e.judgments
		}
		for _, u := range usages {
			counts, ok := usageToCounts(u)
			if !ok {
				continue
			}
			if usd, ok := priceTokens(prices, targetModel, counts); ok {
				sum += usd
				n++
			}
		}
	}
	if n == 0 {
		return 0, false
	}
	return sum / float64(n), true
}

// pendingJudgments returns the rubric trials of u that will be judged.
func pendingJudgments(u *runUnit, judgeOnly bool) []Trial {
	dir := filepath.Join(u.dir, "judgments")
	var out []Trial
	for _, t := range u.plan.Trials {
		c, ok := u.plan.caseByID(t.Case)
		if !ok || c.Expect.Rubric == nil {
			continue
		}
		if judgeOnly {
			if _, err := os.Lstat(filepath.Join(dir, t.ID+".json")); err == nil {
				continue
			}
			rec, err := readRecord(u.dir, t.ID)
			if err != nil || rec.Status != StatusOK {
				continue
			}
		}
		out = append(out, t)
	}
	return out
}

func dirBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		if info, err := d.Info(); err == nil {
			total += info.Size()
		}
		return nil
	})
	return total
}

func catalogDiscoveryBytes(u *runUnit) int64 {
	var total int64
	for _, c := range u.mapping.Catalog {
		p := filepath.Join(u.dir, "private", "catalog", c.Name, skillFile)
		data, err := readBounded(p)
		if err != nil {
			continue
		}
		if h, _, err := skillmeta.Parse(data); err == nil {
			total += int64(len(h.Name) + len(h.Description))
		} else {
			total += int64(len(data))
		}
	}
	return total
}

func priceFloorTrials(u *runUnit, opts RunOptions, prices *pricing.PriceTable, model string) (float64, bool) {
	if prices == nil || model == "" {
		return 0, false
	}
	catBytes := catalogDiscoveryBytes(u)
	armBytes := map[string]int64{}
	for arm, a := range u.mapping.Arms {
		if a.Skill {
			armBytes[arm] = dirBytes(filepath.Join(u.dir, "private", "arms", arm, a.Name))
		}
	}
	var (
		sum  float64
		zero int64
	)
	outTok := priceFloorOutputTokens
	for _, t := range u.plan.Trials {
		spec := trialSpec(u, t, opts)
		arm := u.mapping.Trials[t.ID]
		totalBytes := int64(len(spec.Prompt)) + armBytes[arm] + catBytes
		inTok := totalBytes / 4
		if inTok == 0 && totalBytes > 0 {
			inTok = 1
		}
		counts := pricing.TokenCounts{
			Input: &inTok, Output: &outTok, CacheRead: &zero, CacheWrite: &zero, Reasoning: &zero,
		}
		usd, ok := priceTokens(prices, model, counts)
		if !ok {
			return 0, false
		}
		sum += usd
	}
	return sum, true
}

func priceFloorJudgments(u *runUnit, pending []Trial, judgeOnly bool, prices *pricing.PriceTable, model string) (float64, bool) {
	if prices == nil || model == "" {
		return 0, false
	}
	var (
		sum  float64
		zero int64
	)
	outTok := priceFloorOutputTokens
	for _, t := range pending {
		c, _ := u.plan.caseByID(t.Case)
		totalBytes := int64(len(c.Prompt))
		if c.Expect.Rubric != nil {
			for _, cr := range c.Expect.Rubric.Criteria {
				totalBytes += int64(len(cr.ID) + len(cr.Pillar) + len(cr.Description))
			}
		}
		if judgeOnly {
			if rec, err := readRecord(u.dir, t.ID); err == nil {
				totalBytes += int64(len(rec.FinalText))
			}
		}
		inTok := totalBytes / 4
		if inTok == 0 && totalBytes > 0 {
			inTok = 1
		}
		counts := pricing.TokenCounts{
			Input: &inTok, Output: &outTok, CacheRead: &zero, CacheWrite: &zero, Reasoning: &zero,
		}
		usd, ok := priceTokens(prices, model, counts)
		if !ok {
			return 0, false
		}
		sum += usd
	}
	return sum, true
}

func basisRank(b string) int {
	switch b {
	case EstimateBasisSkillHistory:
		return 1
	case EstimateBasisModelHistory:
		return 2
	case EstimateBasisTokenHistory:
		return 3
	case EstimateBasisPriceFloor:
		return 4
	default:
		return 5
	}
}

func weakestBasis(a, b string) string {
	if a == "" {
		return b
	}
	if basisRank(b) > basisRank(a) {
		return b
	}
	return a
}

// estimateRun computes the pre-run USD estimate for the units that will run
// (reused skills excluded), following the cold-start ladder:
// skill-history -> model-history -> token-history -> price-floor -> unknown.
func estimateRun(units []*runUnit, opts RunOptions, id RunIdentity, prices *pricing.PriceTable) Estimate {
	var (
		totalTrials    int
		totalJudgments int
		unitPending    = make([][]Trial, len(units))
	)
	for i, u := range units {
		if !opts.JudgeOnly {
			totalTrials += len(u.plan.Trials)
		}
		pending := pendingJudgments(u, opts.JudgeOnly)
		unitPending[i] = pending
		totalJudgments += len(pending)
	}
	if totalTrials == 0 && totalJudgments == 0 {
		return Estimate{USD: 0, Known: true, Basis: EstimateBasisNone}
	}
	history := scanStoreHistory(opts.EvidenceStore)
	var (
		totalUSD float64
		basis    string
	)
	for i, u := range units {
		if !opts.JudgeOnly && len(u.plan.Trials) > 0 {
			if mean, b, ok := meanFromHistory(history, prices, u.plan.Skill, id.Model, false); ok {
				totalUSD += float64(len(u.plan.Trials)) * mean
				basis = weakestBasis(basis, b)
			} else if floor, ok := priceFloorTrials(u, opts, prices, id.Model); ok {
				totalUSD += floor
				basis = weakestBasis(basis, EstimateBasisPriceFloor)
			} else {
				return Estimate{Known: false, Basis: EstimateBasisUnknown, Trials: totalTrials, Judgments: totalJudgments}
			}
		}
		if pending := unitPending[i]; len(pending) > 0 {
			if mean, b, ok := meanFromHistory(history, prices, u.plan.Skill, id.JudgeModel, true); ok {
				totalUSD += float64(len(pending)) * mean
				basis = weakestBasis(basis, b)
			} else if floor, ok := priceFloorJudgments(u, pending, opts.JudgeOnly, prices, id.JudgeModel); ok {
				totalUSD += floor
				basis = weakestBasis(basis, EstimateBasisPriceFloor)
			} else {
				return Estimate{Known: false, Basis: EstimateBasisUnknown, Trials: totalTrials, Judgments: totalJudgments}
			}
		}
	}
	return Estimate{USD: totalUSD, Known: true, Basis: basis, Trials: totalTrials, Judgments: totalJudgments}
}

// gatePreRun estimates the run's cost, enforces --max-cost-usd pre-run, calls
// opts.BeforeSpend (when work will run), emits any pre-run estimate warnings,
// and returns the estimate and effective runtime cap.
func gatePreRun(units []*runUnit, opts RunOptions, id RunIdentity, prices *pricing.PriceTable) (Estimate, float64, error) {
	est := estimateRun(units, opts, id, prices)
	effectiveCap := opts.MaxCostUSD
	if est.Trials == 0 && est.Judgments == 0 {
		return est, effectiveCap, nil
	}
	if opts.MaxCostUSD > 0 && est.Known && est.USD > opts.MaxCostUSD {
		return est, effectiveCap, refusef("estimated $%.4f for %d trials and %d judgments exceeds --max-cost-usd $%.4f",
			est.USD, est.Trials, est.Judgments, opts.MaxCostUSD)
	}
	if opts.BeforeSpend != nil {
		hookCap, err := opts.BeforeSpend(est)
		if err != nil {
			return est, effectiveCap, err
		}
		if err := validCap(hookCap); err != nil {
			return est, effectiveCap, err
		}
		if hookCap > 0 && (effectiveCap == 0 || hookCap < effectiveCap) {
			effectiveCap = hookCap
		}
	}
	switch {
	case !est.Known && effectiveCap > 0:
		progress(opts.Progress, "warning: pre-run cost estimate is unknown; --max-cost-usd is enforced during the run only")
	case est.Basis == EstimateBasisPriceFloor:
		progress(opts.Progress, "warning: pre-run cost estimate ($%.4f) is a price-floor from staged bytes; actual multi-turn cost may be higher", est.USD)
	}
	return est, effectiveCap, nil
}
