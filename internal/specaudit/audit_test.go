package specaudit

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/speclint"
	"github.com/tehomio/lotan/internal/specstd"
)

const cleanSpec = `# Example Specification

## Purpose

Defines the observable behavior of the example capability.

## Requirements

### Requirement: Example behavior

The system SHALL perform the example action deterministically.

#### Scenario: Happy path

- **WHEN** the caller invokes the example action
- **THEN** the system succeeds
`

func writeFiles(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func findingSeverities(r Report) map[string]speclint.Severity {
	out := map[string]speclint.Severity{}
	for _, f := range r.Findings {
		if prev, ok := out[f.Rule]; !ok || prev != speclint.SeverityError {
			out[f.Rule] = f.Severity
		}
	}
	return out
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec` standards, lint, audit, and export-checker subcommands
// @spec-ref: openspec/specs/lotan/testing/spec.md#OpenSpec storage taxonomy and structural quality standard
func TestAuditCleanRepositoryCountersAndRubric(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"openspec/specs/lotan/cli/suites/spec.md": cleanSpec,
		"openspec/specs/lotan/README.md":          "# Lotan Specs\n\nConcise domain index.\n",
		".agents/spec-waivers.toml": `[[waiver]]
spec_ref = "openspec/specs/lotan/cli/suites/spec.md#Example behavior"
reason = "external-repo: verified in consumer repository"
`,
	})

	rep, err := Audit(dir, Options{IncludeRubric: true})
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	if rep.ExitCode() != 0 || rep.HasErrors() {
		t.Fatalf("expected clean audit, got:\n%s", rep.Text())
	}
	errs, warns := rep.Counts()
	if errs != 0 || warns != 0 {
		t.Fatalf("Counts = (%d,%d), want (0,0)\n%s", errs, warns, rep.Text())
	}
	if rep.SpecsTotal != 1 || rep.RequirementsTotal != 1 || rep.ScenariosTotal != 1 {
		t.Fatalf("summary = (%d,%d,%d), want (1,1,1)", rep.SpecsTotal, rep.RequirementsTotal, rep.ScenariosTotal)
	}
	if rep.WaiverFile != ".agents/spec-waivers.toml" {
		t.Fatalf("WaiverFile = %q, want .agents/spec-waivers.toml", rep.WaiverFile)
	}
	builtin, err := specstd.Builtin()
	if err != nil {
		t.Fatalf("specstd.Builtin: %v", err)
	}
	wantRubrics := builtin.Rubrics()
	if len(wantRubrics) == 0 {
		t.Fatal("specstd.Builtin returned no rubric rules")
	}
	if len(rep.Rubrics) != len(wantRubrics) {
		t.Fatalf("len(Rubrics) = %d, want %d", len(rep.Rubrics), len(wantRubrics))
	}
	for i, c := range rep.Rubrics {
		if c.ID != wantRubrics[i].ID {
			t.Errorf("rubric[%d].ID = %q, want %q", i, c.ID, wantRubrics[i].ID)
		}
		if len(c.Sources) == 0 || c.Sources[0].Title == "" {
			t.Errorf("rubric %q missing hydrated source: %+v", c.ID, c.Sources)
		}
	}

	raw, err := rep.JSON()
	if err != nil {
		t.Fatalf("JSON: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal JSON: %v", err)
	}
	if decoded["schema"] != Schema {
		t.Fatalf("schema = %v, want %q", decoded["schema"], Schema)
	}
	if decoded["specs_total"] != float64(1) || decoded["requirements_total"] != float64(1) || decoded["scenarios_total"] != float64(1) {
		t.Fatalf("unexpected summary counters in JSON: %s", raw)
	}
	if _, ok := decoded["rubrics"]; !ok {
		t.Fatalf("expected rubrics in JSON when IncludeRubric=true: %s", raw)
	}

	// Without IncludeRubric, rubrics should be omitted.
	noRubric, err := Audit(dir, Options{IncludeRubric: false})
	if err != nil {
		t.Fatalf("Audit without rubric: %v", err)
	}
	if len(noRubric.Rubrics) != 0 {
		t.Fatalf("expected no rubrics when IncludeRubric=false, got %d", len(noRubric.Rubrics))
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#OpenSpec storage taxonomy and structural quality standard
func TestAuditAllEightAdvisoryRules(t *testing.T) {
	dir := t.TempDir()

	// Build a spec that triggers rfc2119-keyword, scenario-markers-bold,
	// requirement-length, and spec-monolith-size.
	var big strings.Builder
	big.WriteString("# Big Spec\n\n## Purpose\n\nTests advisory rules.\n\n## Requirements\n\n")
	big.WriteString("### Requirement: Missing RFC2119 and too long\n\n")
	big.WriteString("this requirement uses lowercase shall and exceeds the 500 character requirement statement limit: ")
	big.WriteString(strings.Repeat("word ", 110))
	big.WriteString("\n\n#### Scenario: Unbolded markers\n\n- WHEN the caller runs\n- THEN it warns\n\n")
	for i := 1; i <= 31; i++ {
		fmt.Fprintf(&big, "### Requirement: Extra %d\n\nThe system SHALL handle item %d.\n\n#### Scenario: S%d\n\n- **WHEN** item %d\n- **THEN** ok\n\n", i, i, i, i)
	}

	writeFiles(t, dir, map[string]string{
		// Triggers monolith size, rfc2119, scenario-markers-bold, requirement-length, AND taxonomy-leaf-only (parent of sub/spec.md)
		"openspec/specs/lotan/parent/spec.md": big.String(),
		// Child spec under parent/
		"openspec/specs/lotan/parent/sub/spec.md": cleanSpec,
		// Too shallow (depth 1 < 2)
		"openspec/specs/shallow/spec.md": cleanSpec,
		// Too deep (depth 5 > 4)
		"openspec/specs/a/b/c/d/e/spec.md": cleanSpec,
		// Bloated README with Later delta:
		"openspec/specs/lotan/README.md": "# Index\n\n- **Later delta:** old history\n" + strings.Repeat("x", 25000),
		// Auto-discovered waiver with disallowed category
		".agents/spec-waivers.toml": `[[waiver]]
spec_ref = "openspec/specs/lotan/parent/sub/spec.md#Example behavior"
reason = "just-because: not in allowlist"
`,
	})

	rep, err := Audit(dir, Options{})
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	if rep.ExitCode() != 0 {
		t.Fatalf("advisory-only findings should exit 0, got %d:\n%s", rep.ExitCode(), rep.Text())
	}

	sevs := findingSeverities(rep)
	expectedWarnings := []string{
		RuleRFC2119Keyword,
		RuleScenarioMarkersBold,
		RuleRequirementLength,
		RuleSpecMonolithSize,
		RuleTaxonomyDepth,
		RuleTaxonomyLeafOnly,
		RuleReadmeBloat,
		RuleWaiverCategory,
	}
	for _, rule := range expectedWarnings {
		sev, ok := sevs[rule]
		if !ok {
			t.Errorf("missing expected advisory rule %q in findings:\n%s", rule, rep.Text())
			continue
		}
		if sev != speclint.SeverityWarning {
			t.Errorf("rule %q severity = %q, want warning", rule, sev)
		}
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Optional `.agents/spec-standards.toml` repository standards overlay
func TestAuditOverlayPromotionSuppressionTighteningAndLockedRefusal(t *testing.T) {
	dir := t.TempDir()
	spec := `# Spec

## Purpose

Tests overlay overrides.

## Requirements

### Requirement: Missing keyword and long

This statement has no uppercase keyword and is longer than forty characters in total.

#### Scenario: Basic

- **WHEN** invoked
- **THEN** runs
`
	writeFiles(t, dir, map[string]string{
		".git/HEAD":                        "ref: refs/heads/main\n",
		"openspec/specs/lotan/cap/spec.md": spec,
		".agents/spec-waivers.toml": `[[waiver]]
spec_ref = "openspec/specs/lotan/cap/spec.md#Missing keyword and long"
reason = "custom-cat: allowed by overlay"
`,
		".agents/spec-standards.toml": `schema_version = 1
waiver_categories = ["custom-cat:"]

[limits]
max_requirement_chars = 40

[[overrides]]
id = "rfc2119-keyword"
action = "error"
reason = "Require uppercase RFC 2119 keywords."

[[overrides]]
id = "requirement-length"
action = "suppress"
reason = "Suppressed for this test."
`,
	})

	// With builtin limits (no overlay), the 85-char requirement does not trigger requirement-length.
	builtin, err := specstd.Builtin()
	if err != nil {
		t.Fatalf("specstd.Builtin: %v", err)
	}
	baseRep, err := Audit(dir, Options{Standards: builtin})
	if err != nil {
		t.Fatalf("Audit with builtin standards: %v", err)
	}
	if _, ok := findingSeverities(baseRep)[RuleRequirementLength]; ok {
		t.Fatalf("expected %s not to fire with builtin limits, got:\n%s", RuleRequirementLength, baseRep.Text())
	}

	// Tightening max_requirement_chars alone makes the 85-char requirement fire as a warning.
	tightenOverlay := filepath.Join(t.TempDir(), "tighten-standards.toml")
	if err := os.WriteFile(tightenOverlay, []byte(`schema_version = 1

[limits]
max_requirement_chars = 40
`), 0o644); err != nil {
		t.Fatal(err)
	}
	tightRep, err := Audit(dir, Options{StandardsPath: tightenOverlay})
	if err != nil {
		t.Fatalf("Audit with tightened limits: %v", err)
	}
	if tightRep.ExitCode() != 0 {
		t.Fatalf("ExitCode = %d, want 0 for warning-only tightened limit:\n%s", tightRep.ExitCode(), tightRep.Text())
	}
	if got := findingSeverities(tightRep)[RuleRequirementLength]; got != speclint.SeverityWarning {
		t.Fatalf("expected %s warning under max_requirement_chars=40, got %q:\n%s", RuleRequirementLength, got, tightRep.Text())
	}

	// Auto-discovered overlay promotes rfc2119-keyword, suppresses requirement-length, and allows custom-cat:.
	rep, err := Audit(dir, Options{})
	if err != nil {
		t.Fatalf("Audit with overlay: %v", err)
	}
	if rep.Overlay != ".agents/spec-standards.toml" {
		t.Fatalf("Overlay = %q, want .agents/spec-standards.toml", rep.Overlay)
	}
	if rep.ExitCode() != 1 {
		t.Fatalf("ExitCode = %d, want 1 (promoted rfc2119-keyword)", rep.ExitCode())
	}
	sevs := findingSeverities(rep)
	if sevs[RuleRFC2119Keyword] != speclint.SeverityError {
		t.Errorf("expected %s promoted to error, got %q", RuleRFC2119Keyword, sevs[RuleRFC2119Keyword])
	}
	if _, ok := sevs[RuleRequirementLength]; ok {
		t.Errorf("expected %s to be suppressed, but found it", RuleRequirementLength)
	}
	if _, ok := sevs[RuleWaiverCategory]; ok {
		t.Errorf("expected custom waiver category to pass, got:\n%s", rep.Text())
	}

	// Attempting to suppress a locked rule must fail closed with specstd.ErrInvalid.
	badOverlay := filepath.Join(t.TempDir(), "bad-standards.toml")
	if err := os.WriteFile(badOverlay, []byte(`schema_version = 1
[[overrides]]
id = "sections-required"
action = "suppress"
reason = "Attempt to relax locked rule."
`), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err = Audit(dir, Options{StandardsPath: badOverlay})
	if !errors.Is(err, specstd.ErrInvalid) {
		t.Fatalf("expected specstd.ErrInvalid for relaxing locked rule, got: %v", err)
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#OpenSpec storage taxonomy and structural quality standard
func TestAuditWaiverAutoDiscoveryFromLifecycleToml(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"openspec/specs/lotan/cap/spec.md": cleanSpec,
		".agents/lifecycle.toml": `[spec_tests]
waiver_file = ".agents/custom-waivers.toml"
`,
		".agents/custom-waivers.toml": `[[waiver]]
spec_ref = "openspec/specs/lotan/cap/spec.md#Example behavior"
reason = "bad-prefix: should warn"
`,
		// Fallback file should NOT be used when lifecycle.toml names custom-waivers.toml.
		".agents/spec-waivers.toml": `[[waiver]]
spec_ref = "openspec/specs/lotan/cap/spec.md#Example behavior"
reason = "external-repo: valid"
`,
	})

	rep, err := Audit(dir, Options{})
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	if rep.WaiverFile != ".agents/custom-waivers.toml" {
		t.Fatalf("WaiverFile = %q, want .agents/custom-waivers.toml", rep.WaiverFile)
	}
	sevs := findingSeverities(rep)
	if sevs[RuleWaiverCategory] != speclint.SeverityWarning {
		t.Fatalf("expected %s warning from custom-waivers.toml, got:\n%s", RuleWaiverCategory, rep.Text())
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#OpenSpec storage taxonomy and structural quality standard
func TestAuditSingleFileModeSkipsRepoWideTaxonomyAndWaivers(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		".git/HEAD":                      "ref: refs/heads/main\n",
		"openspec/specs/shallow/spec.md": cleanSpec,
		"openspec/specs/lotan/README.md": "- **Later delta:** bloat\n",
		".agents/spec-waivers.toml": `[[waiver]]
spec_ref = "openspec/specs/shallow/spec.md#Example behavior"
reason = "bad-prefix: ignored in single-file mode"
`,
	})
	specFile := filepath.Join(dir, "openspec", "specs", "shallow", "spec.md")

	rep, err := Audit(specFile, Options{})
	if err != nil {
		t.Fatalf("Audit single file: %v", err)
	}
	if rep.Kind != speclint.ReportFile {
		t.Fatalf("Kind = %q, want %q", rep.Kind, speclint.ReportFile)
	}
	if len(rep.Findings) != 0 {
		t.Fatalf("expected 0 findings in single-file mode, got:\n%s", rep.Text())
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec` standards, lint, audit, and export-checker subcommands
func TestAuditRefusesSymlinkEscapingRootForReadmeAndWaiver(t *testing.T) {
	t.Run("escaping-readme", func(t *testing.T) {
		outside := t.TempDir()
		outsideFile := filepath.Join(outside, "README.md")
		if err := os.WriteFile(outsideFile, []byte("# Outside\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		repo := t.TempDir()
		writeFiles(t, repo, map[string]string{
			"openspec/specs/lotan/cap/spec.md": cleanSpec,
		})
		if err := os.Symlink(outsideFile, filepath.Join(repo, "openspec", "specs", "lotan", "README.md")); err != nil {
			t.Fatal(err)
		}
		if _, err := Audit(repo, Options{}); err == nil {
			t.Fatal("expected os.Root to refuse symlinked README escaping repo root")
		}
	})

	t.Run("escaping-waiver", func(t *testing.T) {
		outside := t.TempDir()
		outsideFile := filepath.Join(outside, "waivers.toml")
		if err := os.WriteFile(outsideFile, []byte("waiver = []\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		repo := t.TempDir()
		writeFiles(t, repo, map[string]string{
			"openspec/specs/lotan/cap/spec.md": cleanSpec,
		})
		if err := os.MkdirAll(filepath.Join(repo, ".agents"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, filepath.Join(repo, ".agents", "spec-waivers.toml")); err != nil {
			t.Fatal(err)
		}
		if _, err := Audit(repo, Options{}); err == nil {
			t.Fatal("expected os.Root to refuse symlinked waiver file escaping repo root")
		}
	})
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec` standards, lint, audit, and export-checker subcommands
// @spec-ref: openspec/specs/lotan/testing/spec.md#OpenSpec storage taxonomy and structural quality standard
func TestAuditSurfacesLintErrorWithExitCode1(t *testing.T) {
	dir := t.TempDir()
	noPurpose := `# Example Specification

## Requirements

### Requirement: Example behavior

The system SHALL perform the example action deterministically.

#### Scenario: Happy path

- **WHEN** the caller invokes the example action
- **THEN** the system succeeds
`
	writeFiles(t, dir, map[string]string{
		"openspec/specs/lotan/cap/spec.md": noPurpose,
	})

	rep, err := Audit(dir, Options{})
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	if rep.ExitCode() != 1 || !rep.HasErrors() {
		t.Fatalf("expected ExitCode=1 and HasErrors=true, got exit=%d:\n%s", rep.ExitCode(), rep.Text())
	}
	sevs := findingSeverities(rep)
	if sevs[speclint.RuleSectionsRequired] != speclint.SeverityError {
		t.Fatalf("expected %s error, got %q:\n%s", speclint.RuleSectionsRequired, sevs[speclint.RuleSectionsRequired], rep.Text())
	}
}

// @spec-ref: openspec/specs/lotan/configuration/lifecycle/spec.md#Optional `.agents/spec-standards.toml` repository standards overlay
func TestAuditOverlayCustomRegexRules(t *testing.T) {
	dir := t.TempDir()
	// Rules are declared in reverse ID order (z-no-todo before a-no-fixme) and
	// alpha/spec.md places FIXME on line 18 before TODO on line 19 while
	// beta/spec.md triggers both on line 18, so raw emission order is unsorted
	// by both line and rule ID.
	writeFiles(t, dir, map[string]string{
		"openspec/specs/lotan/alpha/spec.md": cleanSpec + "\nFIXME: earlier line\nTODO: later line\n",
		"openspec/specs/lotan/beta/spec.md":  cleanSpec + "\nTODO: FIXME: same line\n",
		".agents/spec-standards.toml": `schema_version = 1

[[rules]]
id = "z-no-todo"
category = "hygiene"
mode = "machine"
severity = "error"
summary = "Specs must not contain TODO markers."
rationale = "Unresolved TODOs leave contracts ambiguous."
sources = ["iso:29148"]
check = "regex-forbid"
[rules.params]
pattern = "TODO:"
message = "unresolved TODO marker"

[[rules]]
id = "a-no-fixme"
category = "hygiene"
mode = "machine"
severity = "error"
summary = "Specs must not contain FIXME markers."
rationale = "Unresolved FIXMEs leave contracts ambiguous."
sources = ["iso:29148"]
check = "regex-forbid"
[rules.params]
pattern = "FIXME:"
message = "unresolved FIXME marker"
`,
	})

	rep, err := Audit(dir, Options{})
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	if rep.ExitCode() != 1 {
		t.Fatalf("expected exit 1 for custom regex-forbid rules, got:\n%s", rep.Text())
	}

	type findingKey struct {
		Path string
		Line int
		Rule string
	}
	got := make([]findingKey, 0, len(rep.Findings))
	for _, f := range rep.Findings {
		if f.Severity != speclint.SeverityError {
			t.Errorf("finding %+v severity = %q, want error", f, f.Severity)
		}
		got = append(got, findingKey{Path: f.Path, Line: f.Line, Rule: f.Rule})
	}
	want := []findingKey{
		{Path: "openspec/specs/lotan/alpha/spec.md", Line: 18, Rule: "a-no-fixme"},
		{Path: "openspec/specs/lotan/alpha/spec.md", Line: 19, Rule: "z-no-todo"},
		{Path: "openspec/specs/lotan/beta/spec.md", Line: 18, Rule: "a-no-fixme"},
		{Path: "openspec/specs/lotan/beta/spec.md", Line: 18, Rule: "z-no-todo"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("findings = %+v, want %+v\n%s", got, want, rep.Text())
	}
}
