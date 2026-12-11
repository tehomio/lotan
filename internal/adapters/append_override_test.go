package adapters

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, text := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// reviewInputs make alpha a core review persona with read-only exclusions and
// give the templates the shipped pointer line.
func reviewInputs(t *testing.T) map[string]*string {
	config := baseTOML + "excludeTools = \"edit, write\"\n[roles]\nalpha = \"review\"\n"
	return withTiers(t, tiersTOML, map[string]*string{
		ConfigPath:                   &config,
		templateFiles["skills"]:      s(skillTmpl + "\nRead `.shachar/skills/{{name}}.md` now and follow it exactly.\n"),
		templateFiles["personas"]:    s(personaTmpl + "\nRead `.shachar/personas/{{name}}.md` now and follow it exactly.\n\n## Context brief\n"),
		".shachar/personas/alpha.md": s("---\nname: alpha\n---\n\ncore body\n"),
		".shachar/skills/s1.md":      s("core skill\n"),
	})
}

func TestRenderRepoLayeredInlinesComposedBodies(t *testing.T) {
	global, repo, home := t.TempDir(), t.TempDir(), t.TempDir()
	writeTree(t, global, map[string]string{
		"overlay/overlay.toml":      "[personas.alpha]\nmode = \"append\"\n",
		"overlay/personas/alpha.md": "enterprise checklist\n",
	})
	writeTree(t, repo, map[string]string{
		".agents/overlay/overlay.toml":    "[skills.s1]\nmode = \"override\"\n[skills.extra]\n",
		".agents/overlay/skills/s1.md":    "---\nname: s1\n---\nrepo skill\n",
		".agents/overlay/skills/extra.md": "extra\n",
	})
	writeTree(t, home, map[string]string{
		"overlay/overlay.toml":      "[personas.alpha]\nmode = \"append\"\nexclude_tools = \"edit, write, bash\"\n",
		"overlay/personas/alpha.md": "repo criteria\n",
	})
	got, err := RenderRepoLayered(RepoOptions{Root: repo, GlobalDir: global, RepoHomeDir: home}, fixture(reviewInputs(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, e := range got {
		m[e.Path] = string(e.Content)
	}
	wantPersona := "---\nname: \"alpha\"\ndescription: \"desc\"\nmodel: \"p/cheap-model\"\nthinking: \"low\"\nexcludeTools: \"edit, write, bash\"\n---\n" + GeneratedMarker + "\nalpha\n\n## Context brief\n\n" +
		"core body\n\n<!-- shachar-overlay-append: global:" + filepath.ToSlash(filepath.Join(global, "overlay/personas/alpha.md")) + " -->\n\nenterprise checklist\n\n" +
		"<!-- shachar-overlay-append: home-local:" + filepath.ToSlash(filepath.Join(home, "overlay/personas/alpha.md")) + " -->\n\nrepo criteria\n"
	if m[".agents/agents/alpha.md"] != wantPersona {
		t.Fatalf("composed persona =\n%s\nwant\n%s", m[".agents/agents/alpha.md"], wantPersona)
	}
	wantSkill := "---\nname: \"s1\"\n---\n" + GeneratedMarker + "\nskill s1\n\n<!-- shachar-overlay-override: repo:.agents/overlay/skills/s1.md -->\n\nrepo skill\n"
	if m[".agents/skills/s1/SKILL.md"] != wantSkill {
		t.Fatalf("overridden skill =\n%s\nwant\n%s", m[".agents/skills/s1/SKILL.md"], wantSkill)
	}
	if want := "Read `.agents/overlay/skills/extra.md` now and follow it exactly.\n"; !strings.HasSuffix(m[".agents/skills/extra/SKILL.md"], want) {
		t.Fatalf("add skill is not a pointer stub: %s", m[".agents/skills/extra/SKILL.md"])
	}
}

func TestRenderRepoRefusesInvalidComposition(t *testing.T) {
	for _, tc := range []struct{ name, manifest, file string }{
		{"override drops write from a review persona", "[personas.alpha]\nmode = \"override\"\nexclude_tools = \"edit\"\n", "personas/alpha.md"},
		{"append drops edit from a review persona", "[personas.alpha]\nmode = \"append\"\nexclude_tools = \"write\"\n", "personas/alpha.md"},
		{"append without target", "[skills.absent]\nmode = \"append\"\n", "skills/absent.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := t.TempDir()
			writeTree(t, repo, map[string]string{".agents/overlay/overlay.toml": tc.manifest, ".agents/overlay/" + tc.file: "body\n"})
			_, err := RenderRepo(repo, fixture(reviewInputs(t)), nil)
			if err == nil || !IsOverlayRefusal(err) {
				t.Fatalf("RenderRepo error = %v, want an overlay refusal", err)
			}
		})
	}
}
