package adapters

import (
	"strings"
	"testing"
)

const tokenSkillTmpl = "---\nname: \"{{name}}\"\ndescription: {{description}}\n{{metadata}}---\n" + GeneratedMarker + "\n{{preamble}}Read {{pointer}} now.\n"

const routerSource = "---\nname: shachar-skill-author\ndescription: Use when \"authoring\" skills.\n---\n\n# Router\n"

func routerFixture(source *string) map[string]*string {
	return map[string]*string{
		templateFiles["skills"]:                   s(tokenSkillTmpl),
		".shachar/skills/shachar-skill-author.md": source,
	}
}

func TestSkillWrapperAdvertisesSourceFrontmatter(t *testing.T) {
	got := renderMap(t, fixture(routerFixture(s(routerSource))))
	router := got[".agents/skills/shachar-skill-author/SKILL.md"]
	for _, want := range []string{
		`description: "Use when \"authoring\" skills."`,
		"shachar skill lint",
		"Read [`.shachar/skills/shachar-skill-author.md`](../../../.shachar/skills/shachar-skill-author.md) now.",
	} {
		if !strings.Contains(router, want) {
			t.Errorf("router wrapper lacks %q:\n%s", want, router)
		}
	}
	plain := got[".agents/skills/s1/SKILL.md"]
	want := "---\nname: \"s1\"\ndescription: \"Adapter for the canonical s1 skill.\"\n---\n" + GeneratedMarker + "\nRead `.shachar/skills/s1.md` now.\n"
	if plain != want {
		t.Errorf("plain wrapper = %q, want %q", plain, want)
	}
}

func TestSkillWrapperRefusesMismatchedFrontmatter(t *testing.T) {
	bad := strings.Replace(routerSource, "name: shachar-skill-author", "name: other", 1)
	if _, err := Render(fixture(routerFixture(&bad))); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("Render with a mismatched source name: err = %v", err)
	}
}

func TestRenderUserSkills(t *testing.T) {
	files := routerFixture(s(routerSource))
	files[".shachar/skills/shachar-skill-eval.md"] = s(strings.ReplaceAll(routerSource, AuthoringSkill, "shachar-skill-eval"))
	out, err := RenderUserSkills(fixture(files))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != 2 || out[0].Path != UserSkillWrapperPath(AuthoringSkill) || out[1].Path != UserSkillWrapperPath("shachar-skill-eval") {
		t.Fatalf("RenderUserSkills = %+v, want the author and eval wrappers in lifecycle order", out)
	}
	for i, name := range []string{AuthoringSkill, "shachar-skill-eval"} {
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

func TestSkillWrapperForwardsDisableModelInvocation(t *testing.T) {
	src := "---\nname: shachar-skill-author\ndescription: Route authoring.\ndisable-model-invocation: true\n---\n\n# Router\n"
	got := renderMap(t, fixture(routerFixture(s(src))))
	router := got[".agents/skills/shachar-skill-author/SKILL.md"]
	if !strings.Contains(router, "description: \"Route authoring.\"\ndisable-model-invocation: true\n---\n") {
		t.Errorf("router wrapper does not forward disable-model-invocation:\n%s", router)
	}
	user, err := RenderUserSkills(fixture(routerFixture(s(src))))
	if err != nil || len(user) != 1 || !strings.Contains(string(user[0].Content), "disable-model-invocation: true\n---\n") {
		t.Fatalf("user wrapper does not forward disable-model-invocation: %+v, %v", user, err)
	}
}

func TestSkillWrapperOmitsMetadataWhenNotDisabled(t *testing.T) {
	src := "---\nname: shachar-skill-author\ndescription: Route authoring.\ndisable-model-invocation: false\n---\n\n# Router\n"
	got := renderMap(t, fixture(routerFixture(s(src))))
	want := "---\nname: \"shachar-skill-author\"\ndescription: \"Route authoring.\"\n---\n"
	if router := got[".agents/skills/shachar-skill-author/SKILL.md"]; !strings.HasPrefix(router, want) {
		t.Errorf("router wrapper frontmatter = %q, want prefix %q", router, want)
	}
}
