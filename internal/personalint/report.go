package personalint

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/mdstruct"
)

// Schema is the schema identifier of Report.JSON.
const Schema = "lotan.persona.lint/v1"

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

// Cost is the advertised description cost of one persona: exact Unicode
// characters and UTF-8 bytes, plus a token estimate of ceil(bytes/4).
type Cost struct {
	Name                 string
	Chars, Bytes, Tokens int
}

// Persona origins.
const (
	OriginCore       = "core"
	OriginOverlay    = "overlay"
	OriginStandalone = "standalone"
)

// Rendered is what a generated adapter declares in its frontmatter. Only the
// fields the standards audit judges are read.
type Rendered struct {
	// Path is the adapter, relative to Report.Root.
	Path string
	// ExcludeTools is the Pi excludeTools value; HasExcludeTools tells an
	// absent key from an empty one.
	ExcludeTools    string
	HasExcludeTools bool
	// Tools is the declared tool list: Pi's tools key or Agy's tools list.
	Tools    []string
	HasTools bool
}

// Persona is one persona as a later check (the standards audit) sees it. A
// roster-only persona (Target false) is a sibling of the linted persona: only
// its identity and advertised metadata are read.
type Persona struct {
	Name string
	// Owned is true for a core or overlay persona of a Shachar repository.
	Owned  bool
	Origin string
	// Target is true for the personas the lint covers.
	Target bool
	// Path is the canonical source, relative to Report.Root.
	Path string
	// Description is the advertised description and DescriptionPath where it
	// is declared: adapter.toml or overlay.toml for an owned persona, the
	// frontmatter of Path for a standalone one. HasDescription is false when
	// none could be read.
	Description     string
	DescriptionPath string
	HasDescription  bool
	// Role is "author", "review" or "" when none is declared.
	Role string
	// ReviewShell is true when a review persona is declared in adapter.toml's
	// review_shell allowlist and may hold run_command on Agy.
	ReviewShell bool
	// Tier is the tier the ladder resolves, "" when it is unknown.
	Tier string
	// ExcludeTools is the manifest (or standalone frontmatter) excludeTools;
	// Tools its Pi tools allowlist key.
	ExcludeTools    string
	HasExcludeTools bool
	Tools           string
	HasTools        bool
	// Pi and Agy are the generated adapters of an owned persona, nil when
	// absent or unreadable.
	Pi, Agy *Rendered
	// Body is the Markdown of Path below any frontmatter, BodyOffset the
	// number of lines above it, Doc its parse and Size the byte size of Path.
	Body       []byte
	BodyOffset int
	Doc        mdstruct.Document
	Size       int
	// Companion is the persona's companion directory relative to Report.Root
	// ("" when it has none), where evals/evals.json would live.
	Companion string
}

// Report is the result of one lint.
type Report struct {
	// Kind names what was linted: "standalone", "owned persona" or "owned
	// corpus".
	Kind     string
	Findings []Finding
	Costs    []Cost
	// Root is the absolute directory every Path is relative to.
	Root string
	// Personas are the target personas, plus for an owned lint every other
	// roster persona (Target false), sorted by name.
	Personas []Persona
}

func newCost(name, description string) Cost {
	b := len(description)
	return Cost{Name: name, Chars: len([]rune(description)), Bytes: b, Tokens: (b + 3) / 4}
}

func (r *Report) add(sev Severity, path string, line int, rule, format string, args ...any) {
	r.Findings = append(r.Findings, Finding{sev, path, line, rule, fmt.Sprintf(format, args...)})
}

// Roster returns the names of every roster persona (core and overlay), sorted.
// For a standalone lint it is the persona itself.
func (r Report) Roster() []string {
	var out []string
	for _, p := range r.Personas {
		out = append(out, p.Name)
	}
	return out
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

// Total sums every persona's description cost.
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
	sort.SliceStable(r.Personas, func(i, j int) bool { return r.Personas[i].Name < r.Personas[j].Name })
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
	fmt.Fprintf(&b, "  total (%d personas): chars=%d bytes=%d est-tokens=%d\n", len(r.Costs), t.Chars, t.Bytes, t.Tokens)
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
