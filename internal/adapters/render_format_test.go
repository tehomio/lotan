package adapters

import (
	"strings"
	"testing"
)

func TestYamlQuoteVectors(t *testing.T) {
	cases := map[string]string{
		`"`: `\"`, `\`: `\\`, "\n": `\n`, "\r": `\r`, "\t": `\t`,
		"\u0007": `\x07`, "\u007f": `\x7f`, "\u0080": `\x80`, "\u0085": `\x85`,
		"\u2028": `\u2028`, "\u2029": `\u2029`, "\ufffe": `\ufffe`,
		"\u00a0": "\u00a0", "\ud7ff": "\ud7ff", "\ufeff": "\ufeff", "\U0001F600": "\U0001F600",
		"\U0010FFFF": "\U0010FFFF", "a/b": "a/b",
		"\u009f": `\x9f`, " ": " ", "~": "~", "\ufffd": "\ufffd", "\U00010000": "\U00010000",
	}
	for in, want := range cases {
		got, err := yamlQuote(in)
		if err != nil || got != `"`+want+`"` {
			t.Errorf("yamlQuote(%q) = %q, %v; want %q", in, got, err, `"`+want+`"`)
		}
	}
	if _, err := yamlQuote("\xff"); err == nil {
		t.Error("invalid UTF-8 accepted")
	}
	// Through Render: description escapes land in the persona file.
	toml := strings.Replace(baseTOML, `alpha = "desc"`, `alpha = "q\"\\ \u0007 \u2028 \u2014"`, 1)
	got := renderMap(t, fixture(map[string]*string{ConfigPath: &toml}))[".agents/agents/alpha.md"]
	if !strings.Contains(got, `description: "q\"\\ \x07 \u2028 —"`) {
		t.Errorf("render = %q", got)
	}
}

func TestSinglePassAndTokens(t *testing.T) {
	toml := strings.Replace(baseTOML, `alpha = "desc"`, `alpha = "see {{metadata}} and {{name}}"`, 1)
	got := renderMap(t, fixture(map[string]*string{ConfigPath: &toml}))[".agents/agents/alpha.md"]
	if !strings.Contains(got, `description: "see {{metadata}} and {{name}}"`) {
		t.Errorf("description rescanned: %q", got)
	}
	if !strings.Contains(got, "model: \"p/cheap-model\"\nthinking: \"low\"\n---") {
		t.Errorf("metadata missing: %q", got)
	}
	for name, c := range map[string]struct {
		over map[string]*string
		want string
	}{
		"typo":         {map[string]*string{templateFiles["skills"]: s("{{nmae}}")}, "token(s): [nmae]"},
		"multi sorted": {map[string]*string{templateFiles["skills"]: s("{{zz}} {{name}} {{aa}} {{zz}}")}, "unfilled template token(s): [aa zz]"},
	} {
		_, err := Render(fixture(c.over))
		if err == nil {
			t.Errorf("%s: no error", name)
		} else if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err %v lacks %q", name, err, c.want)
		}
	}
	// The leftover check scans the template, not the output: an unknown
	// token inside a substituted description renders literally.
	toml = strings.Replace(baseTOML, `alpha = "desc"`, `alpha = "has {{zzz}} inside"`, 1)
	got = renderMap(t, fixture(map[string]*string{ConfigPath: &toml}))[".agents/agents/alpha.md"]
	if !strings.Contains(got, `description: "has {{zzz}} inside"`) {
		t.Errorf("unknown token in description not literal: %q", got)
	}
	// Template tokens are ASCII \w only: {{é}} is left verbatim, no error.
	m := renderMap(t, fixture(map[string]*string{templateFiles["skills"]: s("{{é}} {{name}}")}))
	if m[".agents/skills/s1/SKILL.md"] != "{{é}} s1" {
		t.Errorf("non-ASCII token = %q", m[".agents/skills/s1/SKILL.md"])
	}
}

func TestMetadataOrder(t *testing.T) {
	prefix := strings.SplitN(baseTOML, "[persona.pi.alpha]", 2)[0]
	const metadata = "zeta = \"first\"\nalpha = \"second\"\n"
	const want = "description: \"desc\"\nmodel: \"p/cheap-model\"\nthinking: \"low\"\nzeta: \"first\"\nalpha: \"second\"\n---"
	for name, cfg := range map[string]string{
		"without binding keys": prefix + "[persona.pi.alpha]\n" + metadata,
		"interleaved keys":     prefix + "[persona.pi.alpha]\neffort = true\nzeta = \"first\"\nmodel = 99\nalpha = \"second\"\n",
		"inline table":         prefix + "[persona.pi]\nalpha = { zeta = \"first\", model = \"ignored\", alpha = \"second\", effort = \"ignored\" }\n",
		"dotted keys":          "persona.pi.alpha.zeta = \"first\"\npersona.pi.alpha.effort = \"ignored\"\npersona.pi.alpha.alpha = \"second\"\n" + prefix,
	} {
		t.Run(name, func(t *testing.T) {
			got := renderMap(t, fixture(map[string]*string{ConfigPath: &cfg}))[".agents/agents/alpha.md"]
			if !strings.Contains(got, want) {
				t.Errorf("frontmatter order wrong: %q", got)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/tiers/spec.md#Rendered persona adapters carry the default provider binding
// @spec-drift-reviewed: lotan-k61h
func TestPersonaTableWithoutManifestBindingRendersIdentically(t *testing.T) {
	cfg := strings.SplitN(baseTOML, "effort =", 2)[0]
	want := renderMap(t, fixture(nil))[".agents/agents/alpha.md"]
	got := renderMap(t, fixture(map[string]*string{ConfigPath: &cfg}))[".agents/agents/alpha.md"]
	if got != want {
		t.Errorf("empty persona table renders %q; want %q", got, want)
	}
}

func TestCRLFInputsNormalised(t *testing.T) {
	render := func(over map[string]*string) map[string]string {
		return renderMap(t, fixture(over))
	}
	persona := func(toml string) string {
		return render(map[string]*string{ConfigPath: &toml})[".agents/agents/alpha.md"]
	}
	for name, desc := range map[string]string{
		"basic":   `alpha = """line1` + "\r\n" + `line2"""`,
		"literal": `alpha = '''line1` + "\r\n" + `line2'''`,
	} {
		got := persona(strings.Replace(baseTOML, `alpha = "desc"`, desc, 1))
		if !strings.Contains(got, `description: "line1\nline2"`) || strings.Contains(got, `\r`) {
			t.Errorf("%s: persona = %q", name, got)
		}
	}
	crlfTOML := strings.ReplaceAll(baseTOML, "\n", "\r\n")
	if got, want := persona(crlfTOML), persona(baseTOML); got != want {
		t.Errorf("CRLF config differs: %q vs %q", got, want)
	}
	const skill = ".agents/skills/s1/SKILL.md"
	want := render(nil)[skill]
	for name, nl := range map[string]string{"crlf": "\r\n", "cr": "\r"} {
		tmpl := strings.ReplaceAll(skillTmpl, "\n", nl)
		got := render(map[string]*string{templateFiles["skills"]: &tmpl})[skill]
		if got != want {
			t.Errorf("%s template: %q, want %q", name, got, want)
		}
	}
	for name, repl := range map[string]string{
		"lone CR":          "alpha = \"\"\"x\ry\"\"\"",
		"CR CR LF basic":   "alpha = \"\"\"x\r\r\ny\"\"\"",
		"CR CR LF literal": "alpha = '''x\r\r\ny'''",
		"CR CR LF comment": "# c\r\r\nalpha = \"desc\"",
	} {
		bad := strings.Replace(baseTOML, `alpha = "desc"`, repl, 1)
		_, err := Render(fixture(map[string]*string{ConfigPath: &bad}))
		if err == nil || !strings.HasPrefix(err.Error(), "adapters: ") || !strings.Contains(err.Error(), "control characters") {
			t.Errorf("%s in config: err = %v", name, err)
		}
	}
}
