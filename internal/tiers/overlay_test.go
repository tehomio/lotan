package tiers

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadOverlayPersonaTiers(t *testing.T) {
	for _, tc := range []struct {
		name, tier, override, model, errPart string
	}{
		{name: "shipped", tier: "base", model: "shipped"},
		{name: "override-only", tier: "extra", override: "[tiers.extra.p]\nmodel = 'repo'\neffort = 'high'\n", model: "repo"},
		{name: "unknown", tier: "absent", errPart: `persona "local" names unknown tier "absent"`},
		{name: "missing", errPart: `persona "local" must name a tier`},
		{name: "cannot bind from override", tier: "base", override: "[personas.local]\ntier = 'base'\n", errPart: `persona "local" is not in the persona set`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			manifest := "[personas.local]\nrole = 'review'\n"
			if tc.tier != "" {
				manifest += "tier = '" + tc.tier + "'\n"
			}
			for rel, text := range map[string]string{
				DefaultPath:                         "default_provider = 'p'\n[tiers.base.p]\nmodel = 'shipped'\neffort = 'high'\n",
				OverridePath:                        tc.override,
				".agents/overlay/overlay.toml":      manifest,
				".agents/overlay/personas/local.md": "local",
			} {
				p := filepath.Join(root, rel)
				if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			l, err := Load(root)
			if tc.errPart != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errPart) {
					t.Fatalf("Load error = %v, want %q", err, tc.errPart)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			p, ok := l.Persona("local")
			if !ok || p.Tier != tc.tier || p.Bindings["p"] != (Binding{Model: tc.model, Effort: "high"}) {
				t.Fatalf("persona = %+v (found %v)", p, ok)
			}
		})
	}
}

// TestLoadLayeredStealthKeepsHomeOverlaysAndSkipsTheCheckout: with a blank
// RepoRoot the checkout's .agents/overlay is never read (a hostile one cannot
// fail the load or add a persona) while both home overlays still add personas.
// @spec-ref: openspec/specs/lotan/tiers/spec.md#Tier ladder configuration has one schema in two layers
func TestLoadLayeredStealthKeepsHomeOverlaysAndSkipsTheCheckout(t *testing.T) {
	core, repo := t.TempDir(), t.TempDir()
	global, home := privateHome(t)
	writeRel(t, core, DefaultPath, "default_provider = 'p'\n[tiers.base.p]\nmodel = 'shipped'\neffort = 'high'\n")
	addPersona := func(root, name string) {
		writeRel(t, root, "overlay/overlay.toml", "[personas."+name+"]\nrole = 'review'\ntier = 'base'\n")
		writeRel(t, root, "overlay/personas/"+name+".md", name)
	}
	addPersona(global, "from-global")
	addPersona(home, "from-home")
	writeRel(t, repo, ".agents/overlay/overlay.toml", "not [valid toml")

	l, err := LoadLayered(LoadOptions{CoreRoot: core, GlobalDir: global, RepoHomeDir: home})
	if err != nil {
		t.Fatalf("LoadLayered: %v", err)
	}
	for _, name := range []string{"from-global", "from-home"} {
		if p, ok := l.Persona(name); !ok || p.Tier != "base" {
			t.Errorf("persona %q = %+v (found %v), want it added from its home overlay", name, p, ok)
		}
	}
	if _, err := LoadLayered(LoadOptions{CoreRoot: core, GlobalDir: global, RepoRoot: repo, RepoHomeDir: home}); err == nil {
		t.Fatal("a non-stealth load must still read (and refuse) the hostile repository overlay")
	}
}
