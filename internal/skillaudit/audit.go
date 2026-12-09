// Package skillaudit audits Agent Skills packages and the owned Shachar
// skill/workflow corpus against the versioned standards in skillstd. It runs
// the skilllint structural checks, then the deterministic machine rules of
// the merged standards manifest: canonical XML section tags, description and
// body conciseness, discovery heuristics, sibling vocabulary collisions,
// evals/evals.json validity and overlay regex rules. It reads files only and
// never calls a model, executes anything or touches the network.
package skillaudit

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/skilllint"
	"github.com/tehomio/lotan/internal/skillstd"
)

// Options configures an audit.
type Options struct {
	// Standards is the manifest to audit against. Nil resolves it from the
	// target: StandardsPath when set, else the repository overlay found above
	// the target, else the built-in manifest.
	Standards     *skillstd.Standards
	StandardsPath string
	// Rubric adds the active rubric criteria and their citations to the
	// report.
	Rubric bool
}

// checks lists the machine checks this build implements, by the check name a
// standards rule carries. Audit refuses a manifest with a machine rule whose
// check is not here, rather than silently skipping it.
var checks = map[string]bool{
	"frontmatter": true, "name": true, "description-length": true, "body-length": true,
	"links": true, "path-leak": true, "owned-pair": true, "evals-schema": true,
	"canonical-structure": true, "anchor": true, "resource-reachability": true,
	"description-concise": true, "body-concise": true, "anti-trigger": true,
	"third-person": true, "description-generic": true, "sibling-collision": true,
	"model-specific": true, skillstd.CheckRegexForbid: true, skillstd.CheckRegexRequire: true,
}

// Audit resolves target the way skilllint.Lint does and audits it. A target
// that cannot be resolved, or standards that cannot be loaded, is an error
// (errors.Is(err, skillstd.ErrInvalid) for the latter), not a finding.
func Audit(target string, opts Options) (Report, error) {
	lint, err := skilllint.Lint(target)
	if err != nil {
		return Report{}, fmt.Errorf("skill audit: %w", err)
	}
	std := opts.Standards
	if std == nil {
		if std, err = skillstd.Resolve(lint.Root, opts.StandardsPath); err != nil {
			return Report{}, err
		}
	}
	for _, r := range std.Rules {
		if r.Mode == skillstd.ModeMachine && !checks[r.Check] {
			return Report{}, fmt.Errorf("%w: rule %q uses check %q, which this build does not implement", skillstd.ErrInvalid, r.ID, r.Check)
		}
	}
	a := &auditor{std: std, lint: lint, upgraded: map[string]bool{}}
	a.report = Report{Kind: lint.Kind, StandardsVersion: std.StandardsVersion, Overlay: overlayLabel(lint.Root, std.Overlay), Costs: lint.Costs}
	for _, o := range std.Overrides {
		if o.Action == skillstd.ActionError {
			a.upgraded[o.ID] = true
		}
	}
	for _, f := range lint.Findings {
		a.addLint(f)
	}
	for _, s := range lint.Skills {
		a.auditSkill(s)
	}
	if err := a.collisions(); err != nil {
		return Report{}, err
	}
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

func rubrics(std *skillstd.Standards) []Criterion {
	byID := map[string]skillstd.Source{}
	for _, s := range std.Sources {
		byID[s.ID] = s
	}
	out := []Criterion{}
	for _, r := range std.Rubrics() {
		c := Criterion{ID: r.ID, Category: r.Category, Summary: r.Summary, Rationale: r.Rationale, Sources: []skillstd.Source{}}
		for _, id := range r.Sources {
			c.Sources = append(c.Sources, byID[id])
		}
		out = append(out, c)
	}
	return out
}

type auditor struct {
	std    *skillstd.Standards
	lint   skilllint.Report
	report Report
	// upgraded holds the rules an overlay raised to error.
	upgraded map[string]bool
}

func scopeOf(s skilllint.Skill) string {
	if s.Owned {
		return skillstd.ScopeOwned
	}
	return skillstd.ScopeStandalone
}

// add records a finding under standard, applying the manifest: a suppressed
// rule or one that does not cover scope records nothing; an overlay that
// raised the rule to error raises the finding.
func (a *auditor) add(sev skilllint.Severity, scope, path string, line int, code, standard, format string, args ...any) {
	if standard != "" {
		rule, ok := a.std.Rule(standard)
		if !ok || rule.Suppressed || !rule.AppliesToScope(scope) {
			return
		}
		if a.upgraded[standard] {
			sev = skilllint.SeverityError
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
	a.add(skilllint.Severity(rule.Severity), scope, path, line, code, standard, format, args...)
}

// lintStandard maps a skilllint finding code to the standards rule it falls
// under. A code not listed is operational (an unreadable file) and always
// stands as the linter graded it.
var lintStandard = map[string]string{
	"frontmatter-missing": "frontmatter-valid", "frontmatter-invalid": "frontmatter-valid", "skill-missing": "frontmatter-valid",
	"name-mismatch": "name-grammar", "name-invalid": "name-grammar",
	"description-too-long": "description-length",
	"body-too-long":        "body-length",
	"link-missing":         "links-valid", "link-absolute": "links-valid", "link-escape": "links-valid",
	"anchor-missing":       "anchor-missing",
	"path-leak":            "path-leak",
	"resource-unreachable": "resource-reachability", "resource-deep": "resource-reachability",
	"source-missing": "owned-pair-integrity", "wrapper-missing": "owned-pair-integrity",
	"wrapper-pointer": "owned-pair-integrity", "wrapper-disable-model-invocation-mismatch": "owned-pair-integrity",
}

func (a *auditor) addLint(f skilllint.Finding) {
	a.add(f.Severity, a.lintScope(), f.Path, f.Line, f.Rule, lintStandard[f.Rule], "%s", f.Message)
}

// lintScope is the scope every finding of the lint belongs to: a standalone
// lint covers one standalone package, any other covers owned pairs.
func (a *auditor) lintScope() string {
	if a.lint.Kind == "standalone" {
		return skillstd.ScopeStandalone
	}
	return skillstd.ScopeOwned
}
