package adapters

import (
	"strings"
	"testing"
)

const tokenSkillTmpl = "---\nname: \"{{name}}\"\ndescription: {{description}}\n{{metadata}}---\n" + GeneratedMarker + "\n{{preamble}}Read {{pointer}} now.\n"

const routerSource = "---\nname: lotan-skill-author\ndescription: Use when \"authoring\" skills.\n---\n\n# Router\n"

func routerFixture(source *string) map[string]*string {
	return map[string]*string{
		templateFiles["skills"]:               s(tokenSkillTmpl),
		".lotan/skills/lotan-skill-author.md": source,
	}
}

func TestSkillWrapperAdvertisesSourceFrontmatter(t *testing.T) {
	got := renderMap(t, fixture(routerFixture(s(routerSource))))
	router := got[".agents/skills/lotan-skill-author/SKILL.md"]
	for _, want := range []string{
		`description: "Use when \"authoring\" skills."`,
		"lotan skill lint",
		"Read [`.lotan/skills/lotan-skill-author.md`](../../../.lotan/skills/lotan-skill-author.md) now.",
	} {
		if !strings.Contains(router, want) {
			t.Errorf("router wrapper lacks %q:\n%s", want, router)
		}
	}
	plain := got[".agents/skills/s1/SKILL.md"]
	want := "---\nname: \"s1\"\ndescription: \"Adapter for the canonical s1 skill.\"\n---\n" + GeneratedMarker + "\nRead `.lotan/skills/s1.md` now.\n"
	if plain != want {
		t.Errorf("plain wrapper = %q, want %q", plain, want)
	}
}

func TestSkillWrapperRefusesMismatchedFrontmatter(t *testing.T) {
	bad := strings.Replace(routerSource, "name: lotan-skill-author", "name: other", 1)
	if _, err := Render(fixture(routerFixture(&bad))); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("Render with a mismatched source name: err = %v", err)
	}
}

func TestRenderUserGeminiSkills(t *testing.T) {
	sup := "---\nname: lotan-supervisor\ndescription: Manage \"fleet\" runs.\n---\n\n# Supervisor\n"
	deploy := "---\nname: lotan-supervisor-deploy\ndescription: Request deploys.\ndisable-model-invocation: true\n---\n\n# Deploy\n"
	files := map[string]*string{
		templateFiles["skills"]:                                      s(tokenSkillTmpl),
		".lotan/skills/lotan-supervisor.md":                          s(sup),
		".lotan/skills/lotan-supervisor-deploy.md":                   s(deploy),
		".lotan/skills/lotan-supervisor-alerts/references/nested.md": s("# nested\n"),
		".lotan/skills/lotan-supervisory.md":                         s("---\nname: lotan-supervisory\ndescription: Not supervisor.\n---\n"),
		".lotan/skills/lotan-skill-author.md":                        s(routerSource),
	}
	out, err := RenderUserGeminiSkills(fixture(files), "/u/core")
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 ||
		out[0].Path != UserGeminiSkillWrapperPath("lotan-supervisor-deploy") ||
		out[1].Path != UserGeminiSkillWrapperPath("lotan-supervisor") {
		t.Fatalf("RenderUserGeminiSkills = %+v, want sorted supervisor wrappers", out)
	}
	deployBody := string(out[0].Content)
	for _, want := range []string{
		`name: "lotan-supervisor-deploy"`,
		`description: "Request deploys."`,
		"disable-model-invocation: true\n---\n",
		GeneratedMarker,
		"Read `/u/core/.lotan/skills/lotan-supervisor-deploy.md` now.",
	} {
		if !strings.Contains(deployBody, want) {
			t.Errorf("deploy wrapper lacks %q:\n%s", want, deployBody)
		}
	}
	if strings.Contains(deployBody, "`.lotan/skills/") {
		t.Errorf("deploy wrapper leaks repo-relative pointer:\n%s", deployBody)
	}
	supBody := string(out[1].Content)
	for _, want := range []string{
		`name: "lotan-supervisor"`,
		`description: "Manage \"fleet\" runs."`,
		GeneratedMarker,
		"Read `/u/core/.lotan/skills/lotan-supervisor.md` now.",
	} {
		if !strings.Contains(supBody, want) {
			t.Errorf("supervisor wrapper lacks %q:\n%s", want, supBody)
		}
	}
	if strings.Contains(supBody, "disable-model-invocation") {
		t.Errorf("supervisor wrapper unexpectedly sets disable-model-invocation:\n%s", supBody)
	}
	if strings.Contains(supBody, "`.lotan/skills/") {
		t.Errorf("supervisor wrapper leaks repo-relative pointer:\n%s", supBody)
	}

	empty, err := RenderUserGeminiSkills(fixture(nil), "/u/core")
	if err != nil || len(empty) != 0 {
		t.Fatalf("RenderUserGeminiSkills without supervisor sources = %+v, %v; want nothing", empty, err)
	}

	bad := strings.Replace(sup, "name: lotan-supervisor", "name: other", 1)
	if _, err := RenderUserGeminiSkills(fixture(map[string]*string{
		templateFiles["skills"]:             s(tokenSkillTmpl),
		".lotan/skills/lotan-supervisor.md": &bad,
	}), "/u/core"); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("RenderUserGeminiSkills with mismatched name: err = %v", err)
	}
}

// @spec-ref: openspec/specs/lotan/payload/spec.md#Core `lotan-session-handoff` skill in the payload and every render
// @spec-ref: openspec/specs/lotan/cli/spec.md#User-scope `lotan init`, `update`, and `verify` publish `lotan-session-handoff` for `agy`
func TestRenderUserGeminiSkillsIncludesSessionHandoff(t *testing.T) {
	handoff := "---\nname: lotan-session-handoff\ndescription: Hands off sessions. Not for commits.\n---\n\n# Handoff\n"
	out, err := RenderUserGeminiSkills(fixture(map[string]*string{
		templateFiles["skills"]:                                      s(tokenSkillTmpl),
		".lotan/skills/lotan-session-handoff.md":                     s(handoff),
		".lotan/skills/lotan-session-handoff/references/template.md": s("# t\n"),
		".lotan/skills/lotan-skill-author.md":                        s(routerSource),
	}), "/u/core")
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 1 || out[0].Path != UserGeminiSkillWrapperPath(SessionHandoffSkill) {
		t.Fatalf("RenderUserGeminiSkills = %+v, want only the handoff wrapper", out)
	}
	body := string(out[0].Content)
	for _, want := range []string{
		`description: "Hands off sessions. Not for commits."`,
		GeneratedMarker,
		"Read `/u/core/.lotan/skills/lotan-session-handoff.md` now.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("handoff wrapper lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "disable-model-invocation") || strings.Contains(body, "lotan skill lint") {
		t.Errorf("handoff wrapper is hidden or carries the lint preamble:\n%s", body)
	}
}

// @spec-ref: openspec/specs/lotan/harness/spec.md#Lotan offers the rendered skill suite outside the source repository
// @spec-ref: openspec/specs/lotan/payload/spec.md#Five extracted hidden built-in supervisor plugin skills
// @spec-ref: openspec/specs/lotan/payload/spec.md#Bundled hidden secondary skill `lotan-supervisor-alerts`
func TestSkillWrapperForwardsDisableModelInvocation(t *testing.T) {
	src := "---\nname: lotan-skill-author\ndescription: Route authoring.\ndisable-model-invocation: true\n---\n\n# Router\n"
	got := renderMap(t, fixture(routerFixture(s(src))))
	router := got[".agents/skills/lotan-skill-author/SKILL.md"]
	if !strings.Contains(router, "description: \"Route authoring.\"\ndisable-model-invocation: true\n---\n") {
		t.Errorf("router wrapper does not forward disable-model-invocation:\n%s", router)
	}
}

func TestSkillWrapperOmitsMetadataWhenNotDisabled(t *testing.T) {
	src := "---\nname: lotan-skill-author\ndescription: Route authoring.\ndisable-model-invocation: false\n---\n\n# Router\n"
	got := renderMap(t, fixture(routerFixture(s(src))))
	want := "---\nname: \"lotan-skill-author\"\ndescription: \"Route authoring.\"\n---\n"
	if router := got[".agents/skills/lotan-skill-author/SKILL.md"]; !strings.HasPrefix(router, want) {
		t.Errorf("router wrapper frontmatter = %q, want prefix %q", router, want)
	}
}

// @spec-ref: openspec/specs/lotan/payload/spec.md#Workflow adapter rendering forwards source frontmatter
func TestWorkflowWrapperForwardsSourceFrontmatter(t *testing.T) {
	tmpl := "---\nname: \"{{name}}\"\ndescription: {{description}}\n{{metadata}}---\n" + GeneratedMarker + "\nRead `.lotan/workflows/{{name}}.md` now.\n"
	src := "---\nname: w1\ndescription: Run the flow.\ndisable-model-invocation: true\n---\n\n# W1\n"
	got := renderMap(t, fixture(map[string]*string{templateFiles["workflows"]: s(tmpl), ".lotan/workflows/w1.md": s(src)}))
	want := "---\nname: \"w1\"\ndescription: \"Run the flow.\"\ndisable-model-invocation: true\n---\n" + GeneratedMarker + "\nRead `.lotan/workflows/w1.md` now.\n"
	if w := got[".agents/skills/w1/SKILL.md"]; w != want {
		t.Errorf("workflow wrapper = %q, want %q", w, want)
	}
	// A workflow without frontmatter keeps the legacy fallback description.
	got = renderMap(t, fixture(map[string]*string{templateFiles["workflows"]: s(tmpl)}))
	want = "---\nname: \"w1\"\ndescription: \"Adapter for the canonical w1 workflow.\"\n---\n" + GeneratedMarker + "\nRead `.lotan/workflows/w1.md` now.\n"
	if w := got[".agents/skills/w1/SKILL.md"]; w != want {
		t.Errorf("legacy workflow wrapper = %q, want %q", w, want)
	}
}
