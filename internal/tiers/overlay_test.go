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
			global, _ := privateHome(t)
			repoUser := filepath.Join(global, "overlay", "repos", "k")
			if err := os.MkdirAll(repoUser, 0o700); err != nil {
				t.Fatal(err)
			}
			manifest := "[personas.local]\nrole = 'review'\n"
			if tc.tier != "" {
				manifest += "tier = '" + tc.tier + "'\n"
			}
			writeRel(t, root, DefaultPath, "default_provider = 'p'\n[tiers.base.p]\nmodel = 'shipped'\neffort = 'high'\n")
			if tc.override != "" {
				writeRel(t, root, OverridePath, tc.override)
			}
			writeRel(t, repoUser, "overlay.toml", manifest)
			writeRel(t, repoUser, "personas/local.md", "local")
			l, err := LoadLayered(LoadOptions{CoreRoot: root, RepoRoot: root, RepoHomeDir: repoUser})
			if tc.errPart != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errPart) {
					t.Fatalf("LoadLayered error = %v, want %q", err, tc.errPart)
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

// TestLoadLayeredUsesUserOverlaysAndIgnoresCommittedOverlay: committed
// .agents/overlay/ is never read (even when RepoRoot is set and .agents/overlay
// holds a persona or malformed TOML), while both user overlay layers add
// personas.
// @spec-ref: openspec/specs/lotan/tiers/spec.md#The tier ladder composes core, user and committed layers
func TestLoadLayeredUsesUserOverlaysAndIgnoresCommittedOverlay(t *testing.T) {
	core, repo := t.TempDir(), t.TempDir()
	privateRoot, _ := privateHome(t)
	global := filepath.Join(privateRoot, "overlay")
	repoUser := filepath.Join(global, "repos", "k")
	if err := os.MkdirAll(repoUser, 0o700); err != nil {
		t.Fatal(err)
	}
	writeRel(t, core, DefaultPath, "default_provider = 'p'\n[tiers.base.p]\nmodel = 'shipped'\neffort = 'high'\n")
	addPersona := func(dir, name string) {
		writeRel(t, dir, "overlay.toml", "[personas."+name+"]\nrole = 'review'\ntier = 'base'\n")
		writeRel(t, dir, "personas/"+name+".md", name)
	}
	addPersona(global, "from-global")
	addPersona(repoUser, "from-repo-user")
	// Committed .agents/overlay persona and malformed manifest are both ignored.
	writeRel(t, repo, ".agents/overlay/overlay.toml", "[personas.committed-evil]\nrole = 'review'\ntier = 'base'\n")
	writeRel(t, repo, ".agents/overlay/personas/committed-evil.md", "evil")

	l, err := LoadLayered(LoadOptions{CoreRoot: core, GlobalDir: global, RepoRoot: repo, RepoHomeDir: repoUser})
	if err != nil {
		t.Fatalf("LoadLayered: %v", err)
	}
	for _, name := range []string{"from-global", "from-repo-user"} {
		if p, ok := l.Persona(name); !ok || p.Tier != "base" {
			t.Errorf("persona %q = %+v (found %v), want it added from its user overlay", name, p, ok)
		}
	}
	if _, ok := l.Persona("committed-evil"); ok {
		t.Error("committed .agents/overlay persona must not be loaded into the tier ladder")
	}
	// A malformed committed overlay manifest must also be ignored.
	writeRel(t, repo, ".agents/overlay/overlay.toml", "not [valid toml")
	if _, err := LoadLayered(LoadOptions{CoreRoot: core, GlobalDir: global, RepoRoot: repo, RepoHomeDir: repoUser}); err != nil {
		t.Fatalf("malformed committed .agents/overlay must be ignored, got %v", err)
	}
}
