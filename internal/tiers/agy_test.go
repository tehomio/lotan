package tiers

import (
	"reflect"
	"strings"
	"testing"
)

func agyFixture(t *testing.T, a, b string) *Ladder {
	t.Helper()
	l := &Ladder{tiers: map[string]map[string]Binding{"basic": {"pi": {Model: "pi-model", Effort: "high"}}, "custom": {"pi": {Model: "other", Effort: "high"}}}, personas: map[string]personaEntry{"alice": {tier: "basic", effort: "medium", hasEffort: true}, "bob": {tier: "custom"}}}
	root := t.TempDir()
	if a != "" {
		writeRel(t, root, AgyDefaultPath, a)
	}
	if b != "" {
		writeRel(t, root, agyOverridePath, b)
	}
	l.agy = &agyState{root: root}
	return l
}

const nativeBase = `default_family = 'gemini'
[tiers.basic.gemini]
model='base'
effort='low'
[tiers.basic.claude]
model='claude'
effort='high'
[research.gemini]
model='research'
effort='high'
[research.claude]
model='other-research'
effort='high'
`

func TestAgyPrecedenceAndPiIndependence(t *testing.T) {
	l := agyFixture(t, nativeBase, `default_family='claude'
[tiers.basic.gemini]
model='override'
[personas.bob.claude]
model='personal'
effort='low'
[research.gemini]
effort='max'
`)
	if err := l.ValidateAgy(); err != nil {
		t.Fatal(err)
	}
	for family, want := range map[string]Binding{"gemini": {"override", "medium"}, "claude": {"claude", "medium"}} {
		if got, ok := l.AgyBinding("alice", family); !ok || got != want {
			t.Fatalf("%s: %v %v", family, got, ok)
		}
	}
	if got, ok := l.AgyBinding("bob", "claude"); !ok || got != (Binding{"personal", "low"}) {
		t.Fatalf("override: %v %v", got, ok)
	}
	if got, ok := l.AgyResearchBinding("gemini"); !ok || got != (Binding{"research", "max"}) {
		t.Fatalf("research: %v %v", got, ok)
	}
	for _, family := range []string{"", "unknown"} {
		if _, ok := l.AgyBinding("alice", family); ok {
			t.Fatal(family)
		}
		if _, ok := l.AgyResearchBinding(family); ok {
			t.Fatal(family)
		}
	}
	if _, ok := l.AgyBinding("bob", "gemini"); ok {
		t.Fatal("unbound tier")
	}
	if got, ok := l.AgyTier("basic", "claude"); !ok || got != (Binding{"claude", "high"}) {
		t.Fatalf("AgyTier: %v %v", got, ok)
	}
	for _, c := range [][2]string{{"custom", "gemini"}, {"basic", "unknown"}, {"basic", ""}} {
		if _, ok := l.AgyTier(c[0], c[1]); ok {
			t.Fatalf("AgyTier(%v) resolved", c)
		}
	}
	if p, ok := l.Persona("alice"); !ok || p.Bindings["pi"] != (Binding{"pi-model", "medium"}) {
		t.Fatalf("Pi: %v", p)
	}
	var zero Ladder
	if _, ok := zero.AgyBinding("alice", "gemini"); ok {
		t.Fatal("zero")
	}
	if _, ok := zero.AgyTier("basic", "gemini"); ok {
		t.Fatal("zero tier")
	}
	if zero.AgyDefaultFamily() != "" || zero.AgyFamilies() != nil {
		t.Fatal("zero getters")
	}
}

func TestAgyFamiliesAndCrossFamily(t *testing.T) {
	l := agyFixture(t, nativeBase, "")
	if l.AgyDefaultFamily() != "gemini" || !reflect.DeepEqual(l.AgyFamilies(), []string{"claude", "gemini"}) {
		t.Fatal(l.AgyFamilies())
	}
	f := l.AgyFamilies()
	f[0] = "changed"
	if l.AgyFamilies()[0] != "claude" {
		t.Fatal("not a copy")
	}
	for in, want := range map[string]string{"gemini": "claude", "claude": "gemini"} {
		if got, ok := l.AgyCrossFamily(in); !ok || got != want {
			t.Fatal(in, got, ok)
		}
	}
	for _, in := range []string{"", "unknown"} {
		if _, ok := l.AgyCrossFamily(in); ok {
			t.Fatal(in)
		}
	}
	single := agyFixture(t, "default_family='gemini'\n[research.gemini]\nmodel='r'\neffort='high'\n", "")
	if _, ok := single.AgyCrossFamily("gemini"); ok {
		t.Fatal("single")
	}
}

func TestAgyResearchOnlyRejectsUnadvertisedOverride(t *testing.T) {
	l := agyFixture(t, "default_family='gemini'\n[research.gemini]\nmodel='r'\neffort='high'\n[personas.alice.claude]\nmodel='p'\neffort='high'\n", "")
	if err := l.ValidateAgy(); err != nil {
		t.Fatal(err)
	}
	if _, ok := l.AgyBinding("alice", "claude"); ok {
		t.Fatal("unadvertised family bound")
	}
}

func TestAgyInvalidLayers(t *testing.T) {
	for _, tc := range []struct{ text, want string }{
		{"default_family=3", "must be a string"}, {"default_family='BAD!'", "invalid name"}, {"default_family='other'\n[research.gemini]\nmodel='r'\neffort='low'", "bound by no tier"},
		{"[tiers.basic]\nmodel='old'\neffort='low'", "table"}, {"[tiers.unknown.gemini]\nmodel='x'", "unknown tier"}, {"[personas.unknown.gemini]\nmodel='x'", "unknown persona"},
		{"[research.\"bad\\nname\"]\nmodel='x'", "invalid name"}, {"[research.gemini]\nmodel=''\neffort='high'", "invalid model"}, {"[research.gemini]\nmodel='auto'\neffort='high'", "invalid model"}, {"[research.gemini]\nmodel='bad model'\neffort='high'", "invalid model"}, {"[research.gemini]\nmodel='x'\neffort='bogus'", "invalid effort"},
		{"[research.gemini]\nmodel='gemini-4-neon-high'\neffort='medium'", "conflicts with model suffix"},
		{nativeBase + "[tiers.custom.gemini]\nmodel='x'\neffort='low'\n", "claude"}, {"default_family='gemini'\n[tiers.basic.gemini]\nmodel='x'\neffort='low'\n[tiers.basic.claude]\nmodel='x'\neffort='low'\n[research.gemini]\nmodel='x'\neffort='low'\n", "claude"},
		{"[research.gemini]\nmodel=3", "model"}, {"[research.gemini]\nextra='x'", "extra"}, {"tiers=3", "table"},
	} {
		t.Run(tc.want+tc.text, func(t *testing.T) {
			l := agyFixture(t, "", tc.text)
			err := l.ValidateAgy()
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), agyOverridePath) {
				t.Fatalf("error: %v", err)
			}
			if strings.Contains(err.Error(), "bad\nname") {
				t.Fatal("unescaped diagnostic", err)
			}
		})
	}
}

func TestAgyErrorProvenanceAcrossLayers(t *testing.T) {
	l := agyFixture(t, "default_family='gemini'\n[research.gemini]\nmodel='invalid model'\neffort='low'\n", "[research.gemini]\neffort='high'\n")
	if err := l.ValidateAgy(); err == nil || !strings.Contains(err.Error(), AgyDefaultPath) {
		t.Fatalf("error %v", err)
	}
	root := t.TempDir()
	writeRel(t, root, AgyDefaultPath, "")
	writeRel(t, root, agyOverridePath, "[research.gemini]\nmodel='r'\neffort='low'\n")
	x := &Ladder{agy: &agyState{root: root}}
	if err := x.ValidateAgy(); err == nil || !strings.Contains(err.Error(), AgyDefaultPath) {
		t.Fatalf("empty shipped provenance: %v", err)
	}
}

func TestAgyShippedCompleteness(t *testing.T) {
	l, err := Load("../..")
	if err != nil {
		t.Fatal(err)
	}
	if err = l.ValidateAgy(); err != nil {
		t.Fatal(err)
	}
	if l.AgyDefaultFamily() != "gemini" || !reflect.DeepEqual(l.AgyFamilies(), []string{"claude", "gemini"}) {
		t.Fatal(l.AgyFamilies())
	}
	for _, name := range l.PersonaNames() {
		for _, family := range l.AgyFamilies() {
			if b, ok := l.AgyBinding(name, family); !ok || b.Model == "" || b.Effort == "" {
				t.Fatal(name, family, b)
			}
		}
	}
	for _, family := range l.AgyFamilies() {
		if _, ok := l.AgyResearchBinding(family); !ok {
			t.Fatal(family)
		}
	}
}

func TestLoadPiIndependentOfInvalidAgy(t *testing.T) {
	root := t.TempDir()
	writeRel(t, root, AdapterPath, testAdapter)
	writeRel(t, root, DefaultPath, testDefault)
	writeRel(t, root, AgyDefaultPath, "default_family='gemini'\n[research.gemini]\nmodel='auto'\neffort='high'\n")
	l, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := l.Persona("architect"); !ok {
		t.Fatal("Pi unavailable")
	}
	if l.ValidateAgy() == nil {
		t.Fatal("expected error")
	}
	if _, ok := l.AgyBinding("architect", "gemini"); ok {
		t.Fatal("invalid binding")
	}
	if _, ok := l.AgyResearchBinding("gemini"); ok {
		t.Fatal("invalid research")
	}
	if l.AgyDefaultFamily() != "" || l.AgyFamilies() != nil {
		t.Fatal("invalid getters")
	}
	if _, ok := l.AgyCrossFamily("gemini"); ok {
		t.Fatal("invalid cross")
	}
	writeRel(t, root, AgyDefaultPath, "")
	if l.ValidateAgy() == nil {
		t.Fatal("error not cached")
	}
}

func TestAgySlugEffortAlignment(t *testing.T) {
	l := &Ladder{
		tiers: map[string]map[string]Binding{
			"capable":  {"pi": {Model: "pi-cap", Effort: "high"}},
			"balanced": {"pi": {Model: "pi-bal", Effort: "high"}},
		},
		personas: map[string]personaEntry{
			"writer":   {tier: "balanced", effort: "medium", hasEffort: true},
			"reviewer": {tier: "capable", effort: "medium", hasEffort: true},
		},
	}
	root := t.TempDir()
	writeRel(t, root, AgyDefaultPath, `default_family = 'gemini'
[tiers.capable.gemini]
model = 'gemini-4-neon-high'
effort = 'high'
[tiers.balanced.gemini]
model = 'gemini-4-carbon-high'
effort = 'high'
[personas.reviewer.gemini]
model = 'gemini-4-neon-medium'
effort = 'medium'
`)
	l.agy = &agyState{root: root}
	if err := l.ValidateAgy(); err != nil {
		t.Fatal(err)
	}
	if got, ok := l.AgyBinding("writer", "gemini"); !ok || got != (Binding{"gemini-4-carbon-high", "high"}) {
		t.Fatalf("suffixed fallback drifted: %v %v", got, ok)
	}
	if got, ok := l.AgyBinding("reviewer", "gemini"); !ok || got != (Binding{"gemini-4-neon-medium", "medium"}) {
		t.Fatalf("explicit persona override: %v %v", got, ok)
	}
}
