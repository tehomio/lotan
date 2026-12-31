package adapters

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/payload/archive"
)

func userAgentsFixture(t *testing.T) []archive.Entry {
	t.Helper()
	config := `
[targets.pi]
skills = ".agents/skills/{name}/SKILL.md"
workflows = ".agents/skills/{name}/SKILL.md"
personas = ".agents/agents/{name}.md"

[targets.agy]
personas = ".lotan/agy-agents/agy-{name}.md"

[descriptions]
build-orchestrator = "orchestrator desc"
mid-engineer = "author desc"
release-mechanic = "release desc"
review-arch = "review desc"
workflow-mechanic = "workflow desc"

[roles]
build-orchestrator = "author"
mid-engineer = "author"
release-mechanic = "author"
review-arch = "review"
workflow-mechanic = "author"

[persona.pi.build-orchestrator]
effort = "high"
model = "p/high-model"

[persona.pi.mid-engineer]
effort = "low"
model = "p/cheap-model"

[persona.pi.release-mechanic]
effort = "low"
model = "p/cheap-model"

[persona.pi.review-arch]
effort = "low"
model = "p/cheap-model"
excludeTools = "edit, write"

[persona.pi.workflow-mechanic]
effort = "low"
model = "p/cheap-model"
`
	tiersCfg := `
default_provider = "p"

[tiers.cheap.p]
model = "cheap-model"
effort = "low"

[tiers.high.p]
model = "high-model"
effort = "high"

[personas.build-orchestrator]
tier = "high"

[personas.mid-engineer]
tier = "cheap"

[personas.release-mechanic]
tier = "cheap"

[personas.review-arch]
tier = "cheap"

[personas.workflow-mechanic]
tier = "cheap"
`
	agyTmpl := "---\nname: \"agy-{{name}}\"\ndescription: {{description}}\nmodel: {{model}}\ntools: [{{tools}}]\n---\n\n" +
		GeneratedMarker + "\n\nRead `{{source}}` now and follow it exactly.{{context_brief}}{{tool_binding}}{{step_protocol}}\n"
	piTmpl := "---\nname: \"{{name}}\"\ndescription: {{description}}\n{{metadata}}---\n\n" +
		GeneratedMarker + "\n\nRead `.lotan/personas/{{name}}.md` now and follow it exactly.\n\n## Context brief\n"
	return fixture(map[string]*string{
		ConfigPath:                              &config,
		defaultTiersPath:                        &tiersCfg,
		templateFiles["personas"]:               &piTmpl,
		templatesDir + "agy-persona.md.tmpl":    &agyTmpl,
		".lotan/adapters/agy-tiers.toml":        s("[named_agents]\ncheap = \"flash\"\n"),
		".lotan/personas/alpha.md":              nil,
		".lotan/personas/build-orchestrator.md": s("---\nname: build-orchestrator\n---\n\nOrchestrator canonical body.\n"),
		".lotan/personas/mid-engineer.md":       s("---\nname: mid-engineer\n---\n\nAuthor canonical body.\n"),
		".lotan/personas/release-mechanic.md":   s("Release body.\n"),
		".lotan/personas/review-arch.md":        s("---\nname: review-arch\n---\n\nReview canonical body.\n"),
		".lotan/personas/workflow-mechanic.md":  s("Workflow body.\n"),
		".lotan/skills/lotan-research.md":       s("---\nname: lotan-research\ndescription: research\n---\n\nResearch body.\n"),
	})
}

func TestRenderUserAgentsSyntheticFixturesReturnNil(t *testing.T) {
	cases := []struct {
		name    string
		entries []archive.Entry
	}{
		{"empty", nil},
		{"missing config", []archive.Entry{{Path: ".lotan/personas/alpha.md", Content: []byte("body")}}},
		{"missing personas", []archive.Entry{{Path: ConfigPath, Content: []byte(baseTOML)}}},
		{"nested persona only", []archive.Entry{
			{Path: ConfigPath, Content: []byte(baseTOML)},
			{Path: ".lotan/personas/sub/alpha.md", Content: []byte("body")},
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := RenderUserGeminiAgents(tc.entries); err != nil || got != nil {
				t.Fatalf("RenderUserGeminiAgents = (%v, %v), want (nil, nil)", got, err)
			}
			if got, err := RenderUserPiAgents(tc.entries); err != nil || got != nil {
				t.Fatalf("RenderUserPiAgents = (%v, %v), want (nil, nil)", got, err)
			}
		})
	}
	// When [targets.agy] is absent, RenderUserGeminiAgents returns (nil, nil)
	// while RenderUserPiAgents still renders canonical personas.
	noAgy := fixture(nil)
	if got, err := RenderUserGeminiAgents(noAgy); err != nil || got != nil {
		t.Fatalf("RenderUserGeminiAgents without agy target = (%v, %v), want (nil, nil)", got, err)
	}
	piOnly, err := RenderUserPiAgents(noAgy)
	if err != nil || len(piOnly) != 1 || piOnly[0].Path != UserPiAgentPath("alpha") {
		t.Fatalf("RenderUserPiAgents without agy target = (%v, %v), want [alpha]", piOnly, err)
	}
}

// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#User-scope Gemini plugin carries inlined canonical `agy` persona agents
func TestRenderUserGeminiAgentsInlinesBodiesAndPreservesFrontmatter(t *testing.T) {
	got, err := RenderUserGeminiAgents(userAgentsFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for i, e := range got {
		if i > 0 && got[i-1].Path >= e.Path {
			t.Fatalf("not strictly sorted at %s", e.Path)
		}
		m[e.Path] = string(e.Content)
	}
	if len(got) != 5 {
		t.Fatalf("got %d entries, want 5 (lotan-research omitted): %v", len(got), m)
	}
	if _, hasResearch := m[UserGeminiAgentPath(researchSkill)]; hasResearch {
		t.Fatal("user Gemini agents must omit lotan-research")
	}

	review := m[UserGeminiAgentPath("review-arch")]
	for _, want := range []string{
		`name: "agy-review-arch"`,
		`description: "review desc"`,
		"model: inherit\n",
		"tools: [read_file]\n",
		GeneratedMarker,
		"## Context brief",
		"## Tool binding",
		"## Step protocol",
		"Review canonical body.\n",
	} {
		if !strings.Contains(review, want) {
			t.Errorf("review agent missing %q:\n%s", want, review)
		}
	}
	for _, forbid := range []string{".lotan/personas/", "list_dir", "grep_search", "find_by_name", "write_to_file", "replace_file_content", "name: review-arch"} {
		if strings.Contains(review, forbid) {
			t.Errorf("review agent unexpectedly contains %q:\n%s", forbid, review)
		}
	}

	author := m[UserGeminiAgentPath("mid-engineer")]
	for _, want := range []string{
		`name: "agy-mid-engineer"`,
		"model: flash\n",
		"tools: [read_file, run_command, write_file, edit_file]\n",
		GeneratedMarker,
		"## Context brief",
		"## Tool binding",
		"## Step protocol",
		"Author canonical body.\n",
	} {
		if !strings.Contains(author, want) {
			t.Errorf("author agent missing %q:\n%s", want, author)
		}
	}
	if strings.Contains(author, ".lotan/personas/") || strings.Contains(author, "invoke_subagent") {
		t.Errorf("author agent has forbidden pointer or invoke_subagent:\n%s", author)
	}

	orch := m[UserGeminiAgentPath("build-orchestrator")]
	if !strings.Contains(orch, "model: inherit\n") || !strings.Contains(orch, "tools: [read_file, run_command, write_file, edit_file, call_mcp_tool, list_resources, read_resource, invoke_subagent]\n") || !strings.Contains(orch, "Orchestrator canonical body.\n") {
		t.Errorf("orchestrator agent unexpected:\n%s", orch)
	}
	if strings.Contains(orch, ".lotan/personas/") {
		t.Errorf("orchestrator agent still has pointer:\n%s", orch)
	}
}

// @spec-ref: openspec/specs/lotan/payload/install-and-rendering/spec.md#User-scope Pi persona agents under `$PI_CODING_AGENT_DIR/agents/lotan/`
func TestRenderUserPiAgentsInlinesBodiesAndPreservesFrontmatter(t *testing.T) {
	got, err := RenderUserPiAgents(userAgentsFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	m := map[string]string{}
	for i, e := range got {
		if i > 0 && got[i-1].Path >= e.Path {
			t.Fatalf("not strictly sorted at %s", e.Path)
		}
		m[e.Path] = string(e.Content)
	}
	if len(got) != 5 {
		t.Fatalf("got %d entries, want 5 (lotan-research omitted): %v", len(got), m)
	}
	if _, hasResearch := m[UserPiAgentPath(researchSkill)]; hasResearch {
		t.Fatal("user Pi agents must omit lotan-research")
	}

	review := m[UserPiAgentPath("review-arch")]
	for _, want := range []string{
		`name: "review-arch"`,
		`description: "review desc"`,
		`model: "p/cheap-model"`,
		`thinking: "low"`,
		`excludeTools: "edit, write"`,
		GeneratedMarker,
		"## Context brief",
		"Review canonical body.\n",
	} {
		if !strings.Contains(review, want) {
			t.Errorf("review Pi agent missing %q:\n%s", want, review)
		}
	}
	if strings.Contains(review, ".lotan/personas/") || strings.Contains(review, "name: review-arch") {
		t.Errorf("review Pi agent retains pointer or source frontmatter:\n%s", review)
	}

	author := m[UserPiAgentPath("mid-engineer")]
	if !strings.Contains(author, `model: "p/cheap-model"`) || !strings.Contains(author, `thinking: "low"`) || !strings.Contains(author, "Author canonical body.\n") {
		t.Errorf("author Pi agent unexpected:\n%s", author)
	}
	if strings.Contains(author, ".lotan/personas/") || strings.Contains(author, "excludeTools:") {
		t.Errorf("author Pi agent retains pointer or unexpected excludeTools:\n%s", author)
	}
}

// agyRender is a repository render holding one add-mode overlay persona
// (ops), one core persona an overlay appends to (architect) and one plain core
// persona (mid-engineer).
func agyRender(opsBody string) []archive.Entry {
	agent := func(name, body string) archive.Entry {
		return archive.Entry{Path: ".agents/agy-agents/agy-" + name + ".md", Content: []byte(
			"---\nname: \"agy-" + name + "\"\ndescription: \"d\"\nmodel: inherit\ntools: [read_file]\n---\n\n" + GeneratedMarker + "\n\n" + body)}
	}
	return []archive.Entry{
		{Path: ".agents/agents.json", Content: []byte(`{"_lotan": "` + GeneratedMarker + `", "entries": [{"path": ".agents/agy-agents"}]}`)},
		agent("ops", opsBody),
		agent("architect", "core body\n\n<!-- lotan-overlay-append: repo-user:/h/.lotan/overlay/repos/acme/one/personas/architect.md -->\n\nextra\n"),
		agent("mid-engineer", "Read `/h/.lotan/user-assets/.lotan/personas/mid-engineer.md` now and follow it exactly.\n"),
	}
}

// Overlay-derived agy agents of a repository render land under namespaced
// agy-ovl-<h8>-<name> slots; core personas do not, and two repositories with
// the same persona name get distinct files.
func TestRenderUserAgyOverlayNamespacesOverlayAgentsPerRepository(t *testing.T) {
	one, err := RenderUserAgyOverlay("acme/one", agyRender("Read `/h/.lotan/overlay/repos/acme/one/personas/ops.md` now and follow it exactly.\n"))
	if err != nil {
		t.Fatal(err)
	}
	two, err := RenderUserAgyOverlay("acme/two", agyRender("Read `/h/.lotan/overlay/repos/acme/two/personas/ops.md` now and follow it exactly.\n"))
	if err != nil {
		t.Fatal(err)
	}
	h1, h2 := AgyOverlayHash("acme/one"), AgyOverlayHash("acme/two")
	if h1 == h2 || len(h1) != 8 {
		t.Fatalf("hashes %q, %q: want two distinct 8-hex hashes", h1, h2)
	}
	if len(one) != 2 || one[0].Path != UserAgyOverlayPath(h1, "architect") || one[1].Path != UserAgyOverlayPath(h1, "ops") {
		t.Fatalf("acme/one overlay agents = %+v, want architect and ops only", one)
	}
	if len(two) != 2 || two[1].Path != UserAgyOverlayPath(h2, "ops") || two[1].Path == one[1].Path {
		t.Fatalf("acme/two overlay agents = %+v, want its own ops slot", two)
	}
	ops := string(one[1].Content)
	for _, want := range []string{
		"name: \"agy-ovl-" + h1 + "-ops\"\n", GeneratedMarker + "\n<!-- lotan-overlay-repo: acme/one -->\n",
		"/h/.lotan/overlay/repos/acme/one/personas/ops.md",
	} {
		if !strings.Contains(ops, want) {
			t.Errorf("acme/one ops agent lacks %q:\n%s", want, ops)
		}
	}
	if !strings.Contains(string(two[1].Content), "repos/acme/two/personas/ops.md") {
		t.Errorf("acme/two ops agent does not carry its own body:\n%s", two[1].Content)
	}
	if none, err := RenderUserAgyOverlay("acme/one", nil); err != nil || none != nil {
		t.Fatalf("a render without agy agents = %+v, %v; want nothing", none, err)
	}
}
