// Whether a persona is in the top tier (frontier membership is by resolved
// tier only), the tier it resolves to, and the spawn time budget that follows
// from them.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/tiers"
)

// personaTier is a persona's resolved tier ("" when it has none) and whether
// that tier is the top tier.
type personaTier struct {
	Tier     string
	Frontier bool
}

// tierOf resolves persona's tier and whether it is frontier: its tier equals
// the top tier. Membership is by resolved tier only. A persona the tier ladder
// does not carry, or one that resolves to no tier, has no tier and is an error
// (never frontier). The tier ladder is loaded once per call and never cached;
// an error from loading it, from resolving the top tier or from the persona
// resolving no tier is returned with the zero personaTier.
func (s *Scheduler) tierOf(persona string) (personaTier, error) {
	l, err := tiers.LoadLayered(s.assetRoots().TierLoadOptions())
	if err != nil {
		return personaTier{}, err
	}
	top, err := config.ResolveTopTier(s.Config.TopTier, l)
	if err != nil {
		return personaTier{}, err
	}
	p, ok := l.Persona(persona)
	if !ok || p.Tier == "" {
		return personaTier{}, fmt.Errorf("persona %q resolves to no tier in the tier ladder", persona)
	}
	return personaTier{Tier: p.Tier, Frontier: top != "" && p.Tier == top}, nil
}

// spawnBudgetFor returns the spawn time budget in seconds for persona and the
// tier it resolved to ("" for none). A tierOf error counts as no tier and not
// frontier, so the budget is the persona's own [spawn_budget.personas] value,
// else default_seconds; the error is still returned for the caller to journal.
func (s *Scheduler) spawnBudgetFor(persona string) (float64, string, error) {
	pt, err := s.tierOf(persona)
	if err != nil {
		pt = personaTier{}
	}
	return s.Config.SpawnBudget.ForTier(persona, pt.Tier, pt.Frontier), pt.Tier, err
}
