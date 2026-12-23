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
	AuthoringSkill        = "lotan-skill-author"
	PersonaAuthoringSkill = "lotan-persona-author"
	ContextAuthoringSkill = "lotan-context-author"
)

// SessionHandoffSkill is the passively advertised session handoff skill. It is
// user-scope only: see UserOnlySkills.
const SessionHandoffSkill = "lotan-session-handoff"

// UserOnlySkills are the skills that exist only in the user scope. Repository
// and stealth installs carry none of their sources and render no repository
// wrappers for them; the user scope publishes the source, the private Pi
// wrapper (when listed in UserScopeSkills) and the Gemini plugin wrapper.
var UserOnlySkills = []string{SessionHandoffSkill}

// IsUserOnlySkill reports whether name is one of UserOnlySkills.
func IsUserOnlySkill(name string) bool {
	return slices.Contains(UserOnlySkills, name)
}

// IsUserOnlySkillPath reports whether the scope-relative "/"-separated path p
// is a UserOnlySkills source: the flat .lotan/skills/<name>.md file, the exact
// .lotan/skills/<name> directory or anything beneath it.
func IsUserOnlySkillPath(p string) bool {
	rest, ok := strings.CutPrefix(p, lotanCore+"/skills/")
	if !ok {
		return false
	}
	name, _, nested := strings.Cut(rest, "/")
	if !nested {
		name = strings.TrimSuffix(name, ".md")
	}
	return IsUserOnlySkill(name)
}

// UserScopeSkills are the lifecycle skills the user scope also publishes as
// private Pi wrappers (UserSkillWrapperPath) and the repository wrappers that
// open with a lint-first preamble.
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
	"lotan-frontier-research-update",
	SessionHandoffSkill,
}

// UserSkillWrapperPath is the scope-relative slot of the user-scope private
// wrapper for the named lifecycle skill. It lies outside every payload root,
// so it is owned only while it carries GeneratedMarker.
func UserSkillWrapperPath(name string) string {
	return ".lotan/pi-resources/skills/" + name + "/SKILL.md"
}

// UserGeminiSkillWrapperPath is the payload-relative slot of the user-scope
// Gemini/Antigravity plugin wrapper for the named supervisor or user-only skill. Because it
// lies under the ".lotan/harness/gemini/" harness prefix, user-scope install
// places it at ~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md.
func UserGeminiSkillWrapperPath(name string) string {
	return ".lotan/harness/gemini/plugins/lotan/skills/" + name + "/SKILL.md"
}

// UserSkillWrapperPattern is the output pattern of every user-scope private
// Pi skill wrapper; verify scans it for obsolete marker-bearing wrappers.
const UserSkillWrapperPattern = ".lotan/pi-resources/skills/{name}/SKILL.md"

// skillLintPreamble opens every UserScopeSkills wrapper except those of
// UserOnlySkills, which any harness may run without a Lotan install.
const skillLintPreamble = "First run `lotan skill lint` on the path of this SKILL.md. On an error\n" +
	"finding, report it and repair the install instead of following the guidance.\n\n"

// skillTokens fills the skill or workflow template's description, metadata,
// preamble and pointer; kind is "skills" or "workflows". A core source carrying
// skillmeta frontmatter advertises its own description and forwards
// disable-model-invocation: true into metadata; every other source keeps the
// generic description and empty metadata. A UserScopeSkills wrapper also asks
// for a lint first (a UserOnlySkills wrapper does not) and links its source
// relative to out; every other wrapper names its source in a plain code span.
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
			if !IsUserOnlySkill(name) {
				mapping["preamble"] = skillLintPreamble
			}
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
		src := lotanCore + "/skills/" + name + ".md"
		if slices.ContainsFunc(entries, func(e archive.Entry) bool { return e.Path == src }) {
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

// RenderUserGeminiSkills renders the user-scope Gemini/Antigravity plugin
// wrapper for every supervisor skill (.lotan/skills/lotan-supervisor.md and
// .lotan/skills/lotan-supervisor-*.md, flat files only) and every
// UserOnlySkills member present in entries, at UserGeminiSkillWrapperPath,
// sorted by path. Each wrapper uses the skill template with an explicit
// `~/.lotan/skills/<name>.md` pointer so agy resolves the user-scope file from
// cwd = ~. It returns nothing when entries carry none of those sources.
func RenderUserGeminiSkills(entries []archive.Entry) ([]archive.Entry, error) {
	const prefix = lotanCore + "/skills/"
	var names []string
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Path, prefix)
		if !ok || strings.Contains(rest, "/") || !strings.HasSuffix(rest, ".md") {
			continue
		}
		name := strings.TrimSuffix(rest, ".md")
		if name != "lotan-supervisor" && !strings.HasPrefix(name, "lotan-supervisor-") && !IsUserOnlySkill(name) {
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return nil, nil
	}
	slices.Sort(names)
	r, _, err := newRenderer(entries, nil)
	if err != nil {
		return nil, err
	}
	out := make([]archive.Entry, 0, len(names))
	for _, name := range names {
		dest := UserGeminiSkillWrapperPath(name)
		mapping := map[string]string{"name": name, "metadata": ""}
		if err := r.skillTokens(mapping, "skills", name, "", dest); err != nil {
			return nil, err
		}
		mapping["pointer"] = "`~/.lotan/skills/" + name + ".md`"
		content, err := renderTemplate(r.tmpls["skills"], mapping)
		if err != nil {
			return nil, err
		}
		out = append(out, archive.Entry{Path: dest, Content: []byte(content)})
	}
	slices.SortFunc(out, func(a, b archive.Entry) int { return strings.Compare(a.Path, b.Path) })
	return out, nil
}
