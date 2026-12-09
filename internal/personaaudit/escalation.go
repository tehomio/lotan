package personaaudit

import (
	"regexp"
	"strings"

	"github.com/tehomio/lotan/internal/personalint"
)

var (
	// escalateProtocolRE is an explicit "escalate: <persona>" protocol line.
	escalateProtocolRE = regexp.MustCompile(`\bescalate:[ \t]*([a-z0-9][a-z0-9-]*)`)
	// directionRE is a clause that sends work to another persona; the targets
	// follow as backticked names.
	directionRE = regexp.MustCompile(`(?i)\b(?:escalat(?:e|es|ed|ing|ion)\s+to|hand(?:s|ed|ing)?(?:\s+off|\s+those)?\s+to|rout(?:e|es|ed|ing)\s+to|belong(?:s)?\s+to|delegat(?:e|es|ed|ing)\s+to|defer(?:s|red|ring)?\s+to)\s+`)
	// targetItemRE is one backticked target; targetSepRE joins two.
	targetItemRE = regexp.MustCompile("^`([^`\n]+)`")
	targetSepRE  = regexp.MustCompile(`^\s*(?:,\s*(?:(?:or|and)\s+)?|(?:or|and)\s+)`)
	personaRE    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
)

// escalation checks escalation-target-valid: every persona named as an
// escalation, hand-off, routing or delegation target exists in the roster or
// is a configured non-persona target. Names with a path, dot, space or leading
// hyphen are not persona references and are ignored.
func (a *auditor) escalation(p personalint.Persona, scope string) {
	const standard = "escalation-target-valid"
	if len(p.Body) == 0 {
		return
	}
	roster := map[string]bool{}
	for _, r := range a.lint.Personas {
		if r.Owned {
			roster[r.Name] = true
		}
	}
	check := func(name string, line int) {
		if roster[name] || a.std.Escalation.NonPersona(name) {
			return
		}
		a.addRule(scope, standard, p.Path, line, "escalation-target-unknown",
			"names %q as an escalation target, but no such persona exists in the roster", name)
	}
	lines := bodyLines(p.Body, p.BodyOffset)
	// Protocol lines count wherever they are, fenced protocol blocks included.
	var all strings.Builder
	for i, l := range lines {
		if i > 0 {
			all.WriteByte('\n')
		}
		all.WriteString(l.text)
	}
	full := all.String()
	for _, m := range escalateProtocolRE.FindAllStringSubmatchIndex(full, -1) {
		check(full[m[2]:m[3]], lineAt(lines, full, m[0]))
	}
	// Directional clauses are judged in prose only.
	text := prose(lines)
	for _, m := range directionRE.FindAllStringIndex(text, -1) {
		pos := m[1]
		for {
			item := targetItemRE.FindStringSubmatchIndex(text[pos:])
			if item == nil {
				break
			}
			if name := text[pos+item[2] : pos+item[3]]; personaRE.MatchString(name) {
				check(name, lineAt(lines, text, pos+item[0]))
			}
			pos += item[1]
			sep := targetSepRE.FindStringIndex(text[pos:])
			if sep == nil {
				break
			}
			pos += sep[1]
		}
	}
}
