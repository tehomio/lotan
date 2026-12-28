package specaudit

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/speclint"
	"github.com/tehomio/lotan/internal/specstd"
)

// Options configures an Audit run.
type Options struct {
	// Standards is the manifest to audit against. Nil resolves it from the
	// target: StandardsPath when set, else <repo>/.agents/spec-standards.toml
	// if present, else the built-in manifest.
	Standards     *specstd.Standards
	StandardsPath string
	// SpecGlob overrides speclint.DefaultSpecGlob in repository mode.
	SpecGlob string
	// WaiverFile names an explicit TOML waiver file to audit. When empty in
	// repository mode, Audit auto-discovers waiver_file from
	// .agents/lifecycle.toml [spec_tests], falling back to
	// .agents/spec-waivers.toml if present.
	WaiverFile string
	// IncludeRubric attaches the active rubric criteria and their hydrated
	// citations to the report.
	IncludeRubric bool
}

// checks lists every machine check this build implements. Audit refuses a
// manifest containing a machine rule with an unrecognized check rather than
// silently skipping it.
var checks = map[string]bool{
	speclint.RuleSectionsRequired:       true,
	speclint.RuleRequirementTitleUnique: true,
	speclint.RuleScenarioRequired:       true,
	speclint.RuleLinksValid:             true,
	speclint.RulePathLeak:               true,
	speclint.RuleSecretLeak:             true,
	speclint.RulePathKebabCase:          true,
	RuleRFC2119Keyword:                  true,
	RuleScenarioMarkersBold:             true,
	RuleRequirementLength:               true,
	RuleSpecMonolithSize:                true,
	RuleTaxonomyDepth:                   true,
	RuleTaxonomyLeafOnly:                true,
	RuleReadmeBloat:                     true,
	RuleWaiverCategory:                  true,
	specstd.CheckRegexForbid:            true,
	specstd.CheckRegexRequire:           true,
}

// Audit resolves target the way speclint.Lint does and audits it against the
// resolved specstd manifest. Invalid targets, invalid overlays, unreadable or
// oversize files, and malformed waiver files return a non-nil error (exit 2).
func Audit(target string, opts Options) (Report, error) {
	if strings.TrimSpace(target) == "" {
		return Report{}, fmt.Errorf("spec audit: target path is required")
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return Report{}, fmt.Errorf("spec audit: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return Report{}, fmt.Errorf("spec audit: %w", err)
	}
	baseDir := abs
	if !info.IsDir() {
		baseDir = filepath.Dir(abs)
	}

	std := opts.Standards
	if std == nil {
		if std, err = specstd.Resolve(baseDir, opts.StandardsPath); err != nil {
			return Report{}, err
		}
	}
	for _, r := range std.Rules {
		if r.Mode == specstd.ModeMachine && !checks[r.Check] {
			return Report{}, fmt.Errorf("%w: rule %q uses check %q, which this build does not implement", specstd.ErrInvalid, r.ID, r.Check)
		}
	}

	lint, err := speclint.Lint(target, speclint.Options{
		SpecGlob:     opts.SpecGlob,
		MaxFileBytes: std.Limits.MaxFileBytes,
	})
	if err != nil {
		return Report{}, fmt.Errorf("spec audit: %w", err)
	}

	a, err := newAuditor(std, lint)
	if err != nil {
		return Report{}, fmt.Errorf("spec audit: %w", err)
	}
	defer a.close()

	specs, reqs, scens := lint.SummaryCounts()
	a.report = Report{
		Kind:              lint.Kind,
		StandardsVersion:  std.StandardsVersion,
		Overlay:           overlayLabel(lint.Root, std.Overlay),
		SpecGlob:          lint.SpecGlob,
		SpecsTotal:        specs,
		RequirementsTotal: reqs,
		ScenariosTotal:    scens,
	}

	for _, f := range lint.Findings {
		a.add(f.Severity, f.Path, f.Line, f.Rule, f.Rule, "%s", f.Message)
	}
	for _, f := range lint.Files {
		a.auditFile(f)
	}
	if lint.Kind == speclint.ReportRepository {
		a.checkTaxonomyDepth()
		a.checkTaxonomyLeafOnly()
		if err := a.checkReadmeBloat(); err != nil {
			return Report{}, fmt.Errorf("spec audit: %w", err)
		}
	}
	if err := a.checkWaivers(opts.WaiverFile); err != nil {
		return Report{}, fmt.Errorf("spec audit: %w", err)
	}
	if opts.IncludeRubric {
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

func rubrics(std *specstd.Standards) []Criterion {
	byID := make(map[string]specstd.Source, len(std.Sources))
	for _, s := range std.Sources {
		byID[s.ID] = s
	}
	out := make([]Criterion, 0)
	for _, r := range std.Rubrics() {
		c := Criterion{
			ID:        r.ID,
			Category:  r.Category,
			Summary:   r.Summary,
			Rationale: r.Rationale,
			Sources:   make([]specstd.Source, 0, len(r.Sources)),
		}
		for _, id := range r.Sources {
			c.Sources = append(c.Sources, byID[id])
		}
		out = append(out, c)
	}
	return out
}

func (a *auditor) add(sev speclint.Severity, p string, line int, code, standard, format string, args ...any) {
	if standard != "" {
		rule, ok := a.std.Rule(standard)
		if !ok || rule.Suppressed {
			return
		}
		if a.upgraded[standard] {
			sev = speclint.SeverityError
		}
	}
	a.report.Findings = append(a.report.Findings, Finding{
		Severity: sev,
		Path:     p,
		Line:     line,
		Rule:     code,
		Standard: standard,
		Message:  fmt.Sprintf(format, args...),
	})
}

func (a *auditor) addRule(standard, p string, line int, format string, args ...any) {
	rule, ok := a.std.Rule(standard)
	if !ok {
		return
	}
	a.add(speclint.Severity(rule.Severity), p, line, standard, standard, format, args...)
}
