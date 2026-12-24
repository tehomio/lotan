package adapters

import (
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/payload/archive"
)

const defaultTiersPath = ".lotan/adapters/tiers.toml"

const tiersTOML = `
default_provider = "p"

[tiers.cheap.p]
model = "cheap-model"
effort = "low"
[tiers.cheap.q]
model = "q-cheap"
effort = "low"

[tiers.deep.p]
model = "deep-model"
effort = "max"
[tiers.deep.q]
model = "q-deep"
effort = "max"

[personas.alpha]
tier = "cheap"
`

const tiersOverride = `
[personas.alpha]
tier = "deep"
`

func withTiers(t *testing.T, tiers string, extra map[string]*string) map[string]*string {
	t.Helper()
	over := map[string]*string{defaultTiersPath: &tiers}
	for k, v := range extra {
		over[k] = v
	}
	return over
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Rendered persona adapters carry the default provider binding
// @spec-drift-reviewed: lotan-k61h
func TestRenderTieredPersonaTakesDefaultProviderBinding(t *testing.T) {
	out := renderMap(t, fixture(withTiers(t, tiersTOML, nil)))
	got := out[".agents/agents/alpha.md"]
	for _, frag := range []string{`model: "p/cheap-model"`, `thinking: "low"`} {
		if !strings.Contains(got, frag) {
			t.Errorf("rendered persona lacks %s:\n%s", frag, got)
		}
	}
	for _, frag := range []string{`m/x`, `"high"`} {
		if strings.Contains(got, frag) {
			t.Errorf("rendered persona still carries legacy %s:\n%s", frag, got)
		}
	}
}

const unassignedTiers = `
default_provider = "p"
[tiers.cheap.p]
model = "cheap-model"
effort = "low"
`

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Rendered persona adapters carry the default provider binding
func TestRenderRefusesIncompleteLadder(t *testing.T) {
	for _, tc := range []struct {
		name string
		def  *string
		file string
	}{
		{"untiered persona", s(unassignedTiers), ConfigPath},
		{"absent default layer", nil, defaultTiersPath},
		{"present empty default layer", s(""), ConfigPath},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entries := fixture(map[string]*string{defaultTiersPath: tc.def})
			for _, render := range []func([]archive.Entry) ([]archive.Entry, error){Render, func(es []archive.Entry) ([]archive.Entry, error) {
				return RenderWithOverride(es, []byte("# override\n"))
			}} {
				_, err := render(entries)
				if err == nil || !strings.HasPrefix(err.Error(), "adapters: tiers: ") || !strings.Contains(err.Error(), tc.file) || !strings.Contains(err.Error(), `"alpha"`) {
					t.Errorf("render: %v; want tier refusal naming %s and alpha", err, tc.file)
				}
			}
		})
	}
}

func TestOutputPatternsWithOverrideCompletesLadder(t *testing.T) {
	entries := fixture(map[string]*string{defaultTiersPath: s(unassignedTiers)})
	override := []byte("[personas.alpha]\ntier = \"cheap\"\n")
	if _, err := OutputPatterns(entries); err == nil || !strings.Contains(err.Error(), `"alpha"`) {
		t.Fatalf("OutputPatterns: %v; want untiered alpha refusal", err)
	}
	if _, err := RenderWithOverride(entries, override); err != nil {
		t.Fatalf("RenderWithOverride: %v", err)
	}
	got, err := OutputPatternsWithOverride(entries, override)
	want := []string{".agents/agents/{name}.md", ".agents/skills/{name}/SKILL.md"}
	if err != nil || !slices.Equal(got, want) {
		t.Fatalf("OutputPatternsWithOverride = %v, %v; want %v", got, err, want)
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Rendered persona adapters carry the default provider binding
func TestRenderWithOverrideReassignsTier(t *testing.T) {
	out, err := RenderWithOverride(fixture(withTiers(t, tiersTOML, nil)), []byte(tiersOverride))
	if err != nil {
		t.Fatal(err)
	}
	var got string
	for _, e := range out {
		if e.Path == ".agents/agents/alpha.md" {
			got = string(e.Content)
		}
	}
	for _, frag := range []string{`model: "p/deep-model"`, `thinking: "max"`} {
		if !strings.Contains(got, frag) {
			t.Errorf("override not applied, lacks %s:\n%s", frag, got)
		}
	}
}

func TestRenderWithOverrideWrapsLadderErrors(t *testing.T) {
	bad := "[personas.alpha]\ntier = \"nope\"\n"
	_, err := RenderWithOverride(fixture(withTiers(t, tiersTOML, nil)), []byte(bad))
	if err == nil || !strings.HasPrefix(err.Error(), "adapters: ") || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("err = %v, want an adapters:-prefixed ladder error naming the tier", err)
	}
}
