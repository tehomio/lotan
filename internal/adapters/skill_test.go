package adapters

import (
	"slices"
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

func TestRenderUserSkills(t *testing.T) {
	files := routerFixture(s(routerSource))
	files[".lotan/skills/lotan-skill-eval.md"] = s(strings.ReplaceAll(routerSource, AuthoringSkill, "lotan-skill-eval"))
	out, err := RenderUserSkills(fixture(files))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || out[0].Path != UserSkillWrapperPath(AuthoringSkill) || out[1].Path != UserSkillWrapperPath("lotan-skill-eval") {
		t.Fatalf("RenderUserSkills = %+v, want the author and eval wrappers in lifecycle order", out)
	}
	for i, name := range []string{AuthoringSkill, "lotan-skill-eval"} {
		body := string(out[i].Content)
		if !strings.Contains(body, "](../../../skills/"+name+".md)") || !strings.Contains(body, GeneratedMarker) {
			t.Errorf("user wrapper %s does not link the user-scope source:\n%s", name, body)
		}
	}
	out, err = RenderUserSkills(fixture(nil))
	if err != nil || len(out) != 0 {
		t.Fatalf("RenderUserSkills without lifecycle sources = %+v, %v; want nothing", out, err)
	}
}

const userOnlySource = "---\nname: lotan-session-handoff\ndescription: Hands off sessions. Not for commits.\n---\n\n# Handoff\n"

func TestIsUserOnlySkillPath(t *testing.T) {
	for p, want := range map[string]bool{
		".lotan/skills/lotan-session-handoff.md":                      true,
		".lotan/skills/lotan-session-handoff":                         true,
		".lotan/skills/lotan-session-handoff/references/template.md":  true,
		".lotan/skills/lotan-session-handoff-extra.md":                false,
		".lotan/skills/lotan-session-handoffs/references/template.md": false,
		".lotan/skills/lotan-skill-author.md":                         false,
		".lotan/workflows/lotan-session-handoff.md":                   false,
		".agents/skills/lotan-session-handoff/SKILL.md":               false,
	} {
		if got := IsUserOnlySkillPath(p); got != want {
			t.Errorf("IsUserOnlySkillPath(%q) = %v, want %v", p, got, want)
		}
	}
}

func TestRenderSkipsUserOnlySkills(t *testing.T) {
	files := routerFixture(s(routerSource))
	files[".lotan/skills/lotan-session-handoff.md"] = s(userOnlySource)
	got := renderMap(t, fixture(files))
	if _, ok := got[".agents/skills/lotan-skill-author/SKILL.md"]; !ok {
		t.Fatal("fixture: the router wrapper was not rendered")
	}
	for p := range got {
		if strings.Contains(p, "lotan-session-handoff") {
			t.Errorf("Render emitted %s for a user-only skill", p)
		}
	}
}

func TestUserOnlySkillWrapperHasNoLintPreamble(t *testing.T) {
	old := UserScopeSkills
	UserScopeSkills = slices.Clone(old)
	if !slices.Contains(UserScopeSkills, SessionHandoffSkill) {
		UserScopeSkills = append(UserScopeSkills, SessionHandoffSkill)
	}
	t.Cleanup(func() { UserScopeSkills = old })
	files := routerFixture(s(routerSource))
	files[".lotan/skills/lotan-session-handoff.md"] = s(userOnlySource)
	out, err := RenderUserSkills(fixture(files))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || out[1].Path != UserSkillWrapperPath(SessionHandoffSkill) {
		t.Fatalf("RenderUserSkills = %+v, want the author and handoff wrappers", out)
	}
	if router := string(out[0].Content); !strings.Contains(router, "lotan skill lint") {
		t.Errorf("router wrapper lost its lint preamble:\n%s", router)
	}
	body := string(out[1].Content)
	if strings.Contains(body, "lotan skill lint") {
		t.Errorf("user-only wrapper carries the lint preamble:\n%s", body)
	}
	if !strings.Contains(body, "](../../../skills/lotan-session-handoff.md)") {
		t.Errorf("user-only wrapper does not link the user-scope source:\n%s", body)
	}
}

func TestRenderUserGeminiSkillsIncludesUserOnlySkills(t *testing.T) {
	out, err := RenderUserGeminiSkills(fixture(map[string]*string{
		templateFiles["skills"]:                                      s(tokenSkillTmpl),
		".lotan/skills/lotan-session-handoff.md":                     s(userOnlySource),
		".lotan/skills/lotan-session-handoff/references/template.md": s("# t\n"),
		".lotan/skills/lotan-skill-author.md":                        s(routerSource),
	}))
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
		"Read `~/.lotan/skills/lotan-session-handoff.md` now.",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("handoff wrapper lacks %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "disable-model-invocation") || strings.Contains(body, "lotan skill lint") {
		t.Errorf("handoff wrapper is hidden or carries the lint preamble:\n%s", body)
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
	out, err := RenderUserGeminiSkills(fixture(files))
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
		"Read `~/.lotan/skills/lotan-supervisor-deploy.md` now.",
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
		"Read `~/.lotan/skills/lotan-supervisor.md` now.",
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

	empty, err := RenderUserGeminiSkills(fixture(nil))
	if err != nil || len(empty) != 0 {
		t.Fatalf("RenderUserGeminiSkills without supervisor sources = %+v, %v; want nothing", empty, err)
	}

	bad := strings.Replace(sup, "name: lotan-supervisor", "name: other", 1)
	if _, err := RenderUserGeminiSkills(fixture(map[string]*string{
		templateFiles["skills"]:             s(tokenSkillTmpl),
		".lotan/skills/lotan-supervisor.md": &bad,
	})); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("RenderUserGeminiSkills with mismatched name: err = %v", err)
	}
}

func TestSkillWrapperForwardsDisableModelInvocation(t *testing.T) {
	src := "---\nname: lotan-skill-author\ndescription: Route authoring.\ndisable-model-invocation: true\n---\n\n# Router\n"
	got := renderMap(t, fixture(routerFixture(s(src))))
	router := got[".agents/skills/lotan-skill-author/SKILL.md"]
	if !strings.Contains(router, "description: \"Route authoring.\"\ndisable-model-invocation: true\n---\n") {
		t.Errorf("router wrapper does not forward disable-model-invocation:\n%s", router)
	}
	user, err := RenderUserSkills(fixture(routerFixture(s(src))))
	if err != nil || len(user) != 1 || !strings.Contains(string(user[0].Content), "disable-model-invocation: true\n---\n") {
		t.Fatalf("user wrapper does not forward disable-model-invocation: %+v, %v", user, err)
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
