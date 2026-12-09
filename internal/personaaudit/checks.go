package personaaudit

import (
	"bytes"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/mdstruct"
	"github.com/tehomio/lotan/internal/personalint"
	"github.com/tehomio/lotan/internal/personastd"
)

var (
	// boundaryRE finds an explicit anti-scope or boundary cue in a description.
	boundaryRE = regexp.MustCompile(`(?i)\b(?:never|not|only|read-only|strictly|escalat|prefer|rather than)`)
	// promptHackRE finds a model-vendor chat token; modelPinRE a concrete model ID.
	promptHackRE = regexp.MustCompile(`<\|[a-z_]+\|>|\bASSISTANT:|\bHUMAN:|\[/?INST\]`)
	modelPinRE   = regexp.MustCompile(`(?i)\b(?:claude-(?:opus|sonnet|haiku|fable)-|gemini-[0-9]-|gpt-[456]|deepseek-|qwen[0-9])[a-z0-9.-]*`)
	// templateOwned are phrases the persona templates already render.
	templateOwned = []string{"LIVE CONFIRMATION.", "SPAWN BUDGET.", "functions.bash", "Work from the brief you were given"}
	// tierLineRE is a standalone Tier: line; tierClaimRE an inline tier claim.
	tierLineRE  = regexp.MustCompile("(?m)^Tier:[ \t]*`?([a-z0-9-]+)`?[ \t]*$")
	tierClaimRE = regexp.MustCompile(`(?:running at|holding)\s+the\s+\*{0,2}(frontier|capable|balanced|efficient)(?:\*{0,2}\s+tier|\s+tier\*{0,2})`)
)

func lineCount(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := bytes.Count(b, []byte{'\n'})
	if b[len(b)-1] != '\n' {
		n++
	}
	return n
}

// auditPersona runs every per-persona machine check.
func (a *auditor) auditPersona(p personalint.Persona) {
	scope := scopeOf(p)
	a.limits(p, scope)
	a.description(p, scope)
	a.body(p, scope)
	a.proseTier(p, scope)
	a.escalation(p, scope)
	a.boundaries(p, scope)
	a.structure(p, scope)
	a.evals(p, scope)
	a.budget(p, scope)
	a.regexRules(p, scope)
}

// descLine is the line a description finding is reported at: the frontmatter
// of a standalone persona has one, a manifest entry does not.
func descLine(p personalint.Persona) int {
	if p.Owned {
		return 0
	}
	return 1
}

// limits enforces an overlay that tightened a hard limit below what
// personalint enforces. At the built-in limits personalint already reports
// these.
func (a *auditor) limits(p personalint.Persona, scope string) {
	l := a.std.Limits
	if n := utf8.RuneCountInString(p.Description); p.HasDescription && l.MaxDescriptionChars < personastd.HardMaxDescriptionChars &&
		n > l.MaxDescriptionChars && n <= personastd.HardMaxDescriptionChars {
		a.addRule(scope, "description-length", p.DescriptionPath, descLine(p), "description-too-long",
			"description of %q is %d characters; the limit is %d", p.Name, n, l.MaxDescriptionChars)
	}
	if n := lineCount(p.Body); l.MaxBodyLines < personastd.HardMaxBodyLines && n > l.MaxBodyLines && n <= personastd.HardMaxBodyLines {
		a.addRule(scope, "body-length", p.Path, 0, "body-too-long", "body is %d lines; the limit is %d", n, l.MaxBodyLines)
	}
	if p.Size > l.MaxFileBytes {
		a.addRule(scope, "body-length", p.Path, 0, "file-too-large", "file is %d bytes; the limit is %d", p.Size, l.MaxFileBytes)
	}
}

// description runs the advisory checks on the advertised description.
func (a *auditor) description(p personalint.Persona, scope string) {
	if !p.HasDescription {
		return
	}
	desc := strings.TrimSpace(p.Description)
	if n := utf8.RuneCountInString(desc); n > a.std.Limits.TargetDescriptionCharsMax {
		a.addRule(scope, "description-concise", p.DescriptionPath, descLine(p), "description-verbose",
			"description of %q is %d characters; aim for at most %d", p.Name, n, a.std.Limits.TargetDescriptionCharsMax)
	}
	if !boundaryRE.MatchString(desc) {
		a.addRule(scope, "exclusion-boundary-missing", p.DescriptionPath, descLine(p), "exclusion-boundary-missing",
			"description of %q states no boundary (for example \"never\", \"only\", \"read-only\" or \"escalates\"), so it may be chosen for neighbouring work", p.Name)
	}
}

// bodyLine is one line of a persona body, numbered in its file.
type bodyLine struct {
	n      int
	text   string
	fenced bool
}

// bodyLines splits body into lines, marking those inside a fenced code block
// (the fence lines included).
func bodyLines(body []byte, offset int) []bodyLine {
	var out []bodyLine
	fence := ""
	for i, line := range strings.Split(string(body), "\n") {
		trimmed := strings.TrimSpace(line)
		fenced := fence != ""
		switch {
		case fence != "":
			if strings.HasPrefix(trimmed, fence) {
				fence = ""
			}
		case strings.HasPrefix(trimmed, "```"), strings.HasPrefix(trimmed, "~~~"):
			fence, fenced = trimmed[:3], true
		}
		out = append(out, bodyLine{offset + i + 1, line, fenced})
	}
	return out
}

// prose returns the body with fenced lines blanked, so a regexp over it never
// matches inside a code example while byte offsets still map to lines.
func prose(lines []bodyLine) string {
	var b strings.Builder
	for i, l := range lines {
		if i > 0 {
			b.WriteByte('\n')
		}
		if !l.fenced {
			b.WriteString(l.text)
		}
	}
	return b.String()
}

// lineAt returns the file line of byte offset off within text built by prose.
func lineAt(lines []bodyLine, text string, off int) int {
	i := strings.Count(text[:off], "\n")
	if i >= len(lines) {
		return lines[len(lines)-1].n
	}
	return lines[i].n
}

func (a *auditor) body(p personalint.Persona, scope string) {
	if n := lineCount(p.Body); n > a.std.Limits.TargetBodyLinesMax {
		a.addRule(scope, "body-concise", p.Path, 0, "body-verbose",
			"body is %d lines; aim for at most %d, moving detail to a reference", n, a.std.Limits.TargetBodyLinesMax)
	}
	lines := bodyLines(p.Body, p.BodyOffset)
	// Vendor tokens and model pins are judged in prose only: one quoted in a
	// code fence is documented, not used.
	seen := map[string]bool{}
	scan := func(text string, n int) {
		for _, re := range []*regexp.Regexp{promptHackRE, modelPinRE} {
			for _, m := range re.FindAllString(text, -1) {
				if !seen[m] && len(seen) < 5 {
					seen[m] = true
					a.addRule(scope, "model-specific-hack", p.Path, n, "model-specific", "%q ties portable prose to one model or vendor", m)
				}
			}
		}
	}
	for _, l := range lines {
		if !l.fenced {
			scan(l.text, l.n)
		}
	}
	if p.HasDescription {
		scan(p.Description, descLine(p))
	}
	reported := map[string]bool{}
	for _, l := range lines {
		for _, phrase := range templateOwned {
			if !reported[phrase] && strings.Contains(l.text, phrase) {
				reported[phrase] = true
				a.addRule(scope, "template-duplication", p.Path, l.n, "template-duplication",
					"%q repeats text the persona templates already render; remove it", phrase)
			}
		}
	}
}

// proseTier compares every tier the persona prose names (a Tier: line or an
// inline claim) with the tier the ladder resolves: a different one is an
// error, the same one is redundant.
func (a *auditor) proseTier(p personalint.Persona, scope string) {
	if p.Tier == "" || len(p.Body) == 0 {
		return
	}
	lines := bodyLines(p.Body, p.BodyOffset)
	text := prose(lines)
	judge := func(off int, claimed, what string) {
		line := lineAt(lines, text, off)
		if claimed != p.Tier {
			a.addRule(scope, "prose-tier-mismatch", p.Path, line, "prose-tier-mismatch",
				"%s names tier %q but the ladder resolves %q for %s; drop the prose tier", what, claimed, p.Tier, p.Name)
			return
		}
		a.addRule(scope, "prose-tier-redundant", p.Path, line, "prose-tier-redundant",
			"%s restates tier %q; remove it so the tier ladder stays the only source", what, claimed)
	}
	for _, m := range tierLineRE.FindAllStringSubmatchIndex(text, -1) {
		judge(m[0], text[m[2]:m[3]], "a Tier: line")
	}
	for _, m := range tierClaimRE.FindAllStringSubmatchIndex(text, -1) {
		judge(m[0], text[m[2]:m[3]], "an inline tier claim")
	}
}

// structure validates the body's XML section tags against [structure]
// through mdstruct.ValidateStructure: only a standalone, blank-line isolated
// tag delimits a section, and tags in code are not tags at all.
//
// Findings are errors on an owned persona and structure.standalone_severity on
// a standalone one.
func (a *auditor) structure(p personalint.Persona, scope string) {
	const standard = "canonical-structure"
	rule, ok := a.std.Rule(standard)
	if !ok || rule.Suppressed || !rule.AppliesToScope(scope) {
		return
	}
	sev := personalint.Severity(rule.Severity)
	if scope == personastd.ScopeStandalone {
		sev = personalint.Severity(a.std.Structure.StandaloneSeverity)
	}
	st := a.std.Structure
	schema := mdstruct.StructureSchema{
		Required:        st.RequiredSections,
		CanonicalOrder:  st.CanonicalOrder,
		AllowUndeclared: st.AllowUndeclaredTopLevelTags,
		RequireNonEmpty: st.RequireNonEmpty,
	}
	for _, f := range mdstruct.ValidateStructure(p.Doc, p.Body, schema) {
		line := f.Line
		if line > 0 {
			line += p.BodyOffset
		}
		a.add(sev, scope, p.Path, line, f.Code, standard, "%s", f.Message)
	}
}

// evals validates the persona's evals/evals.json when it has one, and that it
// names this persona.
func (a *auditor) evals(p personalint.Persona, scope string) {
	if p.Companion == "" {
		return
	}
	root, err := os.OpenRoot(a.lint.Root)
	if err != nil {
		return
	}
	defer func() { _ = root.Close() }()
	pkg := root
	if p.Companion != "." {
		if pkg, err = root.OpenRoot(p.Companion); err != nil {
			return // no companion directory, so no evals
		}
		defer func() { _ = pkg.Close() }()
	}
	ev, problems, err := personastd.ValidateCompanionEvals(pkg)
	if err != nil {
		return // personastd.ErrNoEvals: nothing to validate
	}
	if ev != nil && personastd.IsPersonaName(ev.Persona) && ev.Persona != p.Name {
		problems = append(problems, fmt.Sprintf("persona %q does not match the persona %q this directory belongs to", ev.Persona, p.Name))
	}
	file := path.Join(p.Companion, personastd.EvalsDir, personastd.EvalsFile)
	for _, pr := range problems {
		a.addRule(scope, "evals-schema-valid", file, 0, "evals-schema-invalid", "%s", pr)
	}
}

// readBudgets reads the per-file byte ceilings of the repository's
// .agents/instruction-budget.toml; none when the file is absent or unusable
// (the repository's own gate reports a broken one).
func readBudgets(root string) map[string]int {
	data, err := os.ReadFile(filepath.Join(root, ".agents", "instruction-budget.toml"))
	if err != nil {
		return nil
	}
	var cfg struct {
		Files map[string]int `toml:"files"`
	}
	if _, err := toml.Decode(string(data), &cfg); err != nil {
		return nil
	}
	return cfg.Files
}

// budget holds a persona's source to its ceiling in instruction-budget.toml.
func (a *auditor) budget(p personalint.Persona, scope string) {
	if ceiling, ok := a.budgets[p.Path]; ok && p.Size > ceiling {
		a.addRule(scope, "instruction-budget-ceiling", p.Path, 0, "instruction-budget-exceeded",
			"file is %d bytes; its ceiling in .agents/instruction-budget.toml is %d", p.Size, ceiling)
	}
}

// regexRules applies the overlay's regex-forbid and regex-require rules.
func (a *auditor) regexRules(p personalint.Persona, scope string) {
	for _, r := range a.std.Rules {
		if r.Mode != personastd.ModeMachine || r.Suppressed || !r.AppliesToScope(scope) ||
			(r.Check != personastd.CheckRegexForbid && r.Check != personastd.CheckRegexRequire) {
			continue
		}
		re := regexp.MustCompile(r.Params["pattern"]) // validated when the manifest was loaded
		target, file, offset := string(p.Body), p.Path, p.BodyOffset
		if r.Params["scope"] == "description" {
			if !p.HasDescription {
				continue
			}
			target, file, offset = p.Description, p.DescriptionPath, 0
		}
		sev := personalint.Severity(r.Severity)
		if r.Check == personastd.CheckRegexRequire {
			if !re.MatchString(target) {
				a.add(sev, scope, file, 0, r.ID, r.ID, "%s", ruleMessage(r, fmt.Sprintf("does not match the required pattern %q", re)))
			}
			continue
		}
		reported := 0
		for i, line := range strings.Split(target, "\n") {
			if re.MatchString(line) {
				if reported++; reported > 20 {
					break
				}
				a.add(sev, scope, file, offset+i+1, r.ID, r.ID, "%s", ruleMessage(r, fmt.Sprintf("matches the forbidden pattern %q", re)))
			}
		}
	}
}

func ruleMessage(r personastd.Rule, fallback string) string {
	if m := r.Params["message"]; m != "" {
		return m
	}
	return r.ID + ": " + fallback
}
