// Package contextaudit audits repository context files against the versioned
// standards in contextstd. It runs the contextlint structural checks, then the
// deterministic machine rules of the merged standards manifest: entrypoint
// size and target size, the repository's instruction-budget ceilings, the
// aggregate always-loaded budget, harness-entrypoint divergence, docs-index
// health, entrypoint/doc duplication and overlay regex rules. For a
// repository target it also computes the read-only session-start budget
// roll-up across the root entrypoint and the passively advertised skills and
// personas. It reads files only and never calls a model, executes anything or
// touches the network.
package contextaudit

import (
	"fmt"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/contextlint"
	"github.com/tehomio/lotan/internal/contextstd"
	"github.com/tehomio/lotan/internal/mdstruct"
)

// Options configures an audit.
type Options struct {
	// Standards is the manifest to audit against. Nil resolves it from the
	// target: StandardsPath when set, else the repository overlay found above
	// the target, else the built-in manifest.
	Standards     *contextstd.Standards
	StandardsPath string
	// Rubric adds the active rubric criteria and their citations to the
	// report.
	Rubric bool
}

// checks lists the machine checks this build implements, by the check name a
// standards rule carries. Audit refuses a manifest with a machine rule whose
// check is not here, rather than silently skipping it.
var checks = map[string]bool{
	"entrypoint-size": true, "entrypoint-target-size": true, "instruction-budget": true,
	"always-loaded-budget": true, "links": true, "harness-divergence": true, "path-leak": true,
	"docs-index": true, "doc-duplication": true,
	contextstd.CheckRegexForbid: true, contextstd.CheckRegexRequire: true,
}

// Audit resolves target the way contextlint.Lint does and audits it. A target
// that cannot be resolved, or standards that cannot be loaded, is an error
// (errors.Is(err, contextstd.ErrInvalid) for the latter), not a finding.
func Audit(target string, opts Options) (Report, error) {
	lint, err := contextlint.Lint(target)
	if err != nil {
		return Report{}, fmt.Errorf("context audit: %w", err)
	}
	std := opts.Standards
	if std == nil {
		if std, err = contextstd.Resolve(lint.Root, opts.StandardsPath); err != nil {
			return Report{}, err
		}
	}
	for _, r := range std.Rules {
		if r.Mode == contextstd.ModeMachine && !checks[r.Check] {
			return Report{}, fmt.Errorf("%w: rule %q uses check %q, which this build does not implement", contextstd.ErrInvalid, r.ID, r.Check)
		}
	}
	a, err := newAuditor(std, lint)
	if err != nil {
		return Report{}, fmt.Errorf("context audit: %w", err)
	}
	defer a.close()
	a.report = Report{
		Kind: lint.Kind, Scope: lint.Scope, StandardsVersion: std.StandardsVersion,
		Overlay: overlayLabel(lint.Root, std.Overlay),
	}
	for _, f := range lint.Findings {
		a.add(f.Severity, f.Path, f.Line, f.Rule, lintStandard(f.Rule), "%s", f.Message)
	}
	for _, f := range lint.Files {
		a.auditFile(f)
	}
	a.instructionBudget()
	a.docsIndexes()
	if lint.Kind == contextlint.ReportRepository {
		a.harnessDivergence()
		roll := rollUp(a.root, std.Limits.MaxAlwaysLoadedBytes)
		a.report.BudgetRollup = &roll
		a.alwaysLoaded(roll)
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

func rubrics(std *contextstd.Standards) []Criterion {
	byID := map[string]contextstd.Source{}
	for _, s := range std.Sources {
		byID[s.ID] = s
	}
	out := []Criterion{}
	for _, r := range std.Rubrics() {
		c := Criterion{ID: r.ID, Category: r.Category, Summary: r.Summary, Rationale: r.Rationale, Sources: []contextstd.Source{}}
		for _, id := range r.Sources {
			c.Sources = append(c.Sources, byID[id])
		}
		out = append(out, c)
	}
	return out
}

// lintStandard maps a contextlint finding code to the standards rule it falls
// under. A code not listed is operational (an unreadable or oversized file)
// and always stands as the linter graded it.
func lintStandard(code string) string {
	switch code {
	case contextlint.CodeEntrypointTooLong, contextlint.CodeEntrypointTooLarge:
		return "entrypoint-size"
	case mdstruct.CodeLinkMissing, mdstruct.CodeLinkAbsolute, mdstruct.CodeLinkEscape, mdstruct.CodeAnchorMissing:
		return "links-valid"
	case mdstruct.CodePathLeak:
		return "path-leak"
	}
	return ""
}

// add records a finding under standard, applying the manifest: a suppressed
// rule or one that does not cover the report's scope records nothing; an
// overlay that raised the rule to error raises the finding.
func (a *auditor) add(sev contextlint.Severity, path string, line int, code, standard, format string, args ...any) {
	if standard != "" {
		rule, ok := a.std.Rule(standard)
		if !ok || rule.Suppressed || !rule.AppliesToScope(a.lint.Scope) {
			return
		}
		if a.upgraded[standard] {
			sev = contextlint.SeverityError
		}
	}
	a.report.Findings = append(a.report.Findings, Finding{sev, path, line, code, standard, fmt.Sprintf(format, args...)})
}

// addRule records a finding graded by the rule's own severity.
func (a *auditor) addRule(standard, path string, line int, code, format string, args ...any) {
	rule, ok := a.std.Rule(standard)
	if !ok {
		return
	}
	a.add(contextlint.Severity(rule.Severity), path, line, code, standard, format, args...)
}
