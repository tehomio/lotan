package adapters

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/payload/archive"
)

const (
	skillTmpl    = "---\nname: \"{{name}}\"\n---\n" + GeneratedMarker + "\nskill {{name}}\n"
	workflowTmpl = "---\nname: \"{{name}}\"\n---\n" + GeneratedMarker + "\nworkflow {{name}}\n"
	personaTmpl  = "---\nname: \"{{name}}\"\ndescription: {{description}}\n{{metadata}}---\n" + GeneratedMarker + "\n{{name}}\n"
	baseTOML     = `
[targets.pi]
skills = ".agents/skills/{name}/SKILL.md"
workflows = ".agents/skills/{name}/SKILL.md"
personas = ".agents/agents/{name}.md"

[descriptions]
alpha = "desc"

[persona.pi.alpha]
effort = "high"
model = "m/x"
`
)

// fixture builds a valid synthetic entry set; mutate via the override map
// (a nil value deletes the path).
func fixture(over map[string]*string) []archive.Entry {
	files := map[string]string{
		ConfigPath:                        baseTOML,
		defaultTiersPath:                  tiersTOML,
		templateFiles["skills"]:           skillTmpl,
		templateFiles["workflows"]:        workflowTmpl,
		templateFiles["personas"]:         personaTmpl,
		".lotan/skills/s1.md":             "x",
		".lotan/workflows/w1.md":          "x",
		".lotan/personas/alpha.md":        "x",
		".lotan/unrelated/readme.md":      "x",
		".lotan/skills/nested/ignored.md": "x",
	}
	for k, v := range over {
		if v == nil {
			delete(files, k)
		} else {
			files[k] = *v
		}
	}
	var es []archive.Entry
	for p, c := range files {
		es = append(es, archive.Entry{Path: p, Content: []byte(c)})
	}
	return es
}

func s(v string) *string { return &v }

func renderMap(t *testing.T, es []archive.Entry) map[string]string {
	t.Helper()
	out, err := Render(es)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	m := map[string]string{}
	for _, e := range out {
		m[e.Path] = string(e.Content)
	}
	return m
}

func TestRenderNativeAgentsAndManifest(t *testing.T) {
	config := baseTOML + "\n[targets.agy]\npersonas = \".lotan/agy-agents/agy-{name}.md\"\n[roles]\nalpha = \"review\"\n"
	tmpl := "---\nname: agy-{{name}}\ndescription: {{description}}\nmodel: {{model}}\ntools: [{{tools}}]\n---\n" + GeneratedMarker + "\nRead `{{source}}`.\n"
	inputs := map[string]*string{
		ConfigPath:                           &config,
		templatesDir + "agy-persona.md.tmpl": &tmpl,
		".lotan/personas/alpha.md":           s("private persona body"),
		".lotan/adapters/agy-tiers.toml":     s("[named_agents]\ncheap = \"flash\"\n"),
	}
	got := renderMap(t, fixture(withTiers(t, tiersTOML, inputs)))
	reviewer := got[".lotan/agy-agents/agy-alpha.md"]
	if !strings.Contains(reviewer, "model: inherit\n") || !strings.Contains(reviewer, "tools: [read_file]\n") || !strings.Contains(reviewer, ".lotan/personas/alpha.md") || strings.Contains(reviewer, "private persona body") || strings.Contains(reviewer, "run_command") || strings.Contains(reviewer, "write_file") || strings.Contains(reviewer, "edit_file") || strings.Contains(reviewer, "write_to_file") || strings.Contains(reviewer, "replace_file_content") || strings.Contains(reviewer, "list_dir") {
		t.Fatalf("review wrapper is not a read-only inherit pointer: %s", reviewer)
	}
	if !strings.Contains(got[".lotan/agy-agents/agy-lotan-research.md"], ".lotan/skills/lotan-research.md") {
		t.Fatal("research wrapper does not point at the canonical skill")
	}
	var manifest struct {
		Entries []struct {
			Path string `json:"path"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(got[".agents/agents.json"]), &manifest); err != nil || len(manifest.Entries) != 1 || manifest.Entries[0].Path != ".lotan/agy-agents" {
		t.Fatalf("manifest = %+v, error %v", manifest, err)
	}
	config = strings.Replace(config, "alpha = \"review\"", "alpha = \"author\"", 1)
	author := renderMap(t, fixture(withTiers(t, tiersTOML, inputs)))[".lotan/agy-agents/agy-alpha.md"]
	if !strings.Contains(author, "model: flash\n") || !strings.Contains(author, "tools: [read_file, run_command, write_file, edit_file]\n") {
		t.Fatalf("author wrapper lacks tier alias or canonical workspace tools: %s", author)
	}
}

// A repo-scope agy pointer to a canonical persona also names the user-scope
// copy for worktrees without .lotan/; a stealth render has no such copy and
// names the absolute core path alone.
// @spec-drift-reviewed: lotan-7xqnj
// @spec-ref: openspec/specs/lotan/payload/spec.md#Tracked repo-scope `.agents/agy-agents/` and legacy `.lotan/agy-agents/` retirement
func TestRenderAgyPointerWorktreeFallback(t *testing.T) {
	config := baseTOML + "\n[targets.agy]\npersonas = \".agents/agy-agents/agy-{name}.md\"\n[roles]\nalpha = \"author\"\n"
	tmpl := "---\nname: agy-{{name}}\n---\n" + GeneratedMarker + "\nRead `{{source}}`{{source_fallback}} now and follow it exactly.\n"
	entries := fixture(withTiers(t, tiersTOML, map[string]*string{
		ConfigPath:                           &config,
		templatesDir + "agy-persona.md.tmpl": &tmpl,
		".lotan/adapters/agy-tiers.toml":     s("[named_agents]\ncheap = \"flash\"\n"),
	}))
	got := renderMap(t, entries)
	const hint = " (or `~/.lotan/personas/alpha.md` if `.lotan/` is absent in a worktree)"
	if p := got[".agents/agy-agents/agy-alpha.md"]; !strings.Contains(p, "Read `.lotan/personas/alpha.md`"+hint+" now") {
		t.Fatalf("persona pointer lacks the worktree fallback: %s", p)
	}
	if r := got[".agents/agy-agents/agy-lotan-research.md"]; strings.Contains(r, "worktree") {
		t.Fatalf("research skill pointer carries a persona fallback: %s", r)
	}
	core := t.TempDir()
	rendered, err := RenderRepoLayered(RepoOptions{CoreRoot: core}, entries, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range rendered {
		if e.Path == ".agents/agy-agents/agy-alpha.md" && !strings.Contains(string(e.Content), "Read `"+core+"/.lotan/personas/alpha.md` now") {
			t.Fatalf("consumer pointer is not the bare absolute path: %s", e.Content)
		}
	}
}

func TestRenderPersonaToolDenylist(t *testing.T) {
	config := baseTOML + "excludeTools = \"edit, bg_run_pi_attested\"\n"
	out := renderMap(t, fixture(map[string]*string{ConfigPath: &config}))
	if !strings.Contains(out[".agents/agents/alpha.md"], `excludeTools: "edit, bg_run_pi_attested"`) {
		t.Errorf("rendered persona does not preserve its tool denylist: %s", out[".agents/agents/alpha.md"])
	}
}

func TestOutputPatternsAreTheDistinctRenderTargets(t *testing.T) {
	got, err := OutputPatterns(fixture(nil))
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".agents/agents/{name}.md", ".agents/skills/{name}/SKILL.md"}
	if !slices.Equal(got, want) {
		t.Fatalf("OutputPatterns = %v, want %v", got, want)
	}
	if _, err := OutputPatterns(fixture(map[string]*string{ConfigPath: nil})); err == nil {
		t.Fatal("OutputPatterns without adapter.toml: want error")
	}
}

func TestRenderRepoOverlayGolden(t *testing.T) {
	repoUser := t.TempDir()
	writeOverlay := func(rel, text string) {
		t.Helper()
		p := filepath.Join(repoUser, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeOverlay("overlay.toml", `[skills.local-skill]
[workflows.local-flow]
[personas.local-persona]
role = "review"
tier = "cheap"
model = "legacy/wrong"
effort = "max"
description = "Local reviewer"
[formulas.local-job]
[scripts.local-helper]
`)
	writeOverlay("skills/local-skill.md", "skill body")
	writeOverlay("workflows/local-flow.md", "workflow body")
	writeOverlay("personas/local-persona.md", "persona body")
	writeOverlay("formulas/local-job.formula.toml", "formula = 'local-job'\n")
	writeOverlay("scripts/local-helper.py", "print('repo only')\n")
	inputs := withTiers(t, tiersTOML, map[string]*string{
		templateFiles["skills"]:    s(skillTmpl + "Read `.lotan/skills/{{name}}.md`.\n"),
		templateFiles["workflows"]: s(workflowTmpl + "Read `.lotan/workflows/{{name}}.md`.\n"),
		templateFiles["personas"]:  s(personaTmpl + "Read `.lotan/personas/{{name}}.md`.\n"),
	})
	got, err := RenderRepoLayered(RepoOptions{RepoHomeDir: repoUser}, fixture(inputs), nil)
	if err != nil {
		t.Fatal(err)
	}
	var actual strings.Builder
	for _, entry := range got {
		if strings.Contains(entry.Path, "local-") {
			fmt.Fprintf(&actual, "== %s ==\n%s", entry.Path, entry.Content)
		}
	}
	want, err := os.ReadFile("testdata/overlay-render.golden")
	wantRendered := strings.ReplaceAll(string(want), "{{REPO_USER}}", filepath.ToSlash(repoUser))
	if err != nil || actual.String() != wantRendered {
		t.Fatalf("overlay render golden (%v):\n%s\nwant:\n%s", err, actual.String(), wantRendered)
	}
	config := baseTOML + "\n[targets.agy]\npersonas = \".lotan/agy-agents/agy-{name}.md\"\n[roles]\nalpha = \"author\"\n"
	tmpl := "{{name}} {{description}} {{tools}} {{source}} " + GeneratedMarker
	inputs[ConfigPath] = &config
	inputs[templatesDir+"agy-persona.md.tmpl"] = &tmpl
	got, err = RenderRepoLayered(RepoOptions{RepoHomeDir: repoUser}, fixture(inputs), nil)
	if err != nil {
		t.Fatal(err)
	}
	wantSource := filepath.ToSlash(filepath.Join(repoUser, "personas/local-persona.md"))
	for _, e := range got {
		if e.Path == ".lotan/agy-agents/agy-local-persona.md" {
			if !strings.Contains(string(e.Content), wantSource) || strings.Contains(string(e.Content), "run_command") {
				t.Fatalf("overlay review wrapper is not read-only pointer: %s", e.Content)
			}
			return
		}
	}
	t.Fatal("native overlay persona missing")
}

func TestRenderOverlayPersonaExcludeTools(t *testing.T) {
	repoUser := t.TempDir()
	write := func(rel, text string) {
		t.Helper()
		p := filepath.Join(repoUser, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("overlay.toml", "[personas.local-persona]\nrole = \"review\"\ntier = \"cheap\"\nexclude_tools = \"edit, write\"\ndescription = \"Local reviewer\"\n")
	write("personas/local-persona.md", "persona body")
	write("personas/local-persona/evals/case.json", "{}")
	inputs := withTiers(t, tiersTOML, map[string]*string{templateFiles["personas"]: s(personaTmpl)})
	got, err := RenderRepoLayered(RepoOptions{RepoHomeDir: repoUser}, fixture(inputs), nil)
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for _, e := range got {
		m[e.Path] = string(e.Content)
	}
	if !strings.Contains(m[".agents/agents/local-persona.md"], `excludeTools: "edit, write"`) {
		t.Fatalf("overlay persona lacks excludeTools: %s", m[".agents/agents/local-persona.md"])
	}
	if strings.Contains(m[".agents/agents/local-persona.md"], "evals") {
		t.Fatal("evals companion leaked into rendered persona")
	}
}

func TestContextBriefOnPiAndAgyPersonasOnly(t *testing.T) {
	config := baseTOML + "\n[targets.agy]\npersonas = \".lotan/agy-agents/agy-{name}.md\"\n[roles]\nalpha = \"author\"\n"
	// Synthetic agy template: the brief placeholder sits at the end of the
	// source-pointer line, as in the shipped template.
	tmpl := "---\nname: agy-{{name}}\n---\n" + GeneratedMarker + "\nRead `{{source}}` now and follow it exactly.{{context_brief}}\n"
	inputs := withTiers(t, tiersTOML, map[string]*string{
		ConfigPath:                           s(config),
		templatesDir + "agy-persona.md.tmpl": &tmpl,
	})
	m := renderMap(t, fixture(inputs))
	if !strings.Contains(m[".lotan/agy-agents/agy-alpha.md"], contextBriefSection) {
		t.Fatalf("agy persona lacks context brief: %s", m[".lotan/agy-agents/agy-alpha.md"])
	}
	if strings.Contains(m[".lotan/agy-agents/agy-lotan-research.md"], "Context brief") {
		t.Fatal("agy lotan-research must not carry a context brief")
	}
}

// Only the lotan marker and the "_lotan" manifest key mark a file as generated;
// the pre-rename spellings are foreign files.
// @spec-ref: openspec/specs/lotan/payload/spec.md#Adapter and overlay markers use the `lotan` name
func TestGeneratedMarkerRecognisesLotanSpellingOnly(t *testing.T) {
	const legacy = "<!-- generated by tevel-harness-adapters; do not edit -->"
	if !HasGeneratedMarker([]byte("---\n" + GeneratedMarker + "\nbody")) {
		t.Error("the lotan marker was not recognised")
	}
	if HasGeneratedMarker([]byte("---\n" + legacy + "\nbody")) {
		t.Error("the pre-rename marker was recognised")
	}
	if !IsGeneratedManifest([]byte(`{"_lotan":"` + GeneratedMarker + `","entries":[]}`)) {
		t.Error("a _lotan manifest was not recognised")
	}
	for _, m := range []string{
		`{"_shachar":"` + GeneratedMarker + `","entries":[]}`,
		`{"_lotan":"` + legacy + `","entries":[]}`,
		`{"custom":true}`,
	} {
		if IsGeneratedManifest([]byte(m)) {
			t.Errorf("manifest %s was recognised as generated", m)
		}
	}
}

func TestRenderReviewShellAllowlist(t *testing.T) {
	tmpl := "---\nname: agy-{{name}}\ndescription: {{description}}\nmodel: {{model}}\ntools: [{{tools}}]\n---\n" + GeneratedMarker + "\nRead `{{source}}`.\n"
	cfg := "review_shell = [\"alpha\"]\n" + baseTOML + "\n[targets.agy]\npersonas = \".lotan/agy-agents/agy-{name}.md\"\n[roles]\nalpha = \"review\"\n"
	inputs := withTiers(t, tiersTOML, map[string]*string{
		ConfigPath:                           &cfg,
		templatesDir + "agy-persona.md.tmpl": &tmpl,
		".lotan/adapters/agy-tiers.toml":     s("[named_agents]\ncheap = \"flash\"\n"),
	})
	got := renderMap(t, fixture(inputs))[".lotan/agy-agents/agy-alpha.md"]
	if !strings.Contains(got, "tools: [read_file, run_command]\n") {
		t.Fatalf("review_shell reviewer should get run_command without mutating/spawn tools: %s", got)
	}
	for _, bad := range []struct {
		name, config, want string
	}{
		{"unknown persona", "review_shell = [\"ghost\"]\n" + baseTOML + "\n[roles]\nalpha = \"review\"\n", "unknown persona"},
		{"author persona", "review_shell = [\"alpha\"]\n" + baseTOML + "\n[roles]\nalpha = \"author\"\n", `role "review"`},
	} {
		t.Run(bad.name, func(t *testing.T) {
			in := withTiers(t, tiersTOML, map[string]*string{ConfigPath: s(bad.config)})
			_, err := Render(fixture(in))
			if err == nil || !strings.Contains(err.Error(), bad.want) {
				t.Fatalf("Render error = %v; want substring %q", err, bad.want)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Rendered persona adapters carry the default provider binding
func TestRenderConditionalMiroToolsGrant(t *testing.T) {
	const miroTools = "read, bash, edit, write, grep, find, ls, mcp:miro/canvas_get_canvas_composer_skill, mcp:miro/canvas_search, mcp:miro/canvas_read_as_svg, mcp:miro/canvas_update_from_svg, mcp:miro/canvas_create_from_svg"
	const enabledTOML = "[architecture.miro]\nenabled = true\nmode = \"per-repo\"\nboard_url = \"https://miro.com/app/board/x/\"\n"
	const disabledTOML = "[architecture.miro]\nenabled = false\n"

	miroCfg := baseTOML + fmt.Sprintf("tools = %q\n", miroTools)
	miroEntries := fixture(map[string]*string{ConfigPath: &miroCfg})

	// Pure Render has no lifecycle layers (miro defaults to disabled), so a
	// tools allowlist carrying mcp:miro/* selectors is omitted.
	if got := renderMap(t, miroEntries)[".agents/agents/alpha.md"]; strings.Contains(got, "tools:") {
		t.Fatalf("Render emitted Miro tools without enabled lifecycle:\n%s", got)
	}

	// Non-Miro tools allowlists remain unconditional under Render.
	plainCfg := baseTOML + "tools = \"read, bash\"\n"
	if got := renderMap(t, fixture(map[string]*string{ConfigPath: &plainCfg}))[".agents/agents/alpha.md"]; !strings.Contains(got, `tools: "read, bash"`) {
		t.Fatalf("Render dropped non-Miro tools allowlist:\n%s", got)
	}

	writeLifecycle := func(dir, rel, body string, mode os.FileMode) {
		t.Helper()
		p := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), mode); err != nil {
			t.Fatal(err)
		}
	}
	alphaOf := func(t *testing.T, es []archive.Entry) string {
		t.Helper()
		for _, e := range es {
			if e.Path == ".agents/agents/alpha.md" {
				return string(e.Content)
			}
		}
		t.Fatal("missing .agents/agents/alpha.md")
		return ""
	}

	// Repo with [architecture.miro] enabled = true emits builtins + mcp:miro/*.
	enabledRepo := t.TempDir()
	writeLifecycle(enabledRepo, filepath.Join(".agents", "lifecycle.toml"), enabledTOML, 0o644)
	got, err := RenderRepo(enabledRepo, miroEntries, nil)
	if err != nil {
		t.Fatalf("RenderRepo(enabled): %v", err)
	}
	if body := alphaOf(t, got); !strings.Contains(body, fmt.Sprintf("tools: %q", miroTools)) {
		t.Fatalf("RenderRepo(enabled) missing Miro tools grant:\n%s", body)
	}

	// Repo with [architecture.miro] enabled = false omits tools.
	disabledRepo := t.TempDir()
	writeLifecycle(disabledRepo, filepath.Join(".agents", "lifecycle.toml"), disabledTOML, 0o644)
	got, err = RenderRepo(disabledRepo, miroEntries, nil)
	if err != nil {
		t.Fatalf("RenderRepo(disabled): %v", err)
	}
	if body := alphaOf(t, got); strings.Contains(body, "tools:") {
		t.Fatalf("RenderRepo(disabled) emitted Miro tools:\n%s", body)
	}

	// Home-local enabled = false overrides repo enabled = true.
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	repoHomeDir := filepath.Join(fakeHome, ".lotan", "repos", "repo")
	writeLifecycle(repoHomeDir, "lifecycle.toml", disabledTOML, 0o600)
	got, err = RenderRepoLayered(RepoOptions{Root: enabledRepo, RepoHomeDir: repoHomeDir}, miroEntries, nil)
	if err != nil {
		t.Fatalf("RenderRepoLayered(home-local disable): %v", err)
	}
	if body := alphaOf(t, got); strings.Contains(body, "tools:") {
		t.Fatalf("RenderRepoLayered(home-local disable) emitted Miro tools:\n%s", body)
	}
}

// @spec-ref: openspec/specs/lotan/payload/spec.md#Canonical Agy persona tool names, read-only enforcement, MCP grants, and Step protocol
func TestRenderAgyCanonicalToolsBoundariesAndProtocol(t *testing.T) {
	cfg := `
review_shell = ["qa-breaker"]

[targets.pi]
skills = ".agents/skills/{name}/SKILL.md"
workflows = ".agents/skills/{name}/SKILL.md"
personas = ".agents/agents/{name}.md"

[targets.agy]
personas = ".agents/agy-agents/agy-{name}.md"

[descriptions]
architect = "arch desc"
architecture-diagrammer = "diagram desc"
build-orchestrator = "orch desc"
mid-engineer = "mid desc"
qa-breaker = "qa desc"
release-mechanic = "rel desc"
review-senior-engineer = "rev desc"
workflow-mechanic = "wf desc"

[roles]
architect = "author"
architecture-diagrammer = "author"
build-orchestrator = "author"
mid-engineer = "author"
qa-breaker = "review"
release-mechanic = "author"
review-senior-engineer = "review"
workflow-mechanic = "author"

[persona.pi.architect]
excludeTools = "edit, bg_run_pi_attested"

[persona.pi.architecture-diagrammer]
tools = "read, bash, grep, find, ls, mcp:miro/canvas_search"
excludeTools = "edit, write"

[persona.pi.build-orchestrator]
[persona.pi.mid-engineer]
[persona.pi.qa-breaker]
excludeTools = "edit, write, bg_run_pi_attested"
[persona.pi.release-mechanic]
[persona.pi.review-senior-engineer]
excludeTools = "edit, write, bg_run_pi_attested"
[persona.pi.workflow-mechanic]
`
	ladder := `
default_provider = "p"

[tiers.cheap.p]
model = "m-cheap"
effort = "low"

[tiers.capable.p]
model = "m-capable"
effort = "high"

[personas.architect]
tier = "capable"
[personas.architecture-diagrammer]
tier = "capable"
[personas.build-orchestrator]
tier = "capable"
[personas.mid-engineer]
tier = "cheap"
[personas.qa-breaker]
tier = "capable"
[personas.release-mechanic]
tier = "cheap"
[personas.review-senior-engineer]
tier = "capable"
[personas.workflow-mechanic]
tier = "cheap"
`
	tmpl := "---\nname: \"agy-{{name}}\"\ndescription: {{description}}\nmodel: {{model}}\ntools: [{{tools}}]\n---\n\n" +
		GeneratedMarker + "\n\nRead `{{source}}`{{source_fallback}} now and follow it exactly.{{context_brief}}{{tool_binding}}{{step_protocol}}\n"
	inputs := map[string]*string{
		ConfigPath:                           &cfg,
		defaultTiersPath:                     &ladder,
		templatesDir + "agy-persona.md.tmpl": &tmpl,
		".lotan/adapters/agy-tiers.toml":     s("[named_agents]\ncheap = \"flash\"\n"),
		".lotan/personas/alpha.md":           nil,
	}
	for _, p := range []string{"architect", "architecture-diagrammer", "build-orchestrator", "mid-engineer", "qa-breaker", "release-mechanic", "review-senior-engineer", "workflow-mechanic"} {
		inputs[".lotan/personas/"+p+".md"] = s("body " + p)
	}
	got := renderMap(t, fixture(inputs))

	wantTools := map[string]string{
		"architect":               "tools: [read_file, run_command, write_file]\n",
		"architecture-diagrammer": "tools: [read_file, run_command, call_mcp_tool, list_resources, read_resource]\n",
		"build-orchestrator":      "tools: [read_file, run_command, write_file, edit_file, call_mcp_tool, list_resources, read_resource, invoke_subagent]\n",
		"lotan-research":          "tools: [read_file, run_command, write_file, edit_file, call_mcp_tool, list_resources, read_resource, invoke_subagent]\n",
		"mid-engineer":            "tools: [read_file, run_command, write_file, edit_file]\n",
		"qa-breaker":              "tools: [read_file, run_command]\n",
		"review-senior-engineer":  "tools: [read_file]\n",
	}
	legacy := []string{"list_dir", "grep_search", "find_by_name", "write_to_file", "replace_file_content"}
	for name, want := range wantTools {
		body := got[".agents/agy-agents/agy-"+name+".md"]
		if !strings.Contains(body, want) {
			t.Errorf("agy-%s tools mismatch; want %q in:\n%s", name, want, body)
		}
		for _, dead := range legacy {
			if strings.Contains(body, dead) {
				t.Errorf("agy-%s emitted legacy IDE tool %q:\n%s", name, dead, body)
			}
		}
		if name == researchSkill {
			for _, omit := range []string{"## Context brief", "## Tool binding", "## Step protocol"} {
				if strings.Contains(body, omit) {
					t.Errorf("agy-%s must omit %q:\n%s", name, omit, body)
				}
			}
			continue
		}
		for _, section := range []string{"## Context brief", "## Tool binding", "lotan_run_subagent", "lotan subagent run", "## Step protocol", "LIVE CONFIRMATION", "NAVIGATION", "SPAWN BUDGET"} {
			if !strings.Contains(body, section) {
				t.Errorf("agy-%s missing %q:\n%s", name, section, body)
			}
		}
	}
}
