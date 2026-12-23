package tiers

import (
	"reflect"
	"testing"
)

// layer turns a fixture string into a layer argument: "" is an absent file (nil).
func layer(s string) []byte {
	if s == "" {
		return nil
	}
	return []byte(s)
}

const testAdapter = `
[targets.pi]
skills = "x"

[persona.pi.architect]
model = "anthropic/claude-opus-5-5"
effort = "high"
excludeTools = "edit"

[persona.pi.builder]
model = "anthropic/claude-sonnet-5-5"
effort = "medium"

[persona.pi.mechanic]
model = "openrouter/vendor/model-x"
effort = "ultra"
`

const testDefault = `
default_provider = "anthropic"

[tiers.frontier.anthropic]
model = "f-claude"
effort = "high"
[tiers.frontier.openai-codex]
model = "f-gpt"
effort = "xhigh"

[tiers.efficient.anthropic]
model = "e-claude"
effort = "low"
[tiers.efficient.openai-codex]
model = "e-gpt"
effort = "low"

[personas.architect]
tier = "frontier"

[personas.builder]
tier = "efficient"
effort = "medium"

[personas.mechanic]
tier = "efficient"
`

func mustParse(t *testing.T, adapter, def, over []byte) *Ladder {
	t.Helper()
	l, err := Parse(adapter, def, over)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if l == nil {
		t.Fatal("Parse returned a nil ladder with a nil error")
	}
	return l
}

func wantPersona(t *testing.T, l *Ladder, name string, want Persona) {
	t.Helper()
	got, ok := l.Persona(name)
	if !ok {
		t.Fatalf("Persona(%q) = not found", name)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Persona(%q) = %+v, want %+v", name, got, want)
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Every persona of the persona set has a tier
func TestManifestOnlySuppliesPersonaNames(t *testing.T) {
	const emptyTables = "[persona.pi.architect]\n[persona.pi.builder]\n[persona.pi.mechanic]\n"
	withKeys := mustParse(t, layer(testAdapter), layer(testDefault), nil)
	withoutKeys := mustParse(t, layer(emptyTables), layer(testDefault), nil)
	if got, want := withoutKeys.PersonaNames(), withKeys.PersonaNames(); !reflect.DeepEqual(got, want) {
		t.Fatalf("persona set = %v, want %v", got, want)
	}
	for _, name := range withKeys.PersonaNames() {
		want, _ := withKeys.Persona(name)
		wantPersona(t, withoutKeys, name, want)
	}
}

func TestPersonaOutsideSetNotFound(t *testing.T) {
	l := mustParse(t, layer(testAdapter), layer(testDefault), nil)
	if _, ok := l.Persona("architect"); !ok {
		t.Fatal("Persona(architect) not found; the persona set must come from adapter.toml")
	}
	if p, ok := l.Persona("stranger"); ok || !reflect.DeepEqual(p, Persona{}) {
		t.Fatalf("Persona(stranger) = %+v, %v; want zero, false", p, ok)
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Every persona of the persona set has a tier
func TestManifestWithoutPersonaTablesNeedsNoLadder(t *testing.T) {
	l := mustParse(t, []byte("[targets.pi]\nskills = \"x\"\n"), nil, nil)
	if len(l.TierNames()) != 0 || len(l.PersonaNames()) != 0 || len(l.Providers()) != 0 || l.DefaultProvider() != "" {
		t.Fatalf("want empty ladder, got tiers %v personas %v providers %v", l.TierNames(), l.PersonaNames(), l.Providers())
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Bindings resolve per persona and provider
func TestResolution(t *testing.T) {
	const over = `
[personas.mechanic]
tier = "efficient"
effort = "minimal"

[personas.mechanic.providers.openai-codex]
model = "hatch-gpt"
effort = "max"
`
	l := mustParse(t, layer(testAdapter), layer(testDefault), layer(over))

	if got, want := l.DefaultProvider(), "anthropic"; got != want {
		t.Fatalf("DefaultProvider = %q, want %q", got, want)
	}
	if got, want := l.TierNames(), []string{"efficient", "frontier"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("TierNames = %v, want %v", got, want)
	}
	if got, want := l.Providers(), []string{"anthropic", "openai-codex"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("Providers = %v, want %v", got, want)
	}

	// Plain tier binding.
	wantPersona(t, l, "architect", Persona{Tier: "frontier", Bindings: map[string]Binding{
		"anthropic":    {"f-claude", "high"},
		"openai-codex": {"f-gpt", "xhigh"},
	}})
	// Persona effort replaces the tier's effort on every provider.
	wantPersona(t, l, "builder", Persona{Tier: "efficient", Bindings: map[string]Binding{
		"anthropic":    {"e-claude", "medium"},
		"openai-codex": {"e-gpt", "medium"},
	}})
	// Escape hatch replaces the binding (model and effort) for one provider only;
	// the persona effort still applies to the other.
	wantPersona(t, l, "mechanic", Persona{Tier: "efficient", Bindings: map[string]Binding{
		"anthropic":    {"e-claude", "minimal"},
		"openai-codex": {"hatch-gpt", "max"},
	}})
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Tier and persona names and an open provider set
func TestEscapeHatchCoversProviderTheTierLacks(t *testing.T) {
	const def = `
default_provider = "anthropic"
[tiers.a.anthropic]
model = "a-claude"
effort = "low"
[tiers.b.anthropic]
model = "b-claude"
effort = "low"
[tiers.b.zeta]
model = "b-zeta"
effort = "low"
[personas.architect]
tier = "a"
[personas.architect.providers.zeta]
model = "hatch-zeta"
effort = "high"
[personas.builder]
tier = "b"
[personas.mechanic]
tier = "b"
`
	l := mustParse(t, layer(testAdapter), layer(def), nil)
	wantPersona(t, l, "architect", Persona{Tier: "a", Bindings: map[string]Binding{
		"anthropic": {"a-claude", "low"},
		"zeta":      {"hatch-zeta", "high"},
	}})
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Tier and persona names and an open provider set
func TestOverrideMergesTablesAndReplacesScalars(t *testing.T) {
	const over = `
default_provider = "openai-codex"

[tiers.frontier.anthropic]
effort = "max"

[tiers.extra.anthropic]
model = "x-claude"
effort = "off"
[tiers.extra.openai-codex]
model = "x-gpt"
effort = "off"

[personas.builder]
tier = "extra"
`
	l := mustParse(t, layer(testAdapter), layer(testDefault), layer(over))
	if got, want := l.DefaultProvider(), "openai-codex"; got != want {
		t.Fatalf("DefaultProvider = %q, want %q", got, want)
	}
	tier, ok := l.Tier("frontier")
	if !ok {
		t.Fatal("Tier(frontier) not found")
	}
	want := map[string]Binding{"anthropic": {"f-claude", "max"}, "openai-codex": {"f-gpt", "xhigh"}}
	if !reflect.DeepEqual(tier, want) {
		t.Fatalf("Tier(frontier) = %v, want %v (override sets only effort; model survives)", tier, want)
	}
	// The override reassigns builder's tier; its effort key (set only in the default) survives the table merge.
	wantPersona(t, l, "builder", Persona{Tier: "extra", Bindings: map[string]Binding{
		"anthropic":    {"x-claude", "medium"},
		"openai-codex": {"x-gpt", "medium"},
	}})
}

func TestTierAndPersonaReturnFreshCopies(t *testing.T) {
	l := mustParse(t, layer(testAdapter), layer(testDefault), nil)

	tier, ok := l.Tier("frontier")
	if !ok {
		t.Fatal("Tier(frontier) not found")
	}
	tier["anthropic"] = Binding{"mutated", "off"}
	delete(tier, "openai-codex")
	again, _ := l.Tier("frontier")
	if again["anthropic"].Model != "f-claude" || len(again) != 2 {
		t.Fatalf("Tier is not a fresh copy: %v", again)
	}

	p, _ := l.Persona("architect")
	p.Bindings["anthropic"] = Binding{"mutated", "off"}
	delete(p.Bindings, "openai-codex")
	again2, _ := l.Persona("architect")
	if again2.Bindings["anthropic"].Model != "f-claude" || len(again2.Bindings) != 2 {
		t.Fatalf("Persona bindings are not a fresh copy: %v", again2.Bindings)
	}

	if m, ok := l.Tier("nope"); ok || m != nil {
		t.Fatalf("Tier(nope) = %v, %v; want nil, false", m, ok)
	}
}
