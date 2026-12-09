package config

import (
	"regexp"
	"slices"

	"github.com/tehomio/lotan/internal/errs"
)

// SpawnBudget is the [spawn_budget] table: how long, in seconds, a spawned
// persona may run before its spawn is considered overdue.
type SpawnBudget struct {
	// DefaultSeconds is the budget for a persona with no override that is not
	// bound to the frontier model.
	DefaultSeconds float64 `toml:"default_seconds"`
	// FrontierSeconds is the budget for a persona bound to the frontier
	// model (see TopTier) with no override.
	FrontierSeconds float64 `toml:"frontier_seconds"`
	// Personas overrides the budget per persona name. It merges key by key
	// across layers, as [worker.env] does.
	Personas map[string]float64 `toml:"personas"`
	// Tiers overrides the budget per tier name, consulted for a persona with no
	// Personas entry. It merges key by key across layers exactly like Personas.
	Tiers map[string]float64 `toml:"tiers"`
}

// DefaultSpawnBudget returns the built-in [spawn_budget] defaults.
func DefaultSpawnBudget() SpawnBudget {
	return SpawnBudget{DefaultSeconds: 3600, FrontierSeconds: 5400, Personas: map[string]float64{}, Tiers: map[string]float64{}}
}

// ForTier returns the budget for persona, whose resolved tier is tier ("" for
// a persona with no tier): its own Personas override when present, else the
// Tiers entry of its tier when present, else FrontierSeconds when frontier,
// else DefaultSeconds.
func (b SpawnBudget) ForTier(persona, tier string, frontier bool) float64 {
	if s, ok := b.Personas[persona]; ok {
		return s
	}
	if tier != "" {
		if s, ok := b.Tiers[tier]; ok {
			return s
		}
	}
	if frontier {
		return b.FrontierSeconds
	}
	return b.DefaultSeconds
}

// TopTier is the [top_tier] table.
type TopTier struct {
	Tier string `toml:"tier"`
	// TierSet records that some layer set tier; it is not a key.
	TierSet bool `toml:"-"`
}

// personaNamePattern is the shape of a persona name.
var personaNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// validateSpawnBudget refuses a non-positive or non-finite budget and a
// malformed persona key. Refusals name the key, never the value.
func validateSpawnBudget(section SpawnBudget) (SpawnBudget, error) {
	if !isFinite(section.DefaultSeconds) || section.DefaultSeconds <= 0 {
		return SpawnBudget{}, errs.Configf("spawn_budget.default_seconds must be a finite number above 0")
	}
	if !isFinite(section.FrontierSeconds) || section.FrontierSeconds <= 0 {
		return SpawnBudget{}, errs.Configf("spawn_budget.frontier_seconds must be a finite number above 0")
	}
	if err := validateBudgetMap("personas", section.Personas); err != nil {
		return SpawnBudget{}, err
	}
	if err := validateBudgetMap("tiers", section.Tiers); err != nil {
		return SpawnBudget{}, err
	}
	if section.Personas == nil {
		section.Personas = map[string]float64{}
	}
	if section.Tiers == nil {
		section.Tiers = map[string]float64{}
	}
	return section, nil
}

// validateBudgetMap refuses a malformed key and a non-positive or non-finite
// value in one spawn_budget map, visiting keys in sorted order. kind names the
// map in refusals.
func validateBudgetMap(kind string, m map[string]float64) error {
	names := make([]string, 0, len(m))
	for name := range m {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if !personaNamePattern.MatchString(name) {
			return errs.Configf("spawn_budget.%s key %q must match %s", kind, name, personaNamePattern)
		}
		if v := m[name]; !isFinite(v) || v <= 0 {
			return errs.Configf("spawn_budget.%s.%s must be a finite number above 0", kind, name)
		}
	}
	return nil
}

// validateTopTier refuses a malformed top tier name, preserving load-tracking flags.
func validateTopTier(section TopTier) (TopTier, error) {
	if !personaNamePattern.MatchString(section.Tier) {
		return TopTier{}, errs.Configf("top_tier.tier must match %s", personaNamePattern)
	}
	return section, nil
}
