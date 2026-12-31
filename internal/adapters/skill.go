package adapters

import (
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/payload/archive"
	"github.com/tehomio/lotan/internal/skillmeta"
)

// AuthoringSkill is the skill lifecycle router, PersonaAuthoringSkill the
// persona lifecycle router, ContextAuthoringSkill the context lifecycle
// router and SpecAuthoringSkill the OpenSpec lifecycle router: the four
// lifecycle skills that are passively advertised; the other UserScopeSkills
// set disable-model-invocation: true.
const (
	AuthoringSkill        = "lotan-skill-author"
	PersonaAuthoringSkill = "lotan-persona-author"
	ContextAuthoringSkill = "lotan-context-author"
	SpecAuthoringSkill    = "lotan-spec-author"
)

// SessionHandoffSkill is the passively advertised session handoff skill. Like
// every core skill it renders into each rendered root and, in the user scope,
// into the Gemini/Antigravity plugin (RenderUserGeminiSkills), so an
// interactive agy session reaches it from any directory.
const SessionHandoffSkill = "lotan-session-handoff"

// UserScopeSkills are the lifecycle skills whose wrappers (in a repository and
// in both rendered roots) open with a lint-first preamble.
var UserScopeSkills = []string{
	AuthoringSkill,
	"lotan-skill-create",
	"lotan-skill-audit",
	"lotan-skill-test",
	"lotan-skill-eval",
	PersonaAuthoringSkill,
	"lotan-persona-create",
	"lotan-persona-audit",
	"lotan-persona-test",
	"lotan-persona-eval",
	ContextAuthoringSkill,
	"lotan-context-create",
	"lotan-context-audit",
	"lotan-context-test",
	"lotan-context-eval",
	SpecAuthoringSkill,
	"lotan-spec-create",
	"lotan-spec-audit",
	"lotan-spec-enforce",
	"lotan-frontier-research-update",
}

// UserGeminiSkillWrapperPath is the payload-relative slot of the user-scope
// Gemini/Antigravity plugin wrapper for the named core skill or workflow.
// Because it lies under the ".lotan/harness/gemini/" harness prefix, user-scope install
// places it at ~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md.
func UserGeminiSkillWrapperPath(name string) string {
	return ".lotan/harness/gemini/plugins/lotan/skills/" + name + "/SKILL.md"
}

// skillLintPreamble opens every UserScopeSkills wrapper.
const skillLintPreamble = "First run `lotan skill lint` on the path of this SKILL.md. On an error\n" +
	"finding, report it and repair the install instead of following the guidance.\n\n"

// skillTokens fills the skill or workflow template's description, metadata,
// preamble and pointer; kind is "skills" or "workflows". A core source carrying
// skillmeta frontmatter advertises its own description and forwards
// disable-model-invocation: true into metadata; every other source keeps the
// generic description and empty metadata. A UserScopeSkills wrapper also asks
// for a lint first and links its source relative to out; every other wrapper
// names its source in a plain code span.
func (r *renderer) skillTokens(mapping map[string]string, kind, name, source, out string) error {
	src := source
	if src == "" {
		src = lotanCore + "/" + kind + "/" + name + ".md"
	}
	desc := "Adapter for the canonical " + name + " " + strings.TrimSuffix(kind, "s") + "."
	mapping["preamble"] = ""
	mapping["pointer"] = "`" + src + "`"
	if source == "" {
		h, ok, err := sourceHeader(name, r.byPath[src])
		if err != nil {
			return err
		}
		if ok {
			desc = h.Description
			if h.DisableModelInvocation {
				mapping["metadata"] = "disable-model-invocation: true\n"
			}
		}
		if ok && kind == "skills" && slices.Contains(UserScopeSkills, name) {
			mapping["preamble"] = skillLintPreamble
			mapping["pointer"] = "[`" + src + "`](" + relLink(out, src) + ")"
		}
	}
	quoted, err := yamlQuote(desc)
	if err != nil {
		return err
	}
	mapping["description"] = quoted
	return nil
}

// sourceHeader returns the frontmatter a skill source declares in its own
// header. A source without frontmatter has none; malformed frontmatter, a name
// other than the source's stem or an empty description is an error.
func sourceHeader(name string, data []byte) (skillmeta.Header, bool, error) {
	h, _, err := skillmeta.Parse(data)
	switch {
	case errors.Is(err, skillmeta.ErrNoFrontmatter):
		return skillmeta.Header{}, false, nil
	case err != nil:
		return skillmeta.Header{}, false, fmt.Errorf("adapters: skill %s: %w", name, err)
	case h.Name != name:
		return skillmeta.Header{}, false, fmt.Errorf("adapters: skill %s: frontmatter name %q does not match", name, h.Name)
	case strings.TrimSpace(h.Description) == "":
		return skillmeta.Header{}, false, fmt.Errorf("adapters: skill %s: frontmatter description is empty", name)
	}
	return h, true, nil
}

// relLink is the relative link from the file at from to the file at to, both
// clean "/"-separated scope-relative paths.
func relLink(from, to string) string {
	a := strings.Split(path.Dir(from), "/")
	b := strings.Split(to, "/")
	i := 0
	for i < len(a) && i < len(b)-1 && a[i] == b[i] {
		i++
	}
	return strings.Repeat("../", len(a)-i) + strings.Join(b[i:], "/")
}

// RenderUserGeminiSkills renders the user-scope Gemini/Antigravity plugin
// wrapper for every core skill (.lotan/skills/<name>.md) and workflow
// (.lotan/workflows/<name>.md) present in entries, flat non-excluded files
// discovered exactly as the adapter renderer discovers them, at
// UserGeminiSkillWrapperPath, sorted by path. Each wrapper uses the skill
// template with the source's own description, forwarded
// disable-model-invocation: true and, for a UserScopeSkills skill, the
// lint-first preamble, and points at the absolute
// `<coreRoot>/.lotan/{skills,workflows}/<name>.md` source (a UserScopeSkills
// wrapper as a Markdown link, as in the user render), so agy resolves the user
// core from any cwd; a blank coreRoot names the default user core root,
// `~/.lotan/user-assets`. A skill and a workflow of the same name collide on one
// wrapper slot and are refused, as Render refuses them. It returns nothing when
// entries carry no skill or workflow source.
func RenderUserGeminiSkills(entries []archive.Entry, coreRoot string) ([]archive.Entry, error) {
	coreRoot = strings.TrimRight(coreRoot, "/")
	if coreRoot == "" {
		coreRoot = "~/.lotan/user-assets"
	}
	type source struct{ kind, name string }
	var sources []source
	owners := map[string]string{}
	for _, kind := range []string{"skills", "workflows"} {
		names, err := discover(entries, kind)
		if err != nil {
			return nil, err
		}
		for _, name := range names {
			dest := UserGeminiSkillWrapperPath(name)
			owner := kind + ":" + name
			if prev, dup := owners[dest]; dup {
				return nil, fmt.Errorf("adapters: adapter output collision at %s: %s and %s", dest, prev, owner)
			}
			owners[dest] = owner
			sources = append(sources, source{kind, name})
		}
	}
	if len(sources) == 0 {
		return nil, nil
	}
	r, _, err := newRenderer(entries, nil)
	if err != nil {
		return nil, err
	}
	out := make([]archive.Entry, 0, len(sources))
	for _, src := range sources {
		dest := UserGeminiSkillWrapperPath(src.name)
		mapping := map[string]string{"name": src.name, "metadata": ""}
		if err := r.skillTokens(mapping, src.kind, src.name, "", dest); err != nil {
			return nil, err
		}
		abs := coreRoot + "/" + lotanCore + "/" + src.kind + "/" + src.name + ".md"
		mapping["pointer"] = "`" + abs + "`"
		if mapping["preamble"] != "" {
			mapping["pointer"] = "[`" + abs + "`](" + abs + ")"
		}
		content, err := renderTemplate(r.tmpls["skills"], mapping)
		if err != nil {
			return nil, err
		}
		out = append(out, archive.Entry{Path: dest, Content: []byte(content)})
	}
	slices.SortFunc(out, func(a, b archive.Entry) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}
