package adapters

import (
	"fmt"
	"slices"

	"github.com/tehomio/lotan/internal/tiers"
)

// TierFloorLadder orders the built-in tiers from lowest to highest. A persona
// with a minimum tier floor must resolve to its floor tier or one above it.
var TierFloorLadder = [...]string{"efficient", "balanced", "capable", "frontier"}

// personaTierFloors declares the minimum tier of each floored persona.
var personaTierFloors = map[string]string{
	"review-appsec":  "capable",
	"qa-breaker":     "capable",
	"video-producer": "capable",
}

// PersonaTierFloor returns the minimum tier declared for persona. The second
// result is false when persona has no floor.
func PersonaTierFloor(persona string) (string, bool) {
	t, ok := personaTierFloors[persona]
	return t, ok
}

// ValidatePersonaFloors holds every floored persona present in l to its
// minimum tier. A persona absent from the ladder is not checked.
//
// A persona is refused when its tier is below its floor, or when a provider
// binding (or an Antigravity family binding) it resolves to either runs the
// distinct model of a tier below the floor at any effort, or, sharing the model
// of a floor-or-higher tier, equals a lower tier's (model, effort) pair that no
// floor-or-higher tier binds. Rules compare bindings only, so they follow the
// tiers when rebound.
func ValidatePersonaFloors(l *tiers.Ladder) error {
	if l == nil {
		return nil
	}
	for _, name := range l.PersonaNames() {
		floor, ok := PersonaTierFloor(name)
		if !ok {
			continue
		}
		if err := validatePersonaFloor(l, name, floor); err != nil {
			return err
		}
	}
	return nil
}

func validatePersonaFloor(l *tiers.Ladder, name, floor string) error {
	idx := slices.Index(TierFloorLadder[:], floor)
	p, _ := l.Persona(name)
	if at := slices.Index(TierFloorLadder[:], p.Tier); at >= 0 && at < idx {
		return fmt.Errorf("adapters: persona tier floor: persona %q is assigned tier %q, below minimum tier %q", name, p.Tier, floor)
	}
	lower, upper := TierFloorLadder[:idx], TierFloorLadder[idx:]
	for _, provider := range l.Providers() {
		b, ok := p.Bindings[provider]
		if !ok {
			continue
		}
		tier := func(t string) (tiers.Binding, bool) {
			m, _ := l.Tier(t)
			tb, ok := m[provider]
			return tb, ok
		}
		if t, hit := lowerTierMatch(b, lower, upper, tier); hit {
			return fmt.Errorf("adapters: persona tier floor: persona %q on provider %q resolves to %s/%s, matching tier %q below minimum tier %q", name, provider, b.Model, b.Effort, t, floor)
		}
	}
	for _, family := range l.AgyFamilies() {
		b, ok := l.AgyBinding(name, family)
		if !ok {
			continue
		}
		tier := func(t string) (tiers.Binding, bool) { return l.AgyTier(t, family) }
		if t, hit := lowerTierMatch(b, lower, upper, tier); hit {
			return fmt.Errorf("adapters: persona tier floor: persona %q on agy family %q resolves to %s/%s, matching tier %q below minimum tier %q", name, family, b.Model, b.Effort, t, floor)
		}
	}
	return nil
}

// lowerTierMatch reports the lower tier whose distinct model b runs, or whose
// distinct (model, effort) pair b equals while sharing a floor-or-higher
// model. tier resolves a tier's binding for the provider or family under test.
func lowerTierMatch(b tiers.Binding, lower, upper []string, tier func(string) (tiers.Binding, bool)) (string, bool) {
	var keep []tiers.Binding
	for _, t := range upper {
		if tb, ok := tier(t); ok {
			keep = append(keep, tb)
		}
	}
	for _, t := range lower {
		lb, ok := tier(t)
		if !ok || b.Model != lb.Model {
			continue
		}
		shared := slices.ContainsFunc(keep, func(k tiers.Binding) bool { return k.Model == lb.Model })
		if !shared || (b == lb && !slices.Contains(keep, lb)) {
			return t, true
		}
	}
	return "", false
}
