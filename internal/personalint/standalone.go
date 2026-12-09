package personalint

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

// lintStandalone lints one standalone persona: the PERSONA.md of the directory
// path, or the Markdown file path. Its optional YAML frontmatter may carry
// name, description, role and excludeTools; links are confined to the
// persona's directory.
func lintStandalone(path string, isDir bool) (Report, error) {
	report := Report{Kind: "standalone"}
	var dir, file, name, companion string
	if isDir {
		dir, file, name, companion = path, personaFile, filepath.Base(path), "."
	} else {
		dir, file = filepath.Dir(path), filepath.Base(path)
		name = strings.TrimSuffix(file, ".md")
	}
	report.Root = dir
	t, err := openTree(dir, &report)
	if err != nil {
		return Report{}, fmt.Errorf("persona lint: %w", err)
	}
	defer t.close()
	t.lintStandalonePersona(name, file, companion)
	report.sort()
	return report, nil
}

func (t *tree) lintStandalonePersona(name, file, companion string) {
	data, ok := t.readFinding(file, "persona-missing")
	if !ok {
		return
	}
	p := Persona{Name: name, Origin: OriginStandalone, Target: true, Path: file, DescriptionPath: file, Companion: companion, Size: len(data)}
	checkName(t.report, file, name)
	fm, body, err := parseFrontmatter(data)
	switch {
	case err == nil:
		if fm.Name != "" && fm.Name != name {
			t.report.add(SeverityError, file, 1, "name-mismatch", "name %q does not match %q", fm.Name, name)
		}
		switch fm.Role {
		case "", "author", "review":
			p.Role = fm.Role
		default:
			t.report.add(SeverityError, file, 1, "role-invalid", "role %q must be author or review", fm.Role)
		}
		p.Description, p.HasDescription = fm.Description, strings.TrimSpace(fm.Description) != ""
		p.ExcludeTools, p.HasExcludeTools = fm.ExcludeTools, fm.HasExcludeTools
		if fm.HasTools {
			p.Tools, p.HasTools = strings.Join(fm.Tools, ", "), true
		}
	case errors.Is(err, errNoFrontmatter):
	default:
		t.report.add(SeverityError, file, 1, "frontmatter-invalid", "%v", err)
		return
	}
	if p.HasDescription {
		t.checkDescription(name, file, p.Description)
	}
	d := newDoc(file, data, body)
	p.Body, p.BodyOffset, p.Doc = body, d.offset, d.md
	t.lintDoc(d)
	t.report.Personas = append(t.report.Personas, p)
}
