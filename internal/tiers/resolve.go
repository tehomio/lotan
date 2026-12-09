package tiers

// Tier returns a fresh copy of the named tier's bindings, keyed by provider.
// The second result is false when no layer defines the tier.
func (l *Ladder) Tier(name string) (map[string]Binding, bool) {
	t, ok := l.tiers[name]
	if !ok {
		return nil, false
	}
	return copyBindings(t), true
}

// Persona resolves the named persona. The second result is false for a name
// outside the persona set.
//
// A persona gets one binding per provider in the union of
// the providers its tier binds and the providers its escape hatch binds: the
// escape hatch where present, otherwise the tier's binding with the persona's
// effort applied when set. The returned Bindings map is a fresh copy.
func (l *Ladder) Persona(name string) (Persona, bool) {
	e, ok := l.personas[name]
	if !ok {
		return Persona{}, false
	}
	out := make(map[string]Binding, len(l.tiers[e.tier])+len(e.hatch))
	for pv, b := range l.tiers[e.tier] {
		if e.hasEffort {
			b.Effort = e.effort
		}
		out[pv] = b
	}
	for pv, b := range e.hatch {
		out[pv] = b
	}
	return Persona{Tier: e.tier, Bindings: out}, true
}

func copyBindings(m map[string]Binding) map[string]Binding {
	out := make(map[string]Binding, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
