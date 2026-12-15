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
// persona lifecycle router and ContextAuthoringSkill the context lifecycle
// router: the three lifecycle skills that are passively advertised; the other
// UserScopeSkills set disable-model-invocation: true.
const (
	AuthoringSkill        = "shachar-skill-author"
	PersonaAuthoringSkill = "shachar-persona-author"
	ContextAuthoringSkill = "shachar-context-author"
)

// UserScopeSkills are the lifecycle skills the user scope also publishes as
// private Pi wrappers (UserSkillWrapperPath) and the repository wrappers that
// open with a lint-first preamble.
var UserScopeSkills = []string{
	AuthoringSkill,
	"shachar-skill-create",
	"shachar-skill-audit",
	"shachar-skill-test",
	"shachar-skill-eval",
	PersonaAuthoringSkill,
	"shachar-persona-create",
	"shachar-persona-audit",
	"shachar-persona-test",
	"shachar-persona-eval",
	ContextAuthoringSkill,
	"shachar-context-create",
	"shachar-context-audit",
	"shachar-context-test",
	"shachar-context-eval",
	"shachar-frontier-research-update",
}

// UserSkillWrapperPath is the scope-relative slot of the user-scope private
// wrapper for the named lifecycle skill. It lies outside every payload root,
// so it is owned only while it carries GeneratedMarker.
func UserSkillWrapperPath(name string) string {
	return ".shachar/pi-resources/skills/" + name + "/SKILL.md"
}

// UserSkillWrapperPattern is the output pattern of every user-scope private
// Pi skill wrapper; verify scans it for obsolete marker-bearing wrappers.
const UserSkillWrapperPattern = ".shachar/pi-resources/skills/{name}/SKILL.md"

// skillLintPreamble opens every UserScopeSkills wrapper.
const skillLintPreamble = "First run `shachar skill lint` on the path of this SKILL.md. On an error\n" +
	"finding, report it and repair the install instead of following the guidance.\n\n"

// skillTokens fills the skill template's description, metadata, preamble and
// pointer. A core source carrying skillmeta frontmatter advertises its own
// description and forwards disable-model-invocation: true into metadata; every
// other skill keeps the generic description and empty metadata. A UserScopeSkills
// wrapper also asks for a lint first and links its source relative to out;
// every other wrapper names its source in a plain code span.
func (r *renderer) skillTokens(mapping map[string]string, name, source, out string) error {
	src := source
	if src == "" {
		src = r.core + "/skills/" + name + ".md"
	}
	desc := "Adapter for the canonical " + name + " skill."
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
		if ok && slices.Contains(UserScopeSkills, name) {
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

// RenderUserSkills renders the user-scope private wrapper of every
// UserScopeSkills member whose source is in entries, at UserSkillWrapperPath,
// with the skill template and a link resolved against the user scope's
// core skills directory. It returns nothing when entries carry none of the sources.
func RenderUserSkills(entries []archive.Entry) ([]archive.Entry, error) {
	var names []string
	for _, name := range UserScopeSkills {
		src := func(core string) string { return core + "/skills/" + name + ".md" }
		if slices.ContainsFunc(entries, func(e archive.Entry) bool { return e.Path == src(legacyCore) || e.Path == src(lotanCore) }) {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return nil, nil
	}
	r, _, err := newRenderer(entries, nil)
	if err != nil {
		return nil, err
	}
	out := make([]archive.Entry, 0, len(names))
	for _, name := range names {
		path := UserSkillWrapperPath(name)
		content, err := r.renderOne("skills", name, "", path)
		if err != nil {
			return nil, err
		}
		out = append(out, archive.Entry{Path: path, Content: []byte(content)})
	}
	return out, nil
}
