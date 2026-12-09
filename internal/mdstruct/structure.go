package mdstruct

import (
	"fmt"
	"slices"
	"strings"
)

// Structure finding codes.
const (
	CodeMalformedTag      = "structure-malformed-tag"
	CodeUndeclaredSection = "structure-undeclared-section"
	CodeDuplicateSection  = "structure-duplicate-section"
	CodeMissingSection    = "structure-missing-section"
	CodeEmptySection      = "structure-empty-section"
	CodeSectionOrder      = "structure-section-order"
)

// StructureSchema declares the XML section tags a body may carry.
type StructureSchema struct {
	// Required sections must appear.
	Required []string
	// CanonicalOrder lists every declared section (required and optional)
	// in the order they must appear.
	CanonicalOrder []string
	// AllowUndeclared accepts a standalone opening tag that is not declared.
	AllowUndeclared bool
	// RequireNonEmpty reports a section with only whitespace inside.
	RequireNonEmpty bool
}

// Declared reports whether name is a declared section.
func (s StructureSchema) Declared(name string) bool {
	return slices.Contains(s.CanonicalOrder, name)
}

// StructureFinding is one structure problem. Line is 1-based within the
// parsed body, 0 when it applies to the body as a whole.
type StructureFinding struct {
	Code    string
	Line    int
	Message string
}

// section is one correctly delimited section: its opening and closing tags.
type section struct {
	name        string
	open, close Tag
}

// ValidateStructure checks doc's XML section tags (body is the Markdown doc
// was parsed from) against schema. Only a standalone tag (the whole of a
// single-line HTML block, so blank-line separated from its neighbours)
// delimits a section; CommonMark would otherwise swallow the Markdown after a
// tight "<workflow>" into an HTML block, hiding its links and headings from
// every other check. Tags in code fences, indented code and code spans are
// not tags at all (Parse never reports them).
func ValidateStructure(doc Document, body []byte, schema StructureSchema) []StructureFinding {
	var out []StructureFinding
	report := func(code string, line int, format string, args ...any) {
		out = append(out, StructureFinding{Code: code, Line: line, Message: fmt.Sprintf(format, args...)})
	}

	var (
		sections []section
		open     *Tag
		seen     = map[string]bool{}
		// broken holds names whose opening tag was reported malformed, so a
		// standalone closing tag that follows is not reported a second time.
		broken = map[string]bool{}
	)
	closeOpen := func(why string) {
		if open != nil {
			report(CodeMalformedTag, open.Line, "<%s> %s", open.Name, why)
			open = nil
		}
	}
	for _, tag := range doc.Tags {
		declared := schema.Declared(tag.Name)
		switch {
		case declared && !tag.Standalone:
			seen[tag.Name] = true
			broken[tag.Name] = !tag.Closing
			report(CodeMalformedTag, tag.Line,
				"<%s%s> is not alone on its line; put the tag on its own line with a blank line before and after, or quote it in code",
				map[bool]string{true: "/", false: ""}[tag.Closing], tag.Name)
		case !declared && tag.Standalone && !tag.Closing && !schema.AllowUndeclared:
			report(CodeUndeclaredSection, tag.Line, "<%s> is not a declared section (%s)",
				tag.Name, strings.Join(schema.CanonicalOrder, ", "))
		case !declared:
		case !tag.Closing:
			if seen[tag.Name] {
				report(CodeDuplicateSection, tag.Line, "<%s> appears more than once", tag.Name)
			}
			seen[tag.Name] = true
			closeOpen("is never closed before the next section starts")
			t := tag
			open = &t
		case open == nil && broken[tag.Name]:
			broken[tag.Name] = false
		case open == nil:
			report(CodeMalformedTag, tag.Line, "</%s> closes nothing", tag.Name)
		case open.Name != tag.Name:
			report(CodeMalformedTag, tag.Line, "</%s> closes <%s>", tag.Name, open.Name)
			open = nil
		default:
			sections = append(sections, section{tag.Name, *open, tag})
			open = nil
		}
	}
	closeOpen("is never closed")

	for _, name := range schema.Required {
		if !seen[name] {
			report(CodeMissingSection, 0, "required section <%s> is missing", name)
		}
	}
	if schema.RequireNonEmpty {
		for _, sec := range sections {
			if strings.TrimSpace(string(body[sec.open.End:sec.close.Start])) == "" {
				report(CodeEmptySection, sec.open.Line, "<%s> is empty", sec.name)
			}
		}
	}
	highest, highestName := -1, ""
	for _, sec := range sections {
		i := slices.Index(schema.CanonicalOrder, sec.name)
		if i < highest {
			report(CodeSectionOrder, sec.open.Line, "<%s> must come before <%s> (order: %s)",
				sec.name, highestName, strings.Join(schema.CanonicalOrder, ", "))
			continue
		}
		highest, highestName = i, sec.name
	}
	return out
}
