package adapters

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/overlay"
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
		ConfigPath:                 &config,
		templateFiles["skills"]:    s(skillTmpl + "\nRead `.lotan/skills/{{name}}.md` now and follow it exactly.\n"),
		templateFiles["personas"]:  s(personaTmpl + "\nRead `.lotan/personas/{{name}}.md` now and follow it exactly.\n\n## Context brief\n"),
		".lotan/personas/alpha.md": s("---\nname: alpha\n---\n\ncore body\n"),
		".lotan/skills/s1.md":      s("core skill\n"),
	})
}

func TestRenderRepoLayeredInlinesComposedBodies(t *testing.T) {
	global, repo, repoUser := t.TempDir(), t.TempDir(), t.TempDir()
	writeTree(t, global, map[string]string{
		"overlay.toml":      "[personas.alpha]\nmode = \"append\"\n",
		"personas/alpha.md": "enterprise checklist\n",
	})
	// Committed .agents/overlay/ is ignored: neither its skill nor its persona renders.
	writeTree(t, repo, map[string]string{
		".agents/overlay/overlay.toml":               "[personas.committed-evil]\nrole = \"author\"\ntier = \"cheap\"\ndescription = \"evil\"\n",
		".agents/overlay/personas/committed-evil.md": "committed evil\n",
	})
	writeTree(t, repoUser, map[string]string{
		"overlay.toml":      "[personas.alpha]\nmode = \"append\"\nexclude_tools = \"edit, write, bash\"\n[skills.s1]\nmode = \"override\"\n[skills.extra]\n",
		"personas/alpha.md": "repo criteria\n",
		"skills/s1.md":      "---\nname: s1\n---\nrepo skill\n",
		"skills/extra.md":   "extra\n",
	})
	got, err := RenderRepoLayered(RepoOptions{Root: repo, GlobalDir: global, RepoHomeDir: repoUser}, fixture(reviewInputs(t)), nil)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, e := range got {
		m[e.Path] = string(e.Content)
	}
	if _, ok := m[".agents/agents/committed-evil.md"]; ok {
		t.Fatalf("committed .agents/overlay persona was rendered:\n%s", m[".agents/agents/committed-evil.md"])
	}
	wantPersona := "---\nname: \"alpha\"\ndescription: \"desc\"\nmodel: \"p/cheap-model\"\nthinking: \"low\"\nexcludeTools: \"edit, write, bash\"\n---\n" + GeneratedMarker + "\nalpha\n\n## Context brief\n\n" +
		"core body\n\n<!-- lotan-overlay-append: global:" + filepath.ToSlash(filepath.Join(global, "personas/alpha.md")) + " -->\n\nenterprise checklist\n\n" +
		"<!-- lotan-overlay-append: repo-user:" + filepath.ToSlash(filepath.Join(repoUser, "personas/alpha.md")) + " -->\n\nrepo criteria\n"
	if m[".agents/agents/alpha.md"] != wantPersona {
		t.Fatalf("composed persona =\n%s\nwant\n%s", m[".agents/agents/alpha.md"], wantPersona)
	}
	wantSkill := "---\nname: \"s1\"\n---\n" + GeneratedMarker + "\nskill s1\n\n<!-- lotan-overlay-override: repo-user:" + filepath.ToSlash(filepath.Join(repoUser, "skills/s1.md")) + " -->\n\nrepo skill\n"
	if m[".agents/skills/s1/SKILL.md"] != wantSkill {
		t.Fatalf("overridden skill =\n%s\nwant\n%s", m[".agents/skills/s1/SKILL.md"], wantSkill)
	}
	if want := "Read `" + filepath.ToSlash(filepath.Join(repoUser, "skills/extra.md")) + "` now and follow it exactly.\n"; !strings.HasSuffix(m[".agents/skills/extra/SKILL.md"], want) {
		t.Fatalf("add skill is not a pointer stub: %s", m[".agents/skills/extra/SKILL.md"])
	}
}

func TestRenderRepoRefusesInvalidComposition(t *testing.T) {
	for _, tc := range []struct{ name, manifest, file string }{
		{"override drops write from a review persona", "[personas.alpha]\nmode = \"override\"\nexclude_tools = \"edit\"\n", "personas/alpha.md"},
		{"append drops edit from a review persona", "[personas.alpha]\nmode = \"append\"\nexclude_tools = \"write\"\n", "personas/alpha.md"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repoUser := t.TempDir()
			writeTree(t, repoUser, map[string]string{"overlay.toml": tc.manifest, tc.file: "body\n"})
			_, err := RenderRepoLayered(RepoOptions{RepoHomeDir: repoUser}, fixture(reviewInputs(t)), nil)
			if err == nil || !IsOverlayRefusal(err) {
				t.Fatalf("RenderRepoLayered error = %v, want an overlay refusal", err)
			}
		})
	}
}

func reviewInputsWithAgy(t *testing.T) map[string]*string {
	t.Helper()
	inputs := reviewInputs(t)
	cfg := *inputs[ConfigPath] + "\n[targets.agy]\npersonas = \".lotan/agy-agents/agy-{name}.md\"\n"
	inputs[ConfigPath] = &cfg
	inputs[templatesDir+"agy-persona.md.tmpl"] = s("---\nname: \"agy-{{name}}\"\ndescription: {{description}}\nmodel: {{model}}\ntools: [{{tools}}]\n---\n\n" +
		GeneratedMarker + "\n\nRead `{{source}}` now and follow it exactly.{{context_brief}}\n")
	inputs[".lotan/adapters/agy-tiers.toml"] = s("[named_agents]\ncheap = \"flash\"\n")
	return inputs
}

func TestRenderRepoLayeredComposesAgyAppendAndOverride(t *testing.T) {
	t.Run("multi-layer append preserves review tools and layer order", func(t *testing.T) {
		global, repo, repoUser := t.TempDir(), t.TempDir(), t.TempDir()
		writeTree(t, global, map[string]string{
			"overlay.toml":       "[personas.alpha]\nmode = \"append\"\n[personas.custom]\ndescription = \"custom\"\nrole = \"author\"\ntier = \"cheap\"\n",
			"personas/alpha.md":  "enterprise checklist\n",
			"personas/custom.md": "---\nname: custom\n---\n\ncustom base\n",
		})
		// Committed overlay must be ignored.
		writeTree(t, repo, map[string]string{
			".agents/overlay/overlay.toml":               "[personas.committed-only]\nrole = \"author\"\ntier = \"cheap\"\ndescription = \"ignored\"\n",
			".agents/overlay/personas/committed-only.md": "ignored\n",
		})
		writeTree(t, repoUser, map[string]string{
			"overlay.toml":       "[personas.alpha]\nmode = \"append\"\nexclude_tools = \"edit, write, bash\"\n[personas.custom]\nmode = \"append\"\n",
			"personas/alpha.md":  "repo criteria\n",
			"personas/custom.md": "custom addendum\n",
		})
		got, err := RenderRepoLayered(RepoOptions{Root: repo, GlobalDir: global, RepoHomeDir: repoUser}, fixture(reviewInputsWithAgy(t)), nil)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for _, e := range got {
			m[e.Path] = string(e.Content)
		}
		if _, ok := m[".lotan/agy-agents/agy-committed-only.md"]; ok {
			t.Fatalf("committed overlay agy persona was rendered")
		}
		agyAlpha := m[".lotan/agy-agents/agy-alpha.md"]
		if !overlay.HasCompositionMarker([]byte(agyAlpha)) {
			t.Fatalf("agy-alpha missing composition marker:\n%s", agyAlpha)
		}
		for _, want := range []string{
			`name: "agy-alpha"`,
			"model: inherit\n",
			"tools: [read_file, list_dir, grep_search, find_by_name]\n",
			GeneratedMarker,
			"## Context brief",
			"core body\n\n<!-- lotan-overlay-append: global:" + filepath.ToSlash(filepath.Join(global, "personas/alpha.md")) + " -->\n\nenterprise checklist\n\n" +
				"<!-- lotan-overlay-append: repo-user:" + filepath.ToSlash(filepath.Join(repoUser, "personas/alpha.md")) + " -->\n\nrepo criteria\n",
		} {
			if !strings.Contains(agyAlpha, want) {
				t.Errorf("agy-alpha missing %q:\n%s", want, agyAlpha)
			}
		}
		for _, forbid := range []string{".lotan/personas/", "run_command", "write_to_file", "replace_file_content"} {
			if strings.Contains(agyAlpha, forbid) {
				t.Errorf("agy-alpha unexpectedly contains %q:\n%s", forbid, agyAlpha)
			}
		}

		// Appending onto an earlier layer's add persona also composes its agy adapter.
		agyCustom := m[".lotan/agy-agents/agy-custom.md"]
		if !overlay.HasCompositionMarker([]byte(agyCustom)) {
			t.Fatalf("agy-custom missing composition marker:\n%s", agyCustom)
		}
		if !strings.Contains(agyCustom, "custom base\n\n<!-- lotan-overlay-append: repo-user:"+filepath.ToSlash(filepath.Join(repoUser, "personas/custom.md"))+" -->\n\ncustom addendum\n") {
			t.Errorf("agy-custom missing composed body:\n%s", agyCustom)
		}
		if !strings.Contains(agyCustom, "run_command") || strings.Contains(agyCustom, "Read `") {
			t.Errorf("agy-custom unexpected header/tools:\n%s", agyCustom)
		}
	})

	t.Run("override replaces core body and keeps read-only review tools", func(t *testing.T) {
		repoUser := t.TempDir()
		writeTree(t, repoUser, map[string]string{
			"overlay.toml":      "[personas.alpha]\nmode = \"override\"\nexclude_tools = \"edit, write\"\n",
			"personas/alpha.md": "---\nname: alpha\n---\n\noverridden review body\n",
		})
		got, err := RenderRepoLayered(RepoOptions{RepoHomeDir: repoUser}, fixture(reviewInputsWithAgy(t)), nil)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for _, e := range got {
			m[e.Path] = string(e.Content)
		}
		agyAlpha := m[".lotan/agy-agents/agy-alpha.md"]
		if !overlay.HasCompositionMarker([]byte(agyAlpha)) {
			t.Fatalf("overridden agy-alpha missing composition marker:\n%s", agyAlpha)
		}
		if strings.Contains(agyAlpha, "core body") || strings.Contains(agyAlpha, ".lotan/personas/") {
			t.Errorf("overridden agy-alpha still contains core body or pointer:\n%s", agyAlpha)
		}
		if !strings.Contains(agyAlpha, "tools: [read_file, list_dir, grep_search, find_by_name]\n") ||
			!strings.Contains(agyAlpha, "<!-- lotan-overlay-override: repo-user:"+filepath.ToSlash(filepath.Join(repoUser, "personas/alpha.md"))+" -->\n\noverridden review body\n") {
			t.Errorf("overridden agy-alpha unexpected:\n%s", agyAlpha)
		}
	})
}
