package tiers

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/fspath"
)

func agyFixture(t *testing.T, a, b string) *Ladder {
	t.Helper()
	l := &Ladder{tiers: map[string]map[string]Binding{"basic": {"pi": {Model: "pi-model", Effort: "high"}}, "custom": {"pi": {Model: "other", Effort: "high"}}}, personas: map[string]personaEntry{"alice": {tier: "basic", effort: "medium", hasEffort: true}, "bob": {tier: "custom"}}}
	root := t.TempDir()
	if a != "" {
		writeRel(t, root, AgyDefaultPath, a)
	}
	if b != "" {
		writeRel(t, root, AgyOverridePath, b)
	}
	l.agy = &agyState{coreRoot: root, repoRoot: root}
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
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), AgyOverridePath) {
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
	writeRel(t, root, AgyOverridePath, "[research.gemini]\nmodel='r'\neffort='low'\n")
	x := &Ladder{agy: &agyState{coreRoot: root, repoRoot: root}}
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
	l.agy = &agyState{coreRoot: root, repoRoot: root}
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

// nativeCoreOnly binds the tiers of testDefault so a real LoadLayered ladder
// validates it.
const nativeCoreOnly = `default_family = 'gemini'
[tiers.frontier.gemini]
model='base'
effort='high'
[tiers.frontier.claude]
model='claude'
effort='high'
[tiers.efficient.gemini]
model='base-e'
effort='low'
[tiers.efficient.claude]
model='claude-e'
effort='low'
[research.gemini]
model='research'
effort='high'
[research.claude]
model='other-research'
effort='high'
`

func loadAgyLayered(t *testing.T, opts LoadOptions) *Ladder {
	t.Helper()
	writeRel(t, opts.CoreRoot, AdapterPath, testAdapter)
	writeRel(t, opts.CoreRoot, DefaultPath, testDefault)
	l, err := LoadLayered(opts)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func agyModel(t *testing.T, l *Ladder, tier, family string) string {
	t.Helper()
	if err := l.ValidateAgy(); err != nil {
		t.Fatal(err)
	}
	b, ok := l.AgyTier(tier, family)
	if !ok {
		t.Fatalf("no %s/%s binding", tier, family)
	}
	return b.Model
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Split-root, four-layer, and stealth Antigravity (`agy-tiers.toml`) resolution
func TestAgyStealthSkipsCheckoutOverrideButLoadsTrustedHome(t *testing.T) {
	core, checkout := t.TempDir(), t.TempDir()
	global, _ := privateHome(t)
	writeRel(t, core, AgyDefaultPath, nativeCoreOnly)
	// Catches a fallback to coreRoot when RepoRoot is empty.
	writeRel(t, core, AgyOverridePath, "[tiers.frontier.gemini]\nmodel='checkout'\n")
	// Catches a cwd-relative read of the override.
	writeRel(t, checkout, AgyOverridePath, "[tiers.frontier.gemini]\nmodel='checkout'\n")
	t.Chdir(checkout)
	writePrivate(t, global, homeAgyName, "[tiers.frontier.claude]\nmodel='home'\n")
	l := loadAgyLayered(t, LoadOptions{CoreRoot: core, GlobalDir: global})
	if got := agyModel(t, l, "frontier", "gemini"); got != "base" {
		t.Fatalf("checkout override read in stealth: %q", got)
	}
	if got := agyModel(t, l, "frontier", "claude"); got != "home" {
		t.Fatalf("trusted home override skipped: %q", got)
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Split-root, four-layer, and stealth Antigravity (`agy-tiers.toml`) resolution
func TestAgyLayersFourSourcesInPrecedenceOrder(t *testing.T) {
	core, repo := t.TempDir(), t.TempDir()
	global, home := privateHome(t)
	writeRel(t, core, AgyDefaultPath, nativeCoreOnly)
	writePrivate(t, global, homeAgyName, "[tiers.frontier.gemini]\nmodel='global'\n[tiers.frontier.claude]\nmodel='global'\n")
	writeRel(t, repo, AgyOverridePath, "[tiers.frontier.claude]\nmodel='repo'\n[research.gemini]\nmodel='repo-research'\n")
	writePrivate(t, home, homeAgyName, "[research.gemini]\nmodel='home-research'\n")
	l := loadAgyLayered(t, LoadOptions{CoreRoot: core, GlobalDir: global, RepoRoot: repo, RepoHomeDir: home})
	if got := agyModel(t, l, "frontier", "gemini"); got != "global" {
		t.Fatalf("global layer: %q", got)
	}
	if got := agyModel(t, l, "frontier", "claude"); got != "repo" {
		t.Fatalf("repo layer must beat global: %q", got)
	}
	if b, ok := l.AgyResearchBinding("gemini"); !ok || b.Model != "home-research" {
		t.Fatalf("repo-home layer must beat repo: %v %v", b, ok)
	}
	if got := agyModel(t, l, "efficient", "gemini"); got != "base-e" {
		t.Fatalf("untouched core default lost: %q", got)
	}
}

func TestAgyHomeLayerRefusesNamedAgentsOutsideCore(t *testing.T) {
	core := t.TempDir()
	global, _ := privateHome(t)
	writeRel(t, core, AgyDefaultPath, "named_agents = {}\n"+nativeCoreOnly)
	writePrivate(t, global, homeAgyName, "[named_agents]\n")
	l := loadAgyLayered(t, LoadOptions{CoreRoot: core, GlobalDir: global})
	if err := l.ValidateAgy(); err == nil || !strings.Contains(err.Error(), filepath.Join(global, homeAgyName)) {
		t.Fatalf("home named_agents accepted: %v", err)
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Split-root, four-layer, and stealth Antigravity (`agy-tiers.toml`) resolution
func TestAgyRefusesUnsafeHomeFileFailClosed(t *testing.T) {
	for _, name := range []string{"mode 0644", "symlink"} {
		for _, layer := range []string{"global", "repo-home"} {
			t.Run(name+"/"+layer, func(t *testing.T) {
				core := t.TempDir()
				global, home := privateHome(t)
				writeRel(t, core, AgyDefaultPath, nativeCoreOnly)
				dir := global
				if layer == "repo-home" {
					dir = home
				}
				path := filepath.Join(dir, homeAgyName)
				body := []byte("[tiers.frontier.gemini]\nmodel='evil'\n")
				if name == "symlink" {
					target := filepath.Join(t.TempDir(), "elsewhere.toml")
					if err := os.WriteFile(target, body, 0o600); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(target, path); err != nil {
						t.Fatal(err)
					}
				} else if err := os.WriteFile(path, body, 0o644); err != nil {
					t.Fatal(err)
				}
				l := loadAgyLayered(t, LoadOptions{CoreRoot: core, GlobalDir: global, RepoHomeDir: home})
				err := l.ValidateAgy()
				if !errors.Is(err, fspath.ErrUnsafePrivatePath) || !strings.Contains(err.Error(), path) {
					t.Fatalf("ValidateAgy = %v, want ErrUnsafePrivatePath naming %s", err, path)
				}
				if _, ok := l.AgyTier("frontier", "gemini"); ok {
					t.Fatal("binding resolved despite unsafe home file")
				}
			})
		}
	}
}
