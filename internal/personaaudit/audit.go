// Package personaaudit audits Shachar personas against the versioned
// standards in personastd. It runs the personalint structural checks, then the
// deterministic machine rules of the merged standards manifest: canonical XML
// section tags, tool-boundary compliance, prose-tier agreement, escalation
// targets, template duplication, roster-cap and sibling-scope checks,
// description and body conciseness, evals/evals.json validity, the
// repository's instruction-budget ceilings and overlay regex rules. It reads
// files only and never calls a model, executes anything or touches the
// network.
package personaaudit

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/mdstruct"
	"github.com/tehomio/lotan/internal/personalint"
	"github.com/tehomio/lotan/internal/personastd"
)

// Options configures an audit.
type Options struct {
	// Standards is the manifest to audit against. Nil resolves it from the
	// target: StandardsPath when set, else the repository overlay found above
	// the target, else the built-in manifest.
	Standards     *personastd.Standards
	StandardsPath string
	// Rubric adds the active rubric criteria and their citations to the
	// report.
	Rubric bool
}

// checks lists the machine checks this build implements, by the check name a
// standards rule carries. Audit refuses a manifest with a machine rule whose
// check is not here, rather than silently skipping it.
var checks = map[string]bool{
	"name": true, "manifest-parity": true, "tool-boundary": true, "prose-tier-mismatch": true,
	"escalation-target": true, "description-length": true, "body-length": true, "links": true,
	"path-leak": true, "evals-schema": true, "roster-cap": true, "canonical-structure": true,
	"instruction-budget": true, "anchor": true, "description-concise": true, "body-concise": true,
	"prose-tier-redundant": true, "template-duplication": true, "sibling-scope-overlap": true,
	"exclusion-boundary": true, "model-specific": true,
	personastd.CheckRegexForbid: true, personastd.CheckRegexRequire: true,
}

// Audit resolves target the way personalint.Lint does and audits it. A target
// that cannot be resolved, or standards that cannot be loaded, is an error
// (errors.Is(err, personastd.ErrInvalid) for the latter), not a finding.
func Audit(target string, opts Options) (Report, error) {
	lint, err := personalint.Lint(target)
	if err != nil {
		return Report{}, fmt.Errorf("persona audit: %w", err)
	}
	std := opts.Standards
	if std == nil {
		if std, err = personastd.Resolve(lint.Root, opts.StandardsPath); err != nil {
			return Report{}, err
		}
	}
	for _, r := range std.Rules {
		if r.Mode == personastd.ModeMachine && !checks[r.Check] {
			return Report{}, fmt.Errorf("%w: rule %q uses check %q, which this build does not implement", personastd.ErrInvalid, r.ID, r.Check)
		}
	}
	a := &auditor{std: std, lint: lint, upgraded: map[string]bool{}}
	a.report = Report{Kind: lint.Kind, StandardsVersion: std.StandardsVersion, Overlay: overlayLabel(lint.Root, std.Overlay), Costs: lint.Costs}
	for _, o := range std.Overrides {
		if o.Action == personastd.ActionError {
			a.upgraded[o.ID] = true
		}
	}
	for _, f := range lint.Findings {
		a.addLint(f)
	}
	a.budgets = readBudgets(lint.Root)
	for _, p := range lint.Personas {
		if p.Target {
			a.auditPersona(p)
		}
	}
	a.roster()
	if opts.Rubric {
		a.report.Rubrics = rubrics(std)
	}
	a.report.sort()
	return a.report, nil
}

// overlayLabel names the overlay without leaking an absolute path: relative
// to the target root when it lies below it, else its base name.
func overlayLabel(root, overlay string) string {
	if overlay == "" {
		return ""
	}
	if rel, err := filepath.Rel(root, overlay); err == nil && !strings.HasPrefix(rel, "..") {
		return filepath.ToSlash(rel)
	}
	return filepath.Base(overlay)
}

func rubrics(std *personastd.Standards) []Criterion {
	byID := map[string]personastd.Source{}
	for _, s := range std.Sources {
		byID[s.ID] = s
	}
	out := []Criterion{}
	for _, r := range std.Rubrics() {
		c := Criterion{ID: r.ID, Category: r.Category, Summary: r.Summary, Rationale: r.Rationale, Sources: []personastd.Source{}}
		for _, id := range r.Sources {
			c.Sources = append(c.Sources, byID[id])
		}
		out = append(out, c)
	}
	return out
}

type auditor struct {
	std    *personastd.Standards
	lint   personalint.Report
	report Report
	// upgraded holds the rules an overlay raised to error.
	upgraded map[string]bool
	// budgets are the per-file byte ceilings of .agents/instruction-budget.toml.
	budgets map[string]int
}

func scopeOf(p personalint.Persona) string {
	if p.Owned {
		return personastd.ScopeOwned
	}
	return personastd.ScopeStandalone
}

// add records a finding under standard, applying the manifest: a suppressed
// rule or one that does not cover scope records nothing; an overlay that
// raised the rule to error raises the finding.
func (a *auditor) add(sev personalint.Severity, scope, path string, line int, code, standard, format string, args ...any) {
	if standard != "" {
		rule, ok := a.std.Rule(standard)
		if !ok || rule.Suppressed || !rule.AppliesToScope(scope) {
			return
		}
		if a.upgraded[standard] {
			sev = personalint.SeverityError
		}
	}
	a.report.Findings = append(a.report.Findings, Finding{sev, path, line, code, standard, fmt.Sprintf(format, args...)})
}

// addRule records a finding graded by the rule's own severity.
func (a *auditor) addRule(scope, standard, path string, line int, code, format string, args ...any) {
	rule, ok := a.std.Rule(standard)
	if !ok {
		return
	}
	a.add(personalint.Severity(rule.Severity), scope, path, line, code, standard, format, args...)
}

// lintStandard maps a personalint finding code to the standards rule it falls
// under. A code not listed is operational (an unreadable file, a malformed
// frontmatter) and always stands as the linter graded it.
func lintStandard(code string) string {
	switch code {
	case "name-invalid", "name-mismatch":
		return "name-grammar"
	case "description-too-long":
		return "description-length"
	case "body-too-long":
		return "body-length"
	case mdstruct.CodeLinkMissing, mdstruct.CodeLinkAbsolute, mdstruct.CodeLinkEscape:
		return "links-valid"
	case mdstruct.CodeAnchorMissing:
		return "anchor-missing"
	case mdstruct.CodePathLeak:
		return "path-leak"
	case "source-missing", "orchestrator-floor", "persona-tier-floor", "tier-ladder-invalid":
		return "manifest-and-tier-parity"
	}
	for _, prefix := range []string{"manifest-", "adapter-", "overlay-", "tier-", "agy-tiers-"} {
		if strings.HasPrefix(code, prefix) {
			return "manifest-and-tier-parity"
		}
	}
	return ""
}

func (a *auditor) addLint(f personalint.Finding) {
	scope := personastd.ScopeOwned
	if a.lint.Kind == "standalone" {
		scope = personastd.ScopeStandalone
	}
	a.add(f.Severity, scope, f.Path, f.Line, f.Rule, lintStandard(f.Rule), "%s", f.Message)
}

// roster runs the checks that judge the roster as a whole: sibling scope
// overlap and the roster cap.
func (a *auditor) roster() {
	var owned []personalint.Persona
	for _, p := range a.lint.Personas {
		if p.Owned {
			owned = append(owned, p)
		}
	}
	if len(owned) == 0 {
		return
	}
	a.siblings(owned)
	limit := a.std.Limits.MaxPersonaFiles
	switch n := len(owned); {
	case limit <= 0:
	case n > limit:
		a.addRule(personastd.ScopeOwned, "roster-cap-exceeded", ".lotan/personas", 0, "roster-cap-exceeded",
			"the roster has %d personas; the limit is %d", n, limit)
	case n == limit:
		a.addRule(personastd.ScopeOwned, "roster-cap-headroom", ".lotan/personas", 0, "roster-cap-headroom",
			"the roster is at its limit of %d personas; a new seat needs a retirement", limit)
	}
}

// siblings reports roster descriptions whose vocabulary overlaps at or above
// limits.max_sibling_jaccard, at the description of the persona being audited.
func (a *auditor) siblings(owned []personalint.Persona) {
	type sibling struct {
		p      personalint.Persona
		tokens map[string]struct{}
	}
	var all []sibling
	for _, p := range owned {
		if toks := mdstruct.Tokenize(p.Description); p.HasDescription && len(toks) > 0 {
			all = append(all, sibling{p, toks})
		}
	}
	sort.Slice(all, func(i, j int) bool { return all[i].p.Name < all[j].p.Name })
	for i, x := range all {
		for _, y := range all[i+1:] {
			if !x.p.Target && !y.p.Target {
				continue
			}
			if j := mdstruct.Jaccard(x.tokens, y.tokens); j >= a.std.Limits.MaxSiblingJaccard {
				at, other := x.p, y.p
				if !x.p.Target {
					at, other = y.p, x.p
				}
				a.addRule(personastd.ScopeOwned, "sibling-scope-overlap", at.DescriptionPath, 0, "sibling-scope-overlap",
					"description of %q shares %.0f%% of its vocabulary with %q (limit %.0f%%); make the two scopes distinguishable",
					at.Name, j*100, other.Name, a.std.Limits.MaxSiblingJaccard*100)
			}
		}
	}
}
