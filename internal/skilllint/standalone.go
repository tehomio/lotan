package skilllint

import (
	"errors"
	"regexp"

	"github.com/tehomio/lotan/internal/skillmeta"
)

const skillFile = "SKILL.md"

// nameRE is the Agent Skills name grammar: lowercase words joined by single
// hyphens.
var nameRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// checkHeader validates a parsed header against the expected name and
// records its description cost. It returns false when the header is unusable.
func (t *tree) checkHeader(rel, wantName string, data []byte) (skillmeta.Header, []byte, bool) {
	h, body, err := skillmeta.Parse(data)
	switch {
	case errors.Is(err, skillmeta.ErrNoFrontmatter):
		t.report.add(SeverityError, rel, 1, "frontmatter-missing", "no YAML frontmatter with name and description")
		return h, data, false
	case err != nil:
		t.report.add(SeverityError, rel, 1, "frontmatter-invalid", "%v", err)
		return h, nil, false
	}
	if h.Name != wantName {
		t.report.add(SeverityError, rel, 1, "name-mismatch", "name %q does not match directory %q", h.Name, wantName)
	}
	if !nameRE.MatchString(h.Name) || len(h.Name) > 64 {
		t.report.add(SeverityError, rel, 1, "name-invalid", "name %q must be 1-64 lowercase letters, digits and single hyphens", h.Name)
	}
	cost := newCost(wantName, h.Description)
	if cost.Chars > maxDescriptionChars {
		t.report.add(SeverityError, rel, 1, "description-too-long", "description is %d characters; the limit is %d", cost.Chars, maxDescriptionChars)
	}
	t.report.Costs = append(t.report.Costs, cost)
	return h, body, true
}

// lintStandalone checks the package rooted at t: SKILL.md's frontmatter and
// body, its links (confined to the package) and its references/ files.
func (t *tree) lintStandalone(name string) {
	data, ok := t.readFinding(skillFile, "skill-missing")
	if !ok {
		return
	}
	h, body, ok := t.checkHeader(skillFile, name, data)
	if body == nil {
		return
	}
	d := newDoc(skillFile, data, body)
	t.report.Skills = append(t.report.Skills, Skill{
		Name: name, Path: skillFile, Header: h, HasHeader: ok,
		Body: body, BodyOffset: d.offset, Doc: d.md, Size: len(data), Package: ".",
	})
	t.checkLength(d)
	targets := t.lintMarkdown(d)
	t.checkResources(skillFile, targets, resourceDirs(""))
}
