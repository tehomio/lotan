// Package skilllint statically checks Agent Skills packages and the owned
// Shachar skill/workflow corpus. It reads files only (bounded, confined to the
// target root through os.Root, so a symlink cannot lead a read outside it),
// never executes anything and never touches the network. Lint resolves an
// explicit target path; the result is a Report of error and warning findings
// plus the advertised description cost of every skill it saw.
package skilllint

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/mdstruct"
	"github.com/tehomio/lotan/internal/skillmeta"
)

// Schema is the schema identifier of Report.JSON.
const Schema = "shachar.skill.lint/v1"

// Severity grades a finding. Only SeverityError fails a lint.
type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Finding is one problem at a path (slash-separated, relative to the target
// root) and line (0 when no line applies).
type Finding struct {
	Severity Severity
	Path     string
	Line     int
	Rule     string
	Message  string
}

// Cost is the advertised description cost of one skill: exact Unicode
// characters and UTF-8 bytes, plus a token estimate of ceil(bytes/4).
type Cost struct {
	Name                 string
	Chars, Bytes, Tokens int
}

// Skill is one linted skill as a later check (the standards audit) sees it.
type Skill struct {
	Name  string
	Owned bool
	// Path is the Markdown file whose body the structure checks apply to,
	// relative to Report.Root: SKILL.md, or an owned skill's neutral source.
	Path string
	// Wrapper is an owned skill's generated wrapper, relative to Report.Root;
	// it is empty for a standalone package.
	Wrapper string
	// Header is the advertised frontmatter: SKILL.md's, or the wrapper's for
	// an owned skill. HasHeader is false when it could not be read.
	Header    skillmeta.Header
	HasHeader bool
	// Body is the Markdown of Path below its frontmatter, BodyOffset the
	// number of lines above it, and Doc its parse.
	Body       []byte
	BodyOffset int
	Doc        mdstruct.Document
	// Size is the byte size of Path.
	Size int
	// Package is the skill's package directory relative to Report.Root ("."
	// for a standalone package), where evals/evals.json would live.
	Package string
}

// Report is the result of one lint.
type Report struct {
	// Kind names what was linted: "standalone", "owned pair" or "owned corpus".
	Kind     string
	Findings []Finding
	Costs    []Cost
	// Root is the absolute directory every Path is relative to.
	Root string
	// Skills are the skills the lint read, sorted by Path.
	Skills []Skill
}

func newCost(name, description string) Cost {
	b := len(description)
	return Cost{Name: name, Chars: len([]rune(description)), Bytes: b, Tokens: (b + 3) / 4}
}

func (r *Report) add(sev Severity, path string, line int, rule, format string, args ...any) {
	r.Findings = append(r.Findings, Finding{sev, path, line, rule, fmt.Sprintf(format, args...)})
}

// Counts returns the number of error and warning findings.
func (r Report) Counts() (errors, warnings int) {
	for _, f := range r.Findings {
		if f.Severity == SeverityError {
			errors++
		} else {
			warnings++
		}
	}
	return errors, warnings
}

// HasErrors reports whether any finding is an error. Warnings never count.
func (r Report) HasErrors() bool {
	errors, _ := r.Counts()
	return errors > 0
}

// Total sums every skill's description cost.
func (r Report) Total() Cost {
	total := Cost{Name: "total"}
	for _, c := range r.Costs {
		total.Chars += c.Chars
		total.Bytes += c.Bytes
		total.Tokens += c.Tokens
	}
	return total
}

func (r *Report) sort() {
	sort.SliceStable(r.Skills, func(i, j int) bool { return r.Skills[i].Path < r.Skills[j].Path })
	sort.SliceStable(r.Findings, func(i, j int) bool {
		a, b := r.Findings[i], r.Findings[j]
		if a.Path != b.Path {
			return a.Path < b.Path
		}
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.Rule != b.Rule {
			return a.Rule < b.Rule
		}
		return a.Message < b.Message
	})
	sort.SliceStable(r.Costs, func(i, j int) bool { return r.Costs[i].Name < r.Costs[j].Name })
}

// Text renders the report deterministically: findings sorted by path, line and
// rule, then the description costs, then the counts.
func (r Report) Text() string {
	var b strings.Builder
	for _, f := range r.Findings {
		loc := f.Path
		if f.Line > 0 {
			loc = fmt.Sprintf("%s:%d", f.Path, f.Line)
		}
		fmt.Fprintf(&b, "%s: %s [%s] %s\n", loc, f.Severity, f.Rule, f.Message)
	}
	if len(r.Findings) > 0 {
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "description cost (%s; tokens are estimates, ceil(bytes/4)):\n", r.Kind)
	for _, c := range r.Costs {
		fmt.Fprintf(&b, "  %s: chars=%d bytes=%d est-tokens=%d\n", c.Name, c.Chars, c.Bytes, c.Tokens)
	}
	t := r.Total()
	fmt.Fprintf(&b, "  total (%d skills): chars=%d bytes=%d est-tokens=%d\n", len(r.Costs), t.Chars, t.Bytes, t.Tokens)
	errors, warnings := r.Counts()
	fmt.Fprintf(&b, "%d errors, %d warnings\n", errors, warnings)
	return b.String()
}

type jsonFinding struct {
	Severity Severity `json:"severity"`
	Path     string   `json:"path"`
	Line     int      `json:"line,omitempty"`
	Rule     string   `json:"rule"`
	Message  string   `json:"message"`
}

type jsonCost struct {
	Name   string `json:"name"`
	Chars  int    `json:"chars"`
	Bytes  int    `json:"bytes"`
	Tokens int    `json:"est_tokens"`
}

func toJSONCost(c Cost) jsonCost { return jsonCost(c) }

// JSON renders the report as indented JSON (schema Schema), deterministically:
// findings and costs in the same order as Text, no timestamps and no absolute
// paths. Token counts are the same ceil(bytes/4) estimates as Text.
func (r Report) JSON() ([]byte, error) {
	errors, warnings := r.Counts()
	out := struct {
		Schema   string        `json:"schema"`
		Kind     string        `json:"kind"`
		Findings []jsonFinding `json:"findings"`
		Costs    []jsonCost    `json:"costs"`
		Total    jsonCost      `json:"total"`
		Errors   int           `json:"errors"`
		Warnings int           `json:"warnings"`
	}{Schema, r.Kind, []jsonFinding{}, []jsonCost{}, toJSONCost(r.Total()), errors, warnings}
	for _, f := range r.Findings {
		out.Findings = append(out.Findings, jsonFinding(f))
	}
	for _, c := range r.Costs {
		out.Costs = append(out.Costs, toJSONCost(c))
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
