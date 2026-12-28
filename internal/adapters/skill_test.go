package adapters

import (
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/payload/archive"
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

// The user-scope Gemini plugin carries a wrapper for every core skill and
// workflow, each pointing at its absolute source.
// @spec-ref: openspec/changes/agy-full-orchestration/specs/lotan/payload/spec.md#User-scope Gemini plugin publishes all core skills and workflows
// @spec-ref: openspec/specs/lotan/cli/spec.md#User-scope `lotan install` publishes supervisor skills for `agy`
func TestRenderUserGeminiSkills(t *testing.T) {
	research := "---\nname: lotan-research\ndescription: Research \"things\".\n---\n\n# Research\n"
	build := "---\nname: lotan-build\ndescription: Build one bead.\n---\n\n# Build\n"
	deploy := "---\nname: lotan-supervisor-deploy\ndescription: Request deploys.\ndisable-model-invocation: true\n---\n\n# Deploy\n"
	files := map[string]*string{
		templateFiles["skills"]:                    s(tokenSkillTmpl),
		".lotan/skills/lotan-research.md":          s(research),
		".lotan/skills/lotan-research/evals/x.md":  s("# nested\n"),
		".lotan/skills/lotan-supervisor-deploy.md": s(deploy),
		".lotan/skills/lotan-skill-author.md":      s(routerSource),
		".lotan/skills/openspec-propose.md":        s("excluded"),
		".lotan/workflows/lotan-build.md":          s(build),
	}
	out, err := RenderUserGeminiSkills(fixture(files), "/u/core")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	var paths []string
	for _, e := range out {
		got[e.Path] = string(e.Content)
		paths = append(paths, e.Path)
	}
	var want []string
	for _, name := range []string{"lotan-build", "lotan-research", "lotan-skill-author", "lotan-supervisor-deploy", "s1", "w1"} {
		want = append(want, UserGeminiSkillWrapperPath(name))
	}
	if !slices.Equal(paths, want) {
		t.Fatalf("RenderUserGeminiSkills paths = %v, want %v", paths, want)
	}
	for name, wants := range map[string][]string{
		"lotan-build":             {`description: "Build one bead."`, "Read `/u/core/.lotan/workflows/lotan-build.md` now."},
		"lotan-research":          {`description: "Research \"things\"."`, "Read `/u/core/.lotan/skills/lotan-research.md` now."},
		"lotan-supervisor-deploy": {"disable-model-invocation: true\n---\n", "Read `/u/core/.lotan/skills/lotan-supervisor-deploy.md` now."},
		"lotan-skill-author":      {"lotan skill lint", "Read [`/u/core/.lotan/skills/lotan-skill-author.md`](/u/core/.lotan/skills/lotan-skill-author.md) now."},
		"w1":                      {`description: "Adapter for the canonical w1 workflow."`, "Read `/u/core/.lotan/workflows/w1.md` now."},
	} {
		body := got[UserGeminiSkillWrapperPath(name)]
		for _, w := range append(wants, `name: "`+name+`"`, GeneratedMarker) {
			if !strings.Contains(body, w) {
				t.Errorf("%s wrapper lacks %q:\n%s", name, w, body)
			}
		}
		if strings.Contains(body, "`.lotan/") || strings.Contains(body, "(.lotan/") {
			t.Errorf("%s wrapper leaks a repo-relative pointer:\n%s", name, body)
		}
		if name != "lotan-supervisor-deploy" && name != "lotan-skill-author" && strings.Contains(body, "disable-model-invocation") {
			t.Errorf("%s wrapper is unexpectedly hidden:\n%s", name, body)
		}
		if name != "lotan-skill-author" && strings.Contains(body, "lotan skill lint") {
			t.Errorf("%s wrapper unexpectedly carries the lint preamble:\n%s", name, body)
		}
	}

	empty, err := RenderUserGeminiSkills(fixture(map[string]*string{".lotan/skills/s1.md": nil, ".lotan/workflows/w1.md": nil}), "/u/core")
	if err != nil || len(empty) != 0 {
		t.Fatalf("RenderUserGeminiSkills without skill or workflow sources = %+v, %v; want nothing", empty, err)
	}

	bad := strings.Replace(research, "name: lotan-research", "name: other", 1)
	if _, err := RenderUserGeminiSkills(fixture(map[string]*string{
		templateFiles["skills"]:           s(tokenSkillTmpl),
		".lotan/skills/lotan-research.md": &bad,
	}), "/u/core"); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("RenderUserGeminiSkills with mismatched name: err = %v", err)
	}

	// A skill and a workflow of one name share a wrapper slot: refused, as Render refuses it.
	if _, err := RenderUserGeminiSkills(fixture(map[string]*string{".lotan/workflows/s1.md": s("x")}), "/u/core"); err == nil || !strings.Contains(err.Error(), "collision") {
		t.Fatalf("RenderUserGeminiSkills with a skill/workflow name collision: err = %v", err)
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
	i := slices.IndexFunc(out, func(e archive.Entry) bool { return e.Path == UserGeminiSkillWrapperPath(SessionHandoffSkill) })
	if i < 0 {
		t.Fatalf("RenderUserGeminiSkills = %+v, want the handoff wrapper", out)
	}
	body := string(out[i].Content)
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
