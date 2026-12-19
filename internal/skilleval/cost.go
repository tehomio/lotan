package skilleval

import (
	"context"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/pricing"
)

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
