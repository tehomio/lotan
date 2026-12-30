package speclint

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const validSpec = `# Example Specification

## Purpose

Defines the observable behavior of the example capability.

## Requirements

### Requirement: Example behavior

The system SHALL perform the example action.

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

func errorRules(r Report) []string {
	var out []string
	for _, f := range r.Findings {
		if f.Severity == SeverityError && !slices.Contains(out, f.Rule) {
			out = append(out, f.Rule)
		}
	}
	slices.Sort(out)
	return out
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#OpenSpec storage taxonomy and structural quality standard
// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec` standards, lint, audit, and export-checker subcommands
func TestLintRepositoryCleanAndSkipsNonSpecDirsAndReadme(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"openspec/specs/lotan/cli/spec.md":            validSpec,
		"openspec/specs/lotan/cli/suites/spec.md":     validSpec,
		"openspec/specs/lotan/README.md":              "# Domain Index\n\nNo ## Purpose or ## Requirements here.\n",
		".git/openspec/specs/Bad_Dir/spec.md":         "broken",
		".worktrees/wt1/openspec/specs/Bad/spec.md":   "broken",
		"node_modules/pkg/openspec/specs/Bad/spec.md": "broken",
		"vendor/dep/openspec/specs/Bad/spec.md":       "broken",
		"docs/guide.md":                               "# Guide\n",
		"openspec/specs/lotan/testing/spec.md":        validSpec + "\nSee [guide](../../../../docs/guide.md).\n",
	})

	rep, err := Lint(dir, Options{})
	if err != nil {
		t.Fatalf("Lint: %v", err)
	}
	if rep.ExitCode() != 0 || rep.HasErrors() {
		t.Fatalf("expected clean lint, got findings:\n%s", rep.Text())
	}
	if rep.Kind != ReportRepository {
		t.Fatalf("Kind = %q, want %q", rep.Kind, ReportRepository)
	}
	specs, reqs, scens := rep.SummaryCounts()
	if specs != 3 || reqs != 3 || scens != 3 {
		t.Fatalf("SummaryCounts = (%d,%d,%d), want (3,3,3)", specs, reqs, scens)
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
	if decoded["specs_total"] != float64(3) {
		t.Fatalf("specs_total = %v, want 3", decoded["specs_total"])
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#OpenSpec storage taxonomy and structural quality standard
func TestLintSingleFileModeResolvesLinksAgainstRepoRoot(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		".git/HEAD":                            "ref: refs/heads/main\n",
		"docs/target.md":                       "# Target\n",
		"openspec/specs/lotan/example/spec.md": validSpec + "\nSee [target](../../../../docs/target.md).\n",
	})
	specFile := filepath.Join(dir, "openspec", "specs", "lotan", "example", "spec.md")

	rep, err := Lint(specFile, Options{})
	if err != nil {
		t.Fatalf("Lint single file: %v", err)
	}
	if rep.Kind != ReportFile {
		t.Fatalf("Kind = %q, want %q", rep.Kind, ReportFile)
	}
	if rep.ExitCode() != 0 {
		t.Fatalf("expected exit 0, got findings:\n%s", rep.Text())
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#OpenSpec storage taxonomy and structural quality standard
func TestLintSectionsRequiredIgnoresFencedCode(t *testing.T) {
	cases := []struct {
		name    string
		content string
		wantErr bool
	}{
		{
			name:    "missing purpose",
			content: "# Spec\n\n## Requirements\n\n### Requirement: A\n\nThe system SHALL work.\n\n#### Scenario: S\n- **WHEN** x\n- **THEN** y\n",
			wantErr: true,
		},
		{
			name:    "empty purpose",
			content: "# Spec\n\n## Purpose\n\n\n## Requirements\n\n### Requirement: A\n\nThe system SHALL work.\n\n#### Scenario: S\n- **WHEN** x\n- **THEN** y\n",
			wantErr: true,
		},
		{
			name:    "missing requirements",
			content: "# Spec\n\n## Purpose\n\nHas purpose.\n",
			wantErr: true,
		},
		{
			name:    "headings only inside fenced code",
			content: "# Spec\n\n```markdown\n## Purpose\n\nFake.\n\n## Requirements\n```\n",
			wantErr: true,
		},
		{
			name:    "valid",
			content: validSpec,
			wantErr: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, map[string]string{"openspec/specs/lotan/cap/spec.md": tc.content})
			rep, err := Lint(dir, Options{})
			if err != nil {
				t.Fatalf("Lint: %v", err)
			}
			gotErr := slices.Contains(errorRules(rep), RuleSectionsRequired)
			if gotErr != tc.wantErr {
				t.Fatalf("sections-required error = %v, want %v\n%s", gotErr, tc.wantErr, rep.Text())
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#OpenSpec storage taxonomy and structural quality standard
func TestLintRequirementTitleUniqueAndScenarioRequired(t *testing.T) {
	dir := t.TempDir()
	content := `# Spec

## Purpose

Tests duplicate titles and missing scenarios.

## Requirements

### Requirement: Same   title

The system SHALL do one thing.

#### Scenario: First
- **WHEN** called
- **THEN** returns

### Requirement: Same title

The system SHALL also fail duplicate check and missing scenario check.

` + "```markdown\n" + `### Requirement: Same title
#### Scenario: Fake inside fence
` + "```\n"

	writeFiles(t, dir, map[string]string{"openspec/specs/lotan/cap/spec.md": content})
	rep, err := Lint(dir, Options{})
	if err != nil {
		t.Fatalf("Lint: %v", err)
	}
	if rep.ExitCode() != 1 {
		t.Fatalf("ExitCode = %d, want 1", rep.ExitCode())
	}
	rules := errorRules(rep)
	if !slices.Contains(rules, RuleRequirementTitleUnique) {
		t.Errorf("expected %s, got %v", RuleRequirementTitleUnique, rules)
	}
	if !slices.Contains(rules, RuleScenarioRequired) {
		t.Errorf("expected %s, got %v", RuleScenarioRequired, rules)
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#OpenSpec storage taxonomy and structural quality standard
func TestLintLinksValidAndPathLeakAndPathKebabCase(t *testing.T) {
	dir := t.TempDir()
	content := validSpec + `
See [missing](./does-not-exist.md) and [escape](../../../../../../etc/passwd).
Machine path: /home/alice/projects/repo/file.go
Placeholder ok: /home/<user>/projects/repo/file.go
`
	writeFiles(t, dir, map[string]string{
		"openspec/specs/Lotan_Bad/cap/spec.md": content,
	})
	rep, err := Lint(dir, Options{})
	if err != nil {
		t.Fatalf("Lint: %v", err)
	}
	rules := errorRules(rep)
	for _, want := range []string{RuleLinksValid, RulePathLeak, RulePathKebabCase} {
		if !slices.Contains(rules, want) {
			t.Errorf("expected rule %q in %v\n%s", want, rules, rep.Text())
		}
	}
	var pathLeakLines []int
	for _, f := range rep.Findings {
		if f.Rule == RulePathLeak {
			pathLeakLines = append(pathLeakLines, f.Line)
		}
	}
	if len(pathLeakLines) != 1 {
		t.Errorf("expected 1 %s finding (machine path only, not <user> placeholder), got %d at lines %v\n%s",
			RulePathLeak, len(pathLeakLines), pathLeakLines, rep.Text())
	}
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#OpenSpec storage taxonomy and structural quality standard
func TestLintSecretLeakAnchoredTokensAndNoEcho(t *testing.T) {
	// Construct synthetic token shapes dynamically so test source stays clear of scanners.
	vaultLegacy := "s." + strings.Repeat("aB12", 6)
	vaultHVS := "hvs." + strings.Repeat("Xy90_", 5)
	ghp := "ghp_" + strings.Repeat("0123456789abcdef", 2) + "abcd"
	glpat := "glpat-" + strings.Repeat("abcd1234_-", 2)
	awsKey := "AKIA" + strings.Repeat("01234567", 2)
	anthKey := "sk-ant-" + strings.Repeat("AbCd1234_-", 2)
	pemHeader := "-----BEGIN " + "RSA PRIVATE KEY-----"

	positives := []struct {
		name  string
		line  string
		token string
	}{
		{"pem", pemHeader, pemHeader},
		{"vault-legacy-bol", vaultLegacy, vaultLegacy},
		{"vault-legacy-quoted", `token = "` + vaultLegacy + `"`, vaultLegacy},
		{"vault-hvs", "VAULT_TOKEN=" + vaultHVS, vaultHVS},
		{"github-pat", "token: " + ghp, ghp},
		{"gitlab-pat", "token: " + glpat, glpat},
		{"aws-akia", "key: " + awsKey, awsKey},
		{"anthropic", "key: " + anthKey, anthKey},
	}

	for _, tc := range positives {
		t.Run("detect/"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, map[string]string{
				"openspec/specs/lotan/sec/spec.md": validSpec + "\n" + tc.line + "\n",
			})
			rep, err := Lint(dir, Options{})
			if err != nil {
				t.Fatalf("Lint: %v", err)
			}
			if !slices.Contains(errorRules(rep), RuleSecretLeak) {
				t.Fatalf("expected %s for %s, got:\n%s", RuleSecretLeak, tc.name, rep.Text())
			}
			for _, f := range rep.Findings {
				if f.Rule == RuleSecretLeak && strings.Contains(f.Message, tc.token) {
					t.Errorf("finding message echoed secret token: %q", f.Message)
				}
			}
		})
	}

	// Unanchored "s." preceded by [A-Za-z0-9._-] must NOT trigger secret-leak.
	negatives := []struct {
		name string
		line string
	}{
		{"alpha-prefix", "docs." + strings.Repeat("aB12", 6)},
		{"digit-prefix", "9s." + strings.Repeat("aB12", 6)},
		{"dot-prefix", "a.s." + strings.Repeat("aB12", 6)},
		{"underscore-prefix", "foo_s." + strings.Repeat("aB12", 6)},
		{"dash-prefix", "foo-s." + strings.Repeat("aB12", 6)},
		{"too-long-vault-legacy", "s." + strings.Repeat("aB12", 7)},
	}
	for _, tc := range negatives {
		t.Run("ignore/"+tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeFiles(t, dir, map[string]string{
				"openspec/specs/lotan/sec/spec.md": validSpec + "\n" + tc.line + "\n",
			})
			rep, err := Lint(dir, Options{})
			if err != nil {
				t.Fatalf("Lint: %v", err)
			}
			if slices.Contains(errorRules(rep), RuleSecretLeak) {
				t.Fatalf("unexpected %s for %s:\n%s", RuleSecretLeak, tc.name, rep.Text())
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/suites/spec.md#`lotan spec` standards, lint, audit, and export-checker subcommands
func TestLintExit2OnInvalidTargetGlobOversizeAndSymlinkEscape(t *testing.T) {
	t.Run("missing-target", func(t *testing.T) {
		if _, err := Lint(filepath.Join(t.TempDir(), "nope"), Options{}); err == nil {
			t.Fatal("expected error for missing target")
		}
	})

	t.Run("invalid-glob", func(t *testing.T) {
		dir := t.TempDir()
		for _, bad := range []string{"/abs/**/spec.md", "../escape/spec.md", "openspec//spec.md"} {
			if _, err := Lint(dir, Options{SpecGlob: bad}); err == nil {
				t.Errorf("expected error for invalid glob %q", bad)
			}
		}
	})

	t.Run("oversize-file", func(t *testing.T) {
		dir := t.TempDir()
		writeFiles(t, dir, map[string]string{
			"openspec/specs/lotan/big/spec.md": validSpec + strings.Repeat("a", 500),
		})
		if _, err := Lint(dir, Options{MaxFileBytes: 200}); err == nil {
			t.Fatal("expected error for oversize file")
		}
	})

	t.Run("symlink-escaping-root-spec", func(t *testing.T) {
		outside := t.TempDir()
		outsideFile := filepath.Join(outside, "secret.md")
		if err := os.WriteFile(outsideFile, []byte(validSpec), 0o644); err != nil {
			t.Fatal(err)
		}
		repo := t.TempDir()
		specDir := filepath.Join(repo, "openspec", "specs", "lotan", "escape")
		if err := os.MkdirAll(specDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outsideFile, filepath.Join(specDir, "spec.md")); err != nil {
			t.Fatal(err)
		}
		if _, err := Lint(repo, Options{}); err == nil {
			t.Fatal("expected os.Root to refuse symlinked spec escaping repo root")
		}
	})

	t.Run("symlink-escaping-root-link-target", func(t *testing.T) {
		outside := t.TempDir()
		outsideFile := filepath.Join(outside, "doc.md")
		if err := os.WriteFile(outsideFile, []byte("# Outside\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		repo := t.TempDir()
		writeFiles(t, repo, map[string]string{
			"openspec/specs/lotan/cap/spec.md": validSpec + "\nSee [out](./escape.md).\n",
		})
		if err := os.Symlink(outsideFile, filepath.Join(repo, "openspec", "specs", "lotan", "cap", "escape.md")); err != nil {
			t.Fatal(err)
		}
		rep, err := Lint(repo, Options{})
		if err != nil {
			t.Fatalf("Lint: %v", err)
		}
		if !slices.Contains(errorRules(rep), RuleLinksValid) {
			t.Fatalf("expected %s for symlink escaping root, got:\n%s", RuleLinksValid, rep.Text())
		}
	})
}

// @spec-ref: openspec/specs/lotan/testing/spec.md#OpenSpec storage taxonomy and structural quality standard
func TestLintDiscoversNestedVendorCapabilityWhileSkippingRootDirs(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, map[string]string{
		"openspec/specs/billing/vendor/spec.md":       validSpec,
		"openspec/specs/vendor/spec.md":               "# Vendor\n\n## Purpose\n\nVendor rules.\n\n## Requirements\n\n### Requirement: Missing scenario\n\nThe system SHALL enforce rules.\n",
		"openspec/specs/.git/Bad_Dir/spec.md":         "broken",
		".worktrees/wt1/openspec/specs/Bad/spec.md":   "broken",
		"node_modules/pkg/openspec/specs/Bad/spec.md": "broken",
		"vendor/dep/openspec/specs/Bad/spec.md":       "broken",
	})

	rep, err := Lint(dir, Options{SpecGlob: "**/spec.md"})
	if err != nil {
		t.Fatalf("Lint: %v", err)
	}
	specs, _, _ := rep.SummaryCounts()
	if specs != 2 {
		t.Fatalf("specs_total = %d, want 2 (nested vendor capabilities only); files=%v", specs, rep.Files)
	}
	if got := errorRules(rep); !slices.Equal(got, []string{RuleScenarioRequired}) {
		t.Fatalf("errorRules = %v, want [%s]\n%s", got, RuleScenarioRequired, rep.Text())
	}
}
