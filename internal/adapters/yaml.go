package adapters

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

var tokenRe = regexp.MustCompile(`\{\{(\w+)\}\}`)

func (r *renderer) renderOne(kind, name, source, out string) (string, error) {
	mapping := map[string]string{"name": name, "metadata": ""}
	if kind == "skills" || kind == "workflows" {
		if err := r.skillTokens(mapping, kind, name, source, out); err != nil {
			return "", err
		}
	}
	if kind == "personas" {
		d, err := yamlQuote(r.descs[name])
		if err != nil {
			return "", err
		}
		mapping["description"] = d
		b := r.bindings[name]
		var sb strings.Builder
		writeScalar := func(k, v string) error {
			q, err := yamlQuote(v)
			if err == nil {
				sb.WriteString(k + ": " + q + "\n")
			}
			return err
		}
		if err := writeScalar("model", b.route); err != nil {
			return "", err
		}
		if err := writeScalar("thinking", b.effort); err != nil {
			return "", err
		}
		for _, k := range b.keys {
			v := b.vals[k].(string)
			if k == "tools" && !r.miroEnabled && hasMiroMCPSelector(v) {
				continue
			}
			if err := writeScalar(k, v); err != nil {
				return "", err
			}
		}
		mapping["metadata"] = sb.String()
	}
	tmpl := r.tmpls[kind]
	if source != "" {
		tmpl = strings.ReplaceAll(tmpl, lotanCore+"/"+kind+"/{{name}}.md", source)
	}
	return renderTemplate(tmpl, mapping)
}

// hasMiroMCPSelector reports whether a comma-separated Pi tools allowlist
// selects any direct Miro MCP tool (mcp:miro or mcp:miro/<tool>). Such entries
// turn Pi's tools field into a strict allowlist that fails child launch when
// the Miro server is absent or disconnected, so they are emitted only when the
// resolved lifecycle enables [architecture.miro].
func hasMiroMCPSelector(tools string) bool {
	for _, entry := range strings.Split(tools, ",") {
		t := strings.TrimSpace(entry)
		if t == "mcp:miro" || strings.HasPrefix(t, "mcp:miro/") {
			return true
		}
	}
	return false
}

// renderTemplate fills {{token}} placeholders in a single pass; substituted
// text is never rescanned, and unknown tokens in the template are an error.
func renderTemplate(tmpl string, mapping map[string]string) (string, error) {
	seen := map[string]bool{}
	var leftover []string
	for _, m := range tokenRe.FindAllStringSubmatch(tmpl, -1) {
		if _, ok := mapping[m[1]]; !ok && !seen[m[1]] {
			seen[m[1]] = true
			leftover = append(leftover, m[1])
		}
	}
	if len(leftover) > 0 {
		sort.Strings(leftover)
		return "", fmt.Errorf("adapters: unfilled template token(s): %v", leftover)
	}
	return tokenRe.ReplaceAllStringFunc(tmpl, func(tok string) string {
		return mapping[tokenRe.FindStringSubmatch(tok)[1]]
	}), nil
}

// yamlPrintable are YAML 1.1's c-printable ranges (besides tab, LF, CR and NEL, listed in yamlCPrintable).
var yamlPrintable = [...][2]rune{{0x20, 0x7E}, {0xA0, 0xD7FF}, {0xE000, 0xFFFD}, {0x10000, 0x10FFFF}}

// yamlCPrintable is YAML 1.1's c-printable production.
func yamlCPrintable(c rune) bool {
	if c == 0x9 || c == 0xA || c == 0xD || c == 0x85 {
		return true
	}
	for _, r := range yamlPrintable {
		if c >= r[0] && c <= r[1] {
			return true
		}
	}
	return false
}

var yamlEscaper = strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n", "\r", "\\r", "\t", "\\t")

// yamlQuote renders s as a YAML double-quoted scalar.
func yamlQuote(s string) (string, error) {
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("adapters: value is not valid UTF-8: %q", s)
	}
	var sb strings.Builder
	sb.WriteByte('"')
	for _, c := range yamlEscaper.Replace(s) {
		switch {
		// NEL (U+0085), LINE SEPARATOR (U+2028) and PARAGRAPH SEPARATOR
		// (U+2029) are c-printable, but a YAML parser treats them as line
		// breaks and folds them (with adjacent whitespace) instead of
		// preserving them, so they are escaped despite being printable, as
		// in renderer.py's _YAML_LINE_BREAKS.
		case yamlCPrintable(c) && c != 0x85 && c != 0x2028 && c != 0x2029:
			sb.WriteRune(c)
		case c <= 0xFF:
			fmt.Fprintf(&sb, "\\x%02x", c)
		case c <= 0xFFFF:
			fmt.Fprintf(&sb, "\\u%04x", c)
		default:
			fmt.Fprintf(&sb, "\\U%08x", c)
		}
	}
	sb.WriteByte('"')
	return sb.String(), nil
}
